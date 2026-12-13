package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/aynaash/nextdeploy/v3/shared/config"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// How the client picks its SSH identity, in order. One nextdeploy.yml works on
// the developer's machine and in their own CI: the key file on the laptop,
// the same key from SSH_PRIVATE_KEY (a GitHub secret, or Doppler through
// `doppler run`) where the file is absent.
//
//   - key_path names a private key that exists: that key, and first its
//     certificate when <key_path>-cert.pub exists (OpenSSH's naming).
//   - key_path names a public key (.pub, or a -cert.pub certificate): only the
//     ssh-agent identity that matches it, so the private key never has to be
//     on disk (a hardware key, 1Password) and one identity is offered.
//   - key_path is empty or its file does not exist: the key's contents from
//     ssh_key (which may be `${SSH_PRIVATE_KEY}`), SSH_PRIVATE_KEY_<SERVER> or
//     SSH_PRIVATE_KEY, read in memory, never written to disk; otherwise every
//     ssh-agent identity, certificates first.
//     With none of these it is an error, so a typo in key_path still fails.
const (
	// sshPrivateKeyEnv carries a private key's contents (PEM, OpenSSH format)
	// for every server, or one server as SSH_PRIVATE_KEY_<SERVER>.
	sshPrivateKeyEnv = "SSH_PRIVATE_KEY"
	// sshAuthSockEnv names the ssh-agent socket, as OpenSSH reads it.
	sshAuthSockEnv = "SSH_AUTH_SOCK"
	// certFileSuffix is appended to a private key's path to find its
	// certificate, as ssh-keygen -s writes it.
	certFileSuffix = "-cert.pub"
	// maxAgentAttempts is MaxAuthTries on a server prepared by NextDeploy
	// (daemon/internal/prepare/security_steps.go). More identities than this
	// and the server disconnects before it reaches the later ones.
	maxAgentAttempts = 4
)

var (
	errNoAgent           = errors.New("no ssh-agent: " + sshAuthSockEnv + " is not set")
	errAgentEmpty        = errors.New("ssh-agent holds no keys")
	errAgentKeyNotLoaded = errors.New("ssh-agent has no key matching this public key")
	errCertNotForKey     = errors.New("certificate was not issued for this key")
)

// agentConn is a cached ssh-agent client and the connection it talks over.
type agentConn struct {
	client agent.ExtendedAgent
	conn   net.Conn
}

// agentConns caches one ssh-agent connection per socket path. Signers from an
// agent sign through its connection, so it stays open while any SSH handshake
// might still use them. A connection that stops answering (the agent
// restarted, or a password manager's agent locked) is dropped and dialed
// again; see agentSigners.
//
//nolint:gochecknoglobals // process-wide cache of agent connections; see above.
var agentConns = struct {
	mu      sync.Mutex
	clients map[string]agentConn
}{mu: sync.Mutex{}, clients: map[string]agentConn{}}

// getAuthMethods returns the SSH auth methods for cfg: public keys (see
// authSigners), then the password when one is set.
func getAuthMethods(ctx context.Context, cfg *config.ServerConfig) ([]ssh.AuthMethod, error) {
	signers, err := authSigners(ctx, cfg)
	if err != nil {
		return nil, err
	}

	authMethods := []ssh.AuthMethod{ssh.PublicKeys(signers...)}

	if cfg.Password != "" {
		authMethods = append(authMethods, ssh.Password(cfg.Password))
	}

	return authMethods, nil
}

