package server

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	testServerName = "prod"
	hangTimeout    = 50 * time.Millisecond
)

func TestExecuteCommandOverSSH(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	t.Run("returns stdout and mirrors it to the stream", func(t *testing.T) {
		var stream bytes.Buffer

		out, err := srv.ExecuteCommand(context.Background(), testServerName, fakeCmdPing, &stream)
		if err != nil {
			t.Fatalf("ExecuteCommand: %v", err)
		}

		if out != "ping\n" {
			t.Errorf("output = %q, want %q", out, "ping\n")
		}

		if stream.String() != "ping\n" {
			t.Errorf("stream = %q, want %q", stream.String(), "ping\n")
		}
	})

	t.Run("folds remote stderr into the error", func(t *testing.T) {
		out, err := srv.ExecuteCommand(context.Background(), testServerName, fakeCmdFail, nil)
		if err == nil {
			t.Fatal("ExecuteCommand(fail) succeeded, want error")
		}

		if !strings.Contains(err.Error(), fakeFailMsg) {
			t.Errorf("error %q does not carry stderr %q", err, fakeFailMsg)
		}

		if out != "partial output\n" {
			t.Errorf("output = %q, want the stdout produced before failing", out)
		}
	})

	// Regression: stdout and stderr are copied by two goroutines that both
	// write to the caller's stream. A bytes.Buffer is not safe for concurrent
	// writes, so without lockedWriter this fails under -race.
	t.Run("serializes stdout and stderr into one stream", func(t *testing.T) {
		var stream bytes.Buffer

		_, err := srv.ExecuteCommand(context.Background(), testServerName, fakeCmdFail, &stream)
		if err == nil {
			t.Fatal("ExecuteCommand(fail) succeeded, want error")
		}

		for _, want := range []string{"partial output\n", fakeFailMsg} {
			if !strings.Contains(stream.String(), want) {
				t.Errorf("stream %q is missing %q", stream.String(), want)
			}
		}
	})

	t.Run("streams stdin to the remote command", func(t *testing.T) {
		out, err := srv.ExecuteCommandWithStdin(context.Background(), testServerName, fakeCmdCat,
			strings.NewReader("hello stdin"), nil)
		if err != nil {
			t.Fatalf("ExecuteCommandWithStdin: %v", err)
		}

		if out != "hello stdin" {
			t.Errorf("output = %q, want %q", out, "hello stdin")
		}
	})

	t.Run("kills the remote command when the context ends", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), hangTimeout)
		defer cancel()

		_, err := srv.ExecuteCommand(ctx, testServerName, fakeCmdHang, nil)
		if err == nil {
			t.Fatal("ExecuteCommand(hang) succeeded after cancellation, want error")
		}
	})

	t.Run("unknown server", func(t *testing.T) {
		_, err := srv.ExecuteCommand(context.Background(), "missing", fakeCmdPing, nil)
		if !errors.Is(err, errServerNotConnected) {
			t.Errorf("error = %v, want errServerNotConnected", err)
		}
	})
}

func TestPingAndStatusOverSSH(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	err := srv.PingServer(testServerName)
	if err != nil {
		t.Fatalf("PingServer: %v", err)
	}

	status, err := srv.GetServerStatus(t.Context(), testServerName, nil)
	if err != nil {
		t.Fatalf("GetServerStatus: %v", err)
	}

	want := "connected (uptime: " + fakeUptime + ")"
	if status != want {
		t.Errorf("status = %q, want %q", status, want)
	}

	if got := srv.ListServers(); !slices.Equal(got, []string{testServerName}) {
		t.Errorf("ListServers = %v, want [%s]", got, testServerName)
	}

	err = srv.PingServer("missing")
	if !errors.Is(err, errServerNotConnected) {
		t.Errorf("PingServer(missing) = %v, want errServerNotConnected", err)
	}

	_, err = srv.GetServerStatus(t.Context(), "missing", nil)
	if !errors.Is(err, errServerNotConnected) {
		t.Errorf("GetServerStatus(missing) = %v, want errServerNotConnected", err)
	}
}

func TestGetServerStatusReportsProbeCause(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	fake.uptimeFails.Store(true)

	status, err := srv.GetServerStatus(t.Context(), testServerName, nil)
	if err != nil {
		t.Fatalf("GetServerStatus: %v", err)
	}

	if !strings.HasPrefix(status, "connected but command failed: ") ||
		!strings.Contains(status, fakeFailMsg) {
		t.Errorf("status = %q, want the probe failure and its cause", status)
	}
}

