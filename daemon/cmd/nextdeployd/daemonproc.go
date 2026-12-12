//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gofrs/flock"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/daemon"
)

const (
	rootLogDir   = "/var/log/nextdeployd"
	rootLockPath = "/run/nextdeployd/nextdeployd.lock"
	metricsAddr  = "127.0.0.1:6060"
	logFileName  = "nextdeployd.log"
	lockFileName = "nextdeployd.lock"
	// privateDirPerm and privateFilePerm keep logs, locks and PID files
	// readable only by the daemon's user (and group, for directories).
	privateDirPerm  os.FileMode = 0o750
	privateFilePerm os.FileMode = 0o600
	foregroundFlag              = "--foreground"
	// daemonLockWait is how long a starting daemon retries the
	// single-instance lock. A hand-run daemon's restart starts its
	// replacement before it shuts down and releases the lock; without the
	// wait the replacement failed at once and no daemon was left running.
	daemonLockWait = 5 * time.Second
	// lockRetryDelay is the pause between lock attempts.
	lockRetryDelay = 50 * time.Millisecond
	// daemonStartupWait is how long daemonize waits for the detached child
	// to answer on its socket. It covers the child's own lock wait.
	daemonStartupWait = daemonLockWait + 5*time.Second
	// startupPollDelay is the pause between readiness checks.
	startupPollDelay = 50 * time.Millisecond
)

// runDaemonCommand is `nextdeployd [--config ...] [--socket-path ...]
// [--foreground]`: it re-executes itself detached unless --foreground is
// set, in which case it runs the daemon in this process.
func (c *cli) runDaemonCommand(ctx context.Context, args []string) error {
	progName, flagArgs := "nextdeployd", []string(nil)
	if len(args) > 0 {
		progName, flagArgs = args[0], args[1:]
	}

	flagSet := newFlagSet(progName, c.stderr)
	configPath := flagSet.String("config", c.defaultConfigPath(), "Path to config file")
	foreground := flagSet.Bool("foreground", false, "Run in foreground")
	socketPath := flagSet.String("socket-path", "",
		"Override Unix socket path (default: /run/nextdeployd/nextdeployd.sock for root, "+
			"~/.nextdeploy/daemon.sock for others)")

	err := parseFlags(flagSet, flagArgs)
	if err != nil {
		return err
	}

	c.socketPathOverride = *socketPath

	if !*foreground {
		return c.daemonize(ctx, flagArgs)
	}

	return c.runDaemon(ctx, *configPath, *socketPath)
}

// defaultConfigPath is the daemon's --config default.
func (c *cli) defaultConfigPath() string {
	if c.euid == 0 {
		return rootConfigPath
	}

	home, err := c.homeDir()
	if err != nil {
		return rootConfigPath
	}

	return home + "/" + userStateDir + "/config.json"
}

// logDir is where a detached daemon's stdout and stderr go.
func (c *cli) logDir() string {
	if c.euid == 0 {
		return rootLogDir
	}

	home, err := c.homeDir()
	if err != nil {
		return rootLogDir
	}

	return home + "/" + userStateDir + "/log"
}

// daemonize starts a detached copy of this binary with --foreground=true and
// the caller's other arguments, logging to logDir.
func (c *cli) daemonize(ctx context.Context, args []string) (err error) {
	execPath, err := c.executable()
	if err != nil {
		return c.fatal(err, "Error getting executable path: %v", err)
	}

	logDir := c.logDir()

	err = os.MkdirAll(logDir, privateDirPerm)
	if err != nil {
		return c.fatal(err, "Error creating log directory: %v", err)
	}

	logFilePath := filepath.Join(logDir, logFileName)

	// #nosec G304 -- logDir is fixed or under $HOME.
	logFile, err := os.OpenFile(logFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, privateFilePerm)
	if err != nil {
		return c.fatal(err, "Error opening log file: %v", err)
	}

	// The child has its own copy of the descriptor; ours can close.
	defer func() {
		closeErr := logFile.Close()
		if closeErr != nil && err == nil {
			err = c.fatal(closeErr, "Error closing log file: %v", closeErr)
		}
	}()

	pid, exited, err := c.startDetached(ctx, execPath, daemonArgs(args), logFile)
	if err != nil {
		return c.fatal(err, "Error starting daemon: %v", err)
	}

	// A child that cannot take the lock or load its config exits at once;
	// wait for it to answer before saying it started.
	ready, err := c.awaitStartup(pid, exited)
	if err != nil {
		return c.fatal(err, "Error: the daemon (PID %d) exited during startup: %v\nSee %s", pid, err, logFilePath)
	}

	c.stdout.printf("Daemon started with PID %d\n", pid)

	if !ready {
		c.stdout.printf("It is not answering on %s yet; check the log if commands fail.\n", c.socketPath())
	}

	c.stdout.printf("Logs are being written to %s\n", logFilePath)

	return nil
}

// awaitStartup waits for the child with pid to be ready (true), to exit
// (an error), or for startupWait to pass while it still runs (false).
func (c *cli) awaitStartup(pid int, exited <-chan error) (bool, error) {
	pidPath := strings.TrimSuffix(c.lockPath(), ".lock") + ".pid"
	socketPath := c.socketPath()

	deadline := time.NewTimer(c.startupWait)
	defer deadline.Stop()

	poll := time.NewTicker(startupPollDelay)
	defer poll.Stop()

	for {
		if c.daemonReady(pidPath, socketPath, pid) {
			return true, nil
		}

		select {
		case waitErr := <-exited:
			if waitErr == nil {
				return false, errDaemonExited
			}

			return false, fmt.Errorf("%w: %w", errDaemonExited, waitErr)
		case <-deadline.C:
			return false, nil
		case <-poll.C:
		}
	}
}

