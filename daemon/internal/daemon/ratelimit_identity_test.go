package daemon

import (
	"net"
	"strings"
	"testing"
	"time"
)

// Two connections from one IP on different source ports must share one
// bucket. Keyed on ip:port, each connection got a fresh burst.
func TestPeerIdentitySharesBucketAcrossSourcePorts(t *testing.T) {
	first := peerIdentity(&net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 40001, Zone: ""}, TransportTCP)
	second := peerIdentity(&net.TCPAddr{IP: net.ParseIP("203.0.113.7"), Port: 40002, Zone: ""}, TransportTCP)

	if first != "203.0.113.7" || second != first {
		t.Fatalf("identities = %q, %q; want both 203.0.113.7", first, second)
	}

	limiter := NewRateLimiter(0, 1)
	if !limiter.Allow(first) {
		t.Fatal("first connection should get the burst")
	}

	if limiter.Allow(second) {
		t.Fatal("a new source port from the same IP drew a fresh bucket")
	}
}

func TestPeerIdentity(t *testing.T) {
	tests := []struct {
		name      string
		addr      net.Addr
		transport PeerTransport
		want      string
	}{
		{"ipv6 tcp", &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 9, Zone: ""}, TransportTCP, "2001:db8::1"},
		{"unix unnamed", &net.UnixAddr{Name: "", Net: "unix"}, TransportUnix, localSocketIdentity},
		{"unix bound path", &net.UnixAddr{Name: "/tmp/client-1.sock", Net: "unix"}, TransportUnix, localSocketIdentity},
		{"tcp nil addr", nil, TransportTCP, unknownTCPPeerIdentity},
		{"tcp addr without port", &net.UnixAddr{Name: "odd", Net: "unix"}, TransportTCP, "odd"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := peerIdentity(test.addr, test.transport); got != test.want {
				t.Fatalf("peerIdentity = %q, want %q", got, test.want)
			}
		})
	}
}

// End to end: two TCP connections from 127.0.0.1 with different source
// ports share the limiter, so the second signed command is refused. The
// nonce is pre-seeded as seen, so a command that passes the limiter stops
// at the replay guard instead of dispatching.
func TestHandleConnectionRateLimitsTCPPeerByIP(t *testing.T) {
	handler := newSocketFixtureHandler()
	handler.rateLimiter = NewRateLimiter(0, 1)
	handler.replayGuard = NewReplayGuard(commandReplayWindow)
	handler.replayGuard.seen["seen-nonce"] = time.Now()
	server := NewSocketServer(newSocketFixtureConfig(""), handler)

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		closeErr := listener.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	}()

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}

			go server.handleConnection(conn, TransportTCP)
		}
	}()

	messages := make([]string, 0, 2)

	for range 2 {
		client, dialErr := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
		if dialErr != nil {
			t.Fatal(dialErr)
		}

		resp := exchangeSocketFixtureCommand(t, client, signedCommand(t, handler.config.SecuritySecret, "seen-nonce"))
		closeSocketConn(client)

		messages = append(messages, resp.Message)
	}

	if !strings.HasPrefix(messages[0], "replay protection") || messages[1] != "rate limit exceeded" {
		t.Fatalf("responses = %q; the second connection was not rate limited", messages)
	}
}
