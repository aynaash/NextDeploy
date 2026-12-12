package client

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

const testSecret = "s3cret"

func newCommand() wire.Command {
	return wire.Command{
		Type:      wire.CommandTypeSwitch,
		Args:      map[string]any{"app": "demo"},
		Signature: "",
		Timestamp: 0,
		Nonce:     "",
	}
}

func newConfig(addr string) *ClientConfig {
	return &ClientConfig{Address: addr, Secret: "", CertFile: "", KeyFile: "", CAFile: "", SkipVerify: false}
}

// serveOnce accepts one connection, decodes one command, sends it on got and
// replies with resp. A nil resp closes the connection without replying.
func serveOnce(t *testing.T, listener net.Listener, resp *wire.Response) <-chan wire.Command {
	t.Helper()

	got := make(chan wire.Command, 1)

	go func() {
		defer close(got)

		conn, err := listener.Accept()
		if err != nil {
			return
		}

		defer func() {
			closeErr := conn.Close()
			if closeErr != nil {
				t.Logf("server close: %v", closeErr)
			}
		}()

		var cmd wire.Command

		err = json.NewDecoder(conn).Decode(&cmd)
		if err != nil {
			t.Errorf("server decode: %v", err)

			return
		}

		got <- cmd

		if resp == nil {
			return
		}

		err = json.NewEncoder(conn).Encode(resp)
		if err != nil {
			t.Errorf("server encode: %v", err)
		}
	}()

	return got
}

func listen(t *testing.T, network, addr string) net.Listener {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), network, addr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, addr, err)
	}

	t.Cleanup(func() {
		closeErr := listener.Close()
		if closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			t.Logf("listener close: %v", closeErr)
		}
	})

	return listener
}

// socketPath returns a Unix socket path in the test's temp dir. The test name
// using it must stay short: macOS limits socket paths to 104 bytes.
func socketPath(t *testing.T) string {
	t.Helper()

	return filepath.Join(t.TempDir(), "d.sock")
}

func wantSignature(t *testing.T, cmd *wire.Command) string {
	t.Helper()

	payload, err := json.Marshal(map[string]any{
		"type":      cmd.Type,
		"args":      cmd.Args,
		"timestamp": cmd.Timestamp,
		"nonce":     cmd.Nonce,
	})
	if err != nil {
		t.Fatal(err)
	}

	mac := hmac.New(sha256.New, []byte(testSecret))
	mac.Write(payload)

	return hex.EncodeToString(mac.Sum(nil))
}

func TestSendUnix(t *testing.T) {
	sock := socketPath(t)
	listener := listen(t, "unix", sock)
	got := serveOnce(t, listener, &wire.Response{Success: true, Message: "ok", Data: nil})

	cfg := newConfig(sock)
	cfg.Secret = testSecret

	resp, err := SendCommand(cfg, newCommand())
	if err != nil {
		t.Fatalf("SendCommand: %v", err)
	}

	if !resp.Success || resp.Message != "ok" {
		t.Errorf("response = %+v", resp)
	}

	cmd := <-got
	if cmd.Timestamp == 0 || len(cmd.Nonce) != 2*nonceSize {
		t.Errorf("timestamp/nonce not set: %+v", cmd)
	}

	if cmd.Signature != wantSignature(t, &cmd) {
		t.Errorf("signature %q does not match the daemon's HMAC", cmd.Signature)
	}
}

func TestSendCommand_TCPUnsigned(t *testing.T) {
	listener := listen(t, "tcp", "127.0.0.1:0")
	got := serveOnce(t, listener, &wire.Response{Success: false, Message: "nope", Data: nil})

	resp, err := SendCommand(newConfig(listener.Addr().String()), newCommand())
	if err != nil {
		t.Fatalf("SendCommand: %v", err)
	}

	if resp.Success || resp.Message != "nope" {
		t.Errorf("response = %+v", resp)
	}

	if cmd := <-got; cmd.Signature != "" {
		t.Errorf("unsigned command carried signature %q", cmd.Signature)
	}
}

func TestSendCommand_NoReply(t *testing.T) {
	listener := listen(t, "tcp", "127.0.0.1:0")
	got := serveOnce(t, listener, nil)

	_, err := SendCommand(newConfig(listener.Addr().String()), newCommand())
	if err == nil || !strings.Contains(err.Error(), "failed to read response") {
		t.Errorf("err = %v, want failed to read response", err)
	}

	<-got
}

