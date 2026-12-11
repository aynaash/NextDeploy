// Package updater fetches NextDeploy releases from GitHub and replaces the
// installed nextdeploy CLI or nextdeployd daemon binary in place.
package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"aead.dev/minisign"
	"github.com/gofrs/flock"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	githubOwner     = "aynaash"
	githubRepo      = "nextdeploy"
	apiURL          = "https://api.github.com/repos/" + githubOwner + "/" + githubRepo + "/releases/latest"
	downloadBaseURL = "https://github.com/" + githubOwner + "/" + githubRepo + "/releases/download"
	lockFile        = "/tmp/nextdeploy-update.lock"
	maxRetries      = 3
	retryDelay      = 2 * time.Second
	// maxBinarySize bounds how many bytes we will extract from a downloaded
	// archive, so a maliciously-crafted (or corrupt) archive cannot exhaust disk
	// via a decompression bomb. The real binaries are ~25-30MB; 512MiB is a
	// generous ceiling that still fails closed.
	maxBinarySize = 512 << 20

	// defaultUpdateTimeout bounds the "fetch latest release" phase.
	defaultUpdateTimeout = 15 * time.Minute

	// execPerm is the mode for installed and downloaded binaries: they must
	// stay executable by every user, exactly like `install -m 755`.
	execPerm fs.FileMode = 0o755

	goosWindows  = "windows"
	cliBinary    = "nextdeploy"
	daemonBinary = "nextdeployd"
	sudoCmd      = "sudo"
)

// Stage names reported in UpdateError.Stage.
const (
	stageAPI          = "api"
	stageLock         = "lock"
	stageValidation   = "validation"
	stageVersion      = "version"
	stageTemp         = "temp"
	stageDownload     = "download"
	stageVerification = "verification"
	stageExtraction   = "extraction"
	stageInstall      = "install"
	stageCritical     = "critical"

	// unverifiedReleaseMessage is the UpdateError message when a release
	// archive cannot be checked against checksums.txt, or fails the check.
	unverifiedReleaseMessage = "refusing to install a release that did not verify against checksums.txt"
)

// errChecksumsUnavailable and errNoChecksumEntry refuse an update that cannot
// be verified: checksums.txt is required, not optional.
var (
	errChecksumsUnavailable = errors.New("checksums.txt could not be downloaded")
	errNoChecksumEntry      = errors.New("checksums.txt has no entry for")
)

var (
	errRateLimited        = errors.New("rate limited")
	errUnsafeBinaryPath   = errors.New("binary path")
	errDowngrade          = errors.New("use --force to downgrade")
	errChecksumMismatch   = errors.New("checksum mismatch")
	errBinaryNotPublished = errors.New("binary not found (may still be building)")
	errIncompleteDownload = errors.New("incomplete download")
	errVersionOutput      = errors.New("unexpected version output")
	errBinaryNotInArchive = errors.New("binary not found in archive")
	errBinaryTooLarge     = errors.New("extracted binary exceeds size limit")
	// errBadDownloadURL is a download URL no request can be built from: a
	// retry would fail the same way, so it is not retried.
	errBadDownloadURL = errors.New("invalid download URL")
	// errUpdateInProgress means another process holds the update lock.
	errUpdateInProgress = errors.New("another update is in progress")
)

type Release struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
}

// UpdateOptions configures the update process.
type UpdateOptions struct {
	Force       bool          // Force downgrade if current is newer.
	Timeout     time.Duration // Overall update timeout.
	VerifySSL   bool          // Verify SSL certificates.
	SkipBackup  bool          // Skip backup creation.
	SkipService bool          // Skip service restart.
}

// DefaultUpdateOptions returns sensible defaults.
func DefaultUpdateOptions() *UpdateOptions {
	return &UpdateOptions{
		Force:       false,
		Timeout:     defaultUpdateTimeout,
		VerifySSL:   true,
		SkipBackup:  false,
		SkipService: false,
	}
}

type UpdateError struct {
	Stage       string
	Message     string
	Recoverable bool
	Err         error
}

// newUpdateError builds an *UpdateError with every field set explicitly.
func newUpdateError(stage, message string, recoverable bool, err error) *UpdateError {
	return &UpdateError{Stage: stage, Message: message, Recoverable: recoverable, Err: err}
}

