package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

var (
	errTestWrite  = errors.New("write failed")
	errTestRead   = errors.New("read failed")
	errTestClose  = errors.New("close failed")
	errTestScan   = errors.New("scan failed")
	errTestOption = errors.New("option failed")
	errTestRemove = errors.New("remove failed")
	errTestSignal = errors.New("signal failed")
)

func TestNewAppliesOptions(t *testing.T) {
	applied := false

	srv, err := New(func(s *ServerStruct) error {
		applied = s.sshClients != nil

		return nil
	}, WithDaemon())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if !applied || srv == nil {
		t.Fatal("option was not applied to an initialized ServerStruct")
	}

	_, err = New(func(*ServerStruct) error { return errTestOption })
	if !errors.Is(err, errTestOption) {
		t.Errorf("New error = %v, want errTestOption", err)
	}
}

func TestWithConfigMissingFile(t *testing.T) {
	t.Chdir(t.TempDir())

	_, err := New(WithConfig())
	if err == nil {
		t.Fatal("New(WithConfig()) succeeded without a nextdeploy.yml")
	}
}

func TestBasicCaddySetupIsNoop(t *testing.T) {
	t.Parallel()

	err := newTestServer(nil).BasicCaddySetup(context.Background(), testServerName, io.Discard)
	if err != nil {
		t.Errorf("BasicCaddySetup = %v, want nil", err)
	}
}

func TestConnectAllCollectsErrors(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	servers := testConfig(
		testServerConfig("a", fakeLoopback, 0, ""),
		testServerConfig("b", fakeLoopback, 0, ""),
	).Servers

	clients, errs := connectAll(servers)
	if len(clients) != 0 {
		t.Errorf("clients = %v, want none", clients)
	}

	if len(errs) != len(servers) {
		t.Fatalf("errs = %v, want one per server", errs)
	}

	for _, err := range errs {
		if !errors.Is(err, errNoKeyPath) {
			t.Errorf("error %v, want errNoKeyPath", err)
		}
	}
}

func TestIsValidHostname(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		want bool
	}{
		{name: "simple", host: "example.com", want: true},
		{name: "single label", host: "localhost", want: true},
		{name: "empty", host: "", want: false},
		{name: "leading dash is an ssh-keyscan option", host: "-oProxyCommand=x", want: false},
		{name: "too long", host: strings.Repeat("a.", 127) + "com", want: false},
		{name: "label too long", host: strings.Repeat("a", maxHostnameLabelLen+1) + ".com", want: false},
		{name: "max label", host: strings.Repeat("a", maxHostnameLabelLen) + ".com", want: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := isValidHostname(test.host); got != test.want {
				t.Errorf("isValidHostname(%q) = %v, want %v", test.host, got, test.want)
			}
		})
	}
}

