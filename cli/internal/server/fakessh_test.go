package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared/config"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Commands the fake SSH server understands. Anything else exits 127.
const (
	fakeCmdPing   = "echo ping"
	fakeCmdUptime = "uptime"
	fakeCmdCat    = "cat"
	fakeCmdFail   = "fail"
	fakeCmdHang   = "hang"

	fakeUptime    = "up 3 days"
	fakeFailMsg   = "boom: disk full"
	fakeUser      = "deploy"
	fakeLoopback  = "127.0.0.1"
	exitKilled    = 137
	exitNotFound  = 127
	exitFailure   = 1
	privateKeyPEM = "OPENSSH PRIVATE KEY"
)

var errFakeUnauthorized = errors.New("fake ssh server: key not authorized")

// exitStatusMsg is the payload of an SSH "exit-status" channel request.
type exitStatusMsg struct {
	Status uint32
}

// execMsg is the payload of an SSH "exec" request.
type execMsg struct {
	Command string
}

// subsystemMsg is the payload of an SSH "subsystem" request.
type subsystemMsg struct {
	Name string
}

// fakeSSHServer is an in-process SSH server on loopback that runs a few canned
// commands and serves SFTP from the real filesystem. It lets the client code
// in this package run end to end with no network access.
type fakeSSHServer struct {
	t        testing.TB
	listener net.Listener
	config   *ssh.ServerConfig
	conns    []net.Conn
	wg       sync.WaitGroup
	mu       sync.Mutex
	port     int
	keyPath  string
	hostKey  ssh.PublicKey
	// uptimeFails makes the uptime command exit non-zero with fakeFailMsg.
	uptimeFails atomic.Bool
	// pingFails makes the ping command exit non-zero.
	pingFails atomic.Bool
	// rejectExec refuses every exec request, as a server with exec disabled.
	rejectExec atomic.Bool
	// sftpLatency, in nanoseconds, delays every SFTP response by that long,
	// like a network round trip, without serializing them: responses stay
	// in flight together, so a client that pipelines requests is not slowed
	// down by more than one round trip per window.
	sftpLatency atomic.Int64
}

// startFakeSSHServer starts a fake server, writes the client's private key to
// a temp file and points $HOME at a temp dir so known_hosts stays hermetic.
func startFakeSSHServer(tb testing.TB) *fakeSSHServer {
	tb.Helper()

	tb.Setenv("HOME", tb.TempDir())
	tb.Setenv(strictHostKeyEnv, "")

	hostSigner := newTestKeyPair(tb).signer

	clientPub, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		tb.Fatalf("generate client key: %v", err)
	}

	authorized, err := ssh.NewPublicKey(clientPub)
	if err != nil {
		tb.Fatalf("client public key: %v", err)
	}

	serverConfig := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return &ssh.Permissions{CriticalOptions: nil, Extensions: nil}, nil
			}

			return nil, errFakeUnauthorized
		},
	}
	serverConfig.AddHostKey(hostSigner)

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "tcp", net.JoinHostPort(fakeLoopback, "0"))
	if err != nil {
		tb.Fatalf("listen: %v", err)
	}

	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		tb.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	srv := &fakeSSHServer{
		t:        tb,
		listener: listener,
		config:   serverConfig,
		conns:    nil,
		wg:       sync.WaitGroup{},
		mu:       sync.Mutex{},
		port:     tcpAddr.Port,
		keyPath:  writeTestPrivateKey(tb, clientPriv, ""),
		hostKey:  hostSigner.PublicKey(),

		uptimeFails: atomic.Bool{},
		pingFails:   atomic.Bool{},
		rejectExec:  atomic.Bool{},
		sftpLatency: atomic.Int64{},
	}

	srv.wg.Go(srv.acceptLoop)
	tb.Cleanup(srv.shutdown)

	return srv
}

// serverConfig returns a nextdeploy server entry pointing at the fake server.
func (f *fakeSSHServer) serverConfig(name string) config.ServerConfig {
	return testServerConfig(name, fakeLoopback, f.port, f.keyPath)
}

// readTestFile reads a file the test itself created.
func readTestFile(t *testing.T, filePath string) []byte {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(filePath))
	if err != nil {
		t.Fatalf("read %s: %v", filePath, err)
	}

	return data
}

func (f *fakeSSHServer) shutdown() {
	closeErr := f.listener.Close()
	if closeErr != nil {
		f.t.Logf("close listener: %v", closeErr)
	}

	f.mu.Lock()
	for _, conn := range f.conns {
		closeQuietly("fake ssh conn", conn)
	}
	f.mu.Unlock()

	f.wg.Wait()
}

func (f *fakeSSHServer) acceptLoop() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}

		f.mu.Lock()
		f.conns = append(f.conns, conn)
		f.mu.Unlock()

		f.wg.Go(func() { f.serveConn(conn) })
	}
}

