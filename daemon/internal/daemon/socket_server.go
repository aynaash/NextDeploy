package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// localSocketIdentity labels a Unix-socket peer in rate-limit keys and audit
// logs. It is a display/bucketing label only — authorization for the local
// transport is decided by the PeerTransport threaded from the listener, never
// by comparing this string.
const localSocketIdentity = "local-unix-socket"

// unknownTCPPeerIdentity labels a TCP peer whose address is unknown. It is
// not an IP, so an ip_whitelist rejects it.
const unknownTCPPeerIdentity = "unknown-tcp-peer"

// PeerTransport says which listener accepted a peer. The two transports have
// different identity models: the Unix socket is gated by filesystem
// permissions, a TCP peer by the IP allow-list. The zero value is TransportTCP,
// the stricter of the two, so a forgotten value never relaxes a check.
type PeerTransport int

const (
	// TransportTCP is a networked peer accepted on the TLS/TCP listener.
	TransportTCP PeerTransport = iota
	// TransportUnix is a local peer accepted on the Unix socket.
	TransportUnix
)

const (
	// socketConnDeadline bounds one control connection, long enough for a
	// full ship (upload, build, health checks).
	socketConnDeadline = 10 * time.Minute
	// socketAcceptRetryDelay is the pause after a transient Accept error.
	socketAcceptRetryDelay = 100 * time.Millisecond
	// socketFilePerm lets root and the nextdeploy group use the socket.
	socketFilePerm = 0o660
	// socketDirPerm is applied to a dedicated socket directory.
	socketDirPerm = 0o770
	// socketGroupName owns the socket so non-root operators can use the CLI.
	socketGroupName = "nextdeploy"
	// socketMaxCommandBytes caps one command. Commands carry paths, names
	// and at most one secret value, never file contents.
	socketMaxCommandBytes = 1 << 20
	// socketMaxConns caps connections handled at once.
	socketMaxConns = 32
	// socketCommandReadDeadline bounds reading the command; the rest of
	// socketConnDeadline is for handling it.
	socketCommandReadDeadline = 30 * time.Second
)

// SocketServer listens for  daemon commands on a unix socket  and when configured
// a mutually authenticated TLS TCP socket.
type SocketServer struct {
	config         *wire.DaemonConfig
	unixListener   net.Listener
	tcpListener    net.Listener
	commandHandler *CommandHandler
	// lookupGroup resolves socketGroupName; user.LookupGroup in production.
	lookupGroup func(name string) (*user.Group, error)
	// connSlots holds one token per connection being handled, up to
	// socketMaxConns.
	connSlots chan struct{}
}

var (
	errClosingListers = errors.New("error closing listeners")
	// errSocketTCPRequiresMutualTLS is why a TCP listener without client
	// certificate verification is refused.
	errSocketTCPRequiresMutualTLS = errors.New(
		"tls_cert_file, tls_key_file and tls_ca_file must all be configured")
	errSocketGroupIDNotNumeric = errors.New("group id is not numeric")
)

// NewSocketServer creates socker server  wired to the given config  and commandHandler
// Listeners are not open until Start is called.
func NewSocketServer(config *wire.DaemonConfig, commandHandler *CommandHandler) *SocketServer {
	return &SocketServer{
		config:         config,
		commandHandler: commandHandler,
		unixListener:   nil,
		tcpListener:    nil,
		lookupGroup:    user.LookupGroup,
		connSlots:      make(chan struct{}, socketMaxConns),
	}
}

// Start opens the configued listens  Unix first then tcp.
func (ss *SocketServer) Start() error {
	err := ss.startUnixListener()
	if err != nil {
		return err
	}

	return ss.startTCPListener()
}

// Close shuts down  all open listeners and  remove the unix socket file.
func (ss *SocketServer) Close() error {
	var errs []error

	if ss.unixListener != nil {
		err := ss.unixListener.Close()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, fmt.Errorf("closing unix listener: %w", err))
		}
	}

	err := os.Remove(ss.config.SocketPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("removing unix sockekt  %q: %w", ss.config.SocketPath, err))
	}

	if ss.tcpListener != nil {
		closeErr := ss.tcpListener.Close()
		if closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			errs = append(errs, fmt.Errorf("closing tcp listener: %w", closeErr))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", errClosingListers, errors.Join(errs...))
	}

	return nil
}

