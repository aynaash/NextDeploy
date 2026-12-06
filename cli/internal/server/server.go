// Package server handles vps deployemtn and connections.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

var serverlogger = shared.PackageLogger("Server", "🅱)SERVERLOGGER")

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
	s := &ServerStruct{
		sshClients: make(map[string]*SSHClient),
	}

	for _, opt := range opts {
		err := opt(s)
		if err != nil {
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}

	return s, nil
}

func WithConfig() ServerOption {
	return func(s *ServerStruct) error {
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("failed to load configuration: %w", err)
		}

		s.config = cfg

		serverlogger.Info("Configuration loaded successfully")

		return nil
	}
}

func WithDaemon() ServerOption {
	return func(s *ServerStruct) error {
		serverlogger.Debug("Writing NextDeploy Agent connection here")

		return nil
	}
}

func WithSSH() ServerOption {
	return func(s *ServerStruct) error {
		if s.config == nil || len(s.config.Servers) == 0 {
			return errors.New("the server configuration is not loaded or no servers configured")
		}

		err := config.ValidateServers(s.config.Servers)
		if err != nil {
			return err
		}

		s.mu.Lock()
		defer s.mu.Unlock()

		var wg sync.WaitGroup

		errChan := make(chan error, len(s.config.Servers))
		serverlogger.Info("The config.Servers value at with withssh function is :%v", s.config.Servers)

		for _, serverCfg := range s.config.Servers {
			wg.Add(1)
			go func(cfg config.ServerConfig) {
				defer wg.Done()

				client, err := connectSSH(cfg)
				if err != nil {
					errChan <- fmt.Errorf("server %s: %w", cfg.Name, err)

					return
				}

				s.sshClients[cfg.Name] = client
				serverlogger.Info("Successfully connected to server %s (%s)", cfg.Name, cfg.Host)
			}(serverCfg)
		}

		wg.Wait()
		close(errChan)

		var errs []error
		for err := range errChan {
			errs = append(errs, err)
		}

		if len(errs) > 0 {
			serverlogger.Debug("errs look like this %s:", errs)

			return fmt.Errorf("failed to connect to some servers: %v", errs)
		}

		return nil
	}
}

func (s *ServerStruct) GetDeploymentServer() (string, error) {
	if s.config == nil || len(s.config.Servers) == 0 {
		return "", errors.New("no servers configured")
	}

	first := s.config.Servers[0]
	if err := config.ValidateServerConfig(first); err != nil {
		return "", err
	}

	_, err := connectSSH(first)
	if err != nil {
		return "", fmt.Errorf("failed to connect to deployment server %s (%s): %w",
			first.Name, first.Host, err)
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
		return "", errors.New("no configuration loaded")
	}

	for _, srv := range s.config.Servers {
		if srv.Name != name {
			continue
		}

		err := config.ValidateServerConfig(srv)
		if err != nil {
			return "", err
		}

		return srv.Host, nil
	}

	return "", fmt.Errorf("server %q not found in nextdeploy.yml", name)
}

func AddHostToKnownHosts(ip, knownHostsPath string) error {
	if net.ParseIP(ip) == nil && !isValidHostname(ip) {
		return fmt.Errorf("invalid IP address or hostname: %s", ip)
	}

	if knownHostsPath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("failed to get home directory: %w", err)
		}

		knownHostsPath = filepath.Join(home, ".ssh", "known_hosts")
	}

	sshDir := filepath.Dir(knownHostsPath)
	if _, err := os.Stat(sshDir); os.IsNotExist(err) {
		err := os.Mkdir(sshDir, 0o700)
		if err != nil {
			return fmt.Errorf("failed to create .ssh directory: %w", err)
		}
	}

	// #nosec G204
	cmd := exec.Command("ssh-keyscan", ip)

	var out bytes.Buffer

	cmd.Stdout = &out

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("ssh-keyscan failed: %w", err)
	}

	hostKey := strings.TrimSpace(out.String())
	if hostKey == "" {
		return fmt.Errorf("no host key returned for %s", ip)
	}

	// #nosec G304
	f, err := os.OpenFile(knownHostsPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("failed to open known_hosts file: %w", err)
	}
	defer f.Close()

	if _, err := f.WriteString(hostKey + "\n"); err != nil {
		return fmt.Errorf("failed to write to known_hosts file: %w", err)
	}

	return nil
}