func TestSendCommand_ConnectErrors(t *testing.T) {
	closed := listen(t, "tcp", "127.0.0.1:0")
	addr := closed.Addr().String()

	err := closed.Close()
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		addr string
	}{
		{name: "missing unix socket", addr: filepath.Join(t.TempDir(), "absent.sock")},
		{name: "refused tcp", addr: addr},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, sendErr := SendCommand(newConfig(testCase.addr), newCommand())
			if sendErr == nil || !strings.Contains(sendErr.Error(), "failed to connect to daemon at") {
				t.Errorf("err = %v, want connect error", sendErr)
			}
		})
	}
}

func TestSendCommandContext_Canceled(t *testing.T) {
	listener := listen(t, "tcp", "127.0.0.1:0")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := SendCommandContext(ctx, newConfig(listener.Addr().String()), newCommand())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestSendCommand_UnencodableArgs(t *testing.T) {
	listener := listen(t, "tcp", "127.0.0.1:0")
	done := acceptAndClose(listener)

	cmd := newCommand()
	cmd.Args = map[string]any{"bad": make(chan int)}

	cfg := newConfig(listener.Addr().String())
	cfg.Secret = testSecret

	_, err := SendCommand(cfg, cmd)
	if err == nil || !strings.Contains(err.Error(), "signing") {
		t.Errorf("err = %v, want signing error", err)
	}

	cfg.Secret = ""

	_, err = SendCommand(cfg, cmd)
	if err == nil {
		t.Error("unencodable args should fail to send")
	}

	closeErr := listener.Close()
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	<-done
}

// acceptAndClose accepts and immediately closes connections until the
// listener is closed.
func acceptAndClose(listener net.Listener) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			closeErr := conn.Close()
			if closeErr != nil {
				return
			}
		}
	}()

	return done
}

func TestIsUnixAddress(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		{addr: "/run/nextdeployd.sock", want: true},
		{addr: "nextdeployd.sock", want: true},
		{addr: "127.0.0.1:8443", want: false},
		{addr: "host:1", want: false},
		{addr: "tcp", want: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.addr, func(t *testing.T) {
			if got := isUnixAddress(testCase.addr); got != testCase.want {
				t.Errorf("isUnixAddress(%q) = %v, want %v", testCase.addr, got, testCase.want)
			}
		})
	}
}

func TestExchangeDeadline(t *testing.T) {
	now := time.Unix(1_000, 0)

	if got := exchangeDeadline(context.Background(), now); !got.Equal(now.Add(commandDeadline)) {
		t.Errorf("no ctx deadline: got %v", got)
	}

	soon := now.Add(time.Second)

	ctx, cancel := context.WithDeadline(context.Background(), soon)
	defer cancel()

	if got := exchangeDeadline(ctx, now); !got.Equal(soon) {
		t.Errorf("earlier ctx deadline: got %v, want %v", got, soon)
	}

	late, cancelLate := context.WithDeadline(context.Background(), now.Add(2*commandDeadline))
	defer cancelLate()

	if got := exchangeDeadline(late, now); !got.Equal(now.Add(commandDeadline)) {
		t.Errorf("later ctx deadline: got %v", got)
	}
}

var errBoom = errors.New("boom")

type failingCloser struct{ closed bool }

func (f *failingCloser) Close() error {
	f.closed = true

	return errBoom
}

func TestCloseQuietly(t *testing.T) {
	closer := &failingCloser{closed: false}
	closeQuietly(closer)

	if !closer.closed {
		t.Error("closeQuietly did not call Close")
	}
}

func TestNewNonce_Unique(t *testing.T) {
	first, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}

	second, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}

	if first == second || len(first) != 2*nonceSize {
		t.Errorf("nonces %q, %q", first, second)
	}
}

func TestInsecureSkipAllowed(t *testing.T) {
	tests := []struct {
		name string
		skip bool
		env  string
		want bool
	}{
		{name: "both set", skip: true, env: "1", want: true},
		{name: "flag only", skip: true, env: "", want: false},
		{name: "env only", skip: false, env: "1", want: false},
		{name: "env not 1", skip: true, env: "true", want: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv(insecureSkipVerifyEnv, testCase.env)

			cfg := newConfig("x:1")
			cfg.SkipVerify = testCase.skip

			if got := insecureSkipAllowed(cfg); got != testCase.want {
				t.Errorf("insecureSkipAllowed() = %v, want %v", got, testCase.want)
			}
		})
	}
}

// writeSelfSignedCert writes a 127.0.0.1 cert/key pair (usable as both server
// and client cert, and as its own CA) into dir.
func writeSelfSignedCert(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "nextdeployd-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")

	err = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Headers: nil, Bytes: der}), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Headers: nil, Bytes: keyDER}), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return certPath, keyPath
}

