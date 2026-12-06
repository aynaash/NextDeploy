package daemon

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

var errSocketFixtureNoGroup = errors.New("group not found")

// newSocketFixtureConfig returns a daemon config with every field zero
// except the socket path.
func newSocketFixtureConfig(socketPath string) *types.DaemonConfig {
	cfg := new(types.DaemonConfig)
	cfg.SocketPath = socketPath

	return cfg
}

// newSocketFixtureHandler is a command handler that can authenticate (and
// refuse) commands without touching the filesystem.
func newSocketFixtureHandler() *CommandHandler {
	handler := new(CommandHandler)
	handler.config = new(types.DaemonConfig)
	handler.config.SecuritySecret = "socket-fixture-secret"
	handler.rateLimiter = NewRateLimiter(100, 100)

	return handler
}

// shortSocketFixtureDir is a temp dir short enough for a Unix socket path
// (macOS caps sun_path at 104 bytes).
func shortSocketFixtureDir(t *testing.T) string {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// sun_path is 104 bytes on macOS including the NUL; leave room for "/d.sock".
	if len(dir) > 96 {
		t.Skipf("temp dir %q is too long for a Unix socket path", dir)
	}

	return dir
}

// exchangeSocketFixtureCommand sends one command and decodes the reply.
func exchangeSocketFixtureCommand(t *testing.T, conn net.Conn, cmd types.Command) types.Response {
	t.Helper()

	err := conn.SetDeadline(time.Now().Add(sidecarFixtureClientTimeout))
	if err != nil {
		t.Fatal(err)
	}

	err = json.NewEncoder(conn).Encode(cmd)
	if err != nil {
		t.Fatal(err)
	}

	var resp types.Response

	err = json.NewDecoder(conn).Decode(&resp)
	if err != nil {
		t.Fatal(err)
	}

	return resp
}

func newSocketFixtureCommand(commandType string) types.Command {
	return types.Command{
		Type:      commandType,
		Args:      map[string]any{},
		Timestamp: time.Now().Unix(),
		Nonce:     "nonce-" + commandType,
		Signature: "not-a-valid-signature",
	}
}

func TestSocketHandleConnRepliesAndCounts(t *testing.T) {
	server := NewSocketServer(newSocketFixtureConfig(""), newSocketFixtureHandler())

	tests := []struct {
		name        string
		cmd         types.Command
		wantMessage string
		wantCounted int64
	}{
		{
			name:        "disallowed command",
			cmd:         newSocketFixtureCommand("rm-rf"),
			wantMessage: "invalid command: command not allowed: rm-rf",
			wantCounted: 0,
		},
		{
			// Regression: each handled command used to add 2 to the
			// commands_handled counter.
			name:        "handled command counts once",
			cmd:         newSocketFixtureCommand("status"),
			wantMessage: "invalid command signature",
			wantCounted: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, serverSide := net.Pipe()
			defer closeSocketConn(client)

			before := CommandsHandled.Value()
			done := make(chan struct{})

			go func() {
				defer close(done)

				server.handleConnection(serverSide, TransportUnix)
			}()

			resp := exchangeSocketFixtureCommand(t, client, test.cmd)

			<-done

			if resp.Success || resp.Message != test.wantMessage {
				t.Fatalf("response = %+v, want message %q", resp, test.wantMessage)
			}

			if got := CommandsHandled.Value() - before; got != test.wantCounted {
				t.Fatalf("commands_handled grew by %d, want %d", got, test.wantCounted)
			}
		})
	}
}