func isValidHostname(hostname string) bool {
	if len(hostname) > 253 {
		return false
	}

	for part := range strings.SplitSeq(hostname, ".") {
		if len(part) > 63 {
			return false
		}
	}

	return true
}

func connectSSH(cfg config.ServerConfig) (*SSHClient, error) {
	if err := config.ValidateServerConfig(cfg); err != nil {
		return nil, err
	}

	if cfg.Port == 0 {
		cfg.Port = 22
	}

	authMethods, err := getAuthMethods(cfg)
	if err != nil {
		return nil, err
	}

	hostKeyCallback, err := getHostKeyCallback()
	if err != nil {
		return nil, err
	}

	sshConfig := &ssh.ClientConfig{
		User:            cfg.Username,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
		Timeout:         15 * time.Second,
		Config: ssh.Config{
			KeyExchanges: []string{"curve25519-sha256@libssh.org"},
			Ciphers:      []string{"chacha20-poly1305@openssh.com"},
		},
	}

	if len(authMethods) == 0 {
		sshConfig.Auth = []ssh.AuthMethod{authMethods[0]}
	}

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)

	client, err := ssh.Dial("tcp", addr, sshConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to dial: %w", err)
	}

	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		_ = client.Close()

		return nil, fmt.Errorf("failed to create SFTP client: %w", err)
	}

	return &SSHClient{
		Client:     client,
		Config:     sshConfig,
		SFTPClient: sftpClient,
		LastUsed:   time.Now(),
	}, nil
}

