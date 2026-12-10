// Package server handles VPS deployment and SSH connections.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

//nolint:gochecknoglobals // package logger; PackageLogger registers the package, so it must be created exactly once.
var serverlogger = shared.PackageLogger("Server", "🅱)SERVERLOGGER")

const (
	defaultSSHPort         = 22
	sshDialTimeout         = 15 * time.Second
	sshKeyExchange         = "curve25519-sha256@libssh.org"
	sshDirPerm             = 0o700
	knownHostsPerm         = 0o600
	maxHostnameLen         = 253
	maxHostnameLabelLen    = 63
	uploadProgressInterval = 5 * time.Second
	percentScale           = 100
	bytesPerMB             = 1_000_000
	keyscanBinary          = "ssh-keyscan"
	strictHostKeyEnv       = "NEXTDEPLOY_STRICT_HOST_KEY"

	// stderrTailLimit caps the retained stderr per command. A streaming command
	// (`logs -f`) can emit stderr for hours, so keep only the tail — the failure
	// message is at the end, and an unbounded buffer would be a leak.
	stderrTailLimit = 8 << 10

	// uploadCancelGrace is how long a canceled upload may take to wind down
	// over the live connection (drain its in-flight writes and remove the
	// partial remote file) before the connection is closed to force it.
	uploadCancelGrace = 5 * time.Second

	// downloadFilePerm is the mode of a download that creates its file:
	// 0644, what os.Create gave under the usual 022 umask before downloads
	// went through a temp file (os.CreateTemp makes it 0600).
	downloadFilePerm fs.FileMode = 0o644
	// maxSymlinkHops bounds symlink resolution of a download destination,
	// like Linux's MAXSYMLINKS.
	maxSymlinkHops = 40

	// sshHandshakeTimeout bounds the SSH handshake (version exchange, key
	// exchange, host-key check and authentication) after the TCP connect,
	// which sshDialTimeout bounds.
	sshHandshakeTimeout = 30 * time.Second
)

// ErrPartialUploadLeft is wrapped by an upload error when the upload failed
// and its partial remote file could not be removed, so it is still on the
// server. It usually means the connection is gone.
var ErrPartialUploadLeft = errors.New("partial upload left on the server")

// ErrLocalSSHConfig is wrapped by a connect error whose cause is on this
// machine, not the server: an invalid server entry, a missing or unreadable
// key file, a key that does not parse or a known_hosts file that cannot be
// read. Retrying, or skipping the server as unreachable, cannot fix it.
var ErrLocalSSHConfig = errors.New("local SSH configuration")

// ErrHostKeyRejected is wrapped by a connect error when the server's host
// key did not verify: it does not match known_hosts, or the host is unknown
// and strict host-key checking is on. That is a security failure, not a dead
// server, so it is also an ErrLocalSSHConfig: nothing retries it and
// --allow-partial never skips it.
var ErrHostKeyRejected = errors.New("host key rejected")

// localConfigError keeps the wrapped error's message and adds
// ErrLocalSSHConfig to its chain.
type localConfigError struct{ err error }

func (e localConfigError) Error() string { return e.err.Error() }

func (e localConfigError) Unwrap() []error { return []error{ErrLocalSSHConfig, e.err} }

var (
	errNoServersLoaded       = errors.New("the server configuration is not loaded or no servers configured")
	errNoTarget              = errors.New("no target server selected (use server.WithTarget)")
	errNoConfigLoaded        = errors.New("no configuration loaded")
	errConfigNotLoaded       = errors.New("configuration not loaded")
	errNotInConfig           = errors.New("not found in nextdeploy.yml")
	errServerNotConnected    = errors.New("not found")
	errServerConfigMissing   = errors.New("server configuration not found")
	errInvalidHost           = errors.New("invalid IP address or hostname")
	errNoHostKey             = errors.New("no host key returned")
	errNoKeyPath             = errors.New("no SSH key path provided")
	errUnpinnedHostKey       = errors.New("strict host-key checking rejected an unpinned key")
	errSomeConnectionsFailed = errors.New("failed to connect to some servers")
	errCloseConnections      = errors.New("errors while closing connections")
	errUploadSizeMismatch    = errors.New("upload size mismatch")
	errTooManySymlinks       = errors.New("too many levels of symbolic links")
)

type ServerStruct struct {
	config     *config.NextDeployConfig
	sshClients map[string]*SSHClient
	// target is the config name of the server WithTarget chose, and
	// hasTarget says whether it ran (a servers[] entry may have no name).
	target    string
	hasTarget bool
	mu        sync.RWMutex
}

type SSHClient struct {
	Client     *ssh.Client
	Config     *ssh.ClientConfig
	SFTPClient *sftp.Client
	LastUsed   time.Time
	mu         sync.Mutex
}

type ServerOption func(*ServerStruct) error

func New(opts ...ServerOption) (*ServerStruct, error) {
	serverStruct := &ServerStruct{
		config:     nil,
		sshClients: make(map[string]*SSHClient),
		target:     "",
		hasTarget:  false,
		mu:         sync.RWMutex{},
	}

	for _, opt := range opts {
		err := opt(serverStruct)
		if err != nil {
			// The caller gets nil and can never close what an earlier option
			// (or a partly failed WithSSH) connected, so close it here.
			closeErr := serverStruct.CloseSSHConnection()
			if closeErr != nil {
				serverlogger.Debug("closing connections after a failed option: %v", closeErr)
			}

			// Every option already says what failed ("failed to load
			// configuration: ...", "target server: ..."), so pass it on as is.
			return nil, err
		}
	}

	return serverStruct, nil
}

func WithConfig() ServerOption {
	return func(serverStruct *ServerStruct) error {
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("failed to load configuration: %w", err)
		}

		// Register the SSH credentials before anything can log a server entry.
		config.RegisterServerSecrets(cfg.Servers)

		serverStruct.config = cfg

		serverlogger.Info("Configuration loaded successfully")

		return nil
	}
}

func WithDaemon() ServerOption {
	return func(_ *ServerStruct) error {
		serverlogger.Debug("Writing NextDeploy Agent connection here")

		return nil
	}
}