func TestGetServerStatusDisconnected(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	client, err := srv.getSSHClient(testServerName)
	if err != nil {
		t.Fatalf("getSSHClient: %v", err)
	}

	closeQuietly("ssh client", client.Client)

	status, err := srv.GetServerStatus(t.Context(), testServerName, nil)
	if err != nil {
		t.Fatalf("GetServerStatus: %v", err)
	}

	if status != "disconnected" {
		t.Errorf("status = %q, want disconnected", status)
	}
}

func TestUploadAndDownloadOverSFTP(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	dir := t.TempDir()
	localPath := filepath.Join(dir, "artifact.tar.gz")
	payload := []byte(strings.Repeat("nextdeploy ", 1000))

	err := os.WriteFile(localPath, payload, knownHostsPerm)
	if err != nil {
		t.Fatalf("write local file: %v", err)
	}

	remotePath := filepath.ToSlash(filepath.Join(dir, "remote", "nested", "artifact.tar.gz"))

	t.Run("upload creates the remote directory and copies the file", func(t *testing.T) {
		uploadErr := srv.UploadFile(context.Background(), testServerName, localPath, remotePath)
		if uploadErr != nil {
			t.Fatalf("UploadFile: %v", uploadErr)
		}

		got := readTestFile(t, remotePath)

		if !bytes.Equal(got, payload) {
			t.Errorf("uploaded %d bytes, want %d identical bytes", len(got), len(payload))
		}
	})

	t.Run("download copies the remote file locally", func(t *testing.T) {
		downloaded := filepath.Join(dir, "downloaded")

		downloadErr := srv.DownloadFile(context.Background(), testServerName, remotePath, downloaded)
		if downloadErr != nil {
			t.Fatalf("DownloadFile: %v", downloadErr)
		}

		got := readTestFile(t, downloaded)

		if !bytes.Equal(got, payload) {
			t.Errorf("downloaded %d bytes, want %d identical bytes", len(got), len(payload))
		}
	})

	t.Run("download of a missing remote file fails", func(t *testing.T) {
		downloadErr := srv.DownloadFile(context.Background(), testServerName,
			filepath.Join(dir, "does-not-exist"), filepath.Join(dir, "never"))
		if downloadErr == nil {
			t.Fatal("DownloadFile succeeded for a missing remote file")
		}
	})

	t.Run("download to an uncreatable local path fails", func(t *testing.T) {
		downloadErr := srv.DownloadFile(context.Background(), testServerName,
			remotePath, filepath.Join(dir, "no-such-dir", "out"))
		if downloadErr == nil {
			t.Fatal("DownloadFile succeeded writing into a missing directory")
		}
	})

	t.Run("upload of a missing local file fails", func(t *testing.T) {
		uploadErr := srv.UploadFile(context.Background(), testServerName,
			filepath.Join(dir, "missing-local"), remotePath)
		if uploadErr == nil {
			t.Fatal("UploadFile succeeded for a missing local file")
		}
	})

	t.Run("download stops when the context is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		downloadErr := srv.DownloadFile(ctx, testServerName, remotePath, filepath.Join(dir, "canceled"))
		if !errors.Is(downloadErr, context.Canceled) {
			t.Errorf("DownloadFile error = %v, want context.Canceled", downloadErr)
		}
	})

	t.Run("upload with a canceled context never starts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		uploadErr := srv.UploadFile(ctx, testServerName, localPath, remotePath)
		if !errors.Is(uploadErr, context.Canceled) {
			t.Errorf("UploadFile error = %v, want context.Canceled", uploadErr)
		}
	})

	t.Run("unknown server", func(t *testing.T) {
		uploadErr := srv.UploadFile(context.Background(), "missing", localPath, remotePath)
		if !errors.Is(uploadErr, errServerNotConnected) {
			t.Errorf("UploadFile error = %v, want errServerNotConnected", uploadErr)
		}

		downloadErr := srv.DownloadFile(context.Background(), "missing", remotePath, localPath)
		if !errors.Is(downloadErr, errServerNotConnected) {
			t.Errorf("DownloadFile error = %v, want errServerNotConnected", downloadErr)
		}
	})
}

func TestReconnectAndClose(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := connectTestServer(t, fake)

	err := srv.Reconnect(testServerName)
	if err != nil {
		t.Fatalf("Reconnect: %v", err)
	}

	_, err = srv.ExecuteCommand(context.Background(), testServerName, fakeCmdPing, nil)
	if err != nil {
		t.Fatalf("ExecuteCommand after Reconnect: %v", err)
	}

	err = srv.Reconnect("missing")
	if !errors.Is(err, errServerConfigMissing) {
		t.Errorf("Reconnect(missing) = %v, want errServerConfigMissing", err)
	}

	err = srv.CloseSSHConnection()
	if err != nil {
		t.Fatalf("CloseSSHConnection: %v", err)
	}

	if got := srv.ListServers(); len(got) != 0 {
		t.Errorf("ListServers after close = %v, want empty", got)
	}

	_, err = srv.ExecuteCommand(context.Background(), testServerName, fakeCmdPing, nil)
	if !errors.Is(err, errServerNotConnected) {
		t.Errorf("ExecuteCommand after close = %v, want errServerNotConnected", err)
	}
}

