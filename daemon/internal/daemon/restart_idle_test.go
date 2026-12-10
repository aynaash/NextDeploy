package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// TestCloseAndDrainWithin: idle at once closes; a lock released in time
// closes; new operations are refused while it waits; a lock still held at
// the deadline leaves deploys accepted.
func TestCloseAndDrainWithin(t *testing.T) {
	t.Parallel()

	busy := newAppLocker()

	release, acquired := busy.tryAcquire(testApp)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}

	if busy.closeAndDrainWithin(50*time.Millisecond, daemonManualRestartMessage) {
		t.Fatal("closed while a deploy still held its lock")
	}

	// Reopened: a second app may deploy.
	releaseOther, otherAcquired := busy.tryAcquire("other")
	if !otherAcquired {
		t.Fatal("a timed-out wait must leave deploys accepted")
	}

	releaseOther()

	drained := make(chan bool, 1)

	go func() { drained <- busy.closeAndDrainWithin(5*time.Second, daemonManualRestartMessage) }()

	waitForRefusal(t, busy, daemonManualRestartMessage)
	release()

	if !<-drained {
		t.Fatal("did not close once the deploy finished")
	}

	if got := busy.refusal(testApp); got != daemonManualRestartMessage {
		t.Errorf("refusal = %q, want the restarting message", got)
	}
}

// waitForRefusal waits until locks refuses a new operation with want, as a
// draining restart must.
func waitForRefusal(t *testing.T, locks *appLocker, want string) {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)
	for locks.refusal("other") != want {
		if time.Now().After(deadline) {
			t.Fatal("new operations were still accepted while the restart waited")
		}

		time.Sleep(5 * time.Millisecond)
	}

	if releaseOther, ok := locks.tryAcquire("other"); ok {
		releaseOther()
		t.Fatal("a new operation started while the restart was draining")
	}
}

// TestRestartDaemonWaitsForRunningDeploy: `nextdeployd restart` (what
// upgrade-daemon runs) used to be a plain systemctl restart that killed a
// deploy in flight. It now waits like a daemon update does, refusing new
// operations while it waits.
func TestRestartDaemonWaitsForRunningDeploy(t *testing.T) {
	t.Setenv("INVOCATION_ID", "0123456789abcdef")

	restarted := make(chan struct{}, 1)
	handler := new(CommandHandler)
	handler.config = new(wire.DaemonConfig)
	handler.deployLocks = newAppLocker()
	handler.restartUnit = func(context.Context) error {
		restarted <- struct{}{}

		return nil
	}

	release, acquired := handler.deployLocks.tryAcquire(testApp)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}

	replies := make(chan wire.Response, 1)

	go func() { replies <- handler.restartDaemon(nil) }()

	select {
	case <-restarted:
		t.Fatal("the daemon restarted while a deploy held its lock")
	case <-time.After(150 * time.Millisecond):
	}

	// New operations are refused while it waits.
	waitForRefusal(t, handler.deployLocks, daemonManualRestartMessage)

	release()

	resp := <-replies
	if !resp.Success || resp.Message != "daemon restart queued with systemd" {
		t.Fatalf("restartDaemon = %+v", resp)
	}

	<-restarted

	// A requested restart did not install an update, so it must not say so.
	if got := handler.deployLocks.refusal(testApp); got != daemonManualRestartMessage {
		t.Errorf("refusal = %q, want the manual restart message", got)
	}
}

// TestRestartDaemonRefusesWhileStillBusy: a deploy outlasting the wait
// fails the restart, restarts nothing, and leaves deploys accepted.
func TestRestartDaemonRefusesWhileStillBusy(t *testing.T) {
	t.Setenv("INVOCATION_ID", "0123456789abcdef")

	handler := new(CommandHandler)
	handler.config = new(wire.DaemonConfig)
	handler.deployLocks = newAppLocker()
	handler.restartIdleWait = 50 * time.Millisecond
	handler.restartUnit = func(context.Context) error {
		t.Error("restarted while a deploy was running")

		return nil
	}

	release, acquired := handler.deployLocks.tryAcquire(testApp)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}
	defer release()

	resp := handler.restartDaemon(nil)
	if resp.Success || !strings.Contains(resp.Message, "a deploy is still running after 50ms") {
		t.Fatalf("restartDaemon = %+v", resp)
	}

	if got := handler.deployLocks.refusal("other"); got != appOperationBusyMessage("other") {
		t.Errorf("refusal = %q: deploys must stay accepted", got)
	}
}

// TestRestartDaemonFailureReopensDeploys: a restart systemd would not queue
// must not leave every later deploy refused.
func TestRestartDaemonFailureReopensDeploys(t *testing.T) {
	t.Setenv("INVOCATION_ID", "0123456789abcdef")

	handler := new(CommandHandler)
	handler.config = new(wire.DaemonConfig)
	handler.deployLocks = newAppLocker()
	handler.restartUnit = func(context.Context) error { return errTestUnitRestart }

	resp := handler.restartDaemon(nil)
	if resp.Success {
		t.Fatalf("restartDaemon = %+v", resp)
	}

	release, acquired := handler.deployLocks.tryAcquire(testApp)
	if !acquired {
		t.Fatal("deploys stay refused after a restart that was never queued")
	}

	release()

	if handler.restartIdleWaitOrDefault() != daemonRestartIdleWait {
		t.Errorf("default wait = %s", handler.restartIdleWaitOrDefault())
	}
}
