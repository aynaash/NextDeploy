package server

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var errTestLaterOption = errors.New("a later option failed")

// deadNode is a TCP port that counts connection attempts and drops each one,
// so a test can prove a server was never dialed (and that dialing it fails).
type deadNode struct {
	listener net.Listener
	dials    atomic.Int32
	wg       sync.WaitGroup
	port     int
}

func startDeadNode(t *testing.T) *deadNode {
	t.Helper()

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "tcp", net.JoinHostPort(fakeLoopback, "0"))
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	tcpAddr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	node := &deadNode{listener: listener, dials: atomic.Int32{}, wg: sync.WaitGroup{}, port: tcpAddr.Port}
	node.wg.Go(node.acceptLoop)

	t.Cleanup(func() {
		closeErr := listener.Close()
		if closeErr != nil {
			t.Logf("close dead node: %v", closeErr)
		}

		node.wg.Wait()
	})

	return node
}

func (d *deadNode) acceptLoop() {
	for {
		conn, err := d.listener.Accept()
		if err != nil {
			return
		}

		d.dials.Add(1)
		closeQuietly("dead node conn", conn)
	}
}

func (d *deadNode) serverConfig(name, keyPath string) config.ServerConfig {
	return testServerConfig(name, fakeLoopback, d.port, keyPath)
}

func TestWithTargetDialsOnlyTheChosenServer(t *testing.T) {
	fake := startFakeSSHServer(t)
	down := startDeadNode(t)

	// web-01 is down. A command aimed at web-02 must not care.
	srv := newTestServer(testConfig(down.serverConfig("web-01", fake.keyPath), fake.serverConfig("web-02")))

	err := WithTarget("web-02")(srv)
	if err != nil {
		t.Fatalf("WithTarget(web-02) with web-01 down: %v", err)
	}

	t.Cleanup(func() { closeTestServer(t, srv) })

	if got := down.dials.Load(); got != 0 {
		t.Errorf("web-01 was dialed %d times; WithTarget must dial only the chosen server", got)
	}

	if got := srv.ListServers(); !slices.Equal(got, []string{"web-02"}) {
		t.Errorf("ListServers = %v, want [web-02]", got)
	}

	target, err := srv.Target()
	if err != nil || target != "web-02" {
		t.Errorf("Target() = %q, %v; want web-02", target, err)
	}

	out, err := srv.ExecuteCommand(context.Background(), target, fakeCmdPing, nil)
	if err != nil || out != "ping\n" {
		t.Errorf("ExecuteCommand on the target = %q, %v", out, err)
	}
}

func TestWithTargetMatchesHostAndIgnoresCase(t *testing.T) {
	fake := startFakeSSHServer(t)
	down := startDeadNode(t)

	cfg := testConfig(down.serverConfig("web-01", fake.keyPath), fake.serverConfig("Web-02"))
	srv := newTestServer(cfg)

	err := WithTarget(" WEB-02 ")(srv)
	if err != nil {
		t.Fatalf("WithTarget: %v", err)
	}

	t.Cleanup(func() { closeTestServer(t, srv) })

	target, err := srv.Target()
	if err != nil || target != "Web-02" {
		t.Errorf("Target() = %q, %v; want the config name Web-02 (the SSH client key)", target, err)
	}
}

func TestWithTargetRefusesToGuess(t *testing.T) {
	first, second := startDeadNode(t), startDeadNode(t)
	srv := newTestServer(testConfig(first.serverConfig("web-01", ""), second.serverConfig("web-02", "")))

	err := WithTarget("")(srv)
	if !errors.Is(err, config.ErrServerChoiceRequired) {
		t.Fatalf("WithTarget(\"\") with two servers = %v, want ErrServerChoiceRequired", err)
	}

	if first.dials.Load()+second.dials.Load() != 0 {
		t.Error("refusing must happen before any dial")
	}

	_, err = srv.Target()
	if !errors.Is(err, errNoTarget) {
		t.Errorf("Target() after a refusal = %v, want errNoTarget", err)
	}

	err = WithTarget("web-09")(srv)
	if !errors.Is(err, config.ErrServerNotFound) {
		t.Errorf("WithTarget(web-09) = %v, want ErrServerNotFound", err)
	}
}

func TestWithTargetSingleServerNeedsNoName(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := newTestServer(testConfig(fake.serverConfig(testServerName)))

	err := WithTarget("")(srv)
	if err != nil {
		t.Fatalf("WithTarget with one server: %v", err)
	}

	t.Cleanup(func() { closeTestServer(t, srv) })

	target, err := srv.Target()
	if err != nil || target != testServerName {
		t.Errorf("Target() = %q, %v; want %q", target, err, testServerName)
	}

	// One connection, not the old connect-then-probe pair.
	fake.mu.Lock()
	conns := len(fake.conns)
	fake.mu.Unlock()

	if conns != 1 {
		t.Errorf("fake server saw %d connections, want exactly 1", conns)
	}
}

func TestWithTargetErrors(t *testing.T) {
	down := startDeadNode(t)

	err := WithTarget("")(newTestServer(nil))
	if !errors.Is(err, errConfigNotLoaded) {
		t.Errorf("WithTarget without config = %v, want errConfigNotLoaded", err)
	}

	err = WithTarget("")(newTestServer(testConfig(down.serverConfig("web-01", ""))))
	if !errors.Is(err, errNoKeyPath) {
		t.Errorf("WithTarget with no credentials = %v, want errNoKeyPath", err)
	}
}

// New returns nil when an option fails, so the caller cannot close what an
// earlier option connected. New must close it.
func TestNewClosesConnectionsWhenAnOptionFails(t *testing.T) {
	fake := startFakeSSHServer(t)

	var opened *SSHClient

	srv, err := New(
		func(s *ServerStruct) error {
			s.config = testConfig(fake.serverConfig(testServerName))

			return nil
		},
		WithTarget(""),
		func(s *ServerStruct) error {
			opened = s.sshClients[testServerName]

			return errTestLaterOption
		},
	)
	if !errors.Is(err, errTestLaterOption) || srv != nil {
		t.Fatalf("New = %v, %v; want nil and the option's error", srv, err)
	}

	if opened == nil {
		t.Fatal("WithTarget did not connect")
	}

	_, _, reqErr := opened.Client.SendRequest("keepalive@openssh.com", true, nil)
	if reqErr == nil {
		t.Error("the connection opened by WithTarget is still alive after New failed")
	}
}

func closeTestServer(t *testing.T, srv *ServerStruct) {
	t.Helper()

	closeErr := srv.CloseSSHConnection()
	if closeErr != nil {
		t.Logf("CloseSSHConnection: %v", closeErr)
	}
}

// WithTargetContext stops at a canceled context instead of dialing on: the
// command's Ctrl-C reaches the SSH connect.
func TestWithTargetContextStopsOnCancel(t *testing.T) {
	fake := startFakeSSHServer(t)
	srv := newTestServer(testConfig(fake.serverConfig("web-01")))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := WithTargetContext(ctx, "web-01")(srv)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WithTargetContext on a canceled context = %v, want context.Canceled", err)
	}

	if got := srv.ListServers(); len(got) != 0 {
		t.Errorf("connected to %v after cancel", got)
	}
}