func (e *UpdateError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Stage, e.Message, e.Err)
	}

	return fmt.Sprintf("[%s] %s", e.Stage, e.Message)
}

func (e *UpdateError) Unwrap() error {
	return e.Err
}

// statusError reports an HTTP response that was not 200 OK.
type statusError struct {
	code int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("HTTP %d", e.code)
}

// updater holds everything the update flow touches in the outside world, so
// tests can point it at an httptest server, a temp dir and a fake command
// runner. Production code always builds it with newUpdater.
type updater struct {
	apiURL       string
	downloadBase string
	lockPath     string
	retryDelay   time.Duration
	goos         string
	goarch       string
	out          io.Writer
	errOut       io.Writer
	cmd          commandRunner
	executable   func() (string, error)
	sleep        func(ctx context.Context, d time.Duration) error
	// rename moves a staged binary over the installed one; os.Rename in
	// production, so tests can see where the staged file lives.
	rename func(oldPath, newPath string) error
	// tempRoots are the temp dirs a binary to replace must not live in.
	tempRoots []string
	// maxChecksumsBytes and maxArchiveBytes cap the checksums.txt and
	// release archive downloads.
	maxChecksumsBytes int64
	maxArchiveBytes   int64
	// publicKey verifies checksums.txt.minisig; the embedded release key in
	// production. firstSigned is FirstSignedVersion: from it on, a release
	// without a signature is refused.
	publicKey   minisign.PublicKey
	firstSigned string
}

// newUpdater returns an updater wired to GitHub, the real filesystem and
// the real process environment.
func newUpdater() *updater {
	return &updater{
		apiURL:       apiURL,
		downloadBase: downloadBaseURL,
		lockPath:     lockFile,
		retryDelay:   retryDelay,
		goos:         runtime.GOOS,
		goarch:       runtime.GOARCH,
		out:          os.Stdout,
		errOut:       os.Stderr,
		cmd:          execRunner{stdout: os.Stdout, stderr: os.Stderr},
		executable:   os.Executable,
		sleep:        sleepContext,
		rename:       os.Rename,
		tempRoots:    tempRoots(),

		maxChecksumsBytes: maxChecksumsSize,
		maxArchiveBytes:   maxArchiveSize,
		publicKey:         mustReleaseKey(),
		firstSigned:       FirstSignedVersion,
	}
}

// updateJob describes one in-place binary replacement.
type updateJob struct {
	current    string // version that is running now.
	binaryBase string // "nextdeploy" or "nextdeployd".
	currentBin string // path of the binary being replaced.
	tag        string // release tag being installed.
	opts       *UpdateOptions
}

// LatestRelease fetches the latest published release from GitHub.
func LatestRelease() (Release, error) {
	return newUpdater().latestRelease(context.Background())
}

// SelfUpdate performs an atomic update of the nextdeploy binary.
func SelfUpdate(current string) error {
	return SelfUpdateWithOptions(current, DefaultUpdateOptions())
}

// SelfUpdateDaemon performs an atomic update of the nextdeployd daemon.
func SelfUpdateDaemon(current string) error {
	opts := DefaultUpdateOptions()
	opts.SkipService = false

	return newUpdater().selfUpdate(context.Background(), current, daemonBinary, opts)
}

// InstallDaemonUpdate installs a newer nextdeployd over the running binary
// without restarting the service, and reports whether it installed one. The
// running daemon calls it on itself: a restart now would kill any deploy in
// flight, so the daemon queues its own restart once no deploy holds a lock.
func InstallDaemonUpdate(current string) (installed bool, err error) {
	opts := DefaultUpdateOptions()
	opts.SkipService = true

	return newUpdater().update(context.Background(), current, daemonBinary, opts)
}

// SelfUpdateWithOptions performs an update with custom options.
func SelfUpdateWithOptions(current string, opts *UpdateOptions) error {
	return newUpdater().selfUpdate(context.Background(), current, cliBinary, opts)
}

// ReleaseArchiveName is the GoReleaser archive name of binaryBase for tag on
// goos/goarch, e.g. nextdeployd_1.3.0_linux_amd64.tar.gz. It matches the
// entry in checksums.txt, so DownloadVerifiedForCLI can find the archive's sum.
func ReleaseArchiveName(tag, binaryBase, goos, goarch string) string {
	return detectArchiveName(tag, binaryBase, goos, goarch)
}