// AcceptConnections spwans one accept loop per active connection.
func (ss *SocketServer) AcceptConnections() {
	if ss.unixListener != nil {
		// The transport is decided by the LISTENER, not by inspecting the connection.
		// Which transport accepted a peer is the one fact about its trust model
		// we know for certain; deriving it later from an address string is how
		// a sentinel typo silently reopens the hole.
		go ss.acceptOnListener(ss.unixListener, TransportUnix)
	}

	if ss.tcpListener != nil {
		go ss.acceptOnListener(ss.tcpListener, TransportTCP)
	}
}

func (ss *SocketServer) startUnixListener() error {
	if ss.config.SocketPath == "" {
		return nil
	}

	ss.cleanupSocket()

	var lc net.ListenConfig

	ul, err := lc.Listen(context.Background(), "unix", ss.config.SocketPath)
	if err != nil {
		return fmt.Errorf("failed to listen on unix socket: %w", err)
	}

	ss.unixListener = ul

	err = ss.setSocketPermissions()
	if err != nil {
		return err
	}

	log.Printf("[socket] Listening on unix:%s", ss.config.SocketPath)

	return nil
}

func (ss *SocketServer) startTCPListener() error {
	if ss.config.TCPListenAddr == "" {
		return nil
	}

	// Refuse to expose the control plane over TCP without mutual TLS. A
	// plaintext (or server-only TLS) listener would let any reachable peer
	// send commands; require a server cert/key AND a client CA so only holders
	// of a CA-issued client certificate can connect.
	if ss.config.TLSCertFile == "" || ss.config.TLSKeyFile == "" || ss.config.TLSCAFile == "" {
		return fmt.Errorf("refusing to start TCP listener on %s without mutual TLS: %w",
			ss.config.TCPListenAddr, errSocketTCPRequiresMutualTLS)
	}

	tlsConfig, err := ss.loadTLSConfig()
	if err != nil {
		return fmt.Errorf("failed to load TLS config: %w", err)
	}

	tlsListener, err := tls.Listen("tcp", ss.config.TCPListenAddr, tlsConfig)
	if err != nil {
		return fmt.Errorf("failed to listen on tcp+tls: %w", err)
	}

	log.Printf("[socket] Listening on tcp+tls:%s (mTLS enforced)", ss.config.TCPListenAddr)
	ss.tcpListener = tlsListener

	return nil
}

func (ss *SocketServer) loadTLSConfig() (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(ss.config.TLSCertFile, ss.config.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load TLS key pair %s: %w", ss.config.TLSCertFile, err)
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	if ss.config.TLSCAFile != "" {
		caCert, readErr := os.ReadFile(ss.config.TLSCAFile)
		if readErr != nil {
			return nil, fmt.Errorf("read client CA %s: %w", ss.config.TLSCAFile, readErr)
		}

		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caCert)
		tlsConfig.ClientCAs = caCertPool
		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	}

	return tlsConfig, nil
}

func (ss *SocketServer) handleConnection(conn net.Conn, transport PeerTransport) {
	defer closeSocketConn(conn)

	start := time.Now()

	err := conn.SetDeadline(start.Add(socketConnDeadline))
	if err != nil {
		log.Printf("[socket] Warning: set connection deadline: %v", err)
	}

	// The command is read before its signature is checked, so any peer that
	// reaches the socket controls it: cap its size and how long it may take.
	err = conn.SetReadDeadline(start.Add(socketCommandReadDeadline))
	if err != nil {
		log.Printf("[socket] Warning: set read deadline: %v", err)
	}

	decoder := json.NewDecoder(io.LimitReader(conn, socketMaxCommandBytes))
	encoder := json.NewEncoder(conn)

	clientIdentity := peerIdentity(conn.RemoteAddr(), transport)

	var cmd wire.Command

	err = decoder.Decode(&cmd)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			log.Printf("[socket] Dropped a command from %s: unreadable or over %d bytes",
				clientIdentity, socketMaxCommandBytes)
		}

		return
	}

	err = conn.SetReadDeadline(start.Add(socketConnDeadline))
	if err != nil {
		log.Printf("[socket] Warning: set read deadline: %v", err)
	}

	err = ss.commandHandler.ValidateCommand(cmd)
	if err != nil {
		writeSocketResponse(encoder, wire.Response{
			Success: false,
			Message: fmt.Sprintf("invalid command: %v", err),
			Data:    nil,
		})

		return
	}

	response := ss.commandHandler.HandleCommand(cmd, clientIdentity, transport)

	CommandsHandled.Add(1)

	writeSocketResponse(encoder, response)
}