func getAuthMethods(cfg config.ServerConfig) ([]ssh.AuthMethod, error) {
	var authMethods []ssh.AuthMethod

	if cfg.KeyPath == "" {
		return nil, fmt.Errorf("no SSH key path provided for server %s", cfg.Name)
	}

	expandedPath := cfg.KeyPath
	if strings.HasPrefix(expandedPath, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to get user home directory: %w", err)
		}

		expandedPath = filepath.Join(home, expandedPath[1:])
	}

	expandedPath = os.ExpandEnv(expandedPath)

	serverlogger.Debug("Key path resolution: %s -> %s", cfg.KeyPath, expandedPath)

	// #nosec G304
	key, err := os.ReadFile(expandedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read SSH key file %s (resolved to %s): %w",
			cfg.KeyPath, expandedPath, err)
	}

	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		passphraseMissingError := &ssh.PassphraseMissingError{}
		if errors.As(err, &passphraseMissingError) {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(cfg.KeyPassphrase))
			if err != nil {
				return nil, fmt.Errorf("failed to parse SSH private key with passphrase: %w", err)
			}
		} else {
			return nil, fmt.Errorf("failed to parse SSH private key: %w", err)
		}
	}

	authMethods = append(authMethods, ssh.PublicKeys(signer))

	if cfg.Password != "" {
		authMethods = append(authMethods, ssh.Password(cfg.Password))
	}

	if len(authMethods) == 0 {
		return nil, fmt.Errorf("no authentication methods provided for server %s", cfg.Name)
	}

	return authMethods, nil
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
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get user home directory: %w", err)
	}

	knownHostsPath := filepath.Join(home, ".ssh", "known_hosts")

	err = os.MkdirAll(filepath.Dir(knownHostsPath), 0o700)
	if err != nil {
		return nil, err
	}
	// #nosec G304
	f, err := os.OpenFile(knownHostsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}

	_ = f.Close()

	initialCallback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return nil, fmt.Errorf("failed to create known hosts callback: %w", err)
	}

	// Strict mode (NEXTDEPLOY_STRICT_HOST_KEY truthy) disables trust-on-first-use
	// and fails closed on any unknown host. Intended for CI, where known_hosts is
	// fresh every run, so *every* connection is a first connection and blind TOFU
	// means host verification effectively never happens. Off by default to keep
	// interactive first deploys ergonomic.
	strict := isTruthyEnv(os.Getenv("NEXTDEPLOY_STRICT_HOST_KEY"))

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := initialCallback(hostname, remote, key)
		if err != nil {
			var keyErr *knownhosts.KeyError
			if errors.As(err, &keyErr) && len(keyErr.Want) == 0 {
				// Unknown host (no entry in known_hosts).
				fingerprint := ssh.FingerprintSHA256(key)
				if strict {
					serverlogger.Error("Refusing to connect to unknown host %s (%s): strict host-key checking is on and the key is not pinned in known_hosts.", hostname, fingerprint)

					return fmt.Errorf("unknown host %s: strict host-key checking rejected an unpinned key (%s)", hostname, fingerprint)
				}
				// TOFU: trust on first use, but log loudly — this connection had
				// zero MITM protection. Operators can pin %s in known_hosts ahead
				// of time (or set NEXTDEPLOY_STRICT_HOST_KEY) to close the window.
				serverlogger.Warn("Trusting host %s on first use (%s) — this first connection is NOT protected against MITM. Set NEXTDEPLOY_STRICT_HOST_KEY=1 to fail closed instead.", hostname, fingerprint)
				// #nosec G304
				f, err = os.OpenFile(knownHostsPath, os.O_APPEND|os.O_WRONLY, 0o600)
				if err != nil {
					return err
				}
				defer f.Close()

				knownHostsLine := knownhosts.Line([]string{hostname}, key)

				_, err = f.WriteString(knownHostsLine + "\n")
				if err != nil {
					return err
				}

				return nil
			}

			serverlogger.Error("Host key verification failed for %s: %v", hostname, err)

			return err
		}

		return nil
	}, nil
}

func (s *ServerStruct) BasicCaddySetup(ctx context.Context, serverName string, stream io.Writer) error {
	return nil
}

func (s *ServerStruct) ExecuteCommand(ctx context.Context, serverName, command string, stream io.Writer) (string, error) {
	return s.ExecuteCommandWithStdin(ctx, serverName, command, nil, stream)
}

func (s *ServerStruct) ExecuteCommandWithStdin(ctx context.Context, serverName, command string, stdin io.Reader, stream io.Writer) (string, error) {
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
	defer session.Close()

	if stdin != nil {
		var stdinPipe io.WriteCloser

		stdinPipe, err = session.StdinPipe()
		if err != nil {
			return "", fmt.Errorf("failed to get stdin pipe: %w", err)
		}

		go func() {
			defer stdinPipe.Close()

			_, _ = io.Copy(stdinPipe, stdin)
		}()
	}

	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("failed to get stdout pipe: %w", err)
	}

	stderrPipe, err := session.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("failed to get stderr pipe: %w", err)
	}

	output := &bytes.Buffer{}

	var stdoutWriters []io.Writer

	stdoutWriters = append(stdoutWriters, output)
	if stream != nil {
		stdoutWriters = append(stdoutWriters, stream)
	}

	stdoutMulti := io.MultiWriter(stdoutWriters...)

	// stderr is ALWAYS captured, even when the caller passes stream == nil to
	// collect stdout only. stdout is the result you parse; stderr is the
	// diagnosis you show a human. Discarding it (the old behavior) reduced
	// every remote failure to a bare "exited with status 1" with the daemon's
	// actual explanation thrown away.
	stderrTail := &tailBuffer{limit: stderrTailLimit}

	stderrWriters := []io.Writer{stderrTail}
	if stream != nil {
		stderrWriters = append(stderrWriters, stream)
	}

	stderrMulti := io.MultiWriter(stderrWriters...)

	err = session.Start(command)
	if err != nil {
		return "", fmt.Errorf("failed to start command: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()

		_, _ = io.Copy(stdoutMulti, stdoutPipe)
	}()

	go func() {
		defer wg.Done()

		_, _ = io.Copy(stderrMulti, stderrPipe)
	}()

	done := make(chan struct{})

	go func() {
		select {
		case <-ctx.Done():
			_ = session.Signal(ssh.SIGKILL)
		case <-done:
		}
	}()

	err = session.Wait()

	close(done)
	wg.Wait()

	client.LastUsed = time.Now()

	if err != nil {
		// Fold the remote process's own words into the error. An exit code alone
		// is a dead end; exit code + stderr is the minimum viable diagnosis.
		if msg := strings.TrimSpace(stderrTail.String()); msg != "" {
			return output.String(), fmt.Errorf("command failed: %w: %s", err, msg)
		}

		return output.String(), fmt.Errorf("command failed: %w", err)
	}

	serverlogger.Debug("Executed command on %s: %s", serverName, command)

	return output.String(), nil
}