// WithSSH connects to every server in nextdeploy.yml, so one unreachable node
// fails the whole call. Commands that act on one server use WithTarget, which
// dials only that server.
func WithSSH() ServerOption {
	return func(serverStruct *ServerStruct) error {
		if serverStruct.config == nil || len(serverStruct.config.Servers) == 0 {
			return errNoServersLoaded
		}

		config.RegisterServerSecrets(serverStruct.config.Servers)

		err := config.ValidateServers(serverStruct.config.Servers)
		if err != nil {
			return fmt.Errorf("invalid server configuration: %w", err)
		}

		clients, errs := connectAll(serverStruct.config.Servers)

		serverStruct.mu.Lock()
		maps.Copy(serverStruct.sshClients, clients)
		serverStruct.mu.Unlock()

		if len(errs) > 0 {
			serverlogger.Debug("errs look like this %s:", errs)

			return fmt.Errorf("%w: %w", errSomeConnectionsFailed, errors.Join(errs...))
		}

		return nil
	}
}

// connectResult is the outcome of dialing one configured server.
type connectResult struct {
	client *SSHClient
	err    error
	name   string
}

// connectAll dials every server concurrently. It returns the clients that
// connected, keyed by server name, plus one error per server that did not.
// Goroutines only send on a channel; the map is built by the caller's
// goroutine, so concurrent dials never write to a shared map.
func connectAll(servers []config.ServerConfig) (map[string]*SSHClient, []error) {
	results := make(chan connectResult, len(servers))

	var connectWG sync.WaitGroup

	for i := range servers {
		cfg := &servers[i]

		connectWG.Go(func() {
			client, err := connectSSH(cfg)
			if err != nil {
				results <- connectResult{client: nil, err: fmt.Errorf("server %s: %w", cfg.Name, err), name: cfg.Name}

				return
			}

			serverlogger.Info("Successfully connected to server %s (%s)", cfg.Name, cfg.Host)

			results <- connectResult{client: client, err: nil, name: cfg.Name}
		})
	}

	connectWG.Wait()
	close(results)

	clients := make(map[string]*SSHClient, len(servers))

	var errs []error

	for res := range results {
		if res.err != nil {
			errs = append(errs, res.err)

			continue
		}

		clients[res.name] = res.client
	}

	return clients, errs
}

// WithTarget connects only to the server a command acts on. name is the
// --server value: a server's name or host from nextdeploy.yml. Empty means
// "the only server", and is refused with config.ErrServerChoiceRequired when
// several are configured. The other servers are never dialed, so a node that
// is down cannot block a command aimed at a healthy one.
func WithTarget(name string) ServerOption {
	return WithTargetContext(context.Background(), name)
}

// WithTargetContext is WithTarget with the SSH connect bounded by ctx as well
// as the handshake timeout, so a command's cancellation (Ctrl-C) also stops
// a dial that is still waiting on the server.
func WithTargetContext(ctx context.Context, name string) ServerOption {
	return func(serverStruct *ServerStruct) error {
		if serverStruct.config == nil {
			return errConfigNotLoaded
		}

		selected, err := config.SelectServers(serverStruct.config.Servers,
			config.ServerSelection{Name: name, All: false})
		if err != nil {
			return fmt.Errorf("target server: %w", err)
		}

		chosen := &selected[0]

		client, err := connectSSHWithin(ctx, chosen, sshHandshakeTimeout)
		if err != nil {
			return fmt.Errorf("failed to connect to deployment server %s (%s): %w", chosen.Name, chosen.Host, err)
		}

		serverlogger.Info("Successfully connected to server %s (%s)", chosen.Name, chosen.Host)

		serverStruct.mu.Lock()
		serverStruct.sshClients[chosen.Name] = client
		serverStruct.target, serverStruct.hasTarget = chosen.Name, true
		serverStruct.mu.Unlock()

		return nil
	}
}

// Target returns the config name of the server WithTarget connected to. It
// does no network work: the connection was opened (once) by WithTarget.
func (s *ServerStruct) Target() (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.hasTarget {
		return "", errNoTarget
	}

	return s.target, nil
}

// ServerHost returns the network address configured for the named server.
//
// Target deliberately returns the server's NAME — that is the key
// sshClients is indexed by, so every Execute/Upload call needs it. But a name
// is a nickname ("production"), not something a DNS A record can point at.
// Anything user-facing that means "the address of the box" has to resolve it
// through here; passing the name straight through is how dns.md ended up
// instructing operators to point their domain at the string "production".
func (s *ServerStruct) ServerHost(name string) (string, error) {
	if s.config == nil {
		return "", errNoConfigLoaded
	}

	for i := range s.config.Servers {
		srv := &s.config.Servers[i]
		if srv.Name != name {
			continue
		}

		err := config.ValidateServerConfig(srv)
		if err != nil {
			return "", fmt.Errorf("invalid server %q: %w", name, err)
		}

		return srv.Host, nil
	}

	return "", fmt.Errorf("server %q %w", name, errNotInConfig)
}

// AddHostToKnownHosts scans the host's public keys with ssh-keyscan and
// appends them to knownHostsPath (~/.ssh/known_hosts when empty).
func AddHostToKnownHosts(ctx context.Context, host, knownHostsPath string) error {
	return pinScannedHostKeys(ctx, host, knownHostsPath, runKeyscan)
}

// keyscanFunc returns ssh-keyscan style output for host.
type keyscanFunc func(ctx context.Context, host string) (string, error)

// pinScannedHostKeys validates host, scans it with keyscan and appends the
// result to knownHostsPath.
func pinScannedHostKeys(ctx context.Context, host, knownHostsPath string, keyscan keyscanFunc) error {
	if net.ParseIP(host) == nil && !isValidHostname(host) {
		return fmt.Errorf("%w: %s", errInvalidHost, host)
	}

	resolvedPath, err := resolveKnownHostsPath(knownHostsPath)
	if err != nil {
		return err
	}

	err = ensureDir(filepath.Dir(resolvedPath))
	if err != nil {
		return err
	}

	out, err := keyscan(ctx, host)
	if err != nil {
		return err
	}

	hostKey := strings.TrimSpace(out)
	if hostKey == "" {
		return fmt.Errorf("%w for %s", errNoHostKey, host)
	}

	return appendLine(resolvedPath, hostKey)
}

// runKeyscan runs ssh-keyscan against host and returns its stdout.
func runKeyscan(ctx context.Context, host string) (string, error) {
	// #nosec G204 -- host passed isValidHostname/ParseIP, which reject a leading '-'.
	cmd := exec.CommandContext(ctx, keyscanBinary, host)

	var out bytes.Buffer

	cmd.Stdout = &out

	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("ssh-keyscan failed: %w", err)
	}

	return out.String(), nil
}

// resolveKnownHostsPath returns knownHostsPath, or ~/.ssh/known_hosts if empty.
func resolveKnownHostsPath(knownHostsPath string) (string, error) {
	if knownHostsPath != "" {
		return knownHostsPath, nil
	}

	return defaultKnownHostsPath()
}

