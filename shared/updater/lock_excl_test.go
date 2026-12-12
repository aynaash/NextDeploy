package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// Regression (B2): acquireLock used os.Create, which never fails on an
// existing file, so two updates both "held" the lock and both replaced the
// binary.
func TestAcquireLock_SecondUpdateFailsWhileFirstHolds(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))

	unlock, err := upd.acquireLock()
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}

	other, _ := testUpdater(t, newFakeRunner(nil))
	other.lockPath = upd.lockPath

	_, err = other.acquireLock()

	updErr, ok := errors.AsType[*UpdateError](err)
	if !ok || updErr.Stage != stageLock || !errors.Is(err, errUpdateInProgress) {
		t.Fatalf("second lock while held: want errUpdateInProgress, got %v", err)
	}

	unlock()

	again, err := other.acquireLock()
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}

	again()
}

// A lock file left behind by a crashed update (here with a dead pid in it)
// holds no flock, so it never blocks the next update.
func TestAcquireLock_ReclaimsStaleLockFile(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))
	writeTestFile(t, upd.lockPath, []byte(strconv.Itoa(1<<22)))

	unlock, err := upd.acquireLock()
	if err != nil {
		t.Fatalf("stale lock file must be reclaimed: %v", err)
	}

	unlock()
}

func TestAcquireLock_FailsWhenLockCannotBeOpened(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.lockPath = filepath.Join(t.TempDir(), "missing-dir", "update.lock")

	_, err := upd.acquireLock()
	if !errors.Is(err, os.ErrNotExist) || errors.Is(err, errUpdateInProgress) {
		t.Fatalf("want an open error, got %v", err)
	}
}

// A concurrent update stops at the lock, before touching the binary.
func TestSelfUpdate_RefusesWhileAnotherUpdateRuns(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))

	unlock, err := upd.acquireLock()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(unlock)

	err = upd.selfUpdate(context.Background(), "v1.0.0", cliBinary, DefaultUpdateOptions())
	if !errors.Is(err, errUpdateInProgress) {
		t.Fatalf("want errUpdateInProgress, got %v", err)
	}
}
