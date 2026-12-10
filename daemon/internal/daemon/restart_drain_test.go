package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// newUpdateRestartHandler is a handler whose unit restart is a fake that
// counts its calls.
func newUpdateRestartHandler(t *testing.T, wait time.Duration) (*CommandHandler, *atomic.Int32) {
	t.Helper()
	t.Setenv("INVOCATION_ID", "0123456789abcdef")

	var restarts atomic.Int32

	handler := new(CommandHandler)
	handler.config = new(wire.DaemonConfig)
	handler.deployLocks = newAppLocker()
	handler.restartIdleWait = wait
	handler.restartUnit = func(context.Context) error {
		restarts.Add(1)

		return nil
	}

	return handler, &restarts
}

// TestRestartIntoUpdateClosesAdmissionWhileDraining: once an update is
// installed, new operations are refused while the running one finishes, and
// the restart follows its release. Before, new operations kept starting and
// the restart could wait forever.
func TestRestartIntoUpdateClosesAdmissionWhileDraining(t *testing.T) {
	handler, restarts := newUpdateRestartHandler(t, 5*time.Second)

	release, acquired := handler.deployLocks.tryAcquire(testApp)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		handler.restartIntoUpdate("[test]")
	}()

	// Wait for the restart to close admission.
	deadline := time.Now().Add(2 * time.Second)
	for handler.deployLocks.refusal("other") != daemonRestartingMessage {
		if time.Now().After(deadline) {
			t.Fatal("new operations were still accepted while the update waited")
		}

		time.Sleep(5 * time.Millisecond)
	}

	if otherRelease, ok := handler.deployLocks.tryAcquire("other"); ok {
		otherRelease()
		t.Fatal("a new operation started while the update was draining")
	}

	if restarts.Load() != 0 {
		t.Fatal("restarted while a deploy held its lock")
	}

	release()
	<-done

	if restarts.Load() != 1 {
		t.Fatalf("restarts = %d, want 1 after the deploy finished", restarts.Load())
	}
}

// TestRestartIntoUpdateGivesUpAfterBound: a deploy outlasting the bound
// leaves the daemon running, with operations accepted again.
func TestRestartIntoUpdateGivesUpAfterBound(t *testing.T) {
	handler, restarts := newUpdateRestartHandler(t, 50*time.Millisecond)

	release, acquired := handler.deployLocks.tryAcquire(testApp)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}
	defer release()

	finished := make(chan struct{})

	go func() {
		defer close(finished)

		handler.restartIntoUpdate("[test]")
	}()

	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("restartIntoUpdate waited past its bound")
	}

	if restarts.Load() != 0 {
		t.Fatal("restarted while a deploy was still running")
	}

	otherRelease, ok := handler.deployLocks.tryAcquire("other")
	if !ok {
		t.Fatal("operations stayed refused after the restart gave up")
	}

	otherRelease()
}

// TestCloseAndDrainWithinIdle: an idle locker closes at once and stays closed.
func TestCloseAndDrainWithinIdle(t *testing.T) {
	t.Parallel()

	locks := newAppLocker()
	if !locks.closeAndDrainWithin(time.Second) {
		t.Fatal("an idle locker must drain at once")
	}

	if _, ok := locks.tryAcquire(testApp); ok {
		t.Fatal("a drained locker accepted an operation")
	}
}