func (f *fakeSSHServer) serveConn(conn net.Conn) {
	f.mu.Lock()
	serverConfig := f.config
	f.mu.Unlock()

	_, chans, reqs, err := ssh.NewServerConn(conn, serverConfig)
	if err != nil {
		closeQuietly("rejected conn", conn)

		return
	}

	f.wg.Go(func() { ssh.DiscardRequests(reqs) })

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			rejectErr := newChannel.Reject(ssh.UnknownChannelType, "only sessions")
			if rejectErr != nil {
				f.t.Logf("reject channel: %v", rejectErr)
			}

			continue
		}

		channel, chanReqs, acceptErr := newChannel.Accept()
		if acceptErr != nil {
			continue
		}

		f.wg.Go(func() { f.serveSession(channel, chanReqs) })
	}
}

func (f *fakeSSHServer) serveSession(channel ssh.Channel, reqs <-chan *ssh.Request) {
	killed := make(chan struct{})

	var killOnce sync.Once

	for req := range reqs {
		switch req.Type {
		case "exec":
			var msg execMsg

			if f.rejectExec.Load() || ssh.Unmarshal(req.Payload, &msg) != nil {
				f.reply(req, false)

				continue
			}

			f.reply(req, true)
			f.wg.Go(func() { f.runCommand(channel, msg.Command, killed) })
		case "subsystem":
			var msg subsystemMsg

			isSFTP := ssh.Unmarshal(req.Payload, &msg) == nil && msg.Name == "sftp"
			f.reply(req, isSFTP)

			if isSFTP {
				f.wg.Go(func() { f.serveSFTP(channel) })
			}
		case "signal":
			killOnce.Do(func() { close(killed) })
		default:
			f.reply(req, false)
		}
	}
}

func (f *fakeSSHServer) reply(req *ssh.Request, accepted bool) {
	if !req.WantReply {
		return
	}

	err := req.Reply(accepted, nil)
	if err != nil {
		f.t.Logf("reply %s: %v", req.Type, err)
	}
}

// setSFTPLatency delays every SFTP response of sessions opened afterwards.
func (f *fakeSSHServer) setSFTPLatency(latency time.Duration) {
	f.sftpLatency.Store(int64(latency))
}

func (f *fakeSSHServer) serveSFTP(channel ssh.Channel) {
	var transport io.ReadWriteCloser = channel
	if latency := time.Duration(f.sftpLatency.Load()); latency > 0 {
		transport = newDelayedChannel(channel, latency)
	}

	sftpServer, err := sftp.NewServer(transport)
	if err != nil {
		f.t.Logf("sftp server: %v", err)
		closeQuietly("sftp channel", channel)

		return
	}

	serveErr := sftpServer.Serve()
	if serveErr != nil && !errors.Is(serveErr, io.EOF) {
		f.t.Logf("sftp serve: %v", serveErr)
	}

	closeQuietly("sftp server", sftpServer)
}

// delayedPacket is one server write waiting for its delivery time.
type delayedPacket struct {
	deliverAt time.Time
	data      []byte
}

// delayedChannel is a delay line on the server's writes: each write is
// delivered latency after it was made, in order, while later writes keep
// queueing. That models a network's round trip rather than a slow server.
type delayedChannel struct {
	ssh.Channel

	queue     chan delayedPacket
	delivered chan struct{}
	mu        sync.Mutex
	latency   time.Duration
	closed    bool
}

// delayedQueueDepth bounds the writes in flight; it is well above the SFTP
// client's 64 outstanding requests, so the queue never throttles a test.
const delayedQueueDepth = 1024

func newDelayedChannel(channel ssh.Channel, latency time.Duration) *delayedChannel {
	delayed := &delayedChannel{
		Channel:   channel,
		queue:     make(chan delayedPacket, delayedQueueDepth),
		delivered: make(chan struct{}),
		mu:        sync.Mutex{},
		latency:   latency,
		closed:    false,
	}

	go delayed.deliver()

	return delayed
}

func (d *delayedChannel) Write(data []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return 0, io.ErrClosedPipe
	}

	d.queue <- delayedPacket{deliverAt: time.Now().Add(d.latency), data: bytes.Clone(data)}

	return len(data), nil
}

// Close flushes the queued writes, then closes the channel.
func (d *delayedChannel) Close() error {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.queue)
	}
	d.mu.Unlock()

	<-d.delivered

	err := d.Channel.Close()
	if err != nil {
		return fmt.Errorf("close delayed channel: %w", err)
	}

	return nil
}

// deliver writes each queued packet once its delivery time has come. After
// a failed write (the client went away) it keeps draining the queue, so a
// writer never blocks on a full queue.
func (d *delayedChannel) deliver() {
	defer close(d.delivered)

	failed := false

	for packet := range d.queue {
		if failed {
			continue
		}

		time.Sleep(time.Until(packet.deliverAt))

		_, err := d.Channel.Write(packet.data)
		failed = err != nil
	}
}