// stderrTailLimit caps the retained stderr per command. A streaming command
// (`logs -f`) can emit stderr for hours, so keep only the tail — the failure
// message is at the end, and an unbounded buffer would be a leak.
const stderrTailLimit = 8 << 10

// tailBuffer is an io.Writer that retains only the last `limit` bytes written.
type tailBuffer struct {
	buf   []byte
	limit int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > t.limit {
		p = p[len(p)-t.limit:]
	}

	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = t.buf[over:]
	}

	return n, nil
}

func (t *tailBuffer) String() string { return string(t.buf) }

func (s *ServerStruct) UploadFile(ctx context.Context, serverName, localPath, remotePath string) error {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return err
	}

	client.mu.Lock()
	defer client.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("upload canceled before starting: %w", err)
	}

	stopContextWatcher := closeOnContextCancellation(ctx, client.Client.Close)
	defer stopContextWatcher()

	remoteDir := filepath.Dir(remotePath)
	serverlogger.Info("Preparing remote upload directory %s on %s", remoteDir, serverName)

	if err := client.SFTPClient.MkdirAll(remoteDir); err != nil {
		return fmt.Errorf("failed to create remote directory %s: %w", remoteDir, err)
	}

	// #nosec G304
	localFile, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("failed to open local file: %w", err)
	}
	defer localFile.Close()

	localInfo, err := localFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat local file: %w", err)
	}

	serverlogger.Info("Opening remote upload file %s on %s", remotePath, serverName)

	remoteFile, err := client.SFTPClient.OpenFile(remotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("failed to open remote file %s: %w", remotePath, err)
	}

	progress := &uploadProgressWriter{writer: remoteFile}
	progressDone := make(chan struct{})

	var progressWG sync.WaitGroup

	progressWG.Go(func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				written := progress.written.Load()
				serverlogger.Info("Upload progress to %s: %d/%d bytes (%.0f%%)",
					serverName, written, localInfo.Size(), uploadPercent(written, localInfo.Size()))
			case <-progressDone:
				return
			}
		}
	})

	_, copyErr := io.Copy(progress, contextReader{ctx: ctx, reader: localFile})

	close(progressDone)
	progressWG.Wait()

	closeErr := remoteFile.Close()

	if copyErr != nil {
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return errors.Join(
				fmt.Errorf("upload canceled after %d/%d bytes: %w", progress.written.Load(), localInfo.Size(), ctxErr),
				copyErr,
			)
		}

		removeErr := client.SFTPClient.Remove(remotePath)

		return errors.Join(fmt.Errorf("failed to upload %s to %s:%s: %w", localPath, serverName, remotePath, copyErr),
			closeErr, removeErr)
	}

	if closeErr != nil {
		return fmt.Errorf("failed to close remote file %s: %w", remotePath, closeErr)
	}

	if err := ctx.Err(); err != nil {
		removeErr := client.SFTPClient.Remove(remotePath)

		return errors.Join(fmt.Errorf("upload canceled: %w", err), removeErr)
	}

	client.LastUsed = time.Now()

	serverlogger.Info("Uploaded %s to %s:%s (SFTP)", localPath, serverName, remotePath)

	return nil
}