// defaultKnownHostsPath returns ~/.ssh/known_hosts for the current user.
func defaultKnownHostsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}

	return filepath.Join(home, ".ssh", "known_hosts"), nil
}

// ensureDir creates dir (mode 0700, no parents) when it does not exist yet.
func ensureDir(dir string) error {
	_, err := os.Stat(dir)
	if !errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	err = os.Mkdir(dir, sshDirPerm)
	if err != nil {
		return fmt.Errorf("failed to create .ssh directory: %w", err)
	}

	return nil
}

// appendLine appends line plus a newline to a known_hosts file, creating it
// with mode 0600 when missing. A failed Close is reported, since the write
// may not have reached the disk.
func appendLine(filePath, line string) (err error) {
	// #nosec G304 -- known_hosts path chosen by the operator or derived from $HOME.
	file, err := os.OpenFile(filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, knownHostsPerm)
	if err != nil {
		return fmt.Errorf("failed to open known_hosts file: %w", err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to close known_hosts file: %w", closeErr))
		}
	}()

	_, err = file.WriteString(line + "\n")
	if err != nil {
		return fmt.Errorf("failed to write to known_hosts file: %w", err)
	}

	return nil
}

func isValidHostname(hostname string) bool {
	if hostname == "" || len(hostname) > maxHostnameLen {
		return false
	}

	// A leading '-' would be parsed as an option by ssh-keyscan.
	if strings.HasPrefix(hostname, "-") {
		return false
	}

	for part := range strings.SplitSeq(hostname, ".") {
		if len(part) > maxHostnameLabelLen {
			return false
		}
	}

	return true
}

// connectSSH dials cfg, giving the SSH handshake sshHandshakeTimeout.
func connectSSH(cfg *config.ServerConfig) (*SSHClient, error) {
	return connectSSHWithin(context.Background(), cfg, sshHandshakeTimeout)
}

// connectSSHWithin is connectSSH with the handshake bounded by
// handshakeTimeout and the whole connect by ctx.
func connectSSHWithin(
	ctx context.Context, cfg *config.ServerConfig, handshakeTimeout time.Duration,
) (*SSHClient, error) {
	config.RegisterServerSecrets([]config.ServerConfig{*cfg})

	err := config.ValidateServerConfig(cfg)
	if err != nil {
		return nil, localConfigError{fmt.Errorf("invalid server config: %w", err)}
	}

	authMethods, err := getAuthMethods(cfg)
	if err != nil {
		return nil, localConfigError{err}
	}

	hostKeyCallback, err := getHostKeyCallback()
	if err != nil {
		return nil, localConfigError{err}
	}

	sshConfig := newClientConfig(cfg.Username, authMethods, hostKeyCallback)

	client, err := dialSSH(ctx, sshAddr(cfg), sshConfig, handshakeTimeout)
	if errors.Is(err, ErrHostKeyRejected) {
		return nil, localConfigError{err}
	}

	if err != nil {
		return nil, fmt.Errorf("failed to dial: %w", err)
	}

	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("failed to create SFTP client: %w", err), client.Close())
	}

	return &SSHClient{
		Client:     client,
		Config:     sshConfig,
		SFTPClient: sftpClient,
		LastUsed:   time.Now(),
		mu:         sync.Mutex{},
	}, nil
}

// dialSSH opens the TCP connection and runs the SSH handshake, like
// ssh.Dial, but with a deadline on the handshake too. ssh.Dial's
// ClientConfig.Timeout only bounds the TCP connect, so a server that accepts
// the connection and then never speaks (overloaded, a tarpit, half dead)
// would hang the caller, and with it every other server in connectAll.
// The deadline is cleared once the handshake is done, so it never limits
// the session itself. A canceled ctx also ends a handshake in progress.
func dialSSH(
	ctx context.Context, addr string, clientConfig *ssh.ClientConfig, handshakeTimeout time.Duration,
) (*ssh.Client, error) {
	dialer := net.Dialer{Timeout: clientConfig.Timeout}

	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", addr, err)
	}

	err = conn.SetDeadline(time.Now().Add(handshakeTimeout))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("set SSH handshake deadline: %w", err), conn.Close())
	}

	// Cancellation sets a deadline in the past, which wakes the blocked read.
	stopCancelWatch := context.AfterFunc(ctx, func() {
		deadlineErr := conn.SetDeadline(time.Unix(1, 0))
		if deadlineErr != nil {
			serverlogger.Debug("interrupting the SSH handshake with %s: %v", addr, deadlineErr)
		}
	})

	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, clientConfig)

	canceled := !stopCancelWatch()

	if err != nil {
		closeErr := conn.Close()

		switch {
		case canceled:
			return nil, errors.Join(fmt.Errorf("SSH handshake with %s: %w", addr, context.Cause(ctx)), closeErr)
		case errors.Is(err, os.ErrDeadlineExceeded):
			return nil, errors.Join(fmt.Errorf("%w: SSH handshake with %s did not finish within %s: %w",
				context.DeadlineExceeded, addr, handshakeTimeout, err), closeErr)
		default:
			return nil, errors.Join(err, closeErr)
		}
	}

	if canceled {
		return nil, errors.Join(fmt.Errorf("SSH handshake with %s: %w", addr, context.Cause(ctx)), sshConn.Close())
	}

	err = conn.SetDeadline(time.Time{})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("clear SSH handshake deadline: %w", err), sshConn.Close())
	}

	return ssh.NewClient(sshConn, chans, reqs), nil
}

// sshAddr returns host:port for cfg, defaulting the port to 22. JoinHostPort
// brackets IPv6 literals, which a plain "%s:%d" would not. Before JoinHostPort
// was used, writing the host as "[2001:db8::1]" was the only way IPv6 worked,
// so one pair of surrounding brackets is stripped first; otherwise those
// configs would become the undialable "[[2001:db8::1]]:22".
func sshAddr(cfg *config.ServerConfig) string {
	port := cfg.Port
	if port == 0 {
		port = defaultSSHPort
	}

	return net.JoinHostPort(stripHostBrackets(cfg.Host), strconv.Itoa(port))
}

// stripHostBrackets removes one pair of surrounding square brackets from host.
func stripHostBrackets(host string) string {
	if len(host) > 1 && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}

	return host
}

// sshCiphers lists the offered ciphers in preference order, all AEAD.
// AES-128-GCM comes first: it is hardware accelerated (AES-NI, ARMv8 crypto
// extensions) on most CPUs, so bulk uploads cost less CPU than with
// ChaCha20-Poly1305. AES-256-GCM follows for servers hardened to allow only
// it, and ChaCha20-Poly1305 stays as the fallback for servers without AES.
func sshCiphers() []string {
	return []string{ssh.CipherAES128GCM, ssh.CipherAES256GCM, ssh.CipherChaCha20Poly1305}
}

