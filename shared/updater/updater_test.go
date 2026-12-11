package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var errFake = errors.New("fake command failed")

// fakeRunner records every command and answers through handle, so no real
// sudo/mv/systemctl ever runs in tests.
type fakeRunner struct {
	mu     sync.Mutex
	calls  []string
	handle func(name string, args []string) ([]byte, error)
}

func newFakeRunner(handle func(name string, args []string) ([]byte, error)) *fakeRunner {
	return &fakeRunner{mu: sync.Mutex{}, calls: nil, handle: handle}
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	_, err := f.record(name, args)

	return err
}

func (f *fakeRunner) Output(_ context.Context, name string, args ...string) ([]byte, error) {
	return f.record(name, args)
}

func (f *fakeRunner) CombinedOutput(_ context.Context, name string, args ...string) ([]byte, error) {
	return f.record(name, args)
}

func (f *fakeRunner) record(name string, args []string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	f.mu.Unlock()

	if f.handle == nil {
		return nil, errFake
	}

	return f.handle(name, args)
}

func (f *fakeRunner) called(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, call := range f.calls {
		if strings.HasPrefix(call, prefix) {
			return true
		}
	}

	return false
}

// testUpdater returns an updater whose output goes to the returned buffer,
// whose commands go to runner, and that never sleeps.
func testUpdater(t *testing.T, runner commandRunner) (*updater, *bytes.Buffer) {
	t.Helper()

	var out bytes.Buffer

	upd := newUpdater()
	upd.apiURL = "http://127.0.0.1:0/unused"
	upd.downloadBase = "http://127.0.0.1:0/unused"
	upd.lockPath = filepath.Join(t.TempDir(), "update.lock")
	upd.retryDelay = time.Millisecond
	upd.goos = "linux"
	upd.goarch = "amd64"
	upd.out = &out
	upd.errOut = &out
	upd.cmd = runner
	upd.sleep = func(context.Context, time.Duration) error { return nil }
	// Test binaries live in t.TempDir(); only go-build paths count as dev.
	upd.tempRoots = nil
	// Releases in tests are signed with a throwaway key, never the real one.
	upd.publicKey = testReleaseKey(t).public

	return upd, &out
}

func TestNewUpdater(t *testing.T) {
	upd := newUpdater()

	if upd.apiURL != apiURL || upd.downloadBase != downloadBaseURL || upd.lockPath != lockFile {
		t.Fatalf("newUpdater must point at GitHub and the shared lock: %+v", upd)
	}

	if upd.retryDelay != retryDelay || upd.cmd == nil || upd.executable == nil || upd.sleep == nil || upd.rename == nil {
		t.Fatal("newUpdater left a dependency unset")
	}

	if upd.out != os.Stdout || upd.errOut != os.Stderr {
		t.Fatal("newUpdater must write to the real stdout/stderr")
	}

	if len(upd.tempRoots) == 0 {
		t.Fatal("newUpdater must refuse binaries in the temp dirs")
	}

	if upd.maxChecksumsBytes != maxChecksumsSize || upd.maxArchiveBytes != maxArchiveSize {
		t.Fatalf("newUpdater download caps = %d/%d", upd.maxChecksumsBytes, upd.maxArchiveBytes)
	}
}

func TestDefaultUpdateOptions(t *testing.T) {
	opts := DefaultUpdateOptions()
	if !opts.VerifySSL || opts.Force || opts.SkipBackup || opts.SkipService || opts.Timeout != 15*time.Minute {
		t.Fatalf("unexpected defaults: %+v", opts)
	}
}

func TestUpdateTimeout(t *testing.T) {
	opts := DefaultUpdateOptions()
	opts.Timeout = 0

	if got := updateTimeout(opts); got != defaultUpdateTimeout {
		t.Fatalf("zero timeout must fall back to the default, got %v", got)
	}

	opts.Timeout = time.Second
	if got := updateTimeout(opts); got != time.Second {
		t.Fatalf("explicit timeout must be kept, got %v", got)
	}
}