// DownloadVerifiedForCLI downloads a release asset to destPath and checks it
// against the release's checksums.txt: the same steps self-update takes.
func DownloadVerifiedForCLI(version, assetName, destPath string, opts *UpdateOptions) error {
	return newUpdater().downloadVerified(context.Background(), version, assetName, destPath, opts)
}

// ExtractBinaryForCLI is an exported wrapper for CLI tools.
func ExtractBinaryForCLI(archivePath, binaryName, destPath string) error {
	return extractBinary(archivePath, binaryName, destPath)
}

// selfUpdate is update for callers that only need the error.
func (u *updater) selfUpdate(ctx context.Context, current, binaryBase string, opts *UpdateOptions) error {
	_, err := u.update(ctx, current, binaryBase, opts)

	return err
}

// update is the core update flow: lock, resolve, fetch, verify, install. It
// reports whether it installed a release; up to date is (false, nil).
func (u *updater) update(
	ctx context.Context, current, binaryBase string, opts *UpdateOptions,
) (installed bool, err error) {
	if opts == nil {
		opts = DefaultUpdateOptions()
	}

	unlock, err := u.acquireLock()
	if err != nil {
		return false, err
	}
	defer unlock()

	currentBin, err := u.resolveCurrentBinary(binaryBase)
	if err != nil {
		return false, err
	}

	if u.isProcessRunning(ctx, binaryBase) {
		u.printf("⚠️  %s is currently running. Continuing anyway...\n", binaryBase)
	}

	u.printf(" Current version: %s\n", current)
	u.printf(" Fetching latest release info...\n")

	latest, err := u.fetchLatest(ctx, updateTimeout(opts))
	if err != nil {
		return false, err
	}

	proceed, err := u.shouldUpdate(latest.TagName, current, opts)
	if err != nil || !proceed {
		return false, err
	}

	u.printf("📈 Updating %s -> %s\n", current, latest.TagName)

	job := updateJob{current: current, binaryBase: binaryBase, currentBin: currentBin, tag: latest.TagName, opts: opts}

	err = u.installRelease(ctx, job)
	if err != nil {
		return false, err
	}

	return true, nil
}

// updateTimeout is opts.Timeout, or the default when the caller left it zero.
func updateTimeout(opts *UpdateOptions) time.Duration {
	if opts.Timeout == 0 {
		return defaultUpdateTimeout
	}

	return opts.Timeout
}

// acquireLock takes an exclusive flock on the update lock file and returns
// the function that releases it. A second update fails while the first holds
// it. The kernel drops the lock when its holder exits, so a lock file left by
// a crashed update never blocks the next one.
//
// The file itself is left in place on unlock: deleting it would let a
// waiting process lock the unlinked file while a third locks a new one.
func (u *updater) acquireLock() (func(), error) {
	fileLock := flock.New(filepath.Clean(u.lockPath))

	locked, err := fileLock.TryLock()
	if err != nil {
		return nil, newUpdateError(stageLock, "cannot take the update lock", true, err)
	}

	if !locked {
		return nil, newUpdateError(stageLock, "another update is in progress", true,
			fmt.Errorf("%w: %s is locked", errUpdateInProgress, u.lockPath))
	}

	return func() { ignoreErr(fileLock.Unlock()) }, nil
}

// resolveCurrentBinary returns the path of the binary to replace and refuses
// to replace a `go run` build or anything living in a temp dir.
func (u *updater) resolveCurrentBinary(binaryBase string) (string, error) {
	currentBin, err := u.executable()
	if err != nil {
		currentBin = "/usr/local/bin/" + binaryBase
	}

	if isDevBinaryPathIn(currentBin, u.tempRoots) {
		return "", newUpdateError(stageValidation, "cannot update from development/temp binary", false,
			fmt.Errorf("%w: %s", errUnsafeBinaryPath, currentBin))
	}

	return currentBin, nil
}

// tempRoots lists the system temp dirs: os.TempDir() ($TMPDIR, which is
// /var/folders/.../T on macOS) and, off Windows, /tmp and /var/tmp.
func tempRoots() []string {
	roots := []string{os.TempDir()}
	if runtime.GOOS != goosWindows {
		roots = append(roots, "/tmp", "/var/tmp")
	}

	return roots
}