func tlsConfigFor(t *testing.T, certPath, keyPath string) *ClientConfig {
	t.Helper()

	cfg := newConfig("127.0.0.1:1")
	cfg.CertFile = certPath
	cfg.KeyFile = keyPath
	cfg.CAFile = certPath

	return cfg
}

func TestSendCommand_TLSRoundTrip(t *testing.T) {
	certPath, keyPath := writeSelfSignedCert(t, t.TempDir())

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}

	inner := listen(t, "tcp", "127.0.0.1:0")
	listener := tls.NewListener(inner, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	got := serveOnce(t, listener, &wire.Response{Success: true, Message: "tls", Data: nil})

	cfg := tlsConfigFor(t, certPath, keyPath)
	cfg.Address = inner.Addr().String()

	resp, err := SendCommand(cfg, newCommand())
	if err != nil {
		t.Fatalf("SendCommand over TLS: %v", err)
	}

	if resp.Message != "tls" {
		t.Errorf("response = %+v", resp)
	}

	<-got
}

// Regression: a failed TLS dial used to assign to a shadowed err, so
// SendCommand went on with a nil conn and panicked instead of returning an
// error.
func TestSendCommand_TLSDialFailureReturnsError(t *testing.T) {
	certPath, keyPath := writeSelfSignedCert(t, t.TempDir())

	closed := listen(t, "tcp", "127.0.0.1:0")
	addr := closed.Addr().String()

	err := closed.Close()
	if err != nil {
		t.Fatal(err)
	}

	cfg := tlsConfigFor(t, certPath, keyPath)
	cfg.Address = addr

	_, err = SendCommand(cfg, newCommand())
	if err == nil || !strings.Contains(err.Error(), "failed to connect to daemon at") {
		t.Errorf("err = %v, want connect error", err)
	}
}

func TestLoadTLSConfig(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeSelfSignedCert(t, dir)

	t.Run("with CA", func(t *testing.T) {
		tlsConfig, err := loadTLSConfig(tlsConfigFor(t, certPath, keyPath))
		if err != nil {
			t.Fatal(err)
		}

		if tlsConfig.RootCAs == nil || len(tlsConfig.Certificates) != 1 || tlsConfig.InsecureSkipVerify {
			t.Errorf("unexpected TLS config: %+v", tlsConfig)
		}

		if tlsConfig.MinVersion != tls.VersionTLS12 {
			t.Errorf("MinVersion = %x", tlsConfig.MinVersion)
		}
	})

	t.Run("without CA", func(t *testing.T) {
		cfg := tlsConfigFor(t, certPath, keyPath)
		cfg.CAFile = ""

		tlsConfig, err := loadTLSConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}

		if tlsConfig.RootCAs != nil {
			t.Error("RootCAs set without a CA file")
		}
	})

	t.Run("missing key pair", func(t *testing.T) {
		cfg := tlsConfigFor(t, certPath, filepath.Join(dir, "absent.pem"))

		_, err := loadTLSConfig(cfg)
		if err == nil {
			t.Error("expected error for missing key")
		}

		_, err = SendCommand(cfg, newCommand())
		if err == nil || !strings.Contains(err.Error(), "failed to load TLS config") {
			t.Errorf("SendCommand err = %v, want TLS config error", err)
		}
	})

	t.Run("missing CA", func(t *testing.T) {
		cfg := tlsConfigFor(t, certPath, keyPath)
		cfg.CAFile = filepath.Join(dir, "absent-ca.pem")

		_, err := loadTLSConfig(cfg)
		if err == nil || !strings.Contains(err.Error(), "read CA file") {
			t.Errorf("err = %v, want CA read error", err)
		}
	})
}

// TestSendSignsDecoded sends an argument with invalid
// UTF-8. The daemon rebuilds the signed payload from the decoded command, so
// the client must sign that same form; on Go 1.26 signing the original value
// produced different bytes and the daemon refused the command.
func TestSendSignsDecoded(t *testing.T) {
	sock := socketPath(t)
	listener := listen(t, "unix", sock)
	got := serveOnce(t, listener, &wire.Response{Success: true, Message: "ok", Data: nil})

	cfg := newConfig(sock)
	cfg.Secret = testSecret

	cmd := newCommand()
	cmd.Args = map[string]any{"appName": "\xff\xfe bad utf8", "steps": 3}

	_, err := SendCommand(cfg, cmd)
	if err != nil {
		t.Fatalf("SendCommand: %v", err)
	}

	received := <-got
	if received.Signature != wantSignature(t, &received) {
		t.Errorf("signature %q does not match the daemon's HMAC of %+v", received.Signature, received)
	}
}
