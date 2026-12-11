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
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

func TestDefaultPaths(t *testing.T) {
	tests := []struct {
		name       string
		euid       int
		homeErr    error
		wantConfig string
		wantLogDir string
	}{
		{name: "root", euid: 0, homeErr: nil, wantConfig: rootConfigPath, wantLogDir: rootLogDir},
		{
			name: "user", euid: testUID, homeErr: nil,
			wantConfig: "/home/u/.nextdeploy/config.json", wantLogDir: "/home/u/.nextdeploy/log",
		},
		{
			name: "user without home", euid: testUID, homeErr: errTestNoHome,
			wantConfig: rootConfigPath, wantLogDir: rootLogDir,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)
			app.euid = test.euid
			app.homeDir = func() (string, error) { return "/home/u", test.homeErr }

			if got := app.defaultConfigPath(); got != test.wantConfig {
				t.Errorf("defaultConfigPath = %q, want %q", got, test.wantConfig)
			}

			if got := app.logDir(); got != test.wantLogDir {
				t.Errorf("logDir = %q, want %q", got, test.wantLogDir)
			}
		})
	}
}

func TestLockPath(t *testing.T) {
	tests := []struct {
		name    string
		euid    int
		xdg     string
		homeErr error
		want    string
	}{
		{name: "root", euid: 0, xdg: "/run/user/1000", homeErr: nil, want: rootLockPath},
		{name: "xdg", euid: testUID, xdg: "/run/user/1000", homeErr: nil, want: "/run/user/1000/nextdeployd.lock"},
		{name: "home", euid: testUID, xdg: "", homeErr: nil, want: "/home/u/.nextdeploy/nextdeployd.lock"},
		{name: "tmp", euid: testUID, xdg: "", homeErr: errTestNoHome, want: "/tmpdir/nextdeployd-1000/nextdeployd.lock"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)
			app.euid = test.euid
			app.getenv = func(key string) string {
				if key == "XDG_RUNTIME_DIR" {
					return test.xdg
				}

				return ""
			}
			app.homeDir = func() (string, error) { return "/home/u", test.homeErr }
			app.tempDir = func() string { return "/tmpdir" }

			if got := app.lockPath(); got != test.want {
				t.Fatalf("lockPath = %q, want %q", got, test.want)
			}
		})
	}
}

func TestDaemonArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "none", args: nil, want: []string{"--foreground=true"}},
		{
			name: "drops caller foreground flags",
			args: []string{"--config=/c.json", "--foreground", "--foreground=false", "--socket-path", "/s"},
			want: []string{"--foreground=true", "--config=/c.json", "--socket-path", "/s"},
		},
		{name: "keeps lookalikes", args: []string{"--foregroundx"}, want: []string{"--foreground=true", "--foregroundx"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := daemonArgs(test.args); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("daemonArgs = %q, want %q", got, test.want)
			}
		})
	}
}

func TestAcquireLock(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "nested", "nextdeployd.lock")

	lock, err := acquireLock(t.Context(), lockPath, 1234, 0)
	if err != nil {
		t.Fatal(err)
	}

	pid, err := os.ReadFile(filepath.Join(filepath.Dir(lockPath), "nextdeployd.pid"))
	if err != nil || string(pid) != "1234\n" {
		t.Fatalf("pid file = %q, %v", pid, err)
	}

	_, err = acquireLock(t.Context(), lockPath, 5678, 0)
	if !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("second acquire err = %v, want errAlreadyRunning", err)
	}

	err = lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	again, err := acquireLock(t.Context(), lockPath, 5678, 0)
	if err != nil {
		t.Fatalf("acquire after unlock: %v", err)
	}

	err = again.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