// isDevBinaryPathIn reports whether path is a `go run`/`go test` build or a
// binary living in a temp dir: neither is an install to replace. It is when
// path has a Go build-cache or go-build
// work dir element (see isGoBuildElem), or lies under one of
// tempRoots. Paths and roots are compared both as given and with symlinks
// resolved, since macOS links /tmp and /var into /private.
func isDevBinaryPathIn(path string, tempRoots []string) bool {
	paths := pathForms(path)

	return hasGoBuildElem(paths) || underTempRoot(paths, tempRoots)
}

// hasGoBuildElem reports whether any of paths has a go-build element.
func hasGoBuildElem(paths []string) bool {
	for _, candidate := range paths {
		for elem := range strings.SplitSeq(filepath.ToSlash(candidate), "/") {
			if isGoBuildElem(elem) {
				return true
			}
		}
	}

	return false
}

// underTempRoot reports whether any of paths lies under one of roots, each
// root taken as given and with symlinks resolved.
func underTempRoot(paths, roots []string) bool {
	for _, root := range roots {
		for _, rootForm := range pathForms(root) {
			// A temp dir of "/" would make every path a temp path.
			if filepath.Dir(rootForm) == rootForm {
				continue
			}

			for _, candidate := range paths {
				if isWithin(candidate, rootForm) {
					return true
				}
			}
		}
	}

	return false
}

// isGoBuildElem reports whether a path element is the Go build cache
// ("go-build") or a `go run`/`go test` work dir ("go-build" plus digits).
func isGoBuildElem(elem string) bool {
	digits, ok := strings.CutPrefix(elem, "go-build")
	if !ok {
		return false
	}

	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}

	return true
}

// pathForms returns path made absolute and clean, plus its symlink-resolved
// form when that exists and differs.
func pathForms(path string) []string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}

	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil || resolved == abs {
		return []string{abs}
	}

	return []string{abs, resolved}
}

// isWithin reports whether path is root or lies below it.
func isWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}

	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// fetchLatest fetches the latest release, giving up after timeout.
func (u *updater) fetchLatest(ctx context.Context, timeout time.Duration) (Release, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	latest, err := u.latestRelease(fetchCtx)
	if err == nil {
		return latest, nil
	}

	ctxErr := fetchCtx.Err()
	if ctxErr != nil {
		return Release{}, newUpdateError(stageAPI, "timeout fetching latest release", true, ctxErr)
	}

	return Release{}, err
}

// shouldUpdate decides whether tag should replace current. It returns
// false with no error when already up to date, and an error for a downgrade
// that was not forced.
func (u *updater) shouldUpdate(tag, current string, opts *UpdateOptions) (bool, error) {
	if tag == current {
		u.printf(" Already up to date (%s).\n", current)

		return false, nil
	}

	if compareVersions(tag, current) < 0 && !opts.Force {
		return false, newUpdateError(stageVersion,
			fmt.Sprintf("current version %s is newer than %s", current, tag), true, errDowngrade)
	}

	return true, nil
}

// installRelease downloads, verifies and installs job.tag over job.currentBin.
// The archive is unpacked in a temp dir, but the binary that replaces
// job.currentBin is first copied next to it, so the final rename stays on one
// filesystem and is atomic.
func (u *updater) installRelease(ctx context.Context, job updateJob) error {
	tmpDir, err := os.MkdirTemp("", job.binaryBase+"-update-*")
	if err != nil {
		return newUpdateError(stageTemp, "failed to create temp directory", true, err)
	}
	defer removeAllBestEffort(tmpDir)

	newBin, err := u.prepareBinary(ctx, job, tmpDir)
	if err != nil {
		return err
	}

	staged, err := u.stageBinary(ctx, newBin, job.currentBin)
	if err != nil {
		return newUpdateError(stageInstall, "failed to stage the new binary next to "+job.currentBin, true, err)
	}
	// After a successful rename the staged file is gone and this is a no-op.
	defer u.removeWithSudo(ctx, staged, "staged binary")

	backupBin := u.backup(ctx, job)

	err = u.replaceBinary(ctx, staged, job.currentBin, backupBin)
	if err != nil {
		return err
	}

	u.finishInstall(ctx, job, backupBin)

	return nil
}