func TestPinScannedHostKeys(t *testing.T) {
	t.Parallel()

	const scanned = "example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample"

	okScan := func(context.Context, string) (string, error) { return "  " + scanned + "\n", nil }

	t.Run("appends the scanned keys, creating the directory", func(t *testing.T) {
		t.Parallel()

		knownHosts := filepath.Join(t.TempDir(), ".ssh", "known_hosts")

		err := pinScannedHostKeys(context.Background(), "example.com", knownHosts, okScan)
		if err != nil {
			t.Fatalf("pinScannedHostKeys: %v", err)
		}

		got := readTestFile(t, knownHosts)

		if string(got) != scanned+"\n" {
			t.Errorf("known_hosts = %q, want %q", got, scanned+"\n")
		}
	})

	t.Run("rejects an invalid host before scanning", func(t *testing.T) {
		t.Parallel()

		called := false
		scan := func(context.Context, string) (string, error) {
			called = true

			return "", nil
		}

		err := pinScannedHostKeys(context.Background(), "-oProxyCommand=evil", t.TempDir()+"/kh", scan)
		if !errors.Is(err, errInvalidHost) {
			t.Errorf("error = %v, want errInvalidHost", err)
		}

		if called {
			t.Error("keyscan ran for an invalid host")
		}
	})

	t.Run("propagates keyscan failure", func(t *testing.T) {
		t.Parallel()

		scan := func(context.Context, string) (string, error) { return "", errTestScan }

		err := pinScannedHostKeys(context.Background(), "203.0.113.10", t.TempDir()+"/kh", scan)
		if !errors.Is(err, errTestScan) {
			t.Errorf("error = %v, want errTestScan", err)
		}
	})

	t.Run("empty scan output", func(t *testing.T) {
		t.Parallel()

		scan := func(context.Context, string) (string, error) { return " \n", nil }

		err := pinScannedHostKeys(context.Background(), "203.0.113.10", t.TempDir()+"/kh", scan)
		if !errors.Is(err, errNoHostKey) {
			t.Errorf("error = %v, want errNoHostKey", err)
		}
	})

	t.Run("directory cannot be created", func(t *testing.T) {
		t.Parallel()

		parentFile := filepath.Join(t.TempDir(), "file")
		writeFile(t, parentFile, "x")

		err := pinScannedHostKeys(context.Background(), "example.com", filepath.Join(parentFile, "sub", "kh"), okScan)
		if err == nil {
			t.Error("pinScannedHostKeys succeeded with a file as the parent directory")
		}
	})
}

func TestAddHostToKnownHostsRejectsInvalidHost(t *testing.T) {
	t.Parallel()

	err := AddHostToKnownHosts(context.Background(), "", t.TempDir()+"/kh")
	if !errors.Is(err, errInvalidHost) {
		t.Errorf("error = %v, want errInvalidHost", err)
	}
}

func TestRunKeyscanHonorsCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := runKeyscan(ctx, "example.com")
	if err == nil {
		t.Fatal("runKeyscan succeeded with a canceled context")
	}
}

func TestResolveKnownHostsPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	got, err := resolveKnownHostsPath("")
	if err != nil {
		t.Fatalf("resolveKnownHostsPath: %v", err)
	}

	if want := filepath.Join(home, ".ssh", "known_hosts"); got != want {
		t.Errorf("default path = %q, want %q", got, want)
	}

	got, err = resolveKnownHostsPath("/custom/known_hosts")
	if err != nil || got != "/custom/known_hosts" {
		t.Errorf("explicit path = %q, %v; want it unchanged", got, err)
	}
}

func TestAppendLineErrors(t *testing.T) {
	t.Parallel()

	err := appendLine(t.TempDir(), "line")
	if err == nil {
		t.Error("appendLine succeeded writing to a directory")
	}
}

func TestEnsureKnownHostsFileErrors(t *testing.T) {
	t.Parallel()

	parentFile := filepath.Join(t.TempDir(), "file")
	writeFile(t, parentFile, "x")

	err := ensureKnownHostsFile(filepath.Join(parentFile, "known_hosts"))
	if err == nil {
		t.Error("ensureKnownHostsFile succeeded under a regular file")
	}

	err = ensureKnownHostsFile(t.TempDir())
	if err == nil {
		t.Error("ensureKnownHostsFile succeeded opening a directory")
	}

	_, err = hostKeyCallbackFor(filepath.Join(parentFile, "known_hosts"), refuseUnpinnedHost)
	if err == nil {
		t.Error("hostKeyCallbackFor succeeded with an unusable known_hosts path")
	}
}

func TestProbeStatus(t *testing.T) {
	t.Parallel()

	if got := probeStatus("up 1 day", nil); got != "connected (uptime: up 1 day)" {
		t.Errorf("probeStatus ok = %q", got)
	}

	if got := probeStatus("", errTestRead); got != "connected but command failed: "+errTestRead.Error() {
		t.Errorf("probeStatus failed = %q", got)
	}
}