func (f *fakeSSHServer) runCommand(channel ssh.Channel, command string, killed <-chan struct{}) {
	status := f.exec(channel, command, killed)

	_, err := channel.SendRequest("exit-status", false, ssh.Marshal(&exitStatusMsg{Status: status}))
	if err != nil {
		f.t.Logf("send exit-status: %v", err)
	}

	closeQuietly("session channel", channel)
}

func (f *fakeSSHServer) exec(channel ssh.Channel, command string, killed <-chan struct{}) uint32 {
	switch command {
	case fakeCmdPing:
		if f.pingFails.Load() {
			return exitFailure
		}

		f.write(channel, "ping\n")

		return 0
	case fakeCmdUptime:
		if f.uptimeFails.Load() {
			f.write(channel.Stderr(), fakeFailMsg+"\n")

			return exitFailure
		}

		f.write(channel, fakeUptime)

		return 0
	case fakeCmdCat:
		_, err := io.Copy(channel, channel)
		if err != nil {
			f.t.Logf("cat: %v", err)
		}

		return 0
	case fakeCmdFail:
		f.write(channel, "partial output\n")
		f.write(channel.Stderr(), fakeFailMsg+"\n")

		return exitFailure
	case fakeCmdHang:
		<-killed

		return exitKilled
	default:
		f.write(channel.Stderr(), "unknown command\n")

		return exitNotFound
	}
}

func (f *fakeSSHServer) write(dst io.Writer, text string) {
	_, err := io.WriteString(dst, text)
	if err != nil {
		f.t.Logf("write %q: %v", text, err)
	}
}

// testKeyPair is a fresh ed25519 SSH key.
type testKeyPair struct {
	signer ssh.Signer
}

// setPublicKeyCallback replaces how the server checks client keys, for
// connections accepted from now on. The config is swapped, not edited, so a
// connection already being served keeps the one it started with.
func (f *fakeSSHServer) setPublicKeyCallback(
	callback func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error),
) {
	f.mu.Lock()
	defer f.mu.Unlock()

	next := *f.config
	next.PublicKeyCallback = callback
	f.config = &next
}

// newTestKeyPair returns a fresh ed25519 SSH key.
func newTestKeyPair(tb testing.TB) testKeyPair {
	tb.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		tb.Fatalf("generate key: %v", err)
	}

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		tb.Fatalf("signer: %v", err)
	}

	return testKeyPair{signer: signer}
}

// writeTestPrivateKey writes priv as an OpenSSH PEM file (encrypted when
// passphrase is non-empty) and returns its path.
func writeTestPrivateKey(tb testing.TB, priv ed25519.PrivateKey, passphrase string) string {
	tb.Helper()

	var (
		block *pem.Block
		err   error
	)

	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "test")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "test", []byte(passphrase))
	}

	if err != nil {
		tb.Fatalf("marshal private key: %v", err)
	}

	if block.Type != privateKeyPEM {
		tb.Fatalf("unexpected PEM type %q", block.Type)
	}

	keyPath := filepath.Join(tb.TempDir(), "id_ed25519")

	err = os.WriteFile(keyPath, pem.EncodeToMemory(block), knownHostsPerm)
	if err != nil {
		tb.Fatalf("write key: %v", err)
	}

	return keyPath
}

// testServerConfig builds a fully specified server entry.
func testServerConfig(name, host string, port int, keyPath string) config.ServerConfig {
	return config.ServerConfig{
		WebServer:     nil,
		Name:          name,
		Host:          host,
		Port:          port,
		Username:      fakeUser,
		Password:      "",
		KeyPath:       keyPath,
		SSHKey:        "",
		KeyPassphrase: "",
	}
}

// testConfig returns a NextDeployConfig holding only servers.
func testConfig(servers ...config.ServerConfig) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.Servers = servers

	return cfg
}

// newTestServer returns a ServerStruct with cfg loaded and no connections.
func newTestServer(cfg *config.NextDeployConfig) *ServerStruct {
	return &ServerStruct{
		config:     cfg,
		sshClients: make(map[string]*SSHClient),
		target:     "",
		hasTarget:  false,
		mu:         sync.RWMutex{},
	}
}

// connectTestServer connects a ServerStruct to the fake server as
// testServerName.
func connectTestServer(tb testing.TB, fake *fakeSSHServer) *ServerStruct {
	tb.Helper()

	srv := newTestServer(testConfig(fake.serverConfig(testServerName)))

	err := WithSSH()(srv)
	if err != nil {
		tb.Fatalf("WithSSH: %v", err)
	}

	tb.Cleanup(func() {
		closeErr := srv.CloseSSHConnection()
		if closeErr != nil {
			tb.Logf("CloseSSHConnection: %v", closeErr)
		}
	})

	return srv
}