// stageBinary copies src into dst's directory under a hidden temp name
// (".nextdeploy.new-*"), mode 0755 and synced to disk, and returns its path.
// When that directory is not writable it copies with sudo instead.
func (u *updater) stageBinary(ctx context.Context, src, dst string) (string, error) {
	dir := filepath.Dir(dst)
	prefix := "." + filepath.Base(dst) + ".new-"

	staged, err := writeStaged(src, dir, prefix+"*")
	if err == nil {
		return staged, nil
	}

	if !errors.Is(err, fs.ErrPermission) {
		return "", err
	}

	staged = filepath.Join(dir, prefix+strconv.Itoa(os.Getpid()))

	sudoErr := u.cmd.Run(ctx, sudoCmd, "install", "-m", "755", src, staged)
	if sudoErr != nil {
		return "", fmt.Errorf("stage %s with sudo: %w", staged, sudoErr)
	}

	// install(1) does not fsync; flush before the rename makes it live.
	ignoreErr(u.cmd.Run(ctx, sudoCmd, "sync"))

	return staged, nil
}

// writeStaged copies src to a new temp file in dir named by pattern, makes it
// executable and syncs it. On failure nothing is left behind.
func writeStaged(src, dir, pattern string) (staged string, err error) {
	source, err := os.Open(filepath.Clean(src))
	if err != nil {
		return "", fmt.Errorf("open %s: %w", src, err)
	}
	defer closeBestEffort(source)

	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("create staged binary in %s: %w", dir, err)
	}

	defer func() {
		err = joinClose(err, file)
		if err != nil {
			removeBestEffort(file.Name())
		}
	}()

	_, err = io.Copy(file, source)
	if err != nil {
		return "", fmt.Errorf("copy %s to %s: %w", src, file.Name(), err)
	}

	err = file.Chmod(execPerm)
	if err != nil {
		return "", fmt.Errorf("chmod %s: %w", file.Name(), err)
	}

	err = file.Sync()
	if err != nil {
		return "", fmt.Errorf("sync %s: %w", file.Name(), err)
	}

	return file.Name(), nil
}

// prepareBinary downloads the release archive into tmpDir, verifies it,
// extracts the binary and checks that it runs. It returns the binary's path.
func (u *updater) prepareBinary(ctx context.Context, job updateJob, tmpDir string) (string, error) {
	archiveName := detectArchiveName(job.tag, job.binaryBase, u.goos, u.goarch)
	archivePath := filepath.Join(tmpDir, archiveName)
	newBin := filepath.Join(tmpDir, job.binaryBase+".new")

	err := u.downloadVerified(ctx, job.tag, archiveName, archivePath, job.opts)
	if err != nil {
		return "", err
	}

	u.printf(" Extracting binary...\n")

	extBinName := job.binaryBase
	if u.goos == goosWindows {
		extBinName += ".exe"
	}

	err = extractBinary(archivePath, extBinName, newBin)
	if err != nil {
		return "", newUpdateError(stageExtraction, "failed to extract binary from archive", true, err)
	}

	u.printf(" Binary extracted\n")
	u.printf("🔍 Testing new binary...\n")

	err = u.verifyBinary(ctx, newBin)
	if err != nil {
		return "", newUpdateError(stageVerification, "binary test failed", true, err)
	}

	u.printf(" Binary test passed\n")

	return newBin, nil
}

// backup copies the current binary aside and returns the backup path, or ""
// when backups are disabled or the copy failed.
func (u *updater) backup(ctx context.Context, job updateJob) string {
	if job.opts.SkipBackup {
		return ""
	}

	backupBin := job.currentBin + ".backup." + job.current
	u.printf(" Creating backup: %s\n", filepath.Base(backupBin))

	err := u.copyFileWithSudo(ctx, job.currentBin, backupBin)
	if err != nil {
		u.warnf("⚠️  Warning: failed to create backup: %v\n", err)

		return ""
	}

	return backupBin
}

// replaceBinary moves newBin over currentBin, restoring backupBin if the
// move fails.
func (u *updater) replaceBinary(ctx context.Context, newBin, currentBin, backupBin string) error {
	u.printf(" Installing update...\n")

	err := u.atomicReplace(ctx, newBin, currentBin)
	if err == nil {
		return nil
	}

	if backupBin != "" {
		u.printf("  Update failed, restoring from backup...\n")

		restoreErr := u.atomicReplace(ctx, backupBin, currentBin)
		if restoreErr != nil {
			return newUpdateError(stageCritical, "update failed AND backup restore failed", false,
				fmt.Errorf("original: %w, restore: %w", err, restoreErr))
		}
	}

	return newUpdateError(stageInstall, "failed to install update", backupBin != "", err)
}