func TestSSHAddr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		host string
		port int
		want string
	}{
		{name: "default port", host: "203.0.113.10", port: 0, want: "203.0.113.10:22"},
		{name: "custom port", host: "example.com", port: 2222, want: "example.com:2222"},
		{name: "ipv6 is bracketed", host: "2001:db8::1", port: 0, want: "[2001:db8::1]:22"},
		{name: "bracketed ipv6 is not double bracketed", host: "[2001:db8::1]", port: 0, want: "[2001:db8::1]:22"},
		{name: "bracketed ipv6 custom port", host: "[2001:db8::1]", port: 2222, want: "[2001:db8::1]:2222"},
		{name: "ipv4 custom port", host: "203.0.113.10", port: 2200, want: "203.0.113.10:2200"},
		{name: "hostname default port", host: "example.com", port: 0, want: "example.com:22"},
		{name: "unbalanced bracket left alone", host: "[2001:db8::1", port: 0, want: "[[2001:db8::1]:22"},
		{name: "lone bracket left alone", host: "[", port: 0, want: "[:22"},
		{name: "empty brackets stripped", host: "[]", port: 0, want: ":22"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := testServerConfig(testServerName, test.host, test.port, "")
			if got := sshAddr(&cfg); got != test.want {
				t.Errorf("sshAddr = %q, want %q", got, test.want)
			}
		})
	}
}

func TestNewClientConfigIsHardened(t *testing.T) {
	t.Parallel()

	cfg := newClientConfig(fakeUser, nil, nil)
	if cfg.User != fakeUser || cfg.Timeout != sshDialTimeout {
		t.Errorf("user/timeout = %q/%v", cfg.User, cfg.Timeout)
	}

	if len(cfg.KeyExchanges) != 1 || cfg.KeyExchanges[0] != sshKeyExchange {
		t.Errorf("KeyExchanges = %v, want [%s]", cfg.KeyExchanges, sshKeyExchange)
	}

	wantCiphers := []string{ssh.CipherAES128GCM, ssh.CipherAES256GCM, ssh.CipherChaCha20Poly1305}
	if !slices.Equal(cfg.Ciphers, wantCiphers) {
		t.Errorf("Ciphers = %v, want %v", cfg.Ciphers, wantCiphers)
	}
}

// The client must reach a server that offers only one of its AEAD ciphers,
// and must refuse a server that offers none of them.
func TestClientCipherNegotiation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		serverCiphers []string
		wantOK        bool
	}{
		{name: "aes128-gcm only", serverCiphers: []string{ssh.CipherAES128GCM}, wantOK: true},
		{name: "aes256-gcm only", serverCiphers: []string{ssh.CipherAES256GCM}, wantOK: true},
		{name: "chacha20-poly1305 only", serverCiphers: []string{ssh.CipherChaCha20Poly1305}, wantOK: true},
		{name: "aes256-ctr only", serverCiphers: []string{ssh.CipherAES256CTR}, wantOK: false},
		{name: "aes128-cbc only", serverCiphers: []string{ssh.InsecureCipherAES128CBC}, wantOK: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := handshakeOverPipe(t, test.serverCiphers)
			if (err == nil) != test.wantOK {
				t.Errorf("handshake error = %v, want success %v", err, test.wantOK)
			}
		})
	}
}

// loopbackConnPair returns both ends of one loopback TCP connection. It is
// used instead of net.Pipe, whose unbuffered writes deadlock an SSH
// handshake: both peers send their version line before reading.
func loopbackConnPair(t *testing.T) (clientConn, serverConn net.Conn) {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", net.JoinHostPort(fakeLoopback, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer closeQuietly("listener", listener)

	var dialer net.Dialer

	clientConn, err = dialer.DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	serverConn, err = listener.Accept()
	if err != nil {
		closeQuietly("client conn", clientConn)
		t.Fatalf("accept: %v", err)
	}

	return clientConn, serverConn
}

