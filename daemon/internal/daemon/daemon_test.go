package daemon

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// errDaemonTestUpdate stands in for a failed self-update.
var errDaemonTestUpdate = errors.New("download failed")

// errDaemonTestUpToDate mimics the updater's "nothing to do" error.
var errDaemonTestUpToDate = errors.New("daemon is up to date")

// newDaemonForTest wires a daemon with a quiet sidecar manager, a socket
// server whose socket path is socketPath, and a log captured in the buffer.
func newDaemonForTest(t *testing.T, socketPath string) (*NextDeployDaemon, *bytes.Buffer) {
	t.Helper()

	var logs bytes.Buffer

	cfg := new(wire.DaemonConfig)
	cfg.SocketPath = socketPath

	handler := new(CommandHandler)
	handler.sidecarManager = newSidecarManagerAt(t.TempDir())
	handler.sidecarManager.SetLogger(log.New(&logs, "", 0))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	daemon := new(NextDeployDaemon)
	daemon.done = ctx.Done()
	daemon.cancel = cancel
	daemon.config = cfg
	daemon.commandHandler = handler
	daemon.socketServer = NewSocketServer(cfg, handler)
	daemon.logger = log.New(&logs, "", 0)

	return daemon, &logs
}

func TestRunDaemonUpdateLoopChecksUntilDone(t *testing.T) {
	done := make(chan struct{})
	checked := make(chan struct{}, 4)

	var calls atomic.Int32

	finished := make(chan struct{})

	go func() {
		defer close(finished)

		runDaemonUpdateLoop(done, time.Millisecond, time.Millisecond, func() {
			calls.Add(1)

			checked <- struct{}{}
		})
	}()

	for range 2 {
		select {
		case <-checked:
		case <-time.After(5 * time.Second):
			t.Fatal("update check did not run")
		}
	}

	close(done)
	<-finished

	if calls.Load() < 2 {
		t.Errorf("calls = %d, want at least 2 (initial + periodic)", calls.Load())
	}
}

func TestRunDaemonUpdateLoopStopsBeforeFirstCheck(t *testing.T) {
	done := make(chan struct{})
	close(done)

	runDaemonUpdateLoop(done, time.Hour, time.Hour, func() {
		t.Error("check ran after shutdown")
	})
}

func TestLogDaemonUpdateResult(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "applied", err: nil, want: "Update successfully applied"},
		{name: "up to date", err: errDaemonTestUpToDate, want: "already up to date"},
		{name: "failed", err: errDaemonTestUpdate, want: "auto-update failed: download failed"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			var logs bytes.Buffer

			logDaemonUpdateResult(log.New(&logs, "", 0), testCase.err)

			if !strings.Contains(logs.String(), testCase.want) {
				t.Errorf("log = %q, want %q", logs.String(), testCase.want)
			}
		})
	}
}

func TestWaitForShutdownSignal(t *testing.T) {
	daemon, logs := newDaemonForTest(t, filepath.Join(t.TempDir(), "sock"))

	signals := make(chan os.Signal, 2)

	signals <- syscall.SIGHUP

	signals <- syscall.SIGTERM

	if !daemon.waitForShutdownSignal(signals) {
		t.Fatal("SIGTERM must request shutdown")
	}

	if !strings.Contains(logs.String(), "Received SIGHUP, ignoring") {
		t.Errorf("SIGHUP was not logged: %q", logs.String())
	}

	daemon.cancel()

	if daemon.waitForShutdownSignal(make(chan os.Signal)) {
		t.Error("a closed daemon must not report a signal")
	}
}

func TestHandleSignalsReturnsWhenAlreadyShutDown(t *testing.T) {
	daemon, _ := newDaemonForTest(t, filepath.Join(t.TempDir(), "sock"))
	daemon.cancel()

	err := daemon.handleSignals()
	if err != nil {
		t.Fatal(err)
	}
}

func TestShutdownLogsSocketCloseFailure(t *testing.T) {
	// A non-empty directory at the socket path cannot be removed.
	socketPath := filepath.Join(t.TempDir(), "sock")

	err := os.MkdirAll(filepath.Join(socketPath, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	daemon, logs := newDaemonForTest(t, socketPath)
	daemon.Shutdown()

	select {
	case <-daemon.done:
	default:
		t.Error("Shutdown did not cancel the daemon context")
	}

	if !strings.Contains(logs.String(), "Warning: closing socket server") ||
		!strings.Contains(logs.String(), "shut down gracefully") {
		t.Errorf("unexpected shutdown log: %q", logs.String())
	}
}