func TestSleepContext(t *testing.T) {
	err := sleepContext(context.Background(), time.Millisecond)
	if err != nil {
		t.Fatalf("short sleep: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err = sleepContext(ctx, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

// fakeRelease is what the fake GitHub server publishes.
type fakeRelease struct {
	tag        string
	binaryBase string
	binary     []byte
	checksum   string // "" = use the real sha256 of the archive.
}

// newFakeGitHub serves the releases API, checksums.txt and the archive for
// one release, the way github.com lays them out.
func newFakeGitHub(t *testing.T, rel fakeRelease) *httptest.Server {
	t.Helper()

	archiveName := detectArchiveName(rel.tag, rel.binaryBase, "linux", "amd64")
	archive := tarGzBytes(t, rel.binaryBase, rel.binary)

	sum := rel.checksum
	if sum == "" {
		raw := sha256.Sum256(archive)
		sum = hex.EncodeToString(raw[:])
	}

	checksums := sum + "  " + archiveName + "\n"

	mux := http.NewServeMux()
	mux.HandleFunc("/latest", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, fmt.Sprintf(`{"tag_name":%q,"html_url":"https://example.test/%s"}`, rel.tag, rel.tag))
	})
	mux.HandleFunc("/download/"+rel.tag+"/checksums.txt", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, checksums)
	})
	mux.HandleFunc("/download/"+rel.tag+"/checksums.txt.minisig", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, string(testReleaseKey(t).sign(checksums)))
	})
	mux.HandleFunc("/download/"+rel.tag+"/"+archiveName, func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, string(archive))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv
}

func writeBody(t *testing.T, writer http.ResponseWriter, body string) {
	t.Helper()

	_, err := writer.Write([]byte(body))
	if err != nil {
		t.Errorf("write response: %v", err)
	}
}

// selfUpdateFixture wires an updater to a fake GitHub and a fake installed
// binary, and keeps os.MkdirTemp inside the test's temp dir.
type selfUpdateFixture struct {
	upd        *updater
	out        *bytes.Buffer
	runner     *fakeRunner
	currentBin string
}

func newSelfUpdateFixture(t *testing.T, rel fakeRelease, installedVersion string) selfUpdateFixture {
	t.Helper()

	t.Setenv("TMPDIR", t.TempDir())

	srv := newFakeGitHub(t, rel)

	currentBin := writeTestFile(t, filepath.Join(t.TempDir(), rel.binaryBase), []byte("old-binary"))

	runner := newFakeRunner(func(name string, args []string) ([]byte, error) {
		switch {
		case name == "pgrep":
			return nil, errFake
		case len(args) == 1 && args[0] == "version":
			return []byte(rel.binaryBase + " " + installedVersion + "\n"), nil
		default:
			return nil, nil
		}
	})

	upd, out := testUpdater(t, runner)
	upd.apiURL = srv.URL + "/latest"
	upd.downloadBase = srv.URL + "/download"
	upd.executable = func() (string, error) { return currentBin, nil }

	return selfUpdateFixture{upd: upd, out: out, runner: runner, currentBin: currentBin}
}

func TestSelfUpdate_InstallsNewerRelease(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("new-binary"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, DefaultUpdateOptions())
	if err != nil {
		t.Fatalf("selfUpdate: %v\n%s", err, fix.out)
	}

	if got := readTestFile(t, fix.currentBin); string(got) != "new-binary" {
		t.Fatalf("installed binary = %q, want the release binary", got)
	}

	_, err = os.Stat(fix.currentBin + ".backup.v1.3.0")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup must be removed after a verified install, stat err = %v", err)
	}

	for _, want := range []string{"Archive integrity verified", "Successfully updated to v1.4.0"} {
		if !strings.Contains(fix.out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, fix.out)
		}
	}

	if fix.runner.called("sudo systemctl") {
		t.Error("the CLI is not a service and must not be restarted")
	}

	if fix.runner.called("sudo rm") {
		t.Error("sudo rm must not run when the backup was removed without it")
	}

	unlock, err := fix.upd.acquireLock()
	if err != nil {
		t.Fatalf("lock must be released after the update: %v", err)
	}

	unlock()
}