// handshakeOverPipe runs an SSH handshake between newClientConfig and a
// server limited to serverCiphers, over a loopback connection.
func handshakeOverPipe(t *testing.T, serverCiphers []string) error {
	t.Helper()

	hostKey := newTestKeyPair(t).signer

	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.Ciphers = serverCiphers
	serverConfig.KeyExchanges = []string{sshKeyExchange}
	serverConfig.AddHostKey(hostKey)

	clientConn, serverConn := loopbackConnPair(t)

	var serverWG sync.WaitGroup

	serverWG.Go(func() {
		conn, chans, reqs, err := ssh.NewServerConn(serverConn, serverConfig)
		if err != nil {
			closeQuietly("server pipe", serverConn)

			return
		}

		go ssh.DiscardRequests(reqs)

		for newChannel := range chans {
			rejectErr := newChannel.Reject(ssh.Prohibited, "test server opens no channels")
			if rejectErr != nil {
				break
			}
		}

		closeQuietly("server conn", conn)
	})

	cfg := newClientConfig(fakeUser, nil, ssh.FixedHostKey(hostKey.PublicKey()))

	conn, chans, reqs, err := ssh.NewClientConn(clientConn, "pipe", cfg)
	if err != nil {
		closeQuietly("client pipe", clientConn)
	} else {
		closeQuietly("client", ssh.NewClient(conn, chans, reqs))
	}

	serverWG.Wait()

	if err != nil {
		return fmt.Errorf("client handshake: %w", err)
	}

	return nil
}

func TestGetAuthMethods(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	plainKey := writeTestPrivateKey(t, priv, "")
	encryptedKey := writeTestPrivateKey(t, priv, "s3cret")

	garbageKey := filepath.Join(t.TempDir(), "garbage")
	writeFile(t, garbageKey, "not a key")

	t.Setenv("HOME", filepath.Dir(plainKey))
	t.Setenv(sshAuthSockEnv, "") // No agent: a missing key is an error, not an agent fallback.
	t.Setenv("TEST_KEY_DIR", filepath.Dir(plainKey))

	tests := []struct {
		name       string
		keyPath    string
		passphrase string
		password   string
		wantN      int
		wantErr    bool
	}{
		{name: "plain key", keyPath: plainKey, passphrase: "", password: "", wantN: 1, wantErr: false},
		{name: "plain key plus password", keyPath: plainKey, passphrase: "", password: "pw", wantN: 2, wantErr: false},
		{
			name: "tilde expands to home", keyPath: "~/" + filepath.Base(plainKey),
			passphrase: "", password: "", wantN: 1, wantErr: false,
		},
		{
			name: "env var expands", keyPath: "$TEST_KEY_DIR/" + filepath.Base(plainKey),
			passphrase: "", password: "", wantN: 1, wantErr: false,
		},
		{
			name: "encrypted key with passphrase", keyPath: encryptedKey,
			passphrase: "s3cret", password: "", wantN: 1, wantErr: false,
		},
		{
			name: "encrypted key wrong passphrase", keyPath: encryptedKey,
			passphrase: "nope", password: "", wantN: 0, wantErr: true,
		},
		{name: "garbage key", keyPath: garbageKey, passphrase: "", password: "", wantN: 0, wantErr: true},
		{
			name: "missing file", keyPath: filepath.Join(t.TempDir(), "missing"),
			passphrase: "", password: "", wantN: 0, wantErr: true,
		},
		{name: "empty path", keyPath: "", passphrase: "", password: "", wantN: 0, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := testServerConfig(testServerName, fakeLoopback, 0, test.keyPath)
			cfg.KeyPassphrase = test.passphrase
			cfg.Password = test.password

			methods, authErr := getAuthMethods(t.Context(), &cfg)
			if (authErr != nil) != test.wantErr {
				t.Fatalf("getAuthMethods error = %v, wantErr %v", authErr, test.wantErr)
			}

			if len(methods) != test.wantN {
				t.Errorf("got %d auth methods, want %d", len(methods), test.wantN)
			}
		})
	}
}

func TestIsUnknownHost(t *testing.T) {
	t.Parallel()

	if isUnknownHost(errTestRead) {
		t.Error("a plain error was treated as an unknown host")
	}
}