// newClientConfig builds the hardened SSH client configuration.
func newClientConfig(user string, auth []ssh.AuthMethod, hostKeyCallback ssh.HostKeyCallback) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         sshDialTimeout,
		Config: ssh.Config{
			KeyExchanges: []string{sshKeyExchange},
			Ciphers:      sshCiphers(),
		},
	}
}

func getAuthMethods(cfg *config.ServerConfig) ([]ssh.AuthMethod, error) {
	if cfg.KeyPath == "" {
		return nil, fmt.Errorf("%w for server %s", errNoKeyPath, cfg.Name)
	}

	expandedPath, err := expandKeyPath(cfg.KeyPath)
	if err != nil {
		return nil, err
	}

	serverlogger.Debug("Key path resolution: %s -> %s", cfg.KeyPath, expandedPath)

	// #nosec G304 -- key path comes from the operator's own nextdeploy.yml.
	key, err := os.ReadFile(expandedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read SSH key file %s (resolved to %s): %w",
			cfg.KeyPath, expandedPath, err)
	}

	signer, err := parseSigner(key, cfg.KeyPassphrase)
	if err != nil {
		return nil, err
	}

	authMethods := []ssh.AuthMethod{ssh.PublicKeys(signer)}

	if cfg.Password != "" {
		authMethods = append(authMethods, ssh.Password(cfg.Password))
	}

	return authMethods, nil
}

// expandKeyPath expands a leading "~" to the home directory and then any
// $VAR references.
func expandKeyPath(keyPath string) (string, error) {
	expanded := keyPath
	if strings.HasPrefix(expanded, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to get user home directory: %w", err)
		}

		expanded = filepath.Join(home, expanded[1:])
	}

	return os.ExpandEnv(expanded), nil
}

// parseSigner parses a private key, retrying with passphrase when the key is
// encrypted.
//
//nolint:ireturn // ssh.ParsePrivateKey itself returns the ssh.Signer interface; there is no concrete type to return.
func parseSigner(key []byte, passphrase string) (ssh.Signer, error) {
	signer, err := ssh.ParsePrivateKey(key)
	if err == nil {
		return signer, nil
	}

	_, missing := errors.AsType[*ssh.PassphraseMissingError](err)
	if !missing {
		return nil, fmt.Errorf("failed to parse SSH private key: %w", err)
	}

	signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(passphrase))
	if err != nil {
		return nil, fmt.Errorf("failed to parse SSH private key with passphrase: %w", err)
	}

	return signer, nil
}

// isTruthyEnv reports whether an env-var value means "on". Accepts the usual
// 1/true/yes/on spellings, case-insensitively; empty or anything else is false.
func isTruthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func getHostKeyCallback() (ssh.HostKeyCallback, error) {
	knownHostsPath, err := defaultKnownHostsPath()
	if err != nil {
		return nil, err
	}

	// Strict mode (NEXTDEPLOY_STRICT_HOST_KEY truthy) disables trust-on-first-use
	// and fails closed on any unknown host. Intended for CI, where known_hosts is
	// fresh every run, so *every* connection is a first connection and blind TOFU
	// means host verification effectively never happens. Off by default to keep
	// interactive first deploys ergonomic.
	onUnknown := trustOnFirstUse(knownHostsPath)
	if isTruthyEnv(os.Getenv(strictHostKeyEnv)) {
		onUnknown = refuseUnpinnedHostIn(knownHostsPath)
	}

	return hostKeyCallbackFor(knownHostsPath, onUnknown)
}

// unknownHostFunc decides what to do with a host that has no known_hosts entry.
type unknownHostFunc func(hostname string, key ssh.PublicKey) error

// hostKeyCallbackFor verifies host keys against knownHostsPath. Hosts with no
// entry at all are handed to onUnknown; a mismatched key is always refused.
func hostKeyCallbackFor(knownHostsPath string, onUnknown unknownHostFunc) (ssh.HostKeyCallback, error) {
	err := ensureKnownHostsFile(knownHostsPath)
	if err != nil {
		return nil, err
	}

	pinned, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create known hosts callback: %w", err)
	}

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		verifyErr := pinned(hostname, remote, key)
		if verifyErr == nil {
			return nil
		}

		if !isUnknownHost(verifyErr) {
			serverlogger.Error("Host key verification failed for %s: %v", hostname, verifyErr)

			return hostKeyMismatch(hostname, key, knownHostsPath, verifyErr)
		}

		return onUnknown(hostname, key)
	}, nil
}

// ensureKnownHostsFile creates the known_hosts file and its directory.
func ensureKnownHostsFile(knownHostsPath string) error {
	err := os.MkdirAll(filepath.Dir(knownHostsPath), sshDirPerm)
	if err != nil {
		return fmt.Errorf("failed to create known_hosts directory: %w", err)
	}

	// #nosec G304 -- known_hosts path derived from $HOME.
	file, err := os.OpenFile(knownHostsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, knownHostsPerm)
	if err != nil {
		return fmt.Errorf("failed to create known_hosts file: %w", err)
	}

	err = file.Close()
	if err != nil {
		return fmt.Errorf("failed to close known_hosts file: %w", err)
	}

	return nil
}

// isUnknownHost reports whether err means known_hosts has no entry for the
// host at all (as opposed to a mismatched, possibly hostile, key).
func isUnknownHost(err error) bool {
	var keyErr *knownhosts.KeyError

	return errors.As(err, &keyErr) && len(keyErr.Want) == 0
}

// hostKeyMismatch is the error for a host whose key is not the pinned one.
// It says how to check the new key, since the only safe fix is a person
// confirming it on the server.
func hostKeyMismatch(hostname string, key ssh.PublicKey, knownHostsPath string, cause error) error {
	return fmt.Errorf("%w: %s presented %s, which is not the key pinned in %s. Unless the server was "+
		"reinstalled or rekeyed, treat this as an attack and stop. Otherwise check the fingerprint on the "+
		"server (`sudo ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`), then remove the old entry with "+
		"`ssh-keygen -R %s -f %s` and connect again: %w",
		ErrHostKeyRejected, hostname, ssh.FingerprintSHA256(key), knownHostsPath,
		knownHostsHost(hostname), knownHostsPath, cause)
}

