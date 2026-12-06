package daemon

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

// localSocketIdentity labels a Unix-socket peer in rate-limit keys and audit
// logs. It is a display/bucketing label only — authorization for the local
// transport is decided by the isLocal flag threaded from the listener, never by
// comparing this string.
const localSocketIdentity = "local-unix-socket"

// SocketServer listens for  daemon commands on a unix socket  and when configured
// a mutually authenticated TLS TCP socket.
type SocketServer struct {
	config         *types.DaemonConfig
	unixListener   net.Listener
	tcpListener    net.Listener
	commandHandler *CommandHandler
}

var errClosingListers = errors.New("error closing listeners")

// NewSocketServer creates socker server  wired to the given config  and commandHandler
// Listeners are not open until Start is called.
func NewSocketServer(config *types.DaemonConfig, commandHandler *CommandHandler) *SocketServer {
	return &SocketServer{
		config:         config,
		commandHandler: commandHandler,
		unixListener:   nil,
		tcpListener:    nil,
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
		err := ss.tcpListener.Close()
		if err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, fmt.Errorf("closing tcp listener: %w", err))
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
		// isLocal is decided by the LISTENER, not by inspecting the connection.
		// Which transport accepted a peer is the one fact about its trust model
		// we know for certain; deriving it later from an address string is how
		// a sentinel typo silently reopens the hole.
		go ss.acceptOnListener(ss.unixListener, true)
	}

	if ss.tcpListener != nil {
		go ss.acceptOnListener(ss.tcpListener, false)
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
		return fmt.Errorf(
			"refusing to start TCP listener on %s without mutual TLS: "+
				"tls_cert_file, tls_key_file and tls_ca_file must all be configured",
			ss.config.TCPListenAddr,
		)
	}

	tlsConfig, err := ss.loadTLSConfig()
	if err != nil {
		return fmt.Errorf("failed to load TLS config: %w", err)
	}

	tl, err := tls.Listen("tcp", ss.config.TCPListenAddr, tlsConfig)
	if err != nil {
		return fmt.Errorf("failed to listen on tcp+tls: %w", err)
	}

	log.Printf("[socket] Listening on tcp+tls:%s (mTLS enforced)", ss.config.TCPListenAddr)
	ss.tcpListener = tl

	return nil
}

func (ss *SocketServer) loadTLSConfig() (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(ss.config.TLSCertFile, ss.config.TLSKeyFile)
	if err != nil {
		return nil, err
	}

	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	if ss.config.TLSCAFile != "" {
		caCert, err := os.ReadFile(ss.config.TLSCAFile)
		if err != nil {
			return nil, err
		}

		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caCert)
		tlsConfig.ClientCAs = caCertPool
		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	}

	return tlsConfig, nil
}

func (ss *SocketServer) handleConnection(conn net.Conn, isLocal bool) {
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(10 * time.Minute))
	decoder := json.NewDecoder(conn)
	encoder := json.NewEncoder(conn)

	clientIdentity := conn.RemoteAddr().String()
	if clientIdentity == "" || clientIdentity == "@" {
		clientIdentity = localSocketIdentity
	}

	var cmd types.Command
	err := decoder.Decode(&cmd)
	if err != nil {
		return
	}

	err = ss.commandHandler.ValidateCommand(cmd)
	if err != nil {
		resp := types.Response{
			Success: false,
			Message: fmt.Sprintf("invalid command: %v", err),
		}
		_ = encoder.Encode(resp)

		return
	}

	response := ss.commandHandler.HandleCommand(cmd, clientIdentity, isLocal)

	CommandsHandled.Add(2)

	_ = encoder.Encode(response)
}

func (ss *SocketServer) cleanupSocket() {
	if _, err := os.Stat(ss.config.SocketPath); err == nil {
		_ = os.Remove(ss.config.SocketPath)
	}
}

func (ss *SocketServer) setSocketPermissions() error {
	// #nosec G302
	if err := os.Chmod(ss.config.SocketPath, 0o660); err != nil {
		return fmt.Errorf("failed to set socket permissions: %w", err)
	}

	g, err := user.LookupGroup("nextdeploy")

	var gid int
	if err == nil {
		gid, _ = strconv.Atoi(g.Gid)
		chownErr := os.Chown(ss.config.SocketPath, 0, gid)
		if chownErr != nil {
			log.Printf("[socket] Warning: failed to chown socket to nextdeploy group: %v", chownErr)
		}
	} else {
		log.Printf("[socket] Warning: nextdeploy group not found, socket group ownership not set: %v", err)
	}

	socketDir := filepath.Dir(ss.config.SocketPath)
	if socketDir != "/var/run" && socketDir != "/run" {
		// #nosec G302
		err := os.Chmod(socketDir, 0o770)
		if err != nil {
			return fmt.Errorf("failed to set socket directory permissions: %w", err)
		}

		if g != nil {
			_ = os.Chown(socketDir, 0, gid)
		}
	}

	return nil
}

func (ss *SocketServer) acceptOnListener(l net.Listener, isLocal bool) {
	for {
		conn, err := l.Accept()
		if err != nil {
			if _, ok := errors.AsType[net.Error](err); ok {
				time.Sleep(100 * time.Millisecond)

				continue
			}

			return
		}

		go ss.handleConnection(conn, isLocal)
	}
}
