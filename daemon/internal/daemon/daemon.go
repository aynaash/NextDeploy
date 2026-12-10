// package daemon:This is nextdeployd which runs on the server where the nextjs web app is running for management.

package daemon

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/config"
	"github.com/aynaash/nextdeploy/v2/daemon/internal/logging"
	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

const (
	// daemonLogMaxFileSizeBytes rotates nextdeployd.log at 10 MiB.
	daemonLogMaxFileSizeBytes = 10 * 1024 * 1024
	// daemonLogMaxBackups is how many rotated logs are kept.
	daemonLogMaxBackups = 5
	// daemonUpdateInitialDelay is the wait before the first update check.
	daemonUpdateInitialDelay = 5 * time.Minute
	// daemonUpdateInterval is the period between later update checks.
	daemonUpdateInterval = 6 * time.Hour
)

type NextDeployDaemon struct {
	// done closes when the daemon shuts down; background loops watch it.
	done           <-chan struct{}
	cancel         context.CancelFunc
	socketPath     string
	config         *wire.DaemonConfig
	socketServer   *SocketServer
	commandHandler *CommandHandler
	logger         *log.Logger
}

func NewNextDeployDaemon(configPath, socketPathOverride string) (*NextDeployDaemon, error) {
	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	// Secure by default: generate and persist a random HMAC secret if none is
	// configured. Without this the daemon would accept unsigned commands (see
	// VerifySignature, which now fails closed on an empty secret).
	generated, err := config.EnsureSecuritySecret(configPath, cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure security secret: %w", err)
	}

	if generated {
		log.Printf("[security] No security_secret configured; generated and persisted a new one at %s", configPath)
	}

	// --socket-path flag from systemd ExecStart takes precedence over config.
	if socketPathOverride != "" {
		cfg.SocketPath = socketPathOverride
	}

	ctx, cancel := context.WithCancel(context.Background())

	logConfig := wire.LoggerConfig{
		LogDir:      cfg.LogDir,
		LogFileName: "nextdeployd.log",
		MaxFileSize: daemonLogMaxFileSizeBytes,
		MaxBackups:  daemonLogMaxBackups,
	}

	logger := logging.SetupLogger(logConfig)
	commandHandler := NewCommandHandler(cfg)
	commandHandler.sidecarManager.SetLogger(logger)
	socketServer := NewSocketServer(cfg, commandHandler)

	return &NextDeployDaemon{
		done:           ctx.Done(),
		cancel:         cancel,
		socketPath:     configPath,
		config:         cfg,
		socketServer:   socketServer,
		commandHandler: commandHandler,
		logger:         logger,
	}, nil
}

func (d *NextDeployDaemon) Start() error {
	err := d.commandHandler.RestoreSidecars()
	if err != nil {
		d.logger.Printf("[gosidecar] startup restore warning: %v", err)
	}

	err = d.socketServer.Start()
	if err != nil {
		return fmt.Errorf("failed to start socket server: %w", err)
	}

	go d.socketServer.AcceptConnections()

	d.logger.Println("NextDeploy Daemon started successfully")

	// Start background auto-update loop.
	go runDaemonUpdateLoop(d.done, daemonUpdateInitialDelay, daemonUpdateInterval, d.checkAndUpdate)

	return d.handleSignals()
}

func (d *NextDeployDaemon) Shutdown() {
	d.logger.Println("Shutting down NextDeploy Daemon...")
	d.cancel()
	d.commandHandler.sidecarManager.Shutdown()

	err := d.socketServer.Close()
	if err != nil {
		d.logger.Printf("Warning: closing socket server: %v", err)
	}

	d.logger.Println("NextDeploy Daemon shut down gracefully")
}

// checkAndUpdate is the periodic update check: first after
// daemonUpdateInitialDelay, then every daemonUpdateInterval (6h). It installs and restarts the
// way a ship's check does: the restart waits for running deploys.
func (d *NextDeployDaemon) checkAndUpdate() {
	d.logger.Println("[auto-update] Checking for daemon updates...")

	if d.commandHandler.selfUpdate == nil {
		return
	}

	d.commandHandler.updateDaemon("[auto-update]")
}

func (d *NextDeployDaemon) handleSignals() error {
	sigChan := make(chan os.Signal, 1)

	notifyDaemonSignals(sigChan)
	defer signal.Stop(sigChan)

	if d.waitForShutdownSignal(sigChan) {
		d.logger.Println("Received interrupt signal, shutting down...")
		d.Shutdown()
	}

	return nil
}

// notifyDaemonSignals routes every signal the daemon handles to signals.
// SIGHUP must be in the set: an unhandled SIGHUP takes Go's default action
// and exits the process, which kills the daemon mid-deploy whenever a tool
// HUPs it (log rotation, a closed terminal).
func notifyDaemonSignals(signals chan<- os.Signal) {
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
}

// waitForShutdownSignal blocks until SIGINT/SIGTERM arrives (true) or the
// daemon is already shutting down (false). SIGHUP is logged and ignored.
func (d *NextDeployDaemon) waitForShutdownSignal(signals <-chan os.Signal) bool {
	for {
		select {
		case sig := <-signals:
			switch sig {
			case syscall.SIGHUP:
				d.logger.Println("Received SIGHUP, ignoring...")
			case syscall.SIGTERM, syscall.SIGINT:
				return true
			default:
			}
		case <-d.done:
			return false
		}
	}
}

// runDaemonUpdateLoop calls check once after initialDelay and then every
// interval, until done closes.
func runDaemonUpdateLoop(done <-chan struct{}, initialDelay, interval time.Duration, check func()) {
	initial := time.NewTimer(initialDelay)
	defer initial.Stop()

	select {
	case <-initial.C:
		check()
	case <-done:
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			check()
		case <-done:
			return
		}
	}
}
