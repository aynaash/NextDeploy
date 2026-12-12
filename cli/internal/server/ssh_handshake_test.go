package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

// silentListener accepts TCP connections and never says a word, like an
// overloaded or half-dead sshd, or a tarpit.
func silentListener(t *testing.T) *net.TCPAddr {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "tcp", net.JoinHostPort(fakeLoopback, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var (
		connsMu  sync.Mutex
		conns    []net.Conn
		acceptWG sync.WaitGroup
	)

	acceptWG.Go(func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			connsMu.Lock()

			conns = append(conns, conn)

			connsMu.Unlock()
		}
	})

	t.Cleanup(func() {
		closeQuietly("silent listener", listener)
		acceptWG.Wait()

		connsMu.Lock()
		defer connsMu.Unlock()

		for _, conn := range conns {
			closeQuietly("silent conn", conn)
		}
	})

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	return addr
}

// Regression for S1: ssh.Dial bounds only the TCP connect, so a server that
// accepted the connection and never answered hung connectSSH forever.
func TestConnectSSHHandshakeDeadline(t *testing.T) {
	fake := startFakeSSHServer(t)
	addr := silentListener(t)

	cfg := testServerConfig(testServerName, fakeLoopback, addr.Port, fake.keyPath)

	const handshakeTimeout = 200 * time.Millisecond

	start := time.Now()

	_, err := connectSSHWithin(context.Background(), &cfg, handshakeTimeout)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("connectSSHWithin = %v, want context.DeadlineExceeded", err)
	}

	if errors.Is(err, ErrLocalSSHConfig) {
		t.Errorf("a stalled server was reported as a local config problem: %v", err)
	}

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("connectSSHWithin took %s with a %s handshake timeout", elapsed, handshakeTimeout)
	}
}

func TestConnectSSHHandshakeCanceled(t *testing.T) {
	fake := startFakeSSHServer(t)
	addr := silentListener(t)

	cfg := testServerConfig(testServerName, fakeLoopback, addr.Port, fake.keyPath)

	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(100*time.Millisecond, cancel)

	t.Cleanup(func() {
		timer.Stop()
		cancel()
	})

	_, err := connectSSHWithin(ctx, &cfg, time.Minute)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("connectSSHWithin = %v, want context.Canceled", err)
	}
}

func TestDialSSHCanceledBeforeConnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := dialSSH(ctx, net.JoinHostPort(fakeLoopback, "22"), newClientConfig(fakeUser, nil, nil), time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("dialSSH = %v, want context.Canceled", err)
	}
}

// The handshake deadline must be cleared afterwards, or every connection
// would die handshakeTimeout after it was opened.
func TestConnectSSHClearsHandshakeDeadline(t *testing.T) {
	fake := startFakeSSHServer(t)
	cfg := fake.serverConfig(testServerName)

	const handshakeTimeout = 500 * time.Millisecond

	client, err := connectSSHWithin(context.Background(), &cfg, handshakeTimeout)
	if err != nil {
		t.Fatalf("connectSSHWithin: %v", err)
	}

	t.Cleanup(func() { closeAll(t, client) })

	time.Sleep(2 * handshakeTimeout)

	session, err := client.Client.NewSession()
	if err != nil {
		t.Fatalf("NewSession after the handshake deadline passed: %v", err)
	}

	closeErr := session.Close()
	if closeErr != nil && !errors.Is(closeErr, io.EOF) {
		t.Errorf("session close: %v", closeErr)
	}
}

// Regression for G5: WithSSH logged the whole server list with %v at Info,
// which wrote every password, key passphrase and inline key to stderr.
// Mutates the package logger and the global sensitive registry, so not
// parallel.
func TestWithSSHDoesNotLogCredentials(t *testing.T) {
	fake := startFakeSSHServer(t)

	const (
		loginProbe   = "g5-ssh-login-probe-value"
		keyLockProbe = "g5-key-lock-probe-value"
		inlineProbe  = "g5-inline-ssh-key-material"
	)

	cfg := fake.serverConfig(testServerName)
	cfg.Password, cfg.KeyPassphrase, cfg.SSHKey = loginProbe, keyLockProbe, inlineProbe

	var logs bytes.Buffer

	sensitive.Clear()
	serverlogger.SetOutput(&logs)

	t.Cleanup(func() {
		serverlogger.SetOutput(os.Stderr)
		sensitive.Clear()
	})

	srv := newTestServer(testConfig(cfg))

	err := WithSSH()(srv)
	if err != nil {
		t.Fatalf("WithSSH: %v", err)
	}

	t.Cleanup(func() {
		closeErr := srv.CloseSSHConnection()
		if closeErr != nil {
			t.Errorf("CloseSSHConnection: %v", closeErr)
		}
	})

	serverlogger.SetOutput(os.Stderr)

	for _, secret := range []string{loginProbe, keyLockProbe, inlineProbe} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("WithSSH logged the credential %q:\n%s", secret, logs.String())
		}

		if got := sensitive.Scrub(secret); got == secret {
			t.Errorf("WithSSH did not register %q with the scrubber", secret)
		}
	}
}