// knownHostsHost is how ssh-keygen -R names hostname: "[host]:port" for a
// port other than 22, the bare host otherwise.
func knownHostsHost(hostname string) string {
	return knownhosts.Normalize(hostname)
}

// refuseUnpinnedHost is the strict-mode policy with the default known_hosts
// file: an unknown host is an error.
func refuseUnpinnedHost(hostname string, key ssh.PublicKey) error {
	return refuseUnpinnedHostIn("~/.ssh/known_hosts")(hostname, key)
}

// refuseUnpinnedHostIn is the strict-mode policy: an unknown host is an
// error that says how to pin it in knownHostsPath.
func refuseUnpinnedHostIn(knownHostsPath string) unknownHostFunc {
	return func(hostname string, key ssh.PublicKey) error {
		fingerprint := ssh.FingerprintSHA256(key)

		serverlogger.Error("Refusing to connect to unknown host %s (%s): strict host-key checking is on "+
			"and the key is not pinned in known_hosts.", hostname, fingerprint)

		return fmt.Errorf("unknown host %s: %w: %w (%s). Check the fingerprint on the server "+
			"(`sudo ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`), then pin it in %s, e.g. "+
			"`ssh-keyscan -t ed25519 <host> >> %s` after comparing",
			hostname, ErrHostKeyRejected, errUnpinnedHostKey, fingerprint, knownHostsPath, knownHostsPath)
	}
}

// trustOnFirstUse returns the default policy: pin an unknown host's key in
// knownHostsPath and accept it.
func trustOnFirstUse(knownHostsPath string) unknownHostFunc {
	return func(hostname string, key ssh.PublicKey) error {
		// TOFU: trust on first use, but log loudly — this connection had zero
		// MITM protection. Operators can pin the key in known_hosts ahead of
		// time (or set NEXTDEPLOY_STRICT_HOST_KEY) to close the window.
		serverlogger.Warn("Trusting host %s on first use (%s) — this first connection is NOT protected against MITM. "+
			"Set NEXTDEPLOY_STRICT_HOST_KEY=1 to fail closed instead.", hostname, ssh.FingerprintSHA256(key))

		return appendLine(knownHostsPath, knownhosts.Line([]string{hostname}, key))
	}
}

func (*ServerStruct) BasicCaddySetup(_ context.Context, _ string, _ io.Writer) error {
	return nil
}

func (s *ServerStruct) ExecuteCommand(
	ctx context.Context, serverName, command string, stream io.Writer,
) (string, error) {
	return s.ExecuteCommandWithStdin(ctx, serverName, command, nil, stream)
}

func (s *ServerStruct) ExecuteCommandWithStdin(
	ctx context.Context, serverName, command string, stdin io.Reader, stream io.Writer,
) (string, error) {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return "", err
	}

	client.mu.Lock()
	defer client.mu.Unlock()

	session, err := client.Client.NewSession()
	if err != nil {
		return "", fmt.Errorf("failed to create session: %w", err)
	}
	defer closeQuietly("ssh session", session)

	output, err := runSession(ctx, session, command, stdin, stream)

	client.LastUsed = time.Now()

	if err != nil {
		return output, err
	}

	serverlogger.Debug("Executed command on %s: %s", serverName, command)

	return output, nil
}

// runSession runs command on session and returns its stdout. stdout and
// stderr are also mirrored to stream when it is non-nil.
func runSession(ctx context.Context, session *ssh.Session, command string, stdin io.Reader,
	stream io.Writer,
) (string, error) {
	err := attachStdin(session, stdin)
	if err != nil {
		return "", err
	}

	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("failed to get stdout pipe: %w", err)
	}

	stderrPipe, err := session.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("failed to get stderr pipe: %w", err)
	}

	// stdout and stderr are copied by two goroutines; serialize writes to the
	// caller's stream so a non-thread-safe writer is not raced.
	if stream != nil {
		stream = &lockedWriter{mu: sync.Mutex{}, writer: stream}
	}

	output := &bytes.Buffer{}

	// stderr is ALWAYS captured, even when the caller passes stream == nil to
	// collect stdout only. stdout is the result you parse; stderr is the
	// diagnosis you show a human. Discarding it (the old behavior) reduced
	// every remote failure to a bare "exited with status 1" with the daemon's
	// actual explanation thrown away.
	stderrTail := &tailBuffer{buf: nil, limit: stderrTailLimit}

	err = session.Start(command)
	if err != nil {
		return "", fmt.Errorf("failed to start command: %w", err)
	}

	var copyWG sync.WaitGroup

	copyWG.Go(func() { drain("stdout", teeTo(output, stream), stdoutPipe) })
	copyWG.Go(func() { drain("stderr", teeTo(stderrTail, stream), stderrPipe) })

	stopSignal := signalOnCancel(ctx, session)
	err = session.Wait()

	stopSignal()
	copyWG.Wait()

	if err != nil {
		return output.String(), commandError(err, stderrTail.String())
	}

	return output.String(), nil
}

// attachStdin streams stdin into the session when it is non-nil.
func attachStdin(session *ssh.Session, stdin io.Reader) error {
	if stdin == nil {
		return nil
	}

	stdinPipe, err := session.StdinPipe()
	if err != nil {
		return fmt.Errorf("failed to get stdin pipe: %w", err)
	}

	go feedStdin(stdinPipe, stdin)

	return nil
}

// feedStdin copies src into dst and closes dst so the remote sees EOF.
func feedStdin(dst io.WriteCloser, src io.Reader) {
	_, err := io.Copy(dst, src)
	if err != nil {
		serverlogger.Debug("copy stdin to remote: %v", err)
	}

	closeQuietly("remote stdin", dst)
}

// drain copies src into dst until EOF. Errors are logged, not returned: the
// command's exit status is the authoritative result.
func drain(name string, dst io.Writer, src io.Reader) {
	_, err := io.Copy(dst, src)
	if err != nil {
		serverlogger.Debug("copy remote %s: %v", name, err)
	}
}

// teeTo returns primary, or primary plus stream when stream is non-nil.
func teeTo(primary, stream io.Writer) io.Writer {
	if stream == nil {
		return primary
	}

	return io.MultiWriter(primary, stream)
}

// signaler is the part of *ssh.Session that signalOnCancel needs.
type signaler interface {
	Signal(sig ssh.Signal) error
}

// signalOnCancel sends SIGKILL to the remote process if ctx is canceled before
// the returned stop function is called. stop waits for the watcher to exit.
func signalOnCancel(ctx context.Context, target signaler) func() {
	done := make(chan struct{})

	var watcherWG sync.WaitGroup

	watcherWG.Go(func() {
		select {
		case <-ctx.Done():
			err := target.Signal(ssh.SIGKILL)
			if err != nil {
				serverlogger.Debug("send SIGKILL to remote command: %v", err)
			}
		case <-done:
		}
	})

	return func() {
		close(done)
		watcherWG.Wait()
	}
}