func TestSocketHandleConnIgnoresGarbage(t *testing.T) {
	server := NewSocketServer(newSocketFixtureConfig(""), newSocketFixtureHandler())
	client, serverSide := net.Pipe()

	done := make(chan struct{})

	go func() {
		defer close(done)

		server.handleConnection(serverSide, TransportUnix)
	}()

	_, err := client.Write([]byte("not json\n"))
	if err != nil {
		t.Fatal(err)
	}

	<-done

	err = client.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSocketUnixLifecycle(t *testing.T) {
	dir := shortSocketFixtureDir(t)
	socketPath := filepath.Join(dir, "d.sock")

	// A stale socket file from a previous run is replaced.
	mustWriteSidecarFixture(t, socketPath, []byte("stale"))

	server := NewSocketServer(newSocketFixtureConfig(socketPath), newSocketFixtureHandler())
	server.lookupGroup = func(string) (*user.Group, error) { return nil, errSocketFixtureNoGroup }

	err := server.Start()
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(socketPath)
	if err != nil || info.Mode().Perm() != socketFilePerm || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode = %v, %v", info, err)
	}

	server.AcceptConnections()

	var dialer net.Dialer

	conn, err := dialer.DialContext(t.Context(), "unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}

	resp := exchangeSocketFixtureCommand(t, conn, newSocketFixtureCommand("rm-rf"))
	closeSocketConn(conn)

	if resp.Message != "invalid command: command not allowed: rm-rf" {
		t.Fatalf("response = %+v", resp)
	}

	err = server.Close()
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(socketPath)
	if !os.IsNotExist(err) {
		t.Fatalf("socket file left behind: %v", err)
	}
}

func TestSocketStartSkipsUnsetListeners(t *testing.T) {
	server := NewSocketServer(newSocketFixtureConfig(""), newSocketFixtureHandler())

	err := server.Start()
	if err != nil || server.unixListener != nil || server.tcpListener != nil {
		t.Fatalf("Start with nothing configured = %v", err)
	}

	server.AcceptConnections()

	err = server.Close()
	if err != nil {
		t.Fatalf("Close with nothing open = %v", err)
	}
}

func TestSocketCloseReportsFailures(t *testing.T) {
	dir := t.TempDir()
	busy := filepath.Join(dir, "busy")
	mustMkdirSidecarFixture(t, filepath.Join(busy, "child"))

	server := NewSocketServer(newSocketFixtureConfig(busy), newSocketFixtureHandler())

	err := server.Close()
	if !errors.Is(err, errClosingListers) || !strings.Contains(err.Error(), "removing unix sockekt") {
		t.Fatalf("err = %v", err)
	}
}

func TestSocketAcceptLoopExitsOnClose(t *testing.T) {
	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	server := NewSocketServer(newSocketFixtureConfig(""), newSocketFixtureHandler())
	done := make(chan struct{})

	go func() {
		defer close(done)

		server.acceptOnListener(listener, TransportTCP)
	}()

	err = listener.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Regression: a closed listener's error is also a net.Error, so the loop
	// used to sleep and retry forever instead of returning.
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("accept loop kept running after its listener closed")
	}
}