// authSigners picks the identities to offer for cfg.
func authSigners(ctx context.Context, cfg *config.ServerConfig) ([]ssh.Signer, error) {
	if cfg.KeyPath == "" {
		signers, found, err := inlineKeySigners(cfg)
		if found || err != nil {
			return signers, err
		}

		signers, err = allAgentSigners(ctx, cfg.Name)
		if errors.Is(err, errNoAgent) {
			return nil, fmt.Errorf("%w for server %s: set key_path or %s, or run ssh-agent",
				errNoKeyPath, cfg.Name, sshPrivateKeyEnv)
		}

		return signers, err
	}

	expandedPath, err := expandKeyPath(cfg.KeyPath)
	if err != nil {
		return nil, err
	}

	serverlogger.Debug("Key path resolution: %s -> %s", cfg.KeyPath, expandedPath)

	// #nosec G304 -- key path comes from the operator's own nextdeploy.yml.
	key, err := os.ReadFile(expandedPath)
	if err != nil {
		return missingKeyFile(ctx, cfg, expandedPath, err)
	}

	if pub, isPublic := parsePublicKeyFile(key); isPublic {
		return matchingAgentSigners(ctx, cfg.Name, expandedPath, pub)
	}

	signer, err := parseSigner(key, cfg.KeyPassphrase)
	if err != nil {
		return nil, err
	}

	return withCertificate(signer, expandedPath+certFileSuffix)
}

// missingKeyFile handles a key_path that can't be read. A file that does not
// exist falls back to SSH_PRIVATE_KEY, then to ssh-agent, so CI keeps the
// laptop's nextdeploy.yml; anything else, or neither, is the read error.
func missingKeyFile(
	ctx context.Context, cfg *config.ServerConfig, expandedPath string, readErr error,
) ([]ssh.Signer, error) {
	readFail := fmt.Errorf("failed to read SSH key file %s (resolved to %s): %w", cfg.KeyPath, expandedPath, readErr)

	if !errors.Is(readErr, fs.ErrNotExist) {
		return nil, readFail
	}

	signers, found, err := inlineKeySigners(cfg)
	if err != nil {
		return nil, err
	}

	if found {
		serverlogger.Debug("SSH key file %s for server %s does not exist; using the key from the environment",
			expandedPath, cfg.Name)

		return signers, nil
	}

	signers, err = allAgentSigners(ctx, cfg.Name)
	if err != nil {
		return nil, errors.Join(readFail, err)
	}

	serverlogger.Warn("SSH key file %s for server %s does not exist; using the %d key(s) in ssh-agent instead",
		expandedPath, cfg.Name, len(signers))

	return signers, nil
}

// inlineKeySigners returns the key whose contents are in ssh_key,
// SSH_PRIVATE_KEY_<SERVER> or SSH_PRIVATE_KEY, the first one set, and
// found=false when none is. The key is parsed in memory. Errors name where
// the key came from, never its value. An ssh_key whose ${VAR} is unset counts
// as not set.
func inlineKeySigners(cfg *config.ServerConfig) ([]ssh.Signer, bool, error) {
	if strings.TrimSpace(cfg.SSHKey) != "" && len(config.ExtractUnresolvedVars(cfg.SSHKey)) == 0 {
		signer, err := parseSigner([]byte(unescapeNewlines(cfg.SSHKey)), cfg.KeyPassphrase)
		if err != nil {
			return nil, true, fmt.Errorf("server %s: ssh_key does not hold a usable private key: %w", cfg.Name, err)
		}

		return []ssh.Signer{signer}, true, nil
	}

	for _, name := range config.ServerEnvNames(cfg.Name, sshPrivateKeyEnv) {
		value := os.Getenv(name)
		if strings.TrimSpace(value) == "" {
			continue
		}

		signer, err := parseSigner([]byte(unescapeNewlines(value)), cfg.KeyPassphrase)
		if err != nil {
			return nil, true, fmt.Errorf("server %s: %s does not hold a usable private key: %w", cfg.Name, name, err)
		}

		return []ssh.Signer{signer}, true, nil
	}

	return nil, false, nil
}

// unescapeNewlines turns a key pasted on one line with literal \n sequences
// (some secret stores and .env files do this) back into PEM lines. A value
// that already has real newlines is returned as is.
func unescapeNewlines(value string) string {
	if strings.ContainsRune(value, '\n') || !strings.Contains(value, `\n`) {
		return value
	}

	return strings.ReplaceAll(value, `\n`, "\n")
}