// commandError folds the remote process's own words into the error. An exit
// code alone is a dead end; exit code + stderr is the minimum viable diagnosis.
func commandError(err error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if msg != "" {
		return fmt.Errorf("command failed: %w: %s", err, msg)
	}

	return fmt.Errorf("command failed: %w", err)
}

// closeQuietly closes closer and logs any error other than io.EOF, which SSH
// sessions routinely return once the remote side has already closed.
func closeQuietly(what string, closer io.Closer) {
	err := closer.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		serverlogger.Debug("close %s: %v", what, err)
	}
}

// lockedWriter serializes writes to an underlying writer.
type lockedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (l *lockedWriter) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	written, err := l.writer.Write(data)
	if err != nil {
		return written, fmt.Errorf("write output stream: %w", err)
	}

	return written, nil
}

// tailBuffer is an io.Writer that retains only the last `limit` bytes written.
type tailBuffer struct {
	buf   []byte
	limit int
}

func (t *tailBuffer) Write(data []byte) (int, error) {
	written := len(data)
	if len(data) > t.limit {
		data = data[len(data)-t.limit:]
	}

	t.buf = append(t.buf, data...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = t.buf[over:]
	}

	return written, nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

func (s *ServerStruct) UploadFile(ctx context.Context, serverName, localPath, remotePath string) error {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return err
	}

	client.mu.Lock()
	defer client.mu.Unlock()

	err = ctx.Err()
	if err != nil {
		return fmt.Errorf("upload canceled before starting: %w", err)
	}

	// A canceled upload stops reading the local file, drains its in-flight
	// writes and removes the partial remote file over the live connection.
	// The connection is closed only if that takes longer than the grace,
	// e.g. when the network is gone.
	stopContextWatcher := closeOnContextCancellation(ctx, uploadCancelGrace, client.Client.Close)
	defer stopContextWatcher()

	err = client.upload(ctx, serverName, localPath, remotePath)
	if err != nil {
		return err
	}

	client.LastUsed = time.Now()

	serverlogger.Info("Uploaded %s to %s:%s (SFTP)", localPath, serverName, remotePath)

	return nil
}

// upload copies localPath to remotePath over SFTP. The caller holds c.mu.
func (c *SSHClient) upload(ctx context.Context, serverName, localPath, remotePath string) error {
	remoteDir := path.Dir(remotePath)
	serverlogger.Info("Preparing remote upload directory %s on %s", remoteDir, serverName)

	err := c.SFTPClient.MkdirAll(remoteDir)
	if err != nil {
		return fmt.Errorf("failed to create remote directory %s: %w", remoteDir, err)
	}

	// #nosec G304 -- local artifact path built by the CLI itself.
	localFile, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("failed to open local file: %w", err)
	}
	defer closeQuietly("local upload source", localFile)

	localInfo, err := localFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat local file: %w", err)
	}

	serverlogger.Info("Opening remote upload file %s on %s", remotePath, serverName)

	remoteFile, err := c.SFTPClient.OpenFile(remotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("failed to open remote file %s: %w", remotePath, err)
	}

	progress := &uploadProgressReader{
		source: contextReader{ctxErr: ctx.Err, reader: localFile},
		read:   atomic.Int64{},
	}
	stopProgress := startProgressReporter(serverName, &progress.read, localInfo.Size(), uploadProgressInterval)

	// ReadFromWithConcurrency keeps up to the client's max concurrent
	// requests (64) write packets in flight. io.Copy into the file sends one
	// 32 KiB write and waits for its reply before the next, which caps an
	// upload at 32 KiB per round trip.
	sent, copyErr := remoteFile.ReadFromWithConcurrency(progress, 0)
	if copyErr == nil {
		copyErr = verifyUploadSize(remoteFile.Stat, sent, localInfo.Size())
	}

	stopProgress()

	result := &uploadResult{
		localPath:  localPath,
		serverName: serverName,
		remotePath: remotePath,
		sent:       progress.read.Load(),
		total:      localInfo.Size(),
		copyErr:    copyErr,
		closeErr:   remoteFile.Close(),
	}

	return finishUpload(ctx, result, c.SFTPClient.Remove)
}

// verifyUploadSize fails an upload unless both the bytes read from the local
// file and the remote file's size equal the local size taken before the
// upload started. A local file that shrank or grew mid-upload, or a remote
// file the server stored short, is never reported as a finished tarball.
func verifyUploadSize(remoteStat func() (os.FileInfo, error), sent, localSize int64) error {
	if sent != localSize {
		return fmt.Errorf("%w: read %d bytes but the local file was %d bytes when the upload started; "+
			"did it change during the upload?", errUploadSizeMismatch, sent, localSize)
	}

	info, err := remoteStat()
	if err != nil {
		return fmt.Errorf("failed to stat uploaded file: %w", err)
	}

	if info.Size() != localSize {
		return fmt.Errorf("%w: remote file is %d bytes, local file is %d bytes",
			errUploadSizeMismatch, info.Size(), localSize)
	}

	return nil
}

// startProgressReporter logs upload progress every interval until the
// returned stop function is called. stop waits for the reporter to exit.
func startProgressReporter(serverName string, sent *atomic.Int64, total int64,
	interval time.Duration,
) func() {
	done := make(chan struct{})
	start := time.Now()

	var reporterWG sync.WaitGroup

	reporterWG.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				serverlogger.Info("Upload progress to %s: %s",
					serverName, formatUploadProgress(sent.Load(), total, time.Since(start)))
			case <-done:
				return
			}
		}
	})

	return func() {
		close(done)
		reporterWG.Wait()
	}
}

// uploadResult is everything finishUpload needs to decide an upload's outcome.
type uploadResult struct {
	copyErr    error
	closeErr   error
	localPath  string
	serverName string
	remotePath string
	// sent counts bytes handed to the SFTP client for sending; the server
	// may not have acknowledged all of them.
	sent  int64
	total int64
}

