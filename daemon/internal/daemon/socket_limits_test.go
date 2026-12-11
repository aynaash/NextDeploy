package daemon

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// The decoder read an unbounded body before the signature was checked, so
// any peer that could reach the socket (the app user can) could make the
// root daemon buffer as much as it sent. A command over the cap now ends
// the connection without a reply.
func TestSocketHandleConnRefusesOversizedCommand(t *testing.T) {
	server := NewSocketServer(newSocketFixtureConfig(""), newSocketFixtureHandler())
	client, serverSide := net.Pipe()

	done := make(chan struct{})

	go func() {
		defer close(done)

		server.handleConnection(serverSide, TransportUnix)
	}()

	cmd := newSocketFixtureCommand("status")
	cmd.Args["pad"] = strings.Repeat("x", 2*socketMaxCommandBytes)

	payload, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}

	// The server stops reading at the cap and closes its end, so this write
	// is cut off.
	written := make(chan error, 1)

	go func() {
		_, writeErr := client.Write(payload)
		written <- writeErr
	}()

	var resp wire.Response

	err = json.NewDecoder(client).Decode(&resp)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("oversized command got a reply (%+v, %v), want the connection closed", resp, err)
	}

	<-done

	writeErr := <-written
	if !errors.Is(writeErr, io.ErrClosedPipe) {
		t.Errorf("write = %v, want it cut off by the server closing", writeErr)
	}

	closeSocketConn(client)
}

// acceptOnListener started a goroutine per connection with no limit, each
// held up to socketConnDeadline. Connections over socketMaxConns are now
// closed at once.
func TestSocketAcceptLoopCapsConnections(t *testing.T) {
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

	var dialer net.Dialer

	conns := make([]net.Conn, 0, socketMaxConns+1)

	defer func() {
		for _, conn := range conns {
			closeSocketConn(conn)
		}

		closeErr := listener.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}

		<-done
	}()

	for range socketMaxConns + 1 {
		conn, dialErr := dialer.DialContext(t.Context(), "tcp", listener.Addr().String())
		if dialErr != nil {
			t.Fatal(dialErr)
		}

		conns = append(conns, conn)
	}

	// The held connections stay open: a read times out.
	first := conns[0]

	err = first.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}

	_, err = first.Read(make([]byte, 1))

	netErr, isNetErr := errors.AsType[net.Error](err)
	if !isNetErr || !netErr.Timeout() {
		t.Fatalf("first connection read = %v, want a timeout (still held)", err)
	}

	// The one over the cap is closed by the server.
	extra := conns[socketMaxConns]

	err = extra.SetReadDeadline(time.Now().Add(2 * time.Second))
	if err != nil {
		t.Fatal(err)
	}

	_, err = extra.Read(make([]byte, 1))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("connection over the cap read = %v, want EOF", err)
	}
}
