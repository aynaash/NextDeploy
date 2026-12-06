package daemon

import (
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// healthMonitorDefaultInterval is how often monitored apps are checked.
const healthMonitorDefaultInterval = 30 * time.Second

// HealthMonitor periodically checks monitored apps. The Docker-based checks it
// once ran were removed; today a check only records when it happened.
type HealthMonitor struct {
	config        *wire.DaemonConfig
	monitoredApps map[string]*MonitoredApp
	interval      time.Duration
	stop          chan struct{}
	stopOnce      sync.Once
}

type MonitoredApp struct {
	ContainerName string
	DesiredState  string // "running" or "stopped".
	RestartPolicy string // "always", "on-failure", "never".
	MaxRestarts   int
	RestartCount  int
	LastCheck     time.Time
}

func NewHealthMonitor(config *wire.DaemonConfig) *HealthMonitor {
	return &HealthMonitor{
		config:        config,
		monitoredApps: make(map[string]*MonitoredApp),
		interval:      healthMonitorDefaultInterval,
		stop:          make(chan struct{}),
		stopOnce:      sync.Once{},
	}
}

// Start runs the check loop in the background until Stop.
func (hm *HealthMonitor) Start() {
	ticker := time.NewTicker(hm.interval)

	go func() {
		defer ticker.Stop()

		hm.monitorLoop(ticker.C)
	}()
}

// Stop ends monitorLoop. Without it the loop goroutine would leak (gosec
// G118). It is safe to call more than once.
func (hm *HealthMonitor) Stop() {
	hm.stopOnce.Do(func() { close(hm.stop) })
}

// monitorLoop checks every app on each tick until Stop.
func (hm *HealthMonitor) monitorLoop(ticks <-chan time.Time) {
	for {
		select {
		case now := <-ticks:
			hm.checkAllContainers(now)
		case <-hm.stop:
			return
		}
	}
}

func (hm *HealthMonitor) checkAllContainers(now time.Time) {
	for _, app := range hm.monitoredApps {
		app.LastCheck = now
	}
}