// finishUpload turns the copy and close results into the upload's error.
// An upload that did not complete has its remote file removed: writes are
// sent concurrently and can land out of order, so a partial file may have
// holes anywhere and must never be mistaken for a finished tarball. When the
// removal fails too, e.g. because a dead network forced the connection
// closed, the error wraps ErrPartialUploadLeft and names the file left behind.
func finishUpload(ctx context.Context, res *uploadResult, remove func(string) error) error {
	var failure error

	ctxErr := ctx.Err()

	switch {
	case ctxErr != nil:
		failure = errors.Join(
			fmt.Errorf("upload canceled after %d/%d bytes sent: %w", res.sent, res.total, ctxErr),
			res.copyErr, res.closeErr)
	case res.copyErr != nil:
		failure = errors.Join(
			fmt.Errorf("failed to upload %s to %s:%s: %w", res.localPath, res.serverName, res.remotePath, res.copyErr),
			res.closeErr)
	case res.closeErr != nil:
		failure = fmt.Errorf("failed to close remote file %s: %w", res.remotePath, res.closeErr)
	default:
		return nil
	}

	removeErr := remove(res.remotePath)
	if removeErr != nil {
		removeErr = fmt.Errorf("%w: the partial file remains at %s:%s because removing it failed: %w",
			ErrPartialUploadLeft, res.serverName, res.remotePath, removeErr)
	}

	return errors.Join(failure, removeErr)
}

// uploadProgressReader counts the bytes read from the local file. The SFTP
// file pulls from it to fill write packets, so the count runs ahead of the
// server's acknowledgements by at most the in-flight window.
type uploadProgressReader struct {
	source contextReader
	read   atomic.Int64
}

func (r *uploadProgressReader) Read(data []byte) (int, error) {
	read, err := r.source.Read(data)
	r.read.Add(int64(read))

	// contextReader already wraps real errors and returns io.EOF bare,
	// which the caller compares against.
	return read, err
}

// formatUploadProgress renders bytes sent, percent, average rate and ETA.
func formatUploadProgress(sent, total int64, elapsed time.Duration) string {
	rate := 0.0
	if elapsed > 0 {
		rate = float64(sent) / elapsed.Seconds()
	}

	eta := "unknown"
	if rate > 0 && total >= sent {
		eta = time.Duration(float64(total-sent) / rate * float64(time.Second)).Round(time.Second).String()
	}

	return fmt.Sprintf("%d/%d bytes (%.0f%%), %.1f MB/s, ETA %s",
		sent, total, uploadPercent(sent, total), rate/bytesPerMB, eta)
}

func uploadPercent(written, total int64) float64 {
	if total <= 0 {
		return 0
	}

	return float64(written) / float64(total) * percentScale
}

// closeOnContextCancellation closes the connection once ctx is done and
// grace has then passed without the returned stop function being called;
// a zero grace closes it as soon as ctx is done. stop waits for the watcher.
func closeOnContextCancellation(ctx context.Context, grace time.Duration, closeConn func() error) func() {
	done := make(chan struct{})

	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)

		select {
		case <-ctx.Done():
		case <-done:
			return
		}

		if grace > 0 {
			timer := time.NewTimer(grace)
			defer timer.Stop()

			select {
			case <-timer.C:
			case <-done:
				return
			}
		}

		err := closeConn()
		if err != nil {
			serverlogger.Debug("close connection after cancellation: %v", err)
		}
	}()

	return func() {
		close(done)
		<-watcherDone
	}
}

// contextReader stops a copy once its context is done. It holds ctx.Err
// rather than the context itself, so no Context is stored in a struct.
type contextReader struct {
	ctxErr func() error
	reader io.Reader
}

func (r contextReader) Read(data []byte) (int, error) {
	err := r.ctxErr()
	if err != nil {
		return 0, fmt.Errorf("copy interrupted: %w", err)
	}

	read, err := r.reader.Read(data)

	switch {
	case err == nil:
		return read, nil
	case errors.Is(err, io.EOF):
		// io.Copy compares against io.EOF with ==, so it must not be wrapped.
		return read, io.EOF
	default:
		return read, fmt.Errorf("read copy source: %w", err)
	}
}

func (s *ServerStruct) DownloadFile(ctx context.Context, serverName, remotePath, localPath string) (err error) {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return err
	}

	client.mu.Lock()
	defer client.mu.Unlock()

	err = ctx.Err()
	if err != nil {
		return fmt.Errorf("download canceled before starting: %w", err)
	}

	// Cancellation closes the connection at once, which unblocks the
	// SFTP transfer, instead of wrapping the source in a reader that checks
	// ctx. Wrapping would hide sftp.File.WriteTo, the concurrent pipelined
	// download path, and fall back to one round trip per 32 KiB read.
	stopContextWatcher := closeOnContextCancellation(ctx, 0, client.Client.Close)
	defer stopContextWatcher()

	remoteFile, err := client.SFTPClient.Open(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %w", err)
	}
	defer closeQuietly("remote download source", remoteFile)

	err = downloadToFile(ctx, remoteFile, localPath)
	if err != nil {
		return err
	}

	client.LastUsed = time.Now()

	serverlogger.Info("Downloaded %s:%s to %s", serverName, remotePath, localPath)

	return nil
}

// downloadToFile copies src into a temp file beside localPath and renames it
// into place only after a complete copy, so a failed or canceled download
// never leaves a partial file at localPath nor clobbers one already there.
// Otherwise it behaves like writing to localPath with os.Create did:
//   - a localPath that is a symlink is written through, so the link stays
//     and its target gets the download;
//   - an existing file keeps its mode, and a new file gets downloadFilePerm.
//
// The temp file is synced before the rename, so a crash cannot leave
// localPath renamed onto data that never reached the disk.
func downloadToFile(ctx context.Context, src io.Reader, localPath string) (err error) {
	destPath, mode, err := downloadDestination(localPath)
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), "."+filepath.Base(destPath)+".partial-*")
	if err != nil {
		return fmt.Errorf("failed to create local file: %w", err)
	}

	tmpPath := tmpFile.Name()

	defer func() {
		if err == nil {
			return
		}

		removeErr := os.Remove(tmpPath)
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("failed to remove partial download %s: %w", tmpPath, removeErr))
		}
	}()

	writeErr := copyDownload(ctx, tmpFile, src)
	if writeErr == nil {
		writeErr = finalizeDownload(tmpFile, mode)
	}

	closeErr := tmpFile.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("failed to close local file: %w", closeErr)
	}

	err = errors.Join(writeErr, closeErr)
	if err != nil {
		return err
	}

	err = os.Rename(tmpPath, destPath)
	if err != nil {
		return fmt.Errorf("failed to move download into place: %w", err)
	}

	return nil
}

