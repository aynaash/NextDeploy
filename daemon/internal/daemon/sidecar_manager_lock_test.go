package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// sidecarLockTestWait bounds how long a test waits for an Upsert that must
// not be blocked.
const sidecarLockTestWait = 5 * time.Second

func newSidecarLockTestRelease(t *testing.T) string {
	t.Helper()

	release := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(release, ".next"))

	return release
}

// Upsert used to close the replaced route table while holding the manager
// mutex, and Close waits for that table's background revalidations. One slow
// revalidation then stalled every other app's Upsert and Stop. The swap is
// still made under the lock; the Close now runs after it.
func TestSidecarUpsertDoesNotHoldLockWhileClosingOldTable(t *testing.T) {
	manager := newSidecarManagerForTest(t)
	slowRelease := newSidecarLockTestRelease(t)

	_, err := manager.Upsert("slow-app", slowRelease, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
	if err != nil {
		t.Fatal(err)
	}

	instance := manager.instances[sidecarInstanceKey("slow-app", slowRelease)]
	if instance == nil {
		t.Fatal("slow-app instance missing")
	}

	// A revalidation on the current table that only ends when the test
	// says so (Close cancels the handler context, not this channel).
	unblock := make(chan struct{})

	if !instance.handler.Load().startRevalidation(func() { <-unblock }) {
		t.Fatal("revalidation did not start")
	}

	// Read the current table before starting the swap. Read after, a fast
	// swap could already have replaced it, and the wait below would then
	// watch the new table for a change that has already happened.
	first := instance.handler.Load()
	swapped := make(chan error, 1)

	go func() {
		_, upsertErr := manager.Upsert("slow-app", slowRelease, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
		swapped <- upsertErr
	}()

	// The hot swap is now waiting in old.Close for the revalidation. Wait
	// until it has swapped the table so the lock window has passed.
	deadline := time.Now().Add(sidecarLockTestWait)

	for instance.handler.Load() == first {
		if time.Now().After(deadline) {
			close(unblock)
			t.Fatal("hot swap never happened")
		}

		time.Sleep(time.Millisecond)
	}

	otherRelease := newSidecarLockTestRelease(t)
	other := make(chan error, 1)

	go func() {
		_, upsertErr := manager.Upsert("other-app", otherRelease, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
		other <- upsertErr
	}()

	select {
	case err = <-other:
		if err != nil {
			t.Errorf("other app Upsert = %v", err)
		}
	case <-time.After(sidecarLockTestWait):
		t.Error("another app's Upsert was blocked by a slow revalidation in a hot swap")
	}

	select {
	case err = <-swapped:
		t.Fatalf("hot swap returned (%v) before the old table drained", err)
	default:
	}

	close(unblock)

	err = <-swapped
	if err != nil {
		t.Errorf("hot swap Upsert = %v", err)
	}
}

// The release tree is app-writable and the daemon is root. A .nextdeploy
// symlink planted by the app used to make the daemon create sidecar.port in
// whatever directory it pointed at.
func TestSidecarPortRefusesSymlinkedStateDir(t *testing.T) {
	release := newSidecarLockTestRelease(t)
	outside := t.TempDir()

	err := os.Symlink(outside, filepath.Join(release, nextdeployDir))
	if err != nil {
		t.Fatal(err)
	}

	_, err = newSidecarManagerForTest(t).Upsert("demo-app", release, "", sidecarManagerTestNodePort, sidecarManagerTestMeta())
	if err == nil {
		t.Error("Upsert followed a .nextdeploy symlink out of the release")
	}

	entries, readErr := os.ReadDir(outside)
	if readErr != nil {
		t.Fatal(readErr)
	}

	if len(entries) != 0 {
		t.Errorf("daemon wrote %v outside the release", entries)
	}
}

// A sidecar.port symlink is replaced, not written through, and a read
// through one that leaves the release fails.
func TestSidecarPortReplacesSymlinkedPortFile(t *testing.T) {
	release := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(release, nextdeployDir))

	target := filepath.Join(t.TempDir(), "victim")
	mustWriteSidecarFixture(t, target, []byte("keep"))

	portName := filepath.Join(nextdeployDir, sidecarPortFile)

	err := os.Symlink(target, filepath.Join(release, portName))
	if err != nil {
		t.Fatal(err)
	}

	root := openSidecarTestRoot(t, release)

	_, err = readSidecarPort(root, portName)
	if err == nil || errors.Is(err, errSidecarPortInvalid) {
		t.Errorf("read through an escaping symlink err = %v", err)
	}

	err = writeSidecarPort(root, portName, 4321)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Clean(target))
	if err != nil || string(data) != "keep" {
		t.Errorf("symlink target = %q, %v; want it untouched", data, err)
	}

	port, err := readSidecarPort(root, portName)
	if err != nil || port != 4321 {
		t.Errorf("port = %d, %v", port, err)
	}
}

// A temp file left behind by an earlier daemon with the same pid is
// replaced rather than failing the write.
func TestWriteSidecarPortReplacesLeftoverTemp(t *testing.T) {
	dir := t.TempDir()
	mustWriteSidecarFixture(t, filepath.Join(dir, ".sidecar-port-"+strconv.Itoa(os.Getpid())), []byte("stale"))

	err := writeSidecarPort(openSidecarTestRoot(t, dir), sidecarPortFile, 1234)
	if err != nil {
		t.Fatal(err)
	}

	port, err := readSidecarPortAt(t, filepath.Join(dir, sidecarPortFile))
	if err != nil || port != 1234 {
		t.Errorf("port = %d, %v", port, err)
	}
}

func TestSidecarUpsertReportsUnopenableRelease(t *testing.T) {
	release := newSidecarLockTestRelease(t)
	manager := newSidecarManagerForTest(t)

	handler, err := NewSidecarHandler(release, "", t.TempDir(), sidecarManagerTestNodePort, sidecarManagerTestMeta())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(handler.Close)

	manager.mu.Lock()
	defer manager.mu.Unlock()

	_, err = manager.startInstanceLocked("k", "demo-app", filepath.Join(release, "absent"), handler, sidecarManagerTestNodePort)
	if err == nil {
		t.Error("startInstanceLocked on a missing release succeeded")
	}
}