func TestReconnectWithoutConfig(t *testing.T) {
	srv := newTestServer(nil)

	err := srv.Reconnect(testServerName)
	if !errors.Is(err, errConfigNotLoaded) {
		t.Errorf("Reconnect = %v, want errConfigNotLoaded", err)
	}
}

func TestReconnectDialFailure(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	srv := newTestServer(testConfig(testServerConfig(testServerName, fakeLoopback, 0, "")))

	err := srv.Reconnect(testServerName)
	if !errors.Is(err, errNoKeyPath) {
		t.Errorf("Reconnect = %v, want errNoKeyPath", err)
	}
}

func TestWithSSHPartialFailure(t *testing.T) {
	fake := startFakeSSHServer(t)

	broken := testServerConfig("broken", fakeLoopback, fake.port, filepath.Join(t.TempDir(), "missing-key"))
	srv := newTestServer(testConfig(fake.serverConfig(testServerName), broken))

	err := WithSSH()(srv)
	if !errors.Is(err, errSomeConnectionsFailed) {
		t.Fatalf("WithSSH = %v, want errSomeConnectionsFailed", err)
	}

	if !strings.Contains(err.Error(), "broken") {
		t.Errorf("error %q does not name the failed server", err)
	}

	if got := srv.ListServers(); !slices.Equal(got, []string{testServerName}) {
		t.Errorf("ListServers = %v, want only the server that connected", got)
	}

	closeErr := srv.CloseSSHConnection()
	if closeErr != nil {
		t.Errorf("CloseSSHConnection: %v", closeErr)
	}
}

// Regression: WithSSH used to write every connected client into the shared
// map from its own dial goroutine. With two servers that is a concurrent map
// write, which -race reports and the runtime can abort on.
func TestWithSSHConnectsServersConcurrently(t *testing.T) {
	fake := startFakeSSHServer(t)
	names := []string{"alpha", "beta", "gamma"}

	servers := make([]config.ServerConfig, 0, len(names))
	for _, name := range names {
		servers = append(servers, fake.serverConfig(name))
	}

	srv := newTestServer(testConfig(servers...))

	err := WithSSH()(srv)
	if err != nil {
		t.Fatalf("WithSSH: %v", err)
	}

	got := srv.ListServers()
	slices.Sort(got)

	if !slices.Equal(got, names) {
		t.Errorf("ListServers = %v, want %v", got, names)
	}

	closeErr := srv.CloseSSHConnection()
	if closeErr != nil {
		t.Errorf("CloseSSHConnection: %v", closeErr)
	}
}

func TestWithSSHRequiresConfig(t *testing.T) {
	for _, cfg := range []*config.NextDeployConfig{nil, testConfig()} {
		err := WithSSH()(newTestServer(cfg))
		if !errors.Is(err, errNoServersLoaded) {
			t.Errorf("WithSSH(%v) = %v, want errNoServersLoaded", cfg, err)
		}
	}
}

func TestHostKeyVerificationOverSSH(t *testing.T) {
	fake := startFakeSSHServer(t)
	cfg := fake.serverConfig(testServerName)

	t.Run("strict mode refuses an unpinned host", func(t *testing.T) {
		t.Setenv(strictHostKeyEnv, "1")

		_, err := connectSSH(&cfg)
		if !errors.Is(err, errUnpinnedHostKey) {
			t.Fatalf("connectSSH = %v, want errUnpinnedHostKey", err)
		}
	})

	t.Run("default mode pins the host on first use", func(t *testing.T) {
		client, err := connectSSH(&cfg)
		if err != nil {
			t.Fatalf("connectSSH: %v", err)
		}

		closeAll(t, client)

		knownHostsPath, err := defaultKnownHostsPath()
		if err != nil {
			t.Fatalf("defaultKnownHostsPath: %v", err)
		}

		pinned := readTestFile(t, knownHostsPath)

		if !strings.Contains(string(pinned), knownhosts.Normalize(sshAddr(&cfg))) {
			t.Errorf("known_hosts %q does not pin %s", pinned, sshAddr(&cfg))
		}
	})

	t.Run("strict mode accepts a pinned host", func(t *testing.T) {
		t.Setenv(strictHostKeyEnv, "true")

		client, err := connectSSH(&cfg)
		if err != nil {
			t.Fatalf("connectSSH with pinned key: %v", err)
		}

		closeAll(t, client)
	})
}

