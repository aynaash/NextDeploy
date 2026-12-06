package daemon

import (
	"encoding/json"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// writeDaemonTestConfig writes cfg as the daemon's JSON config file.
func writeDaemonTestConfig(t *testing.T, path string, cfg map[string]any) {
	t.Helper()

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	writeCommandHandlerFile(t, path, string(data))
}

func TestNewNextDeployDaemon(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root, NewNextDeployDaemon creates /etc/caddy/nextdeploy.d on the host")
	}

	t.Setenv("HOME", t.TempDir())

	dir := t.TempDir()
	configPath := filepath.Join(dir, "daemon.json")
	logDir := filepath.Join(dir, "logs")
	writeDaemonTestConfig(t, configPath, map[string]any{
		"socket_path": filepath.Join(dir, "config.sock"),
		"log_dir":     logDir,
	})

	daemon, err := NewNextDeployDaemon(configPath, filepath.Join(dir, "override.sock"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(daemon.commandHandler.sidecarManager.Shutdown)
	t.Cleanup(daemon.cancel)

	if daemon.config.SocketPath != filepath.Join(dir, "override.sock") {
		t.Errorf("socket path = %q, want the --socket-path override", daemon.config.SocketPath)
	}

	if daemon.config.SecuritySecret == "" || daemon.commandHandler.config != daemon.config {
		t.Error("the daemon runs without a security secret or with a different config")
	}

	var persisted wire.DaemonConfig

	err = json.Unmarshal([]byte(readCommandHandlerFile(t, configPath)), &persisted)
	if err != nil {
		t.Fatal(err)
	}

	if persisted.SecuritySecret != daemon.config.SecuritySecret {
		t.Error("the generated secret was not persisted for the CLI to sign with")
	}

	if !commandHandlerPathExists(filepath.Join(logDir, "nextdeployd.log")) {
		t.Error("the daemon log file was not created")
	}

	select {
	case <-daemon.done:
		t.Error("a new daemon is already shut down")
	default:
	}
}

func TestNewNextDeployDaemonFailures(t *testing.T) {
	t.Run("config does not parse", func(t *testing.T) {
		configPath := filepath.Join(t.TempDir(), "daemon.json")
		writeCommandHandlerFile(t, configPath, "{not json")

		_, err := NewNextDeployDaemon(configPath, "")
		if err == nil || !strings.Contains(err.Error(), "failed to load config") {
			t.Fatalf("NewNextDeployDaemon() = %v", err)
		}
	})

	t.Run("secret cannot be persisted", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can write to a read-only directory")
		}

		dir := filepath.Join(t.TempDir(), "readonly")
		writeCommandHandlerDir(t, dir)

		// A directory needs its search bit, so the config file reads as missing.
		err := os.Chmod(dir, 0o500) //nolint:gosec // G302: read-only, but searchable.
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			chmodErr := os.Chmod(dir, 0o700) //nolint:gosec // G302: restore so t.TempDir can clean up.
			if chmodErr != nil {
				t.Error(chmodErr)
			}
		})

		_, err = NewNextDeployDaemon(filepath.Join(dir, "daemon.json"), "")
		if err == nil || !strings.Contains(err.Error(), "failed to ensure security secret") {
			t.Fatalf("NewNextDeployDaemon() = %v", err)
		}
	})
}

// startDaemonForTest is newDaemonForTest with a race-safe log and its
// handler's apps directory set to appsDir.
func startDaemonForTest(t *testing.T, socketPath, appsDir string) (*NextDeployDaemon, *lockedLogBuffer) {
	t.Helper()

	daemon, _ := newDaemonForTest(t, socketPath)
	logs := new(lockedLogBuffer)
	daemon.logger = log.New(logs, "", 0)
	daemon.commandHandler.paths = sandboxPaths(t.TempDir())
	daemon.commandHandler.paths.apps = appsDir

	return daemon, logs
}

func TestDaemonStartServesUntilShutdown(t *testing.T) {
	dir := shortSocketFixtureDir(t)
	socketPath := filepath.Join(dir, "d.sock")

	// An apps path that is a file: the sidecar restore fails, which only warns.
	appsFile := filepath.Join(dir, "apps")
	writeCommandHandlerFile(t, appsFile, "x")

	daemon, logs := startDaemonForTest(t, socketPath, appsFile)
	t.Cleanup(func() {
		closeErr := daemon.socketServer.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	started := make(chan error, 1)

	go func() { started <- daemon.Start() }()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "started successfully") {
		if time.Now().After(deadline) {
			t.Fatalf("daemon did not start; log:\n%s", logs.String())
		}

		time.Sleep(10 * time.Millisecond)
	}

	var dialer net.Dialer

	conn, err := dialer.DialContext(t.Context(), "unix", socketPath)
	if err != nil {
		t.Fatalf("the started daemon does not accept connections: %v", err)
	}

	closeErr := conn.Close()
	if closeErr != nil {
		t.Error(closeErr)
	}

	daemon.cancel()

	select {
	case err = <-started:
		if err != nil {
			t.Errorf("Start() = %v after shutdown, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the daemon was shut down")
	}

	if !strings.Contains(logs.String(), "startup restore warning") {
		t.Errorf("log = %q, want the sidecar restore warning", logs.String())
	}
}

func TestDaemonStartFailsWithoutSocket(t *testing.T) {
	root := t.TempDir()
	daemon, _ := startDaemonForTest(t, filepath.Join(root, "missing", "d.sock"), filepath.Join(root, "no-apps"))

	err := daemon.Start()
	if err == nil || !strings.Contains(err.Error(), "failed to start socket server") {
		t.Fatalf("Start() = %v", err)
	}
}
