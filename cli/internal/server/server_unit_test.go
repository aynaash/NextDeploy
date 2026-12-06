package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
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

	if len(cfg.Ciphers) != 1 || cfg.Ciphers[0] != sshCipher {
		t.Errorf("Ciphers = %v, want [%s]", cfg.Ciphers, sshCipher)
	}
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

			methods, authErr := getAuthMethods(&cfg)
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

func TestUploadProgressWriter(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	progress := &uploadProgressWriter{writer: &buf, written: atomic.Int64{}}

	_, err := progress.Write([]byte("hello"))
	if err != nil || progress.written.Load() != 5 {
		t.Errorf("written = %d, err = %v; want 5, nil", progress.written.Load(), err)
	}

	_, err = (&uploadProgressWriter{writer: failingWriter{}, written: atomic.Int64{}}).Write([]byte("x"))
	if !errors.Is(err, errTestWrite) {
		t.Errorf("error = %v, want errTestWrite", err)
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

	progress := &uploadProgressWriter{writer: io.Discard, written: atomic.Int64{}}
	progress.written.Store(50)

	stop := startProgressReporter(testServerName, progress, 100, time.Millisecond)

	time.Sleep(5 * time.Millisecond)
	stop()
}

func TestCloseOnContextCancellationLogsCloseError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	closed := make(chan struct{})

	stop := closeOnContextCancellation(ctx, func() error {
		close(closed)

		return errTestClose
	})

	cancel()
	<-closed
	stop()
}

func TestFinishUpload(t *testing.T) {
	t.Parallel()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name        string
		ctx         context.Context //nolint:containedctx // table-driven test input, not stored beyond the case.
		copyErr     error
		closeErr    error
		removeErr   error
		wantErr     []error
		wantRemoved bool
	}{
		{
			name: "success", ctx: context.Background(),
			copyErr: nil, closeErr: nil, removeErr: nil, wantErr: nil, wantRemoved: false,
		},
		{
			name: "copy error removes partial file", ctx: context.Background(),
			copyErr: errTestWrite, closeErr: nil, removeErr: errTestRemove,
			wantErr: []error{errTestWrite, errTestRemove}, wantRemoved: true,
		},
		{
			name: "copy error after cancel keeps file", ctx: canceled,
			copyErr: errTestWrite, closeErr: nil, removeErr: nil,
			wantErr: []error{context.Canceled, errTestWrite}, wantRemoved: false,
		},
		{
			name: "close error", ctx: context.Background(),
			copyErr: nil, closeErr: errTestClose, removeErr: nil,
			wantErr: []error{errTestClose}, wantRemoved: false,
		},
		{
			name: "canceled after complete copy removes file", ctx: canceled,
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
				written:    1,
				total:      2,
			}

			err := finishUpload(test.ctx, res, remove)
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
