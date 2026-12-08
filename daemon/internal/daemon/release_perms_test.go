package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ownAccount is the test process's own uid/gid, so Lchown succeeds
// without root.
func ownAccount() *serviceOwner {
	return &serviceOwner{uid: os.Getuid(), gid: os.Getgid()}
}

func modeOf(t *testing.T, path string) fs.FileMode {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	return info.Mode().Perm()
}

// The release pass keeps execute bits (node_modules/.bin/next, esbuild,
// prisma engines) and drops world access; the old `chmod 0644` stripped them.
func TestEnsureReleasePermissionsKeepsExecuteBits(t *testing.T) {
	captureCommandHandlerLog(t)

	release := t.TempDir()
	bin := filepath.Join(release, "node_modules", ".bin")

	err := os.MkdirAll(bin, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	writeCommandHandlerFile(t, filepath.Join(bin, "next"), "#!/usr/bin/env node")
	writeCommandHandlerFile(t, filepath.Join(release, "server.js"), "x")

	err = os.Chmod(filepath.Join(bin, "next"), 0o755) // #nosec G302 -- an executable as shipped, the case under test.
	if err != nil {
		t.Fatal(err)
	}

	err = os.Chmod(filepath.Join(release, "server.js"), 0o666) // #nosec G302 -- world-writable input the pass must tighten.
	if err != nil {
		t.Fatal(err)
	}

	ensureReleasePermissions(release, ownAccount())

	for path, want := range map[string]fs.FileMode{
		release:                             0o750,
		bin:                                 0o750,
		filepath.Join(bin, "next"):          0o750,
		filepath.Join(release, "server.js"): 0o640,
	} {
		if got := modeOf(t, path); got != want {
			t.Errorf("%s mode = %v, want %v", path, got, want)
		}
	}
}

// A symlink in the release to a file outside it is re-owned as a link
// (Lchown) and never chmod-ed through: the target keeps its mode.
func TestEnsureReleasePermissionsDoesNotFollowSymlinks(t *testing.T) {
	captureCommandHandlerLog(t)

	outside := filepath.Join(t.TempDir(), "shadow")
	writeCommandHandlerFile(t, outside, "root:*:")

	err := os.Chmod(outside, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()

	err = os.Chmod(outsideDir, 0o700) // #nosec G302 -- a directory; the mode is the assertion.
	if err != nil {
		t.Fatal(err)
	}

	release := t.TempDir()

	err = os.Symlink(outside, filepath.Join(release, "public-shadow"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(outsideDir, filepath.Join(release, "etc"))
	if err != nil {
		t.Fatal(err)
	}

	ensureReleasePermissions(release, ownAccount())

	if got := modeOf(t, outside); got != 0o600 {
		t.Errorf("symlink target mode = %v, want 0600 (followed the link)", got)
	}

	if got := modeOf(t, outsideDir); got != 0o700 {
		t.Errorf("symlinked dir mode = %v, want 0700 (followed the link)", got)
	}
}

// Only the fresh release is walked: an older release the app could write
// while it was live (and plant links in) is never touched.
func TestPlaceShipReleaseLeavesOlderReleasesAlone(t *testing.T) {
	captureCommandHandlerLog(t)

	handler, _ := newCommandHandlerTestSandbox(t)
	handler.serviceOwner = ownAccount()
	appDir := filepath.Join(handler.dirs().apps, commandHandlerTestApp)
	old := filepath.Join(appDir, "releases", "1-old")

	err := os.MkdirAll(old, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	planted := filepath.Join(old, "planted")
	writeCommandHandlerFile(t, planted, "x")

	err = os.Chmod(planted, 0o604) // #nosec G302 -- an odd mode the pass would change if it walked here.
	if err != nil {
		t.Fatal(err)
	}

	upload := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(upload, "server.js"), "x")

	releaseDir, err := handler.placeShipRelease(commandHandlerTestApp, "2-new", upload)
	if err != nil {
		t.Fatal(err)
	}

	if got := modeOf(t, planted); got != 0o604 {
		t.Errorf("older release file mode = %v, want 0604 untouched", got)
	}

	if got := modeOf(t, old); got != 0o700 {
		t.Errorf("older release dir mode = %v, want 0700 untouched", got)
	}

	if got := modeOf(t, filepath.Join(releaseDir, "server.js")); got != 0o640 {
		t.Errorf("new release server.js mode = %v, want 0640", got)
	}

	for _, dir := range []string{appDir, filepath.Join(appDir, "releases")} {
		if got := modeOf(t, dir); got != appDirsPerm {
			t.Errorf("%s mode = %v, want %v", dir, got, appDirsPerm)
		}
	}
}

// A `releases` symlink planted by the app user (old installs gave it the app
// dir) is refused instead of followed.
func TestSecureAppDirsRefusesSymlink(t *testing.T) {
	appDir := t.TempDir()
	target := t.TempDir()

	err := os.Symlink(target, filepath.Join(appDir, "releases"))
	if err != nil {
		t.Fatal(err)
	}

	err = secureAppDirs(appDir, ownAccount())
	if err == nil || !strings.Contains(err.Error(), "without following links") {
		t.Fatalf("secureAppDirs = %v, want a refusal", err)
	}
}

func TestEnsureReleasePermissionsLogsFailures(t *testing.T) {
	captured := captureCommandHandlerLog(t)

	ensureReleasePermissions(filepath.Join(t.TempDir(), "missing"), nil)

	if !strings.Contains(captured.String(), "open release") {
		t.Errorf("log = %s", captured.String())
	}
}

// Off-server there is no nextdeploy account: the handler logs and leaves
// ownership alone.
func TestReleaseOwnerWithoutAccount(t *testing.T) {
	captured := captureCommandHandlerLog(t)
	handler := new(CommandHandler)

	_, err := lookupServiceOwner()
	if err == nil {
		t.Skip("a nextdeploy account exists on this machine")
	}

	if owner := handler.releaseOwner(); owner != nil {
		t.Fatalf("releaseOwner = %+v, want nil", owner)
	}

	if !strings.Contains(captured.String(), "release files keep their owner") {
		t.Errorf("log = %s", captured.String())
	}
}