func TestSelfUpdate_DaemonRestartsService(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: daemonBinary, binary: []byte("new-daemon"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", daemonBinary, DefaultUpdateOptions())
	if err != nil {
		t.Fatalf("selfUpdate: %v\n%s", err, fix.out)
	}

	if !fix.runner.called("sudo systemctl restart nextdeployd") {
		t.Fatalf("daemon update must restart the service, calls: %v", fix.runner.calls)
	}
}

// TestUpdate_DaemonInstallWithoutRestart is what the running daemon uses: it
// installs, says so, and leaves the restart to the daemon, which waits for
// running deploys first.
func TestUpdate_DaemonInstallWithoutRestart(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: daemonBinary, binary: []byte("new-daemon"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")

	opts := DefaultUpdateOptions()
	opts.SkipService = true

	installed, err := fix.upd.update(context.Background(), "v1.3.0", daemonBinary, opts)
	if err != nil || !installed {
		t.Fatalf("update: installed=%v err=%v\n%s", installed, err, fix.out)
	}

	if fix.runner.called("sudo systemctl") {
		t.Errorf("the daemon's own update must not restart it, calls: %v", fix.runner.calls)
	}

	installed, err = fix.upd.update(context.Background(), "v1.4.0", daemonBinary, opts)
	if err != nil || installed {
		t.Fatalf("up to date: installed=%v err=%v", installed, err)
	}

	installed, err = fix.upd.update(context.Background(), "v1.5.0", daemonBinary, opts)
	if err == nil || installed {
		t.Fatalf("a downgrade: installed=%v err=%v", installed, err)
	}
}

func TestSelfUpdate_SkipServiceAndBackup(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: daemonBinary, binary: []byte("new-daemon"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")

	opts := DefaultUpdateOptions()
	opts.SkipService = true
	opts.SkipBackup = true

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", daemonBinary, opts)
	if err != nil {
		t.Fatalf("selfUpdate: %v", err)
	}

	if fix.runner.called("sudo systemctl") {
		t.Error("SkipService must not restart the service")
	}

	if strings.Contains(fix.out.String(), "Creating backup") {
		t.Error("SkipBackup must not create a backup")
	}
}

func TestSelfUpdate_VersionMismatchKeepsBackup(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("new-binary"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.3.9")

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, nil)
	if err != nil {
		t.Fatalf("selfUpdate: %v", err)
	}

	backup := fix.currentBin + ".backup.v1.3.0"
	if got := readTestFile(t, backup); string(got) != "old-binary" {
		t.Fatalf("backup = %q, want the old binary", got)
	}

	if !strings.Contains(fix.out.String(), "Backup preserved at: "+backup) {
		t.Fatalf("output must point at the preserved backup:\n%s", fix.out)
	}
}

func TestSelfUpdate_AlreadyUpToDate(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("new"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")

	err := fix.upd.selfUpdate(context.Background(), "v1.4.0", cliBinary, DefaultUpdateOptions())
	if err != nil {
		t.Fatalf("selfUpdate: %v", err)
	}

	if !strings.Contains(fix.out.String(), "Already up to date (v1.4.0)") {
		t.Fatalf("output:\n%s", fix.out)
	}

	if got := readTestFile(t, fix.currentBin); string(got) != "old-binary" {
		t.Fatal("binary must not change when already up to date")
	}
}

func TestSelfUpdate_RefusesDowngradeWithoutForce(t *testing.T) {
	rel := fakeRelease{tag: "v1.2.0", binaryBase: cliBinary, binary: []byte("older"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.2.0")

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, DefaultUpdateOptions())
	if !errors.Is(err, errDowngrade) {
		t.Fatalf("want errDowngrade, got %v", err)
	}

	updErr, ok := errors.AsType[*UpdateError](err)
	if !ok || updErr.Stage != stageVersion {
		t.Fatalf("want stage %q, got %v", stageVersion, err)
	}

	opts := DefaultUpdateOptions()
	opts.Force = true

	err = fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, opts)
	if err != nil {
		t.Fatalf("forced downgrade: %v", err)
	}

	if got := readTestFile(t, fix.currentBin); string(got) != "older" {
		t.Fatalf("forced downgrade must install, got %q", got)
	}
}

func TestSelfUpdate_ChecksumMismatchAborts(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("tampered"), checksum: "deadbeef"}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, DefaultUpdateOptions())
	if !errors.Is(err, errChecksumMismatch) {
		t.Fatalf("want errChecksumMismatch, got %v", err)
	}

	if got := readTestFile(t, fix.currentBin); string(got) != "old-binary" {
		t.Fatal("a tampered archive must never be installed")
	}
}

func TestSelfUpdate_BrokenBinaryAborts(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("crashes"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")
	fix.runner.handle = func(string, []string) ([]byte, error) { return []byte("segfault"), errFake }

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, DefaultUpdateOptions())

	updErr, ok := errors.AsType[*UpdateError](err)
	if !ok || updErr.Stage != stageVerification || updErr.Message != "binary test failed" {
		t.Fatalf("want binary test failure, got %v", err)
	}

	if got := readTestFile(t, fix.currentBin); string(got) != "old-binary" {
		t.Fatal("a binary that does not run must never be installed")
	}
}

func TestSelfUpdate_MissingAssetFailsDownload(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("x"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")
	fix.upd.goarch = "riscv64" // no such asset on the fake server.

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, DefaultUpdateOptions())
	if !errors.Is(err, errBinaryNotPublished) {
		t.Fatalf("want errBinaryNotPublished, got %v", err)
	}
}

func TestSelfUpdate_RejectsDevBinary(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.executable = func() (string, error) { return "/home/me/.cache/go-build/x/exe/nextdeploy", nil }

	err := upd.selfUpdate(context.Background(), "v1.0.0", cliBinary, DefaultUpdateOptions())
	if !errors.Is(err, errUnsafeBinaryPath) {
		t.Fatalf("want errUnsafeBinaryPath, got %v", err)
	}
}

func TestSelfUpdate_LockFailure(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.lockPath = filepath.Join(t.TempDir(), "missing-dir", "update.lock")

	err := upd.selfUpdate(context.Background(), "v1.0.0", cliBinary, DefaultUpdateOptions())

	updErr, ok := errors.AsType[*UpdateError](err)
	if !ok || updErr.Stage != stageLock {
		t.Fatalf("want lock stage error, got %v", err)
	}
}

func TestSelfUpdate_ReleaseFetchFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)

	runner := newFakeRunner(func(string, []string) ([]byte, error) { return nil, nil })
	upd, out := testUpdater(t, runner)
	upd.apiURL = srv.URL
	upd.executable = func() (string, error) { return "/usr/local/bin/nextdeploy", nil }

	err := upd.selfUpdate(context.Background(), "v1.0.0", cliBinary, DefaultUpdateOptions())

	statusErr, ok := errors.AsType[*statusError](err)
	if !ok || statusErr.code != http.StatusBadGateway {
		t.Fatalf("want HTTP 502 status error, got %v", err)
	}

	if !strings.Contains(out.String(), "nextdeploy is currently running") {
		t.Fatalf("pgrep success must print the running warning:\n%s", out)
	}
}