// parsePublicKeyFile reports whether data is an authorized_keys-style public
// key or certificate line, as in id_ed25519.pub or id_ed25519-cert.pub:
// "<type> <base64> [comment]".
//
//nolint:ireturn // ssh.ParsePublicKey returns the ssh.PublicKey interface (a key or an *ssh.Certificate).
func parsePublicKeyFile(data []byte) (ssh.PublicKey, bool) {
	const typeAndKey = 2

	fields := bytes.Fields(data)
	if len(fields) < typeAndKey {
		return nil, false
	}

	raw, err := base64.StdEncoding.DecodeString(string(fields[1]))
	if err != nil {
		return nil, false
	}

	pub, err := ssh.ParsePublicKey(raw)
	if err != nil || pub.Type() != string(fields[0]) {
		return nil, false
	}

	return pub, true
}

// withCertificate returns the certificate signer then the plain one when
// certPath holds a certificate for signer's key, and just signer when there
// is no certificate file. A certificate for another key is an error: offering
// it would fail, and silently skipping it hides a stale file.
func withCertificate(signer ssh.Signer, certPath string) ([]ssh.Signer, error) {
	// #nosec G304 -- derived from the operator's key_path.
	data, err := os.ReadFile(certPath)
	if errors.Is(err, fs.ErrNotExist) {
		return []ssh.Signer{signer}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("failed to read SSH certificate %s: %w", certPath, err)
	}

	pub, isPublic := parsePublicKeyFile(data)

	cert, isCert := pub.(*ssh.Certificate)
	if !isPublic || !isCert {
		return nil, fmt.Errorf("%w: %s is not an SSH certificate", errCertNotForKey, certPath)
	}

	certSigner, err := ssh.NewCertSigner(cert, signer)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", errCertNotForKey, certPath, err)
	}

	return []ssh.Signer{certSigner, signer}, nil
}

// matchingAgentSigners returns the agent identities for pub: pub itself, and
// any certificate the agent holds for the same key (offered first).
func matchingAgentSigners(ctx context.Context, name, pubPath string, pub ssh.PublicKey) ([]ssh.Signer, error) {
	signers, err := agentSigners(ctx)
	if err != nil {
		return nil, fmt.Errorf("server %s: key_path %s is a public key, which needs ssh-agent: %w", name, pubPath, err)
	}

	want := pub.Marshal()
	if cert, isCert := pub.(*ssh.Certificate); isCert {
		want = cert.Key.Marshal()
	}

	var matched []ssh.Signer

	for _, signer := range signers {
		if bytes.Equal(identityKey(signer.PublicKey()), want) {
			matched = append(matched, signer)
		}
	}

	if len(matched) == 0 {
		return nil, fmt.Errorf("server %s: %w (%s, %s); add it with ssh-add",
			name, errAgentKeyNotLoaded, pubPath, ssh.FingerprintSHA256(pub))
	}

	return certificatesFirst(matched), nil
}

// allAgentSigners returns every agent identity, certificates first, warning
// when there are more than a NextDeploy-prepared server will try.
func allAgentSigners(ctx context.Context, name string) ([]ssh.Signer, error) {
	signers, err := agentSigners(ctx)
	if err != nil {
		return nil, err
	}

	if len(signers) > maxAgentAttempts {
		serverlogger.Warn("ssh-agent holds %d keys, but servers prepared by NextDeploy disconnect after %d attempts. "+
			"If server %s refuses the connection, set key_path to the deploy key's .pub file so only that key is offered",
			len(signers), maxAgentAttempts, name)
	}

	return certificatesFirst(signers), nil
}