func TestRefuseUnpinnedHost(t *testing.T) {
	t.Parallel()

	err := refuseUnpinnedHost("example.com", newTestKeyPair(t).signer.PublicKey())
	if !errors.Is(err, errUnpinnedHostKey) {
		t.Errorf("error = %v, want errUnpinnedHostKey", err)
	}
}

func TestTrustOnFirstUsePinsKey(t *testing.T) {
	t.Parallel()

	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	key := newTestKeyPair(t).signer.PublicKey()

	err := trustOnFirstUse(knownHosts)("example.com:22", key)
	if err != nil {
		t.Fatalf("trustOnFirstUse: %v", err)
	}

	got := readTestFile(t, knownHosts)

	if !strings.HasPrefix(string(got), "example.com ") {
		t.Errorf("known_hosts = %q, want a line for example.com", got)
	}
}

func TestCommandError(t *testing.T) {
	t.Parallel()

	base := errTestRead

	withStderr := commandError(base, "  boom \n")
	if !errors.Is(withStderr, base) || !strings.HasSuffix(withStderr.Error(), ": boom") {
		t.Errorf("commandError with stderr = %v", withStderr)
	}

	bare := commandError(base, " ")
	if bare.Error() != "command failed: "+base.Error() {
		t.Errorf("commandError without stderr = %v", bare)
	}
}

type fakeCloser struct {
	err    error
	closed bool
}

func (f *fakeCloser) Close() error {
	f.closed = true

	return f.err
}

func TestCloseQuietly(t *testing.T) {
	t.Parallel()

	for _, closeErr := range []error{nil, io.EOF, errTestClose} {
		closer := &fakeCloser{err: closeErr, closed: false}
		closeQuietly("test", closer)

		if !closer.closed {
			t.Errorf("Close not called for err=%v", closeErr)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errTestWrite }

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errTestRead }

func TestLockedWriter(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	writer := &lockedWriter{mu: sync.Mutex{}, writer: &buf}

	var writersWG sync.WaitGroup
	for range 10 {
		writersWG.Go(func() {
			_, err := writer.Write([]byte("x"))
			if err != nil {
				t.Errorf("Write: %v", err)
			}
		})
	}

	writersWG.Wait()

	if buf.Len() != 10 {
		t.Errorf("wrote %d bytes, want 10", buf.Len())
	}

	_, err := (&lockedWriter{mu: sync.Mutex{}, writer: failingWriter{}}).Write([]byte("x"))
	if !errors.Is(err, errTestWrite) {
		t.Errorf("error = %v, want errTestWrite", err)
	}
}

func TestUploadProgressReader(t *testing.T) {
	t.Parallel()

	progress := &uploadProgressReader{
		source: contextReader{ctxErr: context.Background().Err, reader: strings.NewReader("hello")},
		read:   atomic.Int64{},
	}

	got, err := io.ReadAll(progress)
	if err != nil || string(got) != "hello" || progress.read.Load() != 5 {
		t.Errorf("read %q (counted %d), err = %v; want \"hello\" (5), nil", got, progress.read.Load(), err)
	}

	_, err = progress.Read(make([]byte, 1))
	if err != io.EOF { //nolint:errorlint // sftp's ReadFrom and io.Copy rely on a bare io.EOF.
		t.Errorf("error at end = %v, want bare io.EOF", err)
	}

	failing := &uploadProgressReader{
		source: contextReader{ctxErr: context.Background().Err, reader: failingReader{}},
		read:   atomic.Int64{},
	}

	_, err = failing.Read(make([]byte, 1))
	if !errors.Is(err, errTestRead) {
		t.Errorf("error = %v, want errTestRead", err)
	}
}

func TestFormatUploadProgress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		want    string
		sent    int64
		total   int64
		elapsed time.Duration
	}{
		{
			name: "halfway", sent: 5_000_000, total: 10_000_000, elapsed: 2 * time.Second,
			want: "5000000/10000000 bytes (50%), 2.5 MB/s, ETA 2s",
		},
		{
			name: "nothing sent yet", sent: 0, total: 10, elapsed: time.Second,
			want: "0/10 bytes (0%), 0.0 MB/s, ETA unknown",
		},
		{
			name: "no time elapsed", sent: 1, total: 10, elapsed: 0,
			want: "1/10 bytes (10%), 0.0 MB/s, ETA unknown",
		},
		{
			name: "done", sent: 10, total: 10, elapsed: time.Second,
			want: "10/10 bytes (100%), 0.0 MB/s, ETA 0s",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := formatUploadProgress(test.sent, test.total, test.elapsed); got != test.want {
				t.Errorf("formatUploadProgress = %q, want %q", got, test.want)
			}
		})
	}
}