// finishInstall runs the best-effort steps after the binary is in place.
func (u *updater) finishInstall(ctx context.Context, job updateJob, backupBin string) {
	err := u.setPermissions(ctx, job.currentBin)
	if err != nil {
		u.warnf("  Warning: could not set permissions: %v\n", err)
	}

	u.printf(" Verifying installed version...\n")
	u.reportInstalledVersion(ctx, job.currentBin, job.tag, backupBin)

	if isDaemonBinary(job.binaryBase) && !job.opts.SkipService {
		u.restartService(ctx, job.binaryBase)
	}

	u.clearCommandCache(ctx)

	u.printf(" You may need to restart your terminal or run 'hash -r'\n")
}

// reportInstalledVersion checks the version the installed binary reports,
// and removes the backup only when it matches tag.
func (u *updater) reportInstalledVersion(ctx context.Context, binPath, tag, backupBin string) {
	installedVersion, err := u.getVersionFromBinary(ctx, binPath)

	switch {
	case err != nil:
		u.printf("  Warning: Could not verify installed version: %v\n", err)
	case compareVersions(installedVersion, tag) != 0:
		u.printf("  Warning: Version mismatch. Expected %s, got %s\n", tag, installedVersion)

		if backupBin != "" {
			u.printf("ℹ️  Backup preserved at: %s\n", backupBin)
		}
	default:
		u.printf(" Successfully updated to %s\n", tag)

		if backupBin != "" {
			u.removeBackup(ctx, backupBin)
		}
	}
}

// isDaemonBinary reports whether binaryBase names a daemon that runs as a
// systemd service.
func isDaemonBinary(binaryBase string) bool {
	return strings.Contains(binaryBase, "daemon") || strings.Contains(binaryBase, daemonBinary)
}

// restartService restarts a systemd service, printing manual steps on failure.
func (u *updater) restartService(ctx context.Context, service string) {
	u.printf(" Restarting service...\n")

	err := u.cmd.Run(ctx, sudoCmd, "systemctl", "restart", service)
	if err != nil {
		u.printf("⚠️  Note: could not restart %s service: %v\n", service, err)
		u.printf("ℹ️  Please restart manually: sudo systemctl restart %s\n", service)
	}
}

// verifyBinary ensures the downloaded binary runs.
func (u *updater) verifyBinary(ctx context.Context, binPath string) error {
	output, err := u.cmd.CombinedOutput(ctx, binPath, "version")
	if err != nil {
		return fmt.Errorf("binary test failed: %w\nOutput: %s", err, output)
	}

	return nil
}

// getVersionFromBinary asks binPath for its version.
func (u *updater) getVersionFromBinary(ctx context.Context, binPath string) (string, error) {
	output, err := u.cmd.Output(ctx, binPath, "version")
	if err != nil {
		return "", fmt.Errorf("read version of %s: %w", binPath, err)
	}

	return parseVersionOutput(output)
}

// versionField is the index of the version in `nextdeploy version` output
// ("nextdeploy v1.2.3 ...").
const versionField = 1

// parseVersionOutput extracts the version from `<binary> version` output.
func parseVersionOutput(output []byte) (string, error) {
	fields := strings.Fields(string(output))
	if len(fields) > versionField {
		return fields[versionField], nil
	}

	return "", fmt.Errorf("%w: %s", errVersionOutput, output)
}

// isProcessRunning checks if a process with the given name is running.
func (u *updater) isProcessRunning(ctx context.Context, name string) bool {
	_, err := u.cmd.Output(ctx, "pgrep", "-f", name)

	return err == nil
}

// copyFileWithSudo copies a file, using sudo if necessary.
func (u *updater) copyFileWithSudo(ctx context.Context, src, dst string) error {
	err := copyFile(src, dst)
	if err == nil {
		return nil
	}

	sudoErr := u.cmd.Run(ctx, sudoCmd, "cp", src, dst)
	if sudoErr != nil {
		return fmt.Errorf("copy %s to %s with sudo: %w", src, dst, sudoErr)
	}

	return nil
}

