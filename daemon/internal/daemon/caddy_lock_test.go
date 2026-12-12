package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

// caddyLockWaitCheck is how long a test gives a blocked call to (wrongly)
// get past the lock.
const caddyLockWaitCheck = 300 * time.Millisecond

// testCaddyLockPath is a Caddy lock file inside the test's temp tree.
func testCaddyLockPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), "run", "caddy.lock")
}

// holdCaddyLock takes manager's Caddy lock the way another process (a
// `caddy-ban reload`) would, and returns its release.
func holdCaddyLock(t *testing.T, manager *CaddyManager) func() {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(manager.caddyLockFile()), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	lock := flock.New(manager.caddyLockFile())

	err = lock.Lock()
	if err != nil {
		t.Fatal(err)
	}

	return func() {
		unlockErr := lock.Unlock()
		if unlockErr != nil {
			t.Error(unlockErr)
		}
	}
}

// requireWaitsForCaddyLock runs call while another holder has the lock and
// checks it neither returns nor touches anything (unchanged reports that)
// until the lock is released.
func requireWaitsForCaddyLock(t *testing.T, manager *CaddyManager, call func() error, unchanged func() bool) {
	t.Helper()

	release := holdCaddyLock(t, manager)
	done := make(chan error, 1)

	go func() { done <- call() }()

	select {
	case err := <-done:
		release()
		t.Fatalf("returned (%v) while another process held the Caddy lock", err)
	case <-time.After(caddyLockWaitCheck):
	}

	if !unchanged() {
		t.Error("changed Caddy state while another process held the Caddy lock")
	}

	release()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("after the lock was released: %v", err)
		}
	case <-time.After(afterReleaseBudget(t)):
		t.Fatal("still blocked after the lock was released")
	}
}

// afterReleaseBudget is how long a call may take once the lock is free. The
// call runs the fake caddy and systemctl scripts, which took over 10 seconds
// on a machine busy with parallel test runs, so a fixed bound was flaky. It
// uses the test binary's own deadline instead, keeping a margin so a real
// hang still fails here with a clear message rather than as a panic.
func afterReleaseBudget(t *testing.T) time.Duration {
	t.Helper()

	const (
		fallback = 2 * time.Minute
		margin   = 10 * time.Second
	)

	deadline, hasDeadline := t.Deadline()
	if !hasDeadline {
		return fallback
	}

	return max(time.Until(deadline)-margin, time.Second)
}

// D11: a deploy's EnsureMainCaddyfileFor and the caddy-ban reload both
// read-modify-write the main Caddyfile. Each must wait for the other.
func TestEnsureMainCaddyfileWaitsForTheCaddyLock(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	writeCaddyTestFile(t, manager.mainCaddyfile, handWrittenCaddyfile)

	requireWaitsForCaddyLock(t, manager, manager.EnsureMainCaddyfile, func() bool {
		return readCaddyTestFile(t, manager.mainCaddyfile) == handWrittenCaddyfile
	})

	if readCaddyTestFile(t, manager.mainCaddyfile) == handWrittenCaddyfile {
		t.Error("EnsureMainCaddyfile did not converge the file after the wait")
	}
}

// The caddy-ban reload holds the lock across both steps: no reload runs
// while a deploy holds it.
func TestEnsureMainCaddyfileAndReloadWaitsForTheCaddyLock(t *testing.T) {
	tools := installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)
	writeCaddyTestFile(t, manager.mainCaddyfile, handWrittenCaddyfile)

	requireWaitsForCaddyLock(t, manager, manager.EnsureMainCaddyfileAndReload, func() bool {
		return tools.calls(t) == nil
	})

	calls := strings.Join(tools.calls(t), "\n")
	if !strings.Contains(calls, "caddy validate") || !strings.Contains(calls, "systemctl reload caddy") {
		t.Errorf("calls after the wait = %q, want a validate and a reload", calls)
	}
}

func TestEnsureMainCaddyfileAndReloadReportsEachStep(t *testing.T) {
	installCaddyFakeTools(t, "1", "0")
	manager := newCaddyManagerForTest(t)

	err := manager.EnsureMainCaddyfileAndReload()
	if err == nil || !strings.HasPrefix(err.Error(), "reload Caddy: ") {
		t.Errorf("err = %v, want the reload step named", err)
	}

	manager.mainCaddyfile = filepath.Join(t.TempDir(), "missing-dir", "Caddyfile")

	err = manager.EnsureMainCaddyfileAndReload()
	if err == nil || !strings.HasPrefix(err.Error(), "main Caddyfile: ") {
		t.Errorf("err = %v, want the Caddyfile step named", err)
	}
}

// Every locked operation waits, fragments included.
func TestFragmentChangesWaitForTheCaddyLock(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)
	fragment := filepath.Join(manager.configDir, "app.caddy")

	requireWaitsForCaddyLock(t, manager, func() error {
		return manager.GenerateConfig(testAppSite("app", filepath.Join(t.TempDir(), "r1"), ".next"))
	}, func() bool { return !exists(fragment) })

	requireWaitsForCaddyLock(t, manager, func() error { return manager.RemoveConfig("app") },
		func() bool { return exists(fragment) })
}