// peerIdentity is the key a peer is rate-limited and audited under. A TCP
// peer is its IP alone: keyed on ip:port, every new connection drew a fresh
// bucket, so the limiter never limited anything over TCP. Every Unix-socket
// peer shares localSocketIdentity, whatever address (if any) it bound.
func peerIdentity(addr net.Addr, transport PeerTransport) string {
	if transport == TransportUnix {
		return localSocketIdentity
	}

	if addr == nil {
		return unknownTCPPeerIdentity
	}

	raw := addr.String()

	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		return raw
	}

	return host
}

// writeSocketResponse sends one reply. The peer may already be gone, so a
// failure is logged rather than returned.
func writeSocketResponse(encoder *json.Encoder, response wire.Response) {
	err := encoder.Encode(response)
	if err != nil {
		log.Printf("[socket] Warning: write response: %v", err)
	}
}

func closeSocketConn(conn net.Conn) {
	err := conn.Close()
	if err != nil && !errors.Is(err, net.ErrClosed) {
		log.Printf("[socket] Warning: close connection: %v", err)
	}
}

func (ss *SocketServer) cleanupSocket() {
	_, err := os.Stat(ss.config.SocketPath)
	if err != nil {
		return
	}

	err = os.Remove(ss.config.SocketPath)
	if err != nil {
		log.Printf("[socket] Warning: remove stale socket %s: %v", ss.config.SocketPath, err)
	}
}

func (ss *SocketServer) setSocketPermissions() error {
	// #nosec G302 -- group access is how non-root operators reach the daemon.
	err := os.Chmod(ss.config.SocketPath, socketFilePerm)
	if err != nil {
		return fmt.Errorf("failed to set socket permissions: %w", err)
	}

	gid, groupErr := ss.socketGroupID()
	if groupErr != nil {
		log.Printf("[socket] Warning: nextdeploy group not found, socket group ownership not set: %v", groupErr)
	} else {
		chownSocketPathToGroup(ss.config.SocketPath, gid, "socket")
	}

	socketDir := filepath.Dir(ss.config.SocketPath)
	if socketDir == "/var/run" || socketDir == "/run" {
		return nil
	}

	// #nosec G302 -- dedicated socket directory shared with the nextdeploy group.
	err = os.Chmod(socketDir, socketDirPerm)
	if err != nil {
		return fmt.Errorf("failed to set socket directory permissions: %w", err)
	}

	if groupErr == nil {
		chownSocketPathToGroup(socketDir, gid, "socket directory")
	}

	return nil
}

// socketGroupID is the numeric ID of the nextdeploy group.
func (ss *SocketServer) socketGroupID() (int, error) {
	lookup := ss.lookupGroup
	if lookup == nil {
		lookup = user.LookupGroup
	}

	group, err := lookup(socketGroupName)
	if err != nil {
		return 0, fmt.Errorf("look up group %s: %w", socketGroupName, err)
	}

	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return 0, fmt.Errorf("%w: group %s has gid %q", errSocketGroupIDNotNumeric, socketGroupName, group.Gid)
	}

	return gid, nil
}

// chownSocketPathToGroup hands path to root:gid. Failure only costs non-root
// access, so it is logged, not returned.
func chownSocketPathToGroup(path string, gid int, what string) {
	err := os.Chown(path, 0, gid)
	if err != nil {
		log.Printf("[socket] Warning: failed to chown %s to nextdeploy group: %v", what, err)
	}
}

func (ss *SocketServer) acceptOnListener(listener net.Listener, transport PeerTransport) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			// A closed listener is the normal shutdown path. It must be
			// checked first: its *net.OpError also satisfies net.Error,
			// which would otherwise retry forever.
			if errors.Is(err, net.ErrClosed) {
				return
			}

			if _, ok := errors.AsType[net.Error](err); ok {
				time.Sleep(socketAcceptRetryDelay)

				continue
			}

			return
		}

		select {
		case ss.connSlots <- struct{}{}:
			go func() {
				defer func() { <-ss.connSlots }()

				ss.handleConnection(conn, transport)
			}()
		default:
			// Every slot is held: refuse rather than queue, so a flood of
			// idle connections cannot grow the daemon's memory.
			log.Printf("[socket] Refused a connection: %d already open", socketMaxConns)
			closeSocketConn(conn)
		}
	}
}