// copyFile performs a regular file copy. A failed Close of dst is reported,
// because it can mean the copy never reached the disk.
func copyFile(src, dst string) (err error) {
	source, err := os.Open(filepath.Clean(src))
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer closeBestEffort(source)

	destination, err := os.Create(filepath.Clean(dst))
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer func() { err = joinClose(err, destination) }()

	_, err = io.Copy(destination, source)
	if err != nil {
		return fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}

	return nil
}

// atomicReplace renames src over dst. src must be in dst's directory (see
// stageBinary), so the rename is atomic: dst is always the old binary or the
// new one, never a partial copy. Only a permission error falls back to
// `sudo mv`, which is the same same-filesystem rename run as root; any other
// failure is returned rather than retried as a cross-filesystem copy.
func (u *updater) atomicReplace(ctx context.Context, src, dst string) error {
	err := u.rename(src, dst)
	if err == nil {
		syncDir(filepath.Dir(dst))

		return nil
	}

	if !errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("rename %s to %s: %w", src, dst, err)
	}

	sudoErr := u.cmd.Run(ctx, sudoCmd, "mv", src, dst)
	if sudoErr != nil {
		return fmt.Errorf("move %s to %s with sudo: %w", src, dst, sudoErr)
	}

	return nil
}

// syncDir fsyncs dir so a rename inside it survives a crash. Best effort:
// some platforms (Windows) cannot sync a directory.
func syncDir(dir string) {
	handle, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return
	}
	defer closeBestEffort(handle)

	ignoreErr(handle.Sync())
}

// setPermissions sets proper executable permissions.
func (u *updater) setPermissions(ctx context.Context, path string) error {
	err := os.Chmod(path, execPerm)
	if err == nil {
		return nil
	}

	sudoErr := u.cmd.Run(ctx, sudoCmd, "chmod", "755", path)
	if sudoErr != nil {
		return fmt.Errorf("chmod %s with sudo: %w", path, sudoErr)
	}

	return nil
}

// removeBackup deletes a backup binary, falling back to sudo only when a
// plain remove was refused.
func (u *updater) removeBackup(ctx context.Context, path string) {
	u.removeWithSudo(ctx, path, "backup")
}

// removeWithSudo deletes path, falling back to `sudo rm -f` only when a plain
// remove was refused. A missing file is not an error. what names the file in
// the warning.
func (u *updater) removeWithSudo(ctx context.Context, path, what string) {
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return
	}

	runErr := u.cmd.Run(ctx, sudoCmd, "rm", "-f", path)
	if runErr != nil {
		u.printf("  Warning: could not remove %s %s: %v\n", what, path, runErr)
	}
}

// clearCommandCache clears the shell command cache.
func (u *updater) clearCommandCache(ctx context.Context) {
	// Try bash hash -r.
	_, bashErr := u.cmd.Output(ctx, "bash", "-c", "hash -r 2>/dev/null")
	ignoreErr(bashErr)
	// Try zsh rehash.
	_, zshErr := u.cmd.Output(ctx, "zsh", "-c", "rehash 2>/dev/null")
	ignoreErr(zshErr)
}

// printf writes progress output. A failed write to the terminal is not
// actionable, so it is ignored.
func (u *updater) printf(format string, args ...any) {
	writef(u.out, format, args...)
}

// warnf is printf with secrets scrubbed, for messages that embed errors.
func (u *updater) warnf(format string, args ...any) {
	_, err := sensitive.Fprintf(u.out, format, args...)
	ignoreErr(err)
}

// sleepContext waits for d, or until ctx is done.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait interrupted: %w", ctx.Err())
	}
}

func ignoreErr(err error) {
	_ = err
}

func closeBestEffort(c io.Closer) {
	if c == nil {
		return
	}

	ignoreErr(c.Close())
}

// joinClose closes c and returns err joined with any Close failure. Use it
// in a defer for files that were written, where Close can report lost data:
//
//	defer func() { err = joinClose(err, file) }()
func joinClose(err error, c io.Closer) error {
	closeErr := c.Close()
	if closeErr != nil {
		return errors.Join(err, fmt.Errorf("close: %w", closeErr))
	}

	return err
}

func removeBestEffort(path string) {
	if path == "" {
		return
	}

	ignoreErr(os.Remove(path))
}

func removeAllBestEffort(path string) {
	if path == "" {
		return
	}

	ignoreErr(os.RemoveAll(path))
}
