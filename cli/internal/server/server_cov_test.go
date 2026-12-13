package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const homeUnsetMsg = "HOME"

func TestWithConfigLoadsNextDeployYAML(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, filepath.Join(dir, "nextdeploy.yml"), "app:\n  name: shop\n")

	srv, err := New(WithConfig())
	if err != nil {
		t.Fatalf("New(WithConfig()): %v", err)
	}

	if srv.config == nil || srv.config.App.Name != "shop" {
		t.Fatalf("config = %+v, want app name shop", srv.config)
	}
}

// TestHomeDirFailuresAreReported covers every helper that falls back to the
// user's home directory when $HOME is unset.
func TestHomeDirFailuresAreReported(t *testing.T) {
	t.Setenv("HOME", "")

	_, err := defaultKnownHostsPath()
	if err == nil || !strings.Contains(err.Error(), "failed to get home directory") {
		t.Errorf("defaultKnownHostsPath err = %v", err)
	}

	_, err = getHostKeyCallback()
	if err == nil || !strings.Contains(err.Error(), "failed to get home directory") {
		t.Errorf("getHostKeyCallback err = %v", err)
	}

	_, err = expandKeyPath("~/.ssh/id_ed25519")
	if err == nil || !strings.Contains(err.Error(), "failed to get user home directory") {
		t.Errorf("expandKeyPath err = %v", err)
	}

	cfg := testServerConfig(testServerName, fakeLoopback, 22, "~/.ssh/id_ed25519")

	_, err = getAuthMethods(t.Context(), &cfg)
	if err == nil || !strings.Contains(err.Error(), homeUnsetMsg) {
		t.Errorf("getAuthMethods err = %v", err)
	}

	scanned := false
	keyscan := func(context.Context, string) (string, error) {
		scanned = true

		return "", nil
	}

	err = pinScannedHostKeys(t.Context(), "example.com", "", keyscan)
	if err == nil || !strings.Contains(err.Error(), "failed to get home directory") {
		t.Errorf("pinScannedHostKeys err = %v", err)
	}

	if scanned {
		t.Error("keyscan must not run when known_hosts cannot be located")
	}
}

func TestConnectSSHFailsWithoutKnownHostsLocation(t *testing.T) {
	fake := startFakeSSHServer(t)
	t.Setenv("HOME", "")

	cfg := fake.serverConfig(testServerName)

	client, err := connectSSH(&cfg)
	if err == nil || !strings.Contains(err.Error(), "failed to get home directory") {
		t.Fatalf("connectSSH err = %v, want the home directory failure", err)
	}

	if client != nil {
		t.Errorf("client = %+v, want nil", client)
	}
}

func TestPinScannedHostKeysCannotCreateSSHDir(t *testing.T) {
	t.Parallel()

	// ensureDir creates one level only, so a missing grandparent fails.
	knownHosts := filepath.Join(t.TempDir(), "missing", ".ssh", "known_hosts")

	err := pinScannedHostKeys(t.Context(), "example.com", knownHosts,
		func(context.Context, string) (string, error) { return "", nil })
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "failed to create .ssh directory") {
		t.Fatalf("err = %v, want a wrapped ErrNotExist from Mkdir", err)
	}
}

func TestHostKeyCallbackForRejectsMalformedKnownHosts(t *testing.T) {
	t.Parallel()

	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	writeFile(t, knownHosts, "example.com ssh-ed25519 !!!not-base64!!!\n")

	callback, err := hostKeyCallbackFor(knownHosts, refuseUnpinnedHost)
	if err == nil || !strings.Contains(err.Error(), "failed to create known hosts callback") {
		t.Fatalf("err = %v, want the knownhosts parse failure", err)
	}

	if callback != nil {
		t.Error("callback must be nil on failure")
	}
}

