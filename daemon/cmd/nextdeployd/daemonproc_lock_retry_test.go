//go:build !windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A hand-run daemon's restart starts the replacement while it still holds
// the single-instance lock, then shuts down. The replacement must wait for
// the lock instead of failing at once, or no daemon is left running.
func TestAcquireLockWaitsForParentToRelease(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "nextdeployd.lock")

	parent, err := acquireLock(t.Context(), lockPath, 1, 0)
	if err != nil {
		t.Fatal(err)
	}

	released := make(chan error, 1)

	go func() {
		time.Sleep(200 * time.Millisecond)

		released <- parent.Unlock()
	}()

	child, err := acquireLock(t.Context(), lockPath, 2, 5*time.Second)
	if err != nil {
		t.Fatalf("replacement could not take the lock after the parent released it: %v", err)
	}

	unlockErr := <-released
	if unlockErr != nil {
		t.Fatal(unlockErr)
	}

	pid, err := os.ReadFile(filepath.Join(filepath.Dir(lockPath), "nextdeployd.pid"))
	if err != nil || string(pid) != "2\n" {
		t.Fatalf("pid file = %q, %v", pid, err)
	}

	err = child.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

// A lock still held when the wait runs out is errAlreadyRunning, after
// roughly the wait and not much longer.
func TestAcquireLockGivesUpAfterWait(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "nextdeployd.lock")

	held, err := acquireLock(t.Context(), lockPath, 1, 0)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		unlockErr := held.Unlock()
		if unlockErr != nil {
			t.Error(unlockErr)
		}
	}()

	start := time.Now()

	_, err = acquireLock(t.Context(), lockPath, 2, 150*time.Millisecond)
	if !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("err = %v, want errAlreadyRunning", err)
	}

	if elapsed := time.Since(start); elapsed < 150*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("gave up after %v, want about 150ms", elapsed)
	}
}

func TestNewCLIWaitsForTheLock(t *testing.T) {
	if got := newCLI().lockWait; got != daemonLockWait || got <= 0 {
		t.Fatalf("lockWait = %v, want daemonLockWait (%v)", got, daemonLockWait)
	}
}