// agentSigners returns the identities of the ssh-agent at $SSH_AUTH_SOCK.
func agentSigners(ctx context.Context) ([]ssh.Signer, error) {
	sock := os.Getenv(sshAuthSockEnv)
	if sock == "" {
		return nil, errNoAgent
	}

	signers, err := listAgentSigners(ctx, sock)
	if err != nil {
		// The cached connection may be dead while the agent is fine (it
		// restarted): forget it and dial once more before giving up.
		signers, err = listAgentSigners(ctx, sock)
	}

	if err != nil {
		return nil, err
	}

	if len(signers) == 0 {
		return nil, fmt.Errorf("%w (%s); load one with ssh-add", errAgentEmpty, sock)
	}

	return signers, nil
}

// listAgentSigners lists the keys of the agent at sock over the cached
// connection, dialing one if there is none. A connection that fails to list
// is closed and forgotten, so the next call dials afresh.
func listAgentSigners(ctx context.Context, sock string) ([]ssh.Signer, error) {
	cached, err := agentClient(ctx, sock)
	if err != nil {
		return nil, err
	}

	signers, err := cached.client.Signers()
	if err != nil {
		dropAgentConn(sock, cached)

		return nil, fmt.Errorf("list ssh-agent keys at %s: %w", sock, err)
	}

	return signers, nil
}

// agentClient returns the cached agent connection for sock, dialing it when
// there is none.
func agentClient(ctx context.Context, sock string) (agentConn, error) {
	agentConns.mu.Lock()
	defer agentConns.mu.Unlock()

	if cached, ok := agentConns.clients[sock]; ok {
		return cached, nil
	}

	dialer := net.Dialer{Timeout: sshDialTimeout}

	conn, err := dialer.DialContext(ctx, "unix", sock)
	if err != nil {
		return agentConn{client: nil, conn: nil}, fmt.Errorf("connect to ssh-agent at %s: %w", sock, err)
	}

	cached := agentConn{client: agent.NewClient(conn), conn: conn}
	agentConns.clients[sock] = cached

	return cached, nil
}

// dropAgentConn closes and forgets stale, unless another caller has already
// replaced it with a fresh connection.
func dropAgentConn(sock string, stale agentConn) {
	agentConns.mu.Lock()
	defer agentConns.mu.Unlock()

	if current, ok := agentConns.clients[sock]; ok && current.conn == stale.conn {
		delete(agentConns.clients, sock)
	}

	closeQuietly("stale ssh-agent connection", stale.conn)
}

// identityKey is the key an identity authenticates as: a certificate's
// underlying key, or the key itself.
func identityKey(pub ssh.PublicKey) []byte {
	if cert, isCert := asCertificate(pub); isCert {
		return cert.Key.Marshal()
	}

	return pub.Marshal()
}

// asCertificate returns pub as a certificate when it is one. ssh-agent hands
// identities back as *agent.Key, whose Type() is the certificate algorithm
// but which is not an *ssh.Certificate, so a type assertion alone misses
// every certificate the agent holds; those are parsed from their wire form.
func asCertificate(pub ssh.PublicKey) (*ssh.Certificate, bool) {
	if cert, isCert := pub.(*ssh.Certificate); isCert {
		return cert, true
	}

	if !strings.Contains(pub.Type(), "-cert-") {
		return nil, false
	}

	parsed, err := ssh.ParsePublicKey(pub.Marshal())
	if err != nil {
		return nil, false
	}

	cert, isCert := parsed.(*ssh.Certificate)

	return cert, isCert
}

// certificatesFirst orders certificates before plain keys, keeping the
// agent's order otherwise, as OpenSSH does.
func certificatesFirst(signers []ssh.Signer) []ssh.Signer {
	out := slices.Clone(signers)
	slices.SortStableFunc(out, func(a, b ssh.Signer) int {
		return certRank(a) - certRank(b)
	})

	return out
}

func certRank(signer ssh.Signer) int {
	if _, isCert := asCertificate(signer.PublicKey()); isCert {
		return 0
	}

	return 1
}