func TestOperationsOnDeadConnectionFail(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	closeErr := srv.sshClients[testServerName].Client.Close()
	if closeErr != nil {
		t.Fatalf("close underlying client: %v", closeErr)
	}

	_, err := srv.ExecuteCommand(t.Context(), testServerName, fakeCmdPing, nil)
	if err == nil || !strings.Contains(err.Error(), "failed to create session") {
		t.Errorf("ExecuteCommand err = %v, want session failure", err)
	}

	err = srv.PingServer(testServerName)
	if err == nil || !strings.Contains(err.Error(), "failed to create session") {
		t.Errorf("PingServer err = %v, want session failure", err)
	}

	// Reconnect closes the dead clients (their Close errors are only logged)
	// and dials a fresh connection.
	err = srv.Reconnect(testServerName)
	if err != nil {
		t.Fatalf("Reconnect: %v", err)
	}

	err = srv.PingServer(testServerName)
	if err != nil {
		t.Errorf("PingServer after Reconnect: %v", err)
	}
}

func TestUploadAndDownloadRemoteFailures(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	dir := t.TempDir()
	localPath := filepath.Join(dir, "artifact.tar.gz")
	writeFile(t, localPath, "payload")

	regularFile := filepath.Join(dir, "regular")
	writeFile(t, regularFile, "x")

	remoteDir := filepath.Join(dir, "remote-dir")

	err := os.Mkdir(remoteDir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = srv.UploadFile(t.Context(), testServerName, localPath, filepath.ToSlash(filepath.Join(regularFile, "sub", "a")))
	if err == nil || !strings.Contains(err.Error(), "failed to create remote directory") {
		t.Errorf("upload under a regular file err = %v", err)
	}

	err = srv.UploadFile(t.Context(), testServerName, localPath, filepath.ToSlash(remoteDir))
	if err == nil || !strings.Contains(err.Error(), "failed to open remote file") {
		t.Errorf("upload onto a directory err = %v", err)
	}

	downloaded := filepath.Join(dir, "downloaded")

	err = srv.DownloadFile(t.Context(), testServerName, filepath.ToSlash(remoteDir), downloaded)
	if err == nil {
		t.Error("downloading a directory must fail")
	}

	// A local path under a regular file cannot be resolved: the download
	// fails before it opens the remote file or writes anything.
	err = srv.DownloadFile(t.Context(), testServerName, filepath.ToSlash(localPath), filepath.Join(regularFile, "out"))
	if err == nil || !strings.Contains(err.Error(), "failed to resolve download destination") {
		t.Errorf("download under a regular file err = %v", err)
	}
}

func TestDownloadModeReportsStatFailures(t *testing.T) {
	regularFile := filepath.Join(t.TempDir(), "regular")
	writeFile(t, regularFile, "x")

	_, err := downloadMode(filepath.Join(regularFile, "child"))
	if err == nil || !strings.Contains(err.Error(), "failed to stat download destination") {
		t.Errorf("downloadMode under a regular file err = %v, want a stat error", err)
	}
}

// TestNewClosesEarlierConnectionsWhenAnOptionFails checks a failed option
// drops what an earlier option connected, even when closing it fails, and
// returns the option's own error.
func TestNewClosesEarlierConnectionsWhenAnOptionFails(t *testing.T) {
	fake := startFakeSSHServer(t)
	connected := connectTestServer(t, fake)
	client := connected.sshClients[testServerName]

	// Close it underneath, so closing it again in New reports an error.
	closeErr := client.Client.Close()
	if closeErr != nil {
		t.Fatalf("close underlying client: %v", closeErr)
	}

	var built *ServerStruct

	adopt := func(s *ServerStruct) error {
		built = s
		s.sshClients[testServerName] = client

		return nil
	}
	failing := func(*ServerStruct) error { return errTestLaterOption }

	srv, err := New(adopt, failing)
	if srv != nil || !errors.Is(err, errTestLaterOption) {
		t.Fatalf("New = %v, %v; want nil and the option's error", srv, err)
	}

	if len(built.sshClients) != 0 {
		t.Errorf("clients left after a failed option: %v", built.sshClients)
	}
}

func TestRemoteCommandFailures(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	fake.pingFails.Store(true)

	err := srv.PingServer(testServerName)
	if err == nil || !strings.Contains(err.Error(), "ping failed") {
		t.Errorf("PingServer with a failing ping = %v, want ping failed", err)
	}

	fake.rejectExec.Store(true)

	_, err = srv.ExecuteCommand(t.Context(), testServerName, fakeCmdUptime, nil)
	if err == nil || !strings.Contains(err.Error(), "failed to start command") {
		t.Errorf("ExecuteCommand on a server refusing exec = %v, want a start failure", err)
	}
}
