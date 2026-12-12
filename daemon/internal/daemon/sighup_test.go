package daemon

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// TestNotifyDaemonSignalsCatchesSIGHUP sends a real SIGHUP to the test
// process. Without SIGHUP in the notify set, Go's default action exits the
// process and the test binary dies; with it, the signal reaches the channel
// that waitForShutdownSignal logs and ignores.
func TestNotifyDaemonSignalsCatchesSIGHUP(t *testing.T) {
	signals := make(chan os.Signal, 1)
	notifyDaemonSignals(signals)

	defer signal.Stop(signals)

	err := syscall.Kill(os.Getpid(), syscall.SIGHUP)
	if err != nil {
		t.Fatalf("send SIGHUP: %v", err)
	}

	select {
	case sig := <-signals:
		if sig != syscall.SIGHUP {
			t.Fatalf("got %v, want SIGHUP", sig)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP was not delivered to the daemon's signal channel")
	}
}