func TestResolveCurrentBinary_FallsBackWhenExecutableUnknown(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.executable = func() (string, error) { return "", errFake }

	got, err := upd.resolveCurrentBinary(daemonBinary)
	if err != nil || got != "/usr/local/bin/nextdeployd" {
		t.Fatalf("resolveCurrentBinary = %q, %v", got, err)
	}
}

func TestFetchLatest_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		<-req.Context().Done()
	}))
	t.Cleanup(srv.Close)

	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.apiURL = srv.URL
	upd.sleep = sleepContext

	_, err := upd.fetchLatest(context.Background(), 20*time.Millisecond)

	updErr, ok := errors.AsType[*UpdateError](err)
	if !ok || updErr.Message != "timeout fetching latest release" {
		t.Fatalf("want timeout UpdateError, got %v", err)
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded in the chain, got %v", err)
	}
}

func TestReplaceBinary(t *testing.T) {
	t.Run("restores backup when install fails", func(t *testing.T) {
		dir := t.TempDir()
		currentBin := filepath.Join(dir, "nextdeploy")
		backupBin := writeTestFile(t, filepath.Join(dir, "nextdeploy.backup"), []byte("old"))

		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.replaceBinary(context.Background(), filepath.Join(dir, "missing"), currentBin, backupBin)

		updErr, ok := errors.AsType[*UpdateError](err)
		if !ok || updErr.Stage != stageInstall || !updErr.Recoverable {
			t.Fatalf("want recoverable install error, got %v", err)
		}

		if got := readTestFile(t, currentBin); string(got) != "old" {
			t.Fatalf("backup must be restored, got %q", got)
		}
	})

	t.Run("critical when restore fails too", func(t *testing.T) {
		dir := t.TempDir()
		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.replaceBinary(context.Background(), filepath.Join(dir, "missing"),
			filepath.Join(dir, "nextdeploy"), filepath.Join(dir, "missing-backup"))

		updErr, ok := errors.AsType[*UpdateError](err)
		if !ok || updErr.Stage != stageCritical || updErr.Recoverable {
			t.Fatalf("want non-recoverable critical error, got %v", err)
		}
	})

	t.Run("no backup is not recoverable", func(t *testing.T) {
		dir := t.TempDir()
		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.replaceBinary(context.Background(), filepath.Join(dir, "missing"), filepath.Join(dir, "nd"), "")

		updErr, ok := errors.AsType[*UpdateError](err)
		if !ok || updErr.Stage != stageInstall || updErr.Recoverable {
			t.Fatalf("want non-recoverable install error, got %v", err)
		}
	})
}