// writerToSource records whether io.Copy used its WriteTo fast path, the
// way sftp.File's concurrent download does.
type writerToSource struct {
	data       string
	usedWriter bool
	cancel     context.CancelFunc
}

func (*writerToSource) Read([]byte) (int, error) { return 0, errTestRead }

func (w *writerToSource) WriteTo(dst io.Writer) (int64, error) {
	w.usedWriter = true

	if w.cancel != nil {
		w.cancel()
	}

	written, err := io.WriteString(dst, w.data)

	return int64(written), err
}

func TestCopyDownload(t *testing.T) {
	t.Parallel()

	t.Run("uses the source's WriteTo fast path", func(t *testing.T) {
		t.Parallel()

		var dst bytes.Buffer

		src := &writerToSource{data: "artifact", usedWriter: false, cancel: nil}

		err := copyDownload(t.Context(), &dst, src)
		if err != nil {
			t.Fatalf("copyDownload: %v", err)
		}

		if !src.usedWriter || dst.String() != "artifact" {
			t.Errorf("usedWriter = %v, dst = %q; want WriteTo used and the data copied", src.usedWriter, dst.String())
		}
	})

	t.Run("a copy that ends after cancellation fails", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())

		var dst bytes.Buffer

		src := &writerToSource{data: "partial", usedWriter: false, cancel: cancel}

		err := copyDownload(ctx, &dst, src)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})

	t.Run("a read error is reported", func(t *testing.T) {
		t.Parallel()

		var dst bytes.Buffer

		err := copyDownload(t.Context(), &dst, failingReader{})
		if !errors.Is(err, errTestRead) {
			t.Errorf("error = %v, want errTestRead", err)
		}
	})
}

func TestContextReaderPassesThroughErrors(t *testing.T) {
	t.Parallel()

	reader := contextReader{ctxErr: context.Background().Err, reader: failingReader{}}

	_, err := reader.Read(make([]byte, 1))
	if !errors.Is(err, errTestRead) {
		t.Errorf("error = %v, want errTestRead", err)
	}

	eofReader := contextReader{ctxErr: context.Background().Err, reader: strings.NewReader("")}

	_, err = eofReader.Read(make([]byte, 1))
	if err != io.EOF { //nolint:errorlint // io.Copy compares io.EOF with ==, so it must be returned unwrapped.
		t.Errorf("error = %v, want bare io.EOF", err)
	}
}

func TestTeeTo(t *testing.T) {
	t.Parallel()

	var primary, stream bytes.Buffer

	if teeTo(&primary, nil) != &primary {
		t.Error("teeTo with nil stream should return primary")
	}

	_, err := io.WriteString(teeTo(&primary, &stream), "abc")
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	if primary.String() != "abc" || stream.String() != "abc" {
		t.Errorf("primary=%q stream=%q, want both abc", primary.String(), stream.String())
	}
}

func TestDrainAndFeedStdin(t *testing.T) {
	t.Parallel()

	drain("test", failingWriter{}, strings.NewReader("data"))

	var buf bytes.Buffer

	drain("test", &buf, strings.NewReader("data"))

	if buf.String() != "data" {
		t.Errorf("drain copied %q", buf.String())
	}

	dst := &nopWriteCloser{Buffer: bytes.Buffer{}, closed: false}
	feedStdin(dst, failingReader{})

	if !dst.closed {
		t.Error("feedStdin did not close stdin after a copy error")
	}
}

