package daemon

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Run as root on Linux with a nextdeploy account
// (NEXTDEPLOY_ROOT_TESTS=1; see md/learning/nextcompile-js-fixes/VPS1.md):
// the old pass, `find <app> ( ! -user nextdeploy ... ) -exec chown`, made a
// symlink planted in an older release give its target (here a stand-in for
// /etc/shadow) to nextdeploy.
func TestPlaceShipReleaseAsRootKeepsLinkTargetsOwners(t *testing.T) {
	if os.Getenv("NEXTDEPLOY_ROOT_TESTS") != "1" || os.Geteuid() != 0 {
		t.Skip("needs root, a nextdeploy account and NEXTDEPLOY_ROOT_TESTS=1")
	}

	owner, err := lookupServiceOwner()
	if err != nil {
		t.Fatal(err)
	}

	captureCommandHandlerLog(t)

	handler, _ := newCommandHandlerTestSandbox(t)
	appDir := filepath.Join(handler.dirs().apps, commandHandlerTestApp)
	old := filepath.Join(appDir, "releases", "1-old")
	victim := filepath.Join(t.TempDir(), "shadow")
	writeCommandHandlerFile(t, victim, "root:*:")

	err = os.MkdirAll(old, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(victim, filepath.Join(old, "planted"))
	if err != nil {
		t.Fatal(err)
	}

	upload := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(upload, "server.js"), "x")

	err = os.Symlink(victim, filepath.Join(upload, "shipped-link"))
	if err != nil {
		t.Fatal(err)
	}

	releaseDir, err := handler.placeShipRelease(commandHandlerTestApp, "2-new", upload)
	if err != nil {
		t.Fatal(err)
	}

	for path, wantUID := range map[string]int{
		victim:                                 0,
		filepath.Join(releaseDir, "server.js"): owner.uid,
		appDir:                                 0,
	} {
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatal(statErr)
		}

		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("no Stat_t")
		}

		if int(stat.Uid) != wantUID {
			t.Errorf("%s uid = %d, want %d", path, stat.Uid, wantUID)
		}
	}

	link, err := os.Lstat(filepath.Join(releaseDir, "shipped-link"))
	if err != nil {
		t.Fatal(err)
	}

	if stat, ok := link.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != owner.uid {
		t.Errorf("shipped link itself not re-owned: %+v", link.Sys())
	}
}