type uploadProgressWriter struct {
	writer  io.Writer
	written atomic.Int64
}

func (w *uploadProgressWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	w.written.Add(int64(n))

	return n, err
}

func uploadPercent(written, total int64) float64 {
	if total <= 0 {
		return 0
	}

	return float64(written) / float64(total) * 100
}

func closeOnContextCancellation(ctx context.Context, closeConn func() error) func() {
	done := make(chan struct{})

	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)

		select {
		case <-ctx.Done():
			_ = closeConn()
		case <-done:
		}
	}()

	return func() {
		close(done)
		<-watcherDone
	}
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	err := r.ctx.Err()
	if err != nil {
		return 0, err
	}

	return r.reader.Read(p)
}

func (s *ServerStruct) DownloadFile(ctx context.Context, serverName, remotePath, localPath string) error {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return err
	}

	client.mu.Lock()
	defer client.mu.Unlock()

	remoteFile, err := client.SFTPClient.Open(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %w", err)
	}
	defer remoteFile.Close()

	// #nosec G304
	localFile, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("failed to create local file: %w", err)
	}
	defer localFile.Close()

	_, err = io.Copy(localFile, remoteFile)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w", err)
	}

	client.LastUsed = time.Now()

	serverlogger.Info("Downloaded %s:%s to %s", serverName, remotePath, localPath)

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
	defer session.Close()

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

	var errs []error

	for name, client := range s.sshClients {
		client.mu.Lock()
		if client.SFTPClient != nil {
			err := client.SFTPClient.Close()
			if err != nil {
				errs = append(errs, fmt.Errorf("error closing SFTP client for %s: %w", name, err))
			}
		}

		err := client.Client.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("error closing SSH client for %s: %w", name, err))
		}
		client.mu.Unlock()
		delete(s.sshClients, name)
	}

	if len(errs) > 0 {
		return fmt.Errorf("errors while closing connections: %v", errs)
	}

	return nil
}

func (s *ServerStruct) getSSHClient(serverName string) (*SSHClient, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	client, ok := s.sshClients[serverName]
	if !ok {
		return nil, fmt.Errorf("server %s not found", serverName)
	}

	return client, nil
}

func (s *ServerStruct) Reconnect(serverName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.config == nil {
		return errors.New("configuration not loaded")
	}

	var serverCfg *config.ServerConfig

	for _, cfg := range s.config.Servers {
		if cfg.Name == serverName {
			serverCfg = &cfg

			break
		}
	}

	if serverCfg == nil {
		return fmt.Errorf("server configuration not found for %s", serverName)
	}

	if oldClient, ok := s.sshClients[serverName]; ok {
		oldClient.mu.Lock()
		if oldClient.SFTPClient != nil {
			_ = oldClient.SFTPClient.Close()
		}

		_ = oldClient.Client.Close()
		oldClient.mu.Unlock()
	}

	client, err := connectSSH(*serverCfg)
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

	var servers []string
	for name := range s.sshClients {
		servers = append(servers, name)
	}

	return servers
}

func (s *ServerStruct) GetServerStatus(serverName string, stream io.Writer) (string, error) {
	client, err := s.getSSHClient(serverName)
	if err != nil {
		return "", err
	}

	client.mu.Lock()
	defer client.mu.Unlock()

	session, err := client.Client.NewSession()
	if err != nil {
		return "disconnected", nil
	}

	_ = session.Close()

	uptime, err := s.ExecuteCommand(context.Background(), serverName, "uptime", stream)
	if err != nil {
		return "connected but command failed", nil
	}

	return fmt.Sprintf("connected (uptime: %s)", uptime), nil
}