func TestAtomicReplace_SudoOnlyForPermissionErrors(t *testing.T) {
	t.Run("permission error falls back to sudo mv", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		dst := filepath.Join(dir, "dst")

		runner := newFakeRunner(func(string, []string) ([]byte, error) { return nil, nil })
		upd, _ := testUpdater(t, runner)
		upd.rename = func(string, string) error {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrPermission}
		}

		err := upd.atomicReplace(context.Background(), src, dst)
		if err != nil {
			t.Fatalf("sudo mv fallback should succeed: %v", err)
		}

		if !runner.called("sudo mv "+src+" "+dst) || runner.called("mv ") {
			t.Fatalf("want only sudo mv, calls: %v", runner.calls)
		}
	})

	t.Run("sudo mv failure is reported", func(t *testing.T) {
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.rename = func(string, string) error { return os.ErrPermission }

		err := upd.atomicReplace(context.Background(), "a", "b")
		if !errors.Is(err, errFake) {
			t.Fatalf("want the sudo failure, got %v", err)
		}
	})

	t.Run("other errors never copy across filesystems", func(t *testing.T) {
		dir := t.TempDir()
		runner := newFakeRunner(func(string, []string) ([]byte, error) { return nil, nil })
		upd, _ := testUpdater(t, runner)

		err := upd.atomicReplace(context.Background(), filepath.Join(dir, "missing"), filepath.Join(dir, "dst"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("want the rename error, got %v", err)
		}

		if len(runner.calls) != 0 {
			t.Fatalf("no mv fallback may run, calls: %v", runner.calls)
		}
	})
}