// downloadDestination resolves localPath through any symlinks to the file a
// download writes, and returns the mode that file gets.
func downloadDestination(localPath string) (destPath string, mode fs.FileMode, err error) {
	destPath, err = resolveSymlinks(localPath)
	if err != nil {
		return "", 0, fmt.Errorf("failed to resolve download destination: %w", err)
	}

	mode, err = downloadMode(destPath)
	if err != nil {
		return "", 0, err
	}

	return destPath, mode, nil
}

// finalizeDownload gives a complete download its final mode and flushes it
// to disk.
func finalizeDownload(file *os.File, mode fs.FileMode) error {
	err := file.Chmod(mode)
	if err != nil {
		return fmt.Errorf("failed to set download mode: %w", err)
	}

	err = file.Sync()
	if err != nil {
		return fmt.Errorf("failed to sync local file: %w", err)
	}

	return nil
}

// downloadMode is the mode a download to destPath gets: the mode of the
// regular file already there, else downloadFilePerm.
func downloadMode(destPath string) (fs.FileMode, error) {
	info, err := os.Stat(destPath)

	switch {
	case err == nil && info.Mode().IsRegular():
		return info.Mode().Perm(), nil
	case err == nil, errors.Is(err, fs.ErrNotExist):
		// Not a regular file (e.g. a directory): the rename reports it.
		return downloadFilePerm, nil
	default:
		return 0, fmt.Errorf("failed to stat download destination: %w", err)
	}
}

// resolveSymlinks follows name while it is a symlink and returns the path it
// ends at, which need not exist: os.Create through a dangling symlink creates
// its target, and so does a download.
func resolveSymlinks(name string) (string, error) {
	current := name

	for range maxSymlinkHops {
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			return current, nil
		}

		if err != nil {
			return "", fmt.Errorf("stat %s: %w", current, err)
		}

		if info.Mode()&fs.ModeSymlink == 0 {
			return current, nil
		}

		target, err := os.Readlink(current)
		if err != nil {
			return "", fmt.Errorf("read symlink %s: %w", current, err)
		}

		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}

		current = target
	}

	return "", fmt.Errorf("%w: %s", errTooManySymlinks, name)
}

// copyDownload copies src to dst with io.Copy, so a src that implements
// io.WriterTo (sftp.File does) keeps its fast path. Cancellation is enforced
// by the caller closing the connection; a copy that fails or finishes after
// ctx is done reports ctx's error, so a partial file is never a success.
func copyDownload(ctx context.Context, dst io.Writer, src io.Reader) error {
	_, err := io.Copy(dst, src)

	ctxErr := ctx.Err()
	if ctxErr != nil {
		return fmt.Errorf("download interrupted: %w", errors.Join(ctxErr, err))
	}

	if err != nil {
		return fmt.Errorf("failed to copy file: %w", err)
	}

	return nil
}

func (s *ServerStruct) PingServer(serverName string) error {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return err
	}

	client.mu.Lock()
	defer client.mu.Unlock()

	session, err := client.Client.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}
	defer closeQuietly("ping session", session)

	_, err = session.CombinedOutput("echo ping")
	if err != nil {
		return fmt.Errorf("ping failed: %w", err)
	}

	client.LastUsed = time.Now()

	return nil
}

func (s *ServerStruct) CloseSSHConnection() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	errs := make([]error, 0, len(s.sshClients))

	for name, client := range s.sshClients {
		client.mu.Lock()
		errs = append(errs, client.closeConnections(name)...)
		client.mu.Unlock()
		delete(s.sshClients, name)
	}

	if len(errs) > 0 {
		return fmt.Errorf("%w: %w", errCloseConnections, errors.Join(errs...))
	}

	return nil
}

func (s *ServerStruct) Reconnect(serverName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.config == nil {
		return errConfigNotLoaded
	}

	var serverCfg *config.ServerConfig

	for i := range s.config.Servers {
		if s.config.Servers[i].Name == serverName {
			serverCfg = &s.config.Servers[i]

			break
		}
	}

	if serverCfg == nil {
		return fmt.Errorf("%w for %s", errServerConfigMissing, serverName)
	}

	oldClient, ok := s.sshClients[serverName]
	if ok {
		oldClient.mu.Lock()

		for _, closeErr := range oldClient.closeConnections(serverName) {
			serverlogger.Debug("closing stale connection: %v", closeErr)
		}

		oldClient.mu.Unlock()
	}

	client, err := connectSSH(serverCfg)
	if err != nil {
		return fmt.Errorf("failed to reconnect to %s: %w", serverName, err)
	}

	s.sshClients[serverName] = client
	serverlogger.Info("Reconnected to server %s", serverName)

	return nil
}

func (s *ServerStruct) ListServers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	servers := make([]string, 0, len(s.sshClients))
	for name := range s.sshClients {
		servers = append(servers, name)
	}

	return servers
}

// GetServerStatus probes serverName and describes its state. A failed probe
// is reported in the status text (with its cause), not as an error; the
// error is only for a server that was never connected.
func (s *ServerStruct) GetServerStatus(ctx context.Context, serverName string, stream io.Writer) (string, error) {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return "", err
	}

	// canOpenSession releases client.mu before ExecuteCommand takes it again;
	// holding it across both calls deadlocked (sync.Mutex is not reentrant).
	if !client.canOpenSession() {
		return "disconnected", nil
	}

	uptime, probeErr := s.ExecuteCommand(ctx, serverName, "uptime", stream)

	return probeStatus(uptime, probeErr), nil
}

// probeStatus describes a connected server from its uptime probe. A failed
// probe is part of the status, with its cause, rather than an error.
func probeStatus(uptime string, probeErr error) string {
	if probeErr != nil {
		return "connected but command failed: " + probeErr.Error()
	}

	return fmt.Sprintf("connected (uptime: %s)", uptime)
}

func (s *ServerStruct) getSSHClient(serverName string) (*SSHClient, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	client, ok := s.sshClients[serverName]
	if !ok {
		return nil, fmt.Errorf("server %s %w", serverName, errServerNotConnected)
	}

	return client, nil
}

// canOpenSession reports whether a new session can be opened on the client.
func (c *SSHClient) canOpenSession() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	session, err := c.Client.NewSession()
	if err != nil {
		return false
	}

	closeQuietly("status probe session", session)

	return true
}

// closeConnections closes the SFTP and SSH clients, returning one error per
// failed close. The caller holds c.mu when the client is shared.
func (c *SSHClient) closeConnections(name string) []error {
	var errs []error

	if c.SFTPClient != nil {
		err := c.SFTPClient.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("error closing SFTP client for %s: %w", name, err))
		}
	}

	if c.Client != nil {
		err := c.Client.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("error closing SSH client for %s: %w", name, err))
		}
	}

	return errs
}