type nopWriteCloser struct {
	bytes.Buffer

	closed bool
}

func (n *nopWriteCloser) Close() error {
	n.closed = true

	return nil
}

type fakeSignaler struct {
	signaled chan ssh.Signal
	err      error
}

func (f *fakeSignaler) Signal(sig ssh.Signal) error {
	f.signaled <- sig

	return f.err
}

func TestSignalOnCancel(t *testing.T) {
	t.Parallel()

	t.Run("signals SIGKILL when canceled", func(t *testing.T) {
		t.Parallel()

		target := &fakeSignaler{signaled: make(chan ssh.Signal, 1), err: errTestSignal}
		ctx, cancel := context.WithCancel(context.Background())

		stop := signalOnCancel(ctx, target)

		cancel()

		select {
		case sig := <-target.signaled:
			if sig != ssh.SIGKILL {
				t.Errorf("signal = %v, want SIGKILL", sig)
			}
		case <-time.After(time.Second):
			t.Fatal("no signal after cancellation")
		}

		stop()
	})

	t.Run("does not signal when stopped first", func(t *testing.T) {
		t.Parallel()

		target := &fakeSignaler{signaled: make(chan ssh.Signal, 1), err: nil}
		stop := signalOnCancel(context.Background(), target)
		stop()

		if len(target.signaled) != 0 {
			t.Error("signal sent although the command finished first")
		}
	})
}

func TestStartProgressReporter(t *testing.T) {
	t.Parallel()

	var sent atomic.Int64

	sent.Store(50)

	stop := startProgressReporter(testServerName, &sent, 100, time.Millisecond)

	time.Sleep(5 * time.Millisecond)
	stop()
}

func TestCloseOnContextCancellationGrace(t *testing.T) {
	t.Parallel()

	const grace = 50 * time.Millisecond

	t.Run("stop within the grace keeps the connection", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var closed atomic.Bool

		stop := closeOnContextCancellation(ctx, time.Hour, func() error {
			closed.Store(true)

			return nil
		})
		stop()

		if closed.Load() {
			t.Error("connection closed although the upload wound down within the grace")
		}
	})

	t.Run("closes once the grace runs out", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		closed := make(chan time.Time, 1)

		stop := closeOnContextCancellation(ctx, grace, func() error {
			closed <- time.Now()

			return nil
		})
		defer stop()

		canceledAt := time.Now()

		cancel()

		select {
		case at := <-closed:
			if waited := at.Sub(canceledAt); waited < grace {
				t.Errorf("closed after %v, want at least the %v grace", waited, grace)
			}
		case <-time.After(time.Second):
			t.Fatal("connection was not closed after the grace")
		}
	})
}

func TestCloseOnContextCancellationLogsCloseError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	closed := make(chan struct{})

	stop := closeOnContextCancellation(ctx, 0, func() error {
		close(closed)

		return errTestClose
	})

	cancel()
	<-closed
	stop()
}