// Two goroutines of the daemon serialize too: each hold opens its own file,
// and flock excludes per open file.
func TestWithCaddyLockSerializesGoroutines(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	var (
		orderMu sync.Mutex
		order   []string
		holders sync.WaitGroup
	)

	record := func(event string) {
		orderMu.Lock()
		defer orderMu.Unlock()

		order = append(order, event)
	}

	for _, name := range []string{"a", "b"} {
		holders.Go(func() {
			err := manager.withCaddyLock(func() error {
				record(name + " in")
				time.Sleep(50 * time.Millisecond)
				record(name + " out")

				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}

	holders.Wait()

	if len(order) != 4 || strings.TrimSuffix(order[0], " in") != strings.TrimSuffix(order[1], " out") ||
		strings.TrimSuffix(order[2], " in") != strings.TrimSuffix(order[3], " out") {
		t.Errorf("order = %q, want one holder at a time", order)
	}
}

func TestWithCaddyLockErrors(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	blocker := filepath.Join(t.TempDir(), "file")
	writeCaddyTestFile(t, blocker, "x")

	manager.lockPath = filepath.Join(blocker, "sub", "caddy.lock")

	err := manager.withCaddyLock(func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "create the Caddy lock dir") {
		t.Errorf("err = %v, want the lock dir failure", err)
	}

	if os.Geteuid() == 0 {
		return // root opens anything; the rest needs an ordinary user.
	}

	readOnly := t.TempDir()

	//nolint:gosec // G302: an owner-only read+search dir, so creating the lock file fails.
	err = os.Chmod(readOnly, 0o500)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: owner-only rwx so t.TempDir can clean up.
		chmodErr := os.Chmod(readOnly, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	manager.lockPath = filepath.Join(readOnly, "caddy.lock")

	err = manager.withCaddyLock(func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "take the Caddy lock") {
		t.Errorf("err = %v, want the lock failure", err)
	}
}

func TestCaddyLockFileDefault(t *testing.T) {
	if got := new(CaddyManager).caddyLockFile(); got != defaultCaddyLockPath {
		t.Errorf("default lock = %q, want %q", got, defaultCaddyLockPath)
	}

	if got := NewCaddyManager().caddyLockFile(); got != defaultCaddyLockPath {
		t.Errorf("NewCaddyManager lock = %q, want %q", got, defaultCaddyLockPath)
	}
}

// D10: writeMainCaddyfile truncated the live file in place (os.WriteFile),
// so a crash mid-write left it empty and every site down at the next start.
// It now writes a new file and renames it over: a reader that opened the old
// file still sees all of it, and the directory holds no leftover temp file.
func TestWriteMainCaddyfileReplacesAtomically(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	writeCaddyTestFile(t, manager.mainCaddyfile, handWrittenCaddyfile)

	reader, err := os.Open(manager.mainCaddyfile)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := reader.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	err = manager.writeMainCaddyfile("new content\n")
	if err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 256)

	n, err := reader.Read(buf)
	if err != nil || string(buf[:n]) != handWrittenCaddyfile {
		t.Errorf("reader of the old file saw %q (%v), want the old file whole", buf[:n], err)
	}

	if got := readCaddyTestFile(t, manager.mainCaddyfile); got != "new content\n" {
		t.Errorf("main Caddyfile = %q", got)
	}

	entries, err := os.ReadDir(filepath.Dir(manager.mainCaddyfile))
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".Caddyfile.") {
			t.Errorf("leftover temp file %s", entry.Name())
		}
	}
}

// The atomic replace keeps the old file's owner and group: an operator's
// root:caddy 0640 stays readable by caddy and no wider.
func TestWriteMainCaddyfileKeepsModeAndOwner(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	writeCaddyTestFile(t, manager.mainCaddyfile, handWrittenCaddyfile)

	//nolint:gosec // G302: the root:caddy 0640 mode an operator may choose.
	err := os.Chmod(manager.mainCaddyfile, 0o640)
	if err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(manager.mainCaddyfile)
	if err != nil {
		t.Fatal(err)
	}

	err = manager.writeMainCaddyfile("new\n")
	if err != nil {
		t.Fatal(err)
	}

	after, err := os.Stat(manager.mainCaddyfile)
	if err != nil {
		t.Fatal(err)
	}

	if after.Mode().Perm() != 0o640 {
		t.Errorf("mode = %o, want 640 kept", after.Mode().Perm())
	}

	was, wasOK := before.Sys().(*syscall.Stat_t)
	now, nowOK := after.Sys().(*syscall.Stat_t)

	if !wasOK || !nowOK || was.Uid != now.Uid || was.Gid != now.Gid {
		t.Errorf("owner changed: %+v -> %+v", was, now)
	}

	if chownLike(fakeFileInfo{FileInfo: before}) != nil {
		t.Error("an info without an owner gave a chown step")
	}
}

// fakeFileInfo is a FileInfo with no system data.
type fakeFileInfo struct{ os.FileInfo }

func (fakeFileInfo) Sys() any { return nil }

// A main Caddyfile the daemon creates gets mainCaddyfilePerm.
func TestWriteMainCaddyfileNewFileMode(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	err := manager.writeMainCaddyfile("new\n")
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(manager.mainCaddyfile)
	if err != nil || info.Mode().Perm() != mainCaddyfilePerm {
		t.Fatalf("mode = %v (%v), want %v", info, err, mainCaddyfilePerm)
	}
}