func TestHostKeyMismatchIsRefused(t *testing.T) {
	fake := startFakeSSHServer(t)
	cfg := fake.serverConfig(testServerName)

	knownHostsPath, err := defaultKnownHostsPath()
	if err != nil {
		t.Fatalf("defaultKnownHostsPath: %v", err)
	}

	err = ensureKnownHostsFile(knownHostsPath)
	if err != nil {
		t.Fatalf("ensureKnownHostsFile: %v", err)
	}

	impostor := newTestKeyPair(t).signer.PublicKey()

	err = appendLine(knownHostsPath, knownhosts.Line([]string{knownhosts.Normalize(sshAddr(&cfg))}, impostor))
	if err != nil {
		t.Fatalf("appendLine: %v", err)
	}

	_, err = connectSSH(&cfg)
	if err == nil {
		t.Fatal("connectSSH accepted a host whose key does not match known_hosts")
	}

	if errors.Is(err, errUnpinnedHostKey) {
		t.Errorf("mismatch reported as unpinned host: %v", err)
	}

	// A security failure, not a dead server: nothing may skip it as
	// unreachable, and the message says how to check the new key.
	if !errors.Is(err, ErrHostKeyRejected) || !errors.Is(err, ErrLocalSSHConfig) {
		t.Errorf("mismatch = %v, want ErrHostKeyRejected and ErrLocalSSHConfig", err)
	}

	for _, want := range []string{"ssh-keygen -R " + knownhosts.Normalize(sshAddr(&cfg)), knownHostsPath, "SHA256:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("mismatch error %q does not mention %q", err, want)
		}
	}
}

func TestStrictUnknownHostIsRejectedNotUnreachable(t *testing.T) {
	fake := startFakeSSHServer(t)
	cfg := fake.serverConfig(testServerName)

	t.Setenv(strictHostKeyEnv, "1")

	_, err := connectSSH(&cfg)
	if !errors.Is(err, ErrHostKeyRejected) || !errors.Is(err, ErrLocalSSHConfig) || !errors.Is(err, errUnpinnedHostKey) {
		t.Fatalf("connectSSH = %v, want a host-key rejection", err)
	}

	if !strings.Contains(err.Error(), "ssh-keyscan") {
		t.Errorf("error %q does not say how to pin the key", err)
	}
}

func TestConnectSSHDialFailure(t *testing.T) {
	fake := startFakeSSHServer(t)

	// Nothing listens on the fake server's port once it is shut down.
	fake.shutdown()

	cfg := fake.serverConfig(testServerName)

	_, err := connectSSH(&cfg)
	if err == nil {
		t.Fatal("connectSSH succeeded against a closed port")
	}
}

func TestConnectSSHInvalidConfig(t *testing.T) {
	cfg := testServerConfig(testServerName, "${UNSET_TEST_HOST}", 0, "/key")

	_, err := connectSSH(&cfg)
	if err == nil || !strings.Contains(err.Error(), "UNSET_TEST_HOST") {
		t.Errorf("connectSSH = %v, want unresolved-variable error", err)
	}
}

func TestConnectSSHMarksLocalConfigErrors(t *testing.T) {
	fake := startFakeSSHServer(t)

	missingKey := fake.serverConfig(testServerName)
	missingKey.KeyPath = filepath.Join(t.TempDir(), "no-such-key")

	_, err := connectSSH(&missingKey)
	if !errors.Is(err, ErrLocalSSHConfig) || !strings.Contains(err.Error(), "failed to read SSH key file") {
		t.Errorf("missing key: %v", err)
	}

	// The message is the cause's own, with nothing added.
	if strings.Contains(err.Error(), ErrLocalSSHConfig.Error()) {
		t.Errorf("message = %q", err)
	}

	invalid := testServerConfig(testServerName, "${UNSET_TEST_HOST}", 0, "/key")

	_, err = connectSSH(&invalid)
	if !errors.Is(err, ErrLocalSSHConfig) {
		t.Errorf("invalid config: %v", err)
	}

	// A server that does not answer is not a local problem.
	fake.shutdown()

	dead := fake.serverConfig(testServerName)

	_, err = connectSSH(&dead)
	if err == nil || errors.Is(err, ErrLocalSSHConfig) {
		t.Errorf("dial failure: %v", err)
	}
}

func closeAll(t *testing.T, client *SSHClient) {
	t.Helper()

	for _, err := range client.closeConnections(testServerName) {
		t.Errorf("close: %v", err)
	}
}