func TestBackup(t *testing.T) {
	t.Run("copy failure falls back to sudo and then gives up", func(t *testing.T) {
		upd, out := testUpdater(t, newFakeRunner(nil))
		job := updateJob{
			current: "v1.0.0", binaryBase: cliBinary, currentBin: filepath.Join(t.TempDir(), "missing"),
			tag: "v1.1.0", opts: DefaultUpdateOptions(),
		}

		got := upd.backup(context.Background(), job)
		if got != "" {
			t.Fatalf("failed backup must return \"\", got %q", got)
		}

		if !strings.Contains(out.String(), "failed to create backup") {
			t.Fatalf("output:\n%s", out)
		}
	})

	t.Run("sudo cp fallback succeeds", func(t *testing.T) {
		runner := newFakeRunner(func(string, []string) ([]byte, error) { return nil, nil })
		upd, _ := testUpdater(t, runner)
		currentBin := filepath.Join(t.TempDir(), "missing")
		job := updateJob{current: "v1.0.0", binaryBase: cliBinary, currentBin: currentBin, tag: "v1.1.0", opts: DefaultUpdateOptions()}

		got := upd.backup(context.Background(), job)
		if got != currentBin+".backup.v1.0.0" {
			t.Fatalf("backup path = %q", got)
		}

		if !runner.called("sudo cp " + currentBin) {
			t.Fatalf("want sudo cp fallback, calls: %v", runner.calls)
		}
	})
}

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src := writeTestFile(t, filepath.Join(dir, "src"), []byte("payload"))

	t.Run("copies", func(t *testing.T) {
		dst := filepath.Join(dir, "dst")

		err := copyFile(src, dst)
		if err != nil {
			t.Fatal(err)
		}

		if got := readTestFile(t, dst); string(got) != "payload" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("missing source", func(t *testing.T) {
		err := copyFile(filepath.Join(dir, "nope"), filepath.Join(dir, "dst2"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("want os.ErrNotExist, got %v", err)
		}
	})

	t.Run("unwritable destination", func(t *testing.T) {
		err := copyFile(src, filepath.Join(dir, "missing-dir", "dst"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("want os.ErrNotExist, got %v", err)
		}
	})

	t.Run("source is a directory", func(t *testing.T) {
		err := copyFile(dir, filepath.Join(t.TempDir(), "dst"))
		if err == nil {
			t.Fatal("copying a directory must fail")
		}
	})
}

func TestSetPermissions(t *testing.T) {
	t.Run("chmod succeeds", func(t *testing.T) {
		runner := newFakeRunner(nil)
		upd, _ := testUpdater(t, runner)
		path := writeTestFile(t, filepath.Join(t.TempDir(), "bin"), []byte("x"))

		err := upd.setPermissions(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}

		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}

		if info.Mode().Perm() != 0o755 {
			t.Fatalf("mode = %v, want 0755", info.Mode().Perm())
		}

		if len(runner.calls) != 0 {
			t.Fatalf("no sudo needed, calls: %v", runner.calls)
		}
	})

	t.Run("falls back to sudo chmod", func(t *testing.T) {
		runner := newFakeRunner(nil)
		upd, _ := testUpdater(t, runner)
		path := filepath.Join(t.TempDir(), "missing")

		err := upd.setPermissions(context.Background(), path)
		if !errors.Is(err, errFake) {
			t.Fatalf("want sudo error, got %v", err)
		}

		if !runner.called("sudo chmod 755 " + path) {
			t.Fatalf("calls: %v", runner.calls)
		}
	})
}

// Regression: the backup used to be removed with os.Remove AND then
// unconditionally with `sudo rm -f`, prompting for a password even when the
// plain remove had already worked.
func TestRemoveBackup(t *testing.T) {
	t.Run("plain remove needs no sudo", func(t *testing.T) {
		runner := newFakeRunner(nil)
		upd, _ := testUpdater(t, runner)
		path := writeTestFile(t, filepath.Join(t.TempDir(), "bak"), []byte("x"))

		upd.removeBackup(context.Background(), path)

		_, err := os.Stat(path)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backup should be gone, stat err = %v", err)
		}

		if len(runner.calls) != 0 {
			t.Fatalf("sudo must not run, calls: %v", runner.calls)
		}
	})

	t.Run("already gone needs no sudo", func(t *testing.T) {
		runner := newFakeRunner(nil)
		upd, _ := testUpdater(t, runner)

		upd.removeBackup(context.Background(), filepath.Join(t.TempDir(), "missing"))

		if len(runner.calls) != 0 {
			t.Fatalf("sudo must not run, calls: %v", runner.calls)
		}
	})

	t.Run("refused remove falls back to sudo", func(t *testing.T) {
		runner := newFakeRunner(nil)
		upd, out := testUpdater(t, runner)
		// A non-empty directory makes os.Remove fail without needing root.
		path := filepath.Join(t.TempDir(), "bak")
		writeTestFile(t, filepath.Join(mkdir(t, path), "child"), []byte("x"))

		upd.removeBackup(context.Background(), path)

		if !runner.called("sudo rm -f " + path) {
			t.Fatalf("want sudo rm fallback, calls: %v", runner.calls)
		}

		if !strings.Contains(out.String(), "could not remove backup") {
			t.Fatalf("a failed sudo rm must be reported:\n%s", out)
		}
	})
}

func mkdir(t *testing.T, path string) string {
	t.Helper()

	err := os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func TestRestartService_ReportsFailure(t *testing.T) {
	upd, out := testUpdater(t, newFakeRunner(nil))

	upd.restartService(context.Background(), daemonBinary)

	if !strings.Contains(out.String(), "Please restart manually: sudo systemctl restart nextdeployd") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestReportInstalledVersion_UnreadableVersion(t *testing.T) {
	upd, out := testUpdater(t, newFakeRunner(nil))

	upd.reportInstalledVersion(context.Background(), "/bin/nd", "v1.0.0", "")

	if !strings.Contains(out.String(), "Could not verify installed version") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestFinishInstall_WarnsWhenChmodFails(t *testing.T) {
	upd, out := testUpdater(t, newFakeRunner(nil))
	job := updateJob{
		current: "v1.0.0", binaryBase: cliBinary, currentBin: filepath.Join(t.TempDir(), "missing"),
		tag: "v1.1.0", opts: DefaultUpdateOptions(),
	}

	upd.finishInstall(context.Background(), job, "")

	if !strings.Contains(out.String(), "could not set permissions") {
		t.Fatalf("output:\n%s", out)
	}
}

func TestClearCommandCache_IgnoresFailures(t *testing.T) {
	runner := newFakeRunner(nil)
	upd, _ := testUpdater(t, runner)

	upd.clearCommandCache(context.Background())

	if !runner.called("bash -c hash -r") || !runner.called("zsh -c rehash") {
		t.Fatalf("calls: %v", runner.calls)
	}
}

func TestStartCheck_DevVersionIsSilent(t *testing.T) {
	// "dev" and "" return before any network call, so Print gets the empty
	// result well inside its wait.
	for _, version := range []string{"dev", ""} {
		var out bytes.Buffer

		StartCheck(version).Print(&out, time.Minute)

		if out.Len() != 0 {
			t.Fatalf("StartCheck(%q) printed %q", version, out.String())
		}
	}
}

func TestWarnf_ScrubsAndWrites(t *testing.T) {
	upd, out := testUpdater(t, newFakeRunner(nil))

	upd.warnf("warning: %s\n", "disk full")

	if out.String() != "warning: disk full\n" {
		t.Fatalf("got %q", out)
	}
}
