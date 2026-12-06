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
	sshCipher              = "chacha20-poly1305@openssh.com"
	sshDirPerm             = 0o700
	knownHostsPerm         = 0o600
	maxHostnameLen         = 253
	maxHostnameLabelLen    = 63
	uploadProgressInterval = 5 * time.Second
	percentScale           = 100
	keyscanBinary          = "ssh-keyscan"
	strictHostKeyEnv       = "NEXTDEPLOY_STRICT_HOST_KEY"

	// stderrTailLimit caps the retained stderr per command. A streaming command
	// (`logs -f`) can emit stderr for hours, so keep only the tail — the failure
	// message is at the end, and an unbounded buffer would be a leak.
	stderrTailLimit = 8 << 10
)

var (
	errNoServersLoaded       = errors.New("the server configuration is not loaded or no servers configured")
	errNoServers             = errors.New("no servers configured")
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
)

type ServerStruct struct {
	config     *config.NextDeployConfig
	sshClients map[string]*SSHClient
	mu         sync.RWMutex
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
		mu:         sync.RWMutex{},
	}

	for _, opt := range opts {
		err := opt(serverStruct)
		if err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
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

func WithSSH() ServerOption {
	return func(serverStruct *ServerStruct) error {
		if serverStruct.config == nil || len(serverStruct.config.Servers) == 0 {
			return errNoServersLoaded
		}

		err := config.ValidateServers(serverStruct.config.Servers)
		if err != nil {
			return fmt.Errorf("invalid server configuration: %w", err)
		}

		serverlogger.Info("The config.Servers value at with withssh function is :%v", serverStruct.config.Servers)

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

func (s *ServerStruct) GetDeploymentServer() (string, error) {
	if s.config == nil || len(s.config.Servers) == 0 {
		return "", errNoServers
	}

	first := &s.config.Servers[0]

	err := config.ValidateServerConfig(first)
	if err != nil {
		return "", fmt.Errorf("invalid deployment server: %w", err)
	}

	client, err := connectSSH(first)
	if err != nil {
		return "", fmt.Errorf("failed to connect to deployment server %s (%s): %w",
			first.Name, first.Host, err)
	}

	// The connection is only a reachability probe; close it rather than leak it.
	for _, closeErr := range client.closeConnections(first.Name) {
		serverlogger.Debug("closing probe connection: %v", closeErr)
	}

	return first.Name, nil
}

// ServerHost returns the network address configured for the named server.
//
// GetDeploymentServer deliberately returns the server's NAME — that is the key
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

func connectSSH(cfg *config.ServerConfig) (*SSHClient, error) {
	err := config.ValidateServerConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid server config: %w", err)
	}

	authMethods, err := getAuthMethods(cfg)
	if err != nil {
		return nil, err
	}

	hostKeyCallback, err := getHostKeyCallback()
	if err != nil {
		return nil, err
	}

	sshConfig := newClientConfig(cfg.Username, authMethods, hostKeyCallback)

	client, err := ssh.Dial("tcp", sshAddr(cfg), sshConfig)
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

// newClientConfig builds the hardened SSH client configuration.
func newClientConfig(user string, auth []ssh.AuthMethod, hostKeyCallback ssh.HostKeyCallback) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         sshDialTimeout,
		Config: ssh.Config{
			KeyExchanges: []string{sshKeyExchange},
			Ciphers:      []string{sshCipher},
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
		onUnknown = refuseUnpinnedHost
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

			return verifyErr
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

// refuseUnpinnedHost is the strict-mode policy: an unknown host is an error.
func refuseUnpinnedHost(hostname string, key ssh.PublicKey) error {
	fingerprint := ssh.FingerprintSHA256(key)

	serverlogger.Error("Refusing to connect to unknown host %s (%s): strict host-key checking is on "+
		"and the key is not pinned in known_hosts.", hostname, fingerprint)

	return fmt.Errorf("unknown host %s: %w (%s)", hostname, errUnpinnedHostKey, fingerprint)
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

	stopContextWatcher := closeOnContextCancellation(ctx, client.Client.Close)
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

	progress := &uploadProgressWriter{writer: remoteFile, written: atomic.Int64{}}
	stopProgress := startProgressReporter(serverName, progress, localInfo.Size(), uploadProgressInterval)

	_, copyErr := io.Copy(progress, contextReader{ctxErr: ctx.Err, reader: localFile})

	stopProgress()

	result := &uploadResult{
		localPath:  localPath,
		serverName: serverName,
		remotePath: remotePath,
		written:    progress.written.Load(),
		total:      localInfo.Size(),
		copyErr:    copyErr,
		closeErr:   remoteFile.Close(),
	}

	return finishUpload(ctx, result, c.SFTPClient.Remove)
}

// startProgressReporter logs upload progress every interval until the
// returned stop function is called. stop waits for the reporter to exit.
func startProgressReporter(serverName string, progress *uploadProgressWriter, total int64,
	interval time.Duration,
) func() {
	done := make(chan struct{})

	var reporterWG sync.WaitGroup

	reporterWG.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				written := progress.written.Load()
				serverlogger.Info("Upload progress to %s: %d/%d bytes (%.0f%%)",
					serverName, written, total, uploadPercent(written, total))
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
	written    int64
	total      int64
}

// finishUpload turns the copy and close results into the upload's error,
// removing a partial remote file when the upload did not complete.
func finishUpload(ctx context.Context, res *uploadResult, remove func(string) error) error {
	if res.copyErr != nil {
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return errors.Join(
				fmt.Errorf("upload canceled after %d/%d bytes: %w", res.written, res.total, ctxErr),
				res.copyErr,
			)
		}

		removeErr := remove(res.remotePath)

		return errors.Join(
			fmt.Errorf("failed to upload %s to %s:%s: %w", res.localPath, res.serverName, res.remotePath, res.copyErr),
			res.closeErr, removeErr)
	}

	if res.closeErr != nil {
		return fmt.Errorf("failed to close remote file %s: %w", res.remotePath, res.closeErr)
	}

	ctxErr := ctx.Err()
	if ctxErr != nil {
		removeErr := remove(res.remotePath)

		return errors.Join(fmt.Errorf("upload canceled: %w", ctxErr), removeErr)
	}

	return nil
}

type uploadProgressWriter struct {
	writer  io.Writer
	written atomic.Int64
}

func (w *uploadProgressWriter) Write(data []byte) (int, error) {
	written, err := w.writer.Write(data)
	w.written.Add(int64(written))

	if err != nil {
		return written, fmt.Errorf("write remote file: %w", err)
	}

	return written, nil
}

func uploadPercent(written, total int64) float64 {
	if total <= 0 {
		return 0
	}

	return float64(written) / float64(total) * percentScale
}

func closeOnContextCancellation(ctx context.Context, closeConn func() error) func() {
	done := make(chan struct{})

	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)

		select {
		case <-ctx.Done():
			err := closeConn()
			if err != nil {
				serverlogger.Debug("close connection after cancellation: %v", err)
			}
		case <-done:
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

	// Like UploadFile: cancellation closes the connection, which unblocks the
	// SFTP transfer, instead of wrapping the source in a reader that checks
	// ctx. Wrapping would hide sftp.File.WriteTo, the concurrent pipelined
	// download path, and fall back to one round trip per 32 KiB read.
	stopContextWatcher := closeOnContextCancellation(ctx, client.Client.Close)
	defer stopContextWatcher()

	remoteFile, err := client.SFTPClient.Open(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %w", err)
	}
	defer closeQuietly("remote download source", remoteFile)

	// #nosec G304 -- destination chosen by the CLI caller.
	localFile, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("failed to create local file: %w", err)
	}

	defer func() {
		closeErr := localFile.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to close local file: %w", closeErr))
		}
	}()

	err = copyDownload(ctx, localFile, remoteFile)
	if err != nil {
		return err
	}

	client.LastUsed = time.Now()

	serverlogger.Info("Downloaded %s:%s to %s", serverName, remotePath, localPath)

	return nil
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