// daemonAnswering reports whether pidPath names pid (the child took the
// single-instance lock, so another daemon's socket is not mistaken for it)
// and socketPath accepts a connection.
func daemonAnswering(pidPath, socketPath string, pid int) bool {
	data, err := os.ReadFile(filepath.Clean(pidPath))
	if err != nil || strings.TrimSpace(string(data)) != strconv.Itoa(pid) {
		return false
	}

	dialer := net.Dialer{Timeout: startupPollDelay}

	conn, err := dialer.DialContext(context.Background(), "unix", socketPath)
	if err != nil {
		return false
	}

	// The connection only probes the socket. A close that fails is treated
	// as not ready yet; the next poll tries again.
	return conn.Close() == nil
}

// daemonArgs is the child's argv: --foreground=true first, then every
// argument except the caller's own --foreground flags.
func daemonArgs(args []string) []string {
	out := []string{foregroundFlag + "=true"}

	for _, arg := range args {
		if arg != foregroundFlag && !strings.HasPrefix(arg, foregroundFlag+"=") {
			out = append(out, arg)
		}
	}

	return out
}

// startDetached starts name in its own session with output to logFile and
// returns its PID without waiting for it. The channel receives the child's
// exit (and reaps it) if it stops while this process runs.
func startDetached(
	ctx context.Context, name string, args []string, logFile *os.File,
) (pid int, exited <-chan error, err error) {
	// The daemon must outlive this process: never let ctx cancellation kill it.
	// #nosec G204 G702 -- name is this binary's own path and args its own argv.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	err = cmd.Start()
	if err != nil {
		return 0, nil, fmt.Errorf("start %s: %w", name, err)
	}

	done := make(chan error, 1)

	go func() {
		done <- cmd.Wait()
	}()

	return cmd.Process.Pid, done, nil
}

// runDaemon holds the single-instance lock for as long as the daemon runs.
func (c *cli) runDaemon(ctx context.Context, configPath, socketPath string) (err error) {
	lock, err := acquireLock(ctx, c.lockPath(), c.pid, c.lockWait)
	if err != nil {
		return c.fatal(err, "Lock error: %v", err)
	}

	defer func() {
		unlockErr := lock.Unlock()
		if unlockErr != nil && err == nil {
			err = c.fatal(unlockErr, "Error releasing lock: %v", unlockErr)
		}
	}()

	c.startMetrics(metricsAddr)

	err = c.startDaemon(configPath, socketPath)
	if err != nil {
		// err reads "initializing daemon: ..." or "starting daemon: ...".
		return c.fatal(err, "Error %v", err)
	}

	return nil
}

// startNextDeployDaemon builds the daemon and serves until it stops.
func startNextDeployDaemon(configPath, socketPath string) error {
	nd, err := daemon.NewNextDeployDaemon(configPath, socketPath)
	if err != nil {
		return fmt.Errorf("initializing daemon: %w", err)
	}

	err = nd.Start()
	if err != nil {
		return fmt.Errorf("starting daemon: %w", err)
	}

	return nil
}

// lockPath is the single-instance lock file for this user.
func (c *cli) lockPath() string {
	if c.euid == 0 {
		return rootLockPath
	}

	// 1. Try XDG per-user runtime dir.
	xdg := c.getenv("XDG_RUNTIME_DIR")
	if xdg != "" {
		return filepath.Join(xdg, lockFileName)
	}

	// 2. Try home dir.
	home, err := c.homeDir()
	if err == nil {
		return filepath.Join(home, userStateDir, lockFileName)
	}

	// 3. Fallback to a UID-protected subdirectory in /tmp.
	return filepath.Join(c.tempDir(), fmt.Sprintf("nextdeployd-%d", c.uid), lockFileName)
}

// acquireLock takes the single-instance lock at lockPath, retrying for up
// to wait while another process holds it, and writes pid next to it. The
// caller must keep the returned lock and Unlock it on exit: once it is
// unreachable the garbage collector may close its file, which silently
// releases the lock and lets a second daemon start.
func acquireLock(ctx context.Context, lockPath string, pid int, wait time.Duration) (*flock.Flock, error) {
	// #nosec G301 G703 -- lockPath is built from fixed names.
	err := os.MkdirAll(filepath.Dir(lockPath), privateDirPerm)
	if err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}

	fileLock := flock.New(lockPath)

	locked, err := tryLockWithin(ctx, fileLock, wait)
	if err != nil {
		return nil, fmt.Errorf("error acquiring lock: %w", err)
	}

	if !locked {
		return nil, errAlreadyRunning
	}

	pidPath := strings.TrimSuffix(lockPath, ".lock") + ".pid"

	// #nosec G306 G703 -- next to the lock file.
	err = os.WriteFile(pidPath, fmt.Appendf(nil, "%d\n", pid), privateFilePerm)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("error writing PID file: %w", err), fileLock.Unlock())
	}

	return fileLock, nil
}

// tryLockWithin tries fileLock until it is taken, wait has passed or ctx
// ends. It reports false with a nil error when the lock is still held when
// the wait runs out.
func tryLockWithin(ctx context.Context, fileLock *flock.Flock, wait time.Duration) (bool, error) {
	if wait <= 0 {
		locked, err := fileLock.TryLock()
		if err != nil {
			return false, fmt.Errorf("try lock: %w", err)
		}

		return locked, nil
	}

	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	locked, err := fileLock.TryLockContext(waitCtx, lockRetryDelay)
	if errors.Is(err, context.DeadlineExceeded) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("try lock: %w", err)
	}

	return locked, nil
}