func TestFinishUpload(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		canceled    bool
		copyErr     error
		closeErr    error
		removeErr   error
		wantErr     []error
		wantRemoved bool
	}{
		{
			name: "success", canceled: false,
			copyErr: nil, closeErr: nil, removeErr: nil, wantErr: nil, wantRemoved: false,
		},
		{
			name: "copy error removes partial file", canceled: false,
			copyErr: errTestWrite, closeErr: nil, removeErr: errTestRemove,
			wantErr: []error{errTestWrite, errTestRemove}, wantRemoved: true,
		},
		{
			name: "copy error after cancel removes partial file", canceled: true,
			copyErr: errTestWrite, closeErr: errTestClose, removeErr: errTestRemove,
			wantErr: []error{context.Canceled, errTestWrite, errTestClose, errTestRemove}, wantRemoved: true,
		},
		{
			name: "close error removes file", canceled: false,
			copyErr: nil, closeErr: errTestClose, removeErr: errTestRemove,
			wantErr: []error{errTestClose, errTestRemove}, wantRemoved: true,
		},
		{
			name: "copy and close errors are both kept", canceled: false,
			copyErr: errTestWrite, closeErr: errTestClose, removeErr: nil,
			wantErr: []error{errTestWrite, errTestClose}, wantRemoved: true,
		},
		{
			name: "canceled after complete copy removes file", canceled: true,
			copyErr: nil, closeErr: nil, removeErr: nil,
			wantErr: []error{context.Canceled}, wantRemoved: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			removed := false
			remove := func(string) error {
				removed = true

				return test.removeErr
			}

			res := &uploadResult{
				copyErr:    test.copyErr,
				closeErr:   test.closeErr,
				localPath:  "local",
				serverName: testServerName,
				remotePath: "/remote",
				sent:       1,
				total:      2,
			}

			ctx := t.Context()
			if test.canceled {
				canceledCtx, cancel := context.WithCancel(ctx)
				cancel()

				ctx = canceledCtx
			}

			err := finishUpload(ctx, res, remove)
			if len(test.wantErr) == 0 && err != nil {
				t.Fatalf("finishUpload = %v, want nil", err)
			}

			for _, want := range test.wantErr {
				if !errors.Is(err, want) {
					t.Errorf("finishUpload = %v, want it to wrap %v", err, want)
				}
			}

			if removed != test.wantRemoved {
				t.Errorf("removed = %v, want %v", removed, test.wantRemoved)
			}
		})
	}
}

// A failed upload's error says where its partial file is when removing it
// failed too (the dead-network case), and a canceled upload counts the bytes
// it sent, not ones the server acknowledged.
func TestFinishUploadMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		canceled     bool
		removeErr    error
		wantLeft     bool
		wantContains string
	}{
		{
			name: "removal fails: partial file named", canceled: true, removeErr: errTestRemove, wantLeft: true,
			wantContains: "the partial file remains at " + testServerName + ":/remote because removing it failed",
		},
		{
			name: "removal succeeds: nothing left", canceled: false, removeErr: nil, wantLeft: false,
			wantContains: "failed to upload local to " + testServerName + ":/remote",
		},
		{
			name: "cancel counts bytes sent", canceled: true, removeErr: nil, wantLeft: false,
			wantContains: "upload canceled after 1/2 bytes sent",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			res := &uploadResult{
				copyErr:    errTestWrite,
				closeErr:   nil,
				localPath:  "local",
				serverName: testServerName,
				remotePath: "/remote",
				sent:       1,
				total:      2,
			}

			ctx := t.Context()
			if test.canceled {
				canceledCtx, cancel := context.WithCancel(ctx)
				cancel()

				ctx = canceledCtx
			}

			err := finishUpload(ctx, res, func(string) error { return test.removeErr })
			if err == nil {
				t.Fatal("finishUpload = nil, want an error")
			}

			if got := errors.Is(err, ErrPartialUploadLeft); got != test.wantLeft {
				t.Errorf("errors.Is(err, ErrPartialUploadLeft) = %v, want %v (err: %v)", got, test.wantLeft, err)
			}

			if !strings.Contains(err.Error(), test.wantContains) {
				t.Errorf("finishUpload = %q, want it to contain %q", err, test.wantContains)
			}
		})
	}
}

func TestCloseConnectionsNilClients(t *testing.T) {
	t.Parallel()

	client := &SSHClient{Client: nil, Config: nil, SFTPClient: nil, LastUsed: time.Time{}, mu: sync.Mutex{}}
	if errs := client.closeConnections(testServerName); len(errs) != 0 {
		t.Errorf("closeConnections on empty client = %v, want none", errs)
	}
}

func writeFile(t *testing.T, filePath, content string) {
	t.Helper()

	err := os.WriteFile(filePath, []byte(content), knownHostsPerm)
	if err != nil {
		t.Fatalf("write %s: %v", filePath, err)
	}
}