func TestSocketSetPermissionsWithGroup(t *testing.T) {
	dir := t.TempDir()
	socketPath := filepath.Join(dir, "p.sock")
	mustWriteSidecarFixture(t, socketPath, nil)

	server := NewSocketServer(newSocketFixtureConfig(socketPath), newSocketFixtureHandler())
	server.lookupGroup = func(name string) (*user.Group, error) {
		return &user.Group{Gid: strconv.Itoa(os.Getgid()), Name: name}, nil
	}

	// Chowning to root fails for a non-root test run; that is only logged.
	err := server.setSocketPermissions()
	if err != nil {
		t.Fatal(err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil || dirInfo.Mode().Perm() != socketDirPerm {
		t.Fatalf("socket dir mode = %v, %v", dirInfo, err)
	}

	missing := NewSocketServer(newSocketFixtureConfig(filepath.Join(dir, "missing.sock")), newSocketFixtureHandler())

	err = missing.setSocketPermissions()
	if err == nil || !strings.Contains(err.Error(), "failed to set socket permissions") {
		t.Fatalf("err = %v", err)
	}
}

func TestSocketGroupID(t *testing.T) {
	server := NewSocketServer(newSocketFixtureConfig(""), newSocketFixtureHandler())

	server.lookupGroup = func(name string) (*user.Group, error) { return &user.Group{Gid: "1234", Name: name}, nil }

	gid, err := server.socketGroupID()
	if err != nil || gid != 1234 {
		t.Fatalf("gid = %d, %v", gid, err)
	}

	server.lookupGroup = func(name string) (*user.Group, error) { return &user.Group{Gid: "S-1-5", Name: name}, nil }

	_, err = server.socketGroupID()
	if !errors.Is(err, errSocketGroupIDNotNumeric) {
		t.Fatalf("non-numeric gid err = %v", err)
	}

	server.lookupGroup = func(string) (*user.Group, error) { return nil, errSocketFixtureNoGroup }

	_, err = server.socketGroupID()
	if !errors.Is(err, errSocketFixtureNoGroup) {
		t.Fatalf("missing group err = %v", err)
	}

	// With no lookup configured the real group database is used; the host may
	// or may not have the group, but a found group must have a sane id.
	server.lookupGroup = nil

	gid, err = server.socketGroupID()
	if err == nil && gid < 0 {
		t.Fatalf("host nextdeploy group has gid %d", gid)
	}
}

func TestSocketTCPRequiresMutualTLS(t *testing.T) {
	cfg := newSocketFixtureConfig("")
	cfg.TCPListenAddr = "127.0.0.1:0"
	cfg.TLSCertFile = "cert.pem"
	cfg.TLSKeyFile = "key.pem"

	server := NewSocketServer(cfg, newSocketFixtureHandler())

	err := server.startTCPListener()
	if !errors.Is(err, errSocketTCPRequiresMutualTLS) {
		t.Fatalf("err = %v", err)
	}

	want := "refusing to start TCP listener on 127.0.0.1:0 without mutual TLS: " +
		"tls_cert_file, tls_key_file and tls_ca_file must all be configured"
	if err.Error() != want {
		t.Fatalf("error text changed:\n got %q\nwant %q", err.Error(), want)
	}
}

// writeSocketFixtureTLS writes a self-signed CA certificate and key and
// returns their paths.
func writeSocketFixtureTLS(t *testing.T) (certPath, keyPath string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "nextdeploy-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")

	mustWriteSidecarFixture(t, certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	mustWriteSidecarFixture(t, keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))

	return certPath, keyPath
}

func TestSocketTCPListenerWithMutualTLS(t *testing.T) {
	certPath, keyPath := writeSocketFixtureTLS(t)

	cfg := newSocketFixtureConfig("")
	cfg.TCPListenAddr = "127.0.0.1:0"
	cfg.TLSCertFile = certPath
	cfg.TLSKeyFile = keyPath
	cfg.TLSCAFile = certPath

	server := NewSocketServer(cfg, newSocketFixtureHandler())

	tlsConfig, err := server.loadTLSConfig()
	if err != nil {
		t.Fatal(err)
	}

	if tlsConfig.ClientAuth != tls.RequireAndVerifyClientCert || tlsConfig.MinVersion != tls.VersionTLS12 ||
		tlsConfig.ClientCAs == nil {
		t.Fatalf("TLS config does not enforce mTLS: %+v", tlsConfig)
	}

	err = server.Start()
	if err != nil {
		t.Fatal(err)
	}

	if server.tcpListener == nil {
		t.Fatal("TCP listener was not opened")
	}

	err = server.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSocketLoadTLSConfigErrors(t *testing.T) {
	certPath, keyPath := writeSocketFixtureTLS(t)

	cfg := newSocketFixtureConfig("")
	cfg.TLSCertFile = filepath.Join(t.TempDir(), "missing.pem")
	cfg.TLSKeyFile = keyPath

	server := NewSocketServer(cfg, newSocketFixtureHandler())

	_, err := server.loadTLSConfig()
	if err == nil || !strings.Contains(err.Error(), "load TLS key pair") {
		t.Fatalf("missing cert err = %v", err)
	}

	cfg.TLSCertFile = certPath
	cfg.TLSCAFile = filepath.Join(t.TempDir(), "missing-ca.pem")

	_, err = server.loadTLSConfig()
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "read client CA") {
		t.Fatalf("missing CA err = %v", err)
	}

	cfg.TCPListenAddr = "127.0.0.1:0"

	err = server.startTCPListener()
	if err == nil || !strings.Contains(err.Error(), "failed to load TLS config") {
		t.Fatalf("startTCPListener err = %v", err)
	}
}
