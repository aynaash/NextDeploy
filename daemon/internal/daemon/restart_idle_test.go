package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// TestCloseWhenIdleWithin: idle at once closes; a lock released in time
// closes; a lock still held at the deadline leaves deploys accepted.
func TestCloseWhenIdleWithin(t *testing.T) {
	t.Parallel()

	idle := newAppLocker()
	if !idle.closeWhenIdleWithin(time.Second) {
		t.Fatal("an idle locker must close at once")
	}

	if got := idle.refusal(testApp); got != daemonRestartingMessage {
		t.Errorf("refusal = %q, want the restarting message", got)
	}

	busy := newAppLocker()

	release, acquired := busy.tryAcquire(testApp)
	if !acquired {
		t.Fatal("could not take the deploy lock")
	}

	if busy.closeWhenIdleWithin(50 * time.Millisecond) {
		t.Fatal("closed while a deploy still held its lock")
	}

	// Still open: a second app may deploy.
	releaseOther, otherAcquired := busy.tryAcquire("other")
	if !otherAcquired {
		t.Fatal("a timed-out wait must leave deploys accepted")
	}

	releaseOther()

	go func() {
		time.Sleep(50 * time.Millisecond)
		release()
	}()

	if !busy.closeWhenIdleWithin(5 * time.Second) {
		t.Fatal("did not close once the deploy finished")
	}
}

// TestRestartDaemonWaitsForRunningDeploy: `nextdeployd restart` (what
// upgrade-daemon runs) used to be a plain systemctl restart that killed a
// deploy in flight. It now waits like a daemon update does.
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

	release()

	resp := <-replies
	if !resp.Success || resp.Message != "daemon restart queued with systemd" {
		t.Fatalf("restartDaemon = %+v", resp)
	}

	<-restarted

	if got := handler.deployLocks.refusal(testApp); got != daemonRestartingMessage {
		t.Errorf("refusal = %q, want the restarting message", got)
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
