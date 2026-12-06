package daemon

import (
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

func TestHealthMonitorRecordsChecksUntilStopped(t *testing.T) {
	monitor := NewHealthMonitor(new(types.DaemonConfig))
	if monitor.interval != healthMonitorDefaultInterval {
		t.Fatalf("interval = %v", monitor.interval)
	}

	app := &MonitoredApp{
		ContainerName: "shop",
		DesiredState:  "running",
		RestartPolicy: "always",
		MaxRestarts:   3,
		RestartCount:  0,
		LastCheck:     time.Time{},
	}
	monitor.monitoredApps["shop"] = app

	ticks := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		monitor.monitorLoop(ticks)
	}()

	checkedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ticks <- checkedAt

	monitor.Stop()
	monitor.Stop() // Idempotent.

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("monitor loop did not exit after Stop")
	}

	if !app.LastCheck.Equal(checkedAt) {
		t.Fatalf("LastCheck = %v, want %v", app.LastCheck, checkedAt)
	}
}

func TestHealthMonitorStartStop(t *testing.T) {
	monitor := NewHealthMonitor(new(types.DaemonConfig))
	monitor.interval = time.Millisecond

	monitor.Start()
	monitor.Stop()

	select {
	case <-monitor.stop:
	default:
		t.Fatal("Stop did not close the stop channel")
	}
}