// TestAcquireLockSurvivesGC is the regression test for the lock that the
// garbage collector could release: acquireLock used to drop its *flock.Flock,
// so a GC could finalize (close) the file and free the lock while the daemon
// still ran. The lock is now returned and held by the caller.
func TestAcquireLockSurvivesGC(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "nextdeployd.lock")

	lock, err := acquireLock(t.Context(), lockPath, 1, 0)
	if err != nil {
		t.Fatal(err)
	}

	runtime.GC() //nolint:revive // forcing a collection is the point: the bug was a finalizer freeing the lock
	runtime.GC() //nolint:revive // a second cycle runs finalizers queued by the first

	locked, err := flock.New(lockPath).TryLock()
	if err != nil {
		t.Fatal(err)
	}

	if locked {
		t.Fatal("a second locker got the lock while the first was still held")
	}

	err = lock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAcquireLockErrors(t *testing.T) {
	t.Run("lock directory cannot be created", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")

		err := os.WriteFile(file, nil, 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, err = acquireLock(t.Context(), filepath.Join(file, "sub", "x.lock"), 1, 0)
		if err == nil || !strings.Contains(err.Error(), "create lock directory") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("pid file cannot be written releases the lock", func(t *testing.T) {
		dir := t.TempDir()
		lockPath := filepath.Join(dir, "x.lock")

		// A directory where the PID file should go makes WriteFile fail.
		err := os.Mkdir(filepath.Join(dir, "x.pid"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		_, err = acquireLock(t.Context(), lockPath, 1, 0)
		if err == nil || !strings.Contains(err.Error(), "error writing PID file") {
			t.Fatalf("err = %v", err)
		}

		locked, err := flock.New(lockPath).TryLock()
		if err != nil || !locked {
			t.Fatalf("lock not released after PID failure: locked=%v err=%v", locked, err)
		}
	})
}

func TestRunDaemon(t *testing.T) {
	t.Run("holds the lock while the daemon runs", func(t *testing.T) {
		app := newTestCLI(t)
		app.getenv = func(string) string { return app.home }

		var metrics, gotConfig, gotSocket string

		app.startMetrics = func(addr string) { metrics = addr }
		app.startDaemon = func(configPath, socketPath string) error {
			gotConfig, gotSocket = configPath, socketPath

			locked, err := flock.New(filepath.Join(app.home, "nextdeployd.lock")).TryLock()
			if err != nil || locked {
				t.Errorf("lock not held while running: locked=%v err=%v", locked, err)
			}

			return nil
		}

		err := app.runDaemon(t.Context(), "/c.json", "/s.sock")
		if err != nil {
			t.Fatal(err)
		}

		if metrics != metricsAddr || gotConfig != "/c.json" || gotSocket != "/s.sock" {
			t.Fatalf("metrics=%q config=%q socket=%q", metrics, gotConfig, gotSocket)
		}

		locked, err := flock.New(filepath.Join(app.home, "nextdeployd.lock")).TryLock()
		if err != nil || !locked {
			t.Fatalf("lock not released on exit: locked=%v err=%v", locked, err)
		}
	})

	t.Run("daemon error is logged like before", func(t *testing.T) {
		app := newTestCLI(t)
		app.getenv = func(string) string { return app.home }
		app.startDaemon = func(string, string) error { return fmt.Errorf("initializing daemon: %w", errTestFake) }

		err := app.runDaemon(t.Context(), "/c.json", "")
		if err == nil || app.errs.String() != "Error initializing daemon: fake failure\n" {
			t.Fatalf("err=%v log=%q", err, app.errs.String())
		}
	})

	t.Run("lock held elsewhere", func(t *testing.T) {
		app := newTestCLI(t)
		app.getenv = func(string) string { return app.home }

		held, err := acquireLock(t.Context(), filepath.Join(app.home, "nextdeployd.lock"), 1, 0)
		if err != nil {
			t.Fatal(err)
		}

		defer func() {
			unlockErr := held.Unlock()
			if unlockErr != nil {
				t.Error(unlockErr)
			}
		}()

		err = app.runDaemon(t.Context(), "/c.json", "")
		if !errors.Is(err, errAlreadyRunning) {
			t.Fatalf("err = %v", err)
		}

		if app.errs.String() != "Lock error: another instance of nextdeployd is already running\n" {
			t.Fatalf("log = %q", app.errs.String())
		}
	})
}

func TestStartNextDeployDaemonBadConfig(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.json")

	err := os.WriteFile(configPath, []byte("{not json"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = startNextDeployDaemon(configPath, "")
	if err == nil || !strings.HasPrefix(err.Error(), "initializing daemon: ") {
		t.Fatalf("err = %v", err)
	}
}

func TestDaemonize(t *testing.T) {
	app := newTestCLI(t)

	var (
		gotName string
		gotArgs []string
		gotLog  string
	)

	app.startDetached = func(ctx context.Context, name string, args []string, logFile *os.File) (int, <-chan error, error) {
		if ctx.Err() != nil {
			t.Error("context already canceled")
		}

		gotName, gotArgs, gotLog = name, args, logFile.Name()

		return 999, nil, nil
	}

	code := app.exec("--config=/c.json")
	if code != exitOK {
		t.Fatalf("code = %d stderr = %q", code, app.errs.String())
	}

	logPath := filepath.Join(app.home, ".nextdeploy", "log", "nextdeployd.log")
	if gotName != "/usr/bin/nextdeployd" || gotLog != logPath {
		t.Fatalf("name=%q log=%q", gotName, gotLog)
	}

	if want := []string{"--foreground=true", "--config=/c.json"}; !reflect.DeepEqual(gotArgs, want) {
		t.Fatalf("args = %q, want %q", gotArgs, want)
	}

	want := "Daemon started with PID 999\nLogs are being written to " + logPath + "\n"
	if app.out.String() != want {
		t.Fatalf("stdout = %q", app.out.String())
	}

	info, err := os.Stat(logPath)
	if err != nil || info.Mode().Perm() != privateFilePerm {
		t.Fatalf("log file mode = %v, %v", info, err)
	}
}

func TestDaemonizeErrors(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(app *testCLI)
		wantLog string
	}{
		{
			name: "executable",
			setup: func(app *testCLI) {
				app.executable = func() (string, error) { return "", errTestFake }
			},
			wantLog: "Error getting executable path: fake failure\n",
		},
		{
			name: "log directory",
			setup: func(app *testCLI) {
				file := filepath.Join(app.home, "file")

				err := os.WriteFile(file, nil, 0o600)
				if err != nil {
					t.Fatal(err)
				}

				app.homeDir = func() (string, error) { return file, nil }
			},
			wantLog: "Error creating log directory: ",
		},
		{
			name: "log file",
			setup: func(app *testCLI) {
				err := os.MkdirAll(filepath.Join(app.home, ".nextdeploy", "log", "nextdeployd.log"), 0o750)
				if err != nil {
					t.Fatal(err)
				}
			},
			wantLog: "Error opening log file: ",
		},
		{
			name: "start",
			setup: func(app *testCLI) {
				app.startDetached = func(context.Context, string, []string, *os.File) (int, <-chan error, error) {
					return 0, nil, errTestFake
				}
			},
			wantLog: "Error starting daemon: fake failure\n",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := newTestCLI(t)
			test.setup(app)

			code := app.exec()
			if code != exitFailure || !strings.HasPrefix(app.errs.String(), test.wantLog) {
				t.Fatalf("code=%d log=%q, want prefix %q", code, app.errs.String(), test.wantLog)
			}
		})
	}
}

func TestRunDaemonCommandForeground(t *testing.T) {
	app := newTestCLI(t)
	app.getenv = func(string) string { return app.home }

	var gotConfig, gotSocket string

	app.startDaemon = func(configPath, socketPath string) error {
		gotConfig, gotSocket = configPath, socketPath

		return nil
	}

	code := app.exec("--foreground", "--socket-path=/s.sock")
	if code != exitOK {
		t.Fatalf("code = %d stderr = %q", code, app.errs.String())
	}

	if want := app.home + "/.nextdeploy/config.json"; gotConfig != want || gotSocket != "/s.sock" {
		t.Fatalf("config=%q socket=%q", gotConfig, gotSocket)
	}

	if app.socketPathOverride != "/s.sock" {
		t.Fatalf("socketPathOverride = %q", app.socketPathOverride)
	}
}

func TestRunDaemonCommandFlags(t *testing.T) {
	app := newTestCLI(t)

	if code := app.exec("--bogus"); code != exitUsage {
		t.Fatalf("code = %d, want %d", code, exitUsage)
	}

	if !strings.HasPrefix(app.errs.String(), "flag provided but not defined: -bogus\nUsage of nextdeployd:\n") {
		t.Fatalf("stderr = %q", app.errs.String())
	}

	// No argv at all still parses (defaults: daemonize).
	app = newTestCLI(t)
	app.startDetached = func(context.Context, string, []string, *os.File) (int, <-chan error, error) {
		return 1, nil, nil
	}

	err := app.runDaemonCommand(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestStartDetached(t *testing.T) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no `true` binary on PATH")
	}

	logFile, err := os.Create(filepath.Join(t.TempDir(), "out.log"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		closeErr := logFile.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())

	pid, exited, err := startDetached(ctx, truePath, nil, logFile)
	if err != nil || pid <= 0 {
		t.Fatalf("pid = %d, err = %v", pid, err)
	}

	// Canceling the caller's context must not matter to the detached child.
	cancel()

	err = <-exited
	if err != nil {
		t.Fatalf("child exited with %v", err)
	}

	_, _, err = startDetached(context.Background(), filepath.Join(t.TempDir(), "missing"), nil, logFile)
	if err == nil {
		t.Fatal("starting a missing binary succeeded")
	}
}

// A detached child that fails at once (lock held, bad config) used to leave
// the parent printing "Daemon started with PID ..." and exiting 0.
func TestDaemonizeReportsAChildThatExitsAtStartup(t *testing.T) {
	falsePath, err := exec.LookPath("false")
	if err != nil {
		t.Skip("no `false` binary on PATH")
	}

	app := newTestCLI(t)
	app.executable = func() (string, error) { return falsePath, nil }
	app.startDetached = startDetached
	app.daemonReady = daemonAnswering

	code := app.exec()
	if code != exitFailure || strings.Contains(app.out.String(), "Daemon started") {
		t.Fatalf("code=%d stdout=%q, want a failure", code, app.out.String())
	}

	if !strings.Contains(app.errs.String(), "exited during startup") {
		t.Fatalf("stderr = %q", app.errs.String())
	}
}

// A child that keeps running but has not answered by startupWait is
// reported as started, with a note that it is not answering yet.
func TestDaemonizeChildNotReadyYet(t *testing.T) {
	app := newTestCLI(t)
	app.startupWait = 10 * time.Millisecond
	app.daemonReady = func(string, string, int) bool { return false }
	app.startDetached = func(context.Context, string, []string, *os.File) (int, <-chan error, error) {
		return 7, nil, nil
	}

	code := app.exec()
	if code != exitOK {
		t.Fatalf("code = %d stderr = %q", code, app.errs.String())
	}

	if !strings.Contains(app.out.String(), "Daemon started with PID 7\nIt is not answering on ") {
		t.Fatalf("stdout = %q", app.out.String())
	}
}

// A child that exits cleanly during startup is still a failure: no daemon
// is left running.
func TestDaemonizeChildExitsCleanly(t *testing.T) {
	app := newTestCLI(t)
	app.daemonReady = func(string, string, int) bool { return false }
	app.startDetached = func(context.Context, string, []string, *os.File) (int, <-chan error, error) {
		exited := make(chan error, 1)
		exited <- nil

		return 7, exited, nil
	}

	code := app.exec()
	if code != exitFailure || !strings.Contains(app.errs.String(), "(PID 7) exited during startup: daemon exited\n") {
		t.Fatalf("code=%d stderr=%q", code, app.errs.String())
	}
}

// daemonAnswering needs both the child's PID in the PID file (so a socket
// left by another daemon does not count) and a socket that accepts.
func TestDaemonAnswering(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// sun_path is 104 bytes on macOS including the NUL; leave room for "/d.sock".
	if len(dir) > 96 {
		t.Skipf("temp dir %q is too long for a Unix socket path", dir)
	}

	pidPath, socketPath := filepath.Join(dir, "d.pid"), filepath.Join(dir, "d.sock")

	if daemonAnswering(pidPath, socketPath, 42) {
		t.Fatal("ready with no PID file")
	}

	err = os.WriteFile(pidPath, []byte("42\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if daemonAnswering(pidPath, socketPath, 42) {
		t.Fatal("ready with no socket")
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		closeErr := listener.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	}()

	if !daemonAnswering(pidPath, socketPath, 42) {
		t.Fatal("not ready with the PID file and a listening socket")
	}

	if daemonAnswering(pidPath, socketPath, 43) {
		t.Fatal("another daemon's socket counted as this child's")
	}
}
