// Package client sends signed commands to the nextdeployd daemon over its
// Unix socket or over TCP (optionally with mutual TLS).
package client

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

const (
	// commandDeadline bounds one request/response round trip. Deploys can
	// take minutes, so this is generous.
	commandDeadline = 10 * time.Minute

	// nonceSize is the number of random bytes in a command nonce.
	nonceSize = 16

	// insecureSkipVerifyEnv must be "1" for ClientConfig.SkipVerify to take
	// effect.
	insecureSkipVerifyEnv = "NEXTDEPLOY_INSECURE_SKIP_VERIFY"
)

// ClientConfig says how to reach and authenticate to the daemon.
type ClientConfig struct {
	Address    string
	Secret     string
	CertFile   string
	KeyFile    string
	CAFile     string
	SkipVerify bool
}

// SendCommand signs cmd, sends it to the daemon and returns its response.
func SendCommand(cfg *ClientConfig, cmd wire.Command) (*wire.Response, error) {
	return SendCommandContext(context.Background(), cfg, cmd)
}

// SendCommandContext is SendCommand with a context that bounds the dial and,
// when it carries a deadline, the whole exchange.
func SendCommandContext(ctx context.Context, cfg *ClientConfig, cmd wire.Command) (*wire.Response, error) {
	conn, err := dial(ctx, cfg)
	if err != nil {
		return nil, err
	}

	defer closeQuietly(conn)

	err = conn.SetDeadline(exchangeDeadline(ctx, time.Now()))
	if err != nil {
		return nil, fmt.Errorf("failed to set connection deadline: %w", err)
	}

	// Freshness + uniqueness metadata, covered by the signature below so the
	// daemon's ReplayGuard can reject stale or replayed commands.
	cmd.Timestamp = time.Now().Unix()

	cmd.Nonce, err = newNonce()
	if err != nil {
		return nil, err
	}

	if cfg.Secret != "" {
		// Sign and send the form the daemon will decode, so the payload it
		// rebuilds matches the signed one byte for byte.
		cmd, err = wire.Canonical(cmd)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare command for signing: %w", err)
		}

		cmd.Signature, err = signCommand(&cmd, cfg.Secret)
		if err != nil {
			return nil, err
		}
	}

	return exchange(conn, &cmd)
}

// isUnixAddress reports whether addr names a Unix socket rather than a TCP
// host:port.
func isUnixAddress(addr string) bool {
	if strings.HasPrefix(addr, "/") {
		return true
	}

	return !strings.Contains(addr, ":") && !strings.Contains(addr, "tcp")
}

// dial connects to cfg.Address over a Unix socket, TLS (when a client cert
// and key are configured) or plain TCP.
func dial(ctx context.Context, cfg *ClientConfig) (net.Conn, error) {
	var (
		conn net.Conn
		err  error
	)

	switch {
	case isUnixAddress(cfg.Address):
		var dialer net.Dialer

		conn, err = dialer.DialContext(ctx, "unix", cfg.Address)
	case cfg.CertFile != "" && cfg.KeyFile != "":
		tlsConfig, tlsErr := loadTLSConfig(cfg)
		if tlsErr != nil {
			return nil, fmt.Errorf("failed to load TLS config: %w", tlsErr)
		}

		dialer := tls.Dialer{NetDialer: nil, Config: tlsConfig}
		conn, err = dialer.DialContext(ctx, "tcp", cfg.Address)
	default:
		var dialer net.Dialer

		conn, err = dialer.DialContext(ctx, "tcp", cfg.Address)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to connect to daemon at %s: %w", cfg.Address, err)
	}

	return conn, nil
}

// exchangeDeadline is now+commandDeadline, or the context deadline if that
// comes first.
func exchangeDeadline(ctx context.Context, now time.Time) time.Time {
	deadline := now.Add(commandDeadline)

	ctxDeadline, ok := ctx.Deadline()
	if ok && ctxDeadline.Before(deadline) {
		return ctxDeadline
	}

	return deadline
}

// closeQuietly closes a connection whose response has already been read (or
// abandoned). A close failure cannot change the outcome, so it is logged.
func closeQuietly(closer io.Closer) {
	err := closer.Close()
	if err != nil {
		log.Printf("nextdeploy: closing daemon connection: %v", err)
	}
}

// newNonce returns a random hex nonce for replay protection.
func newNonce() (string, error) {
	nonceBytes := make([]byte, nonceSize)

	_, err := rand.Read(nonceBytes)
	if err != nil {
		return "", fmt.Errorf("failed to generate command nonce: %w", err)
	}

	return hex.EncodeToString(nonceBytes), nil
}

// signCommand returns the hex HMAC-SHA256 of the command's type, args,
// timestamp and nonce. The payload must match what the daemon rebuilds in
// command_handler.go byte for byte, so it stays a map (json.Marshal sorts map
// keys).
func signCommand(cmd *wire.Command, secret string) (string, error) {
	payload, err := json.Marshal(map[string]any{
		"type":      cmd.Type,
		"args":      cmd.Args,
		"timestamp": cmd.Timestamp,
		"nonce":     cmd.Nonce,
	})
	if err != nil {
		return "", fmt.Errorf("failed to encode command for signing: %w", err)
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)

	return hex.EncodeToString(mac.Sum(nil)), nil
}

// exchange writes one JSON command and reads one JSON response.
func exchange(conn io.ReadWriter, cmd *wire.Command) (*wire.Response, error) {
	err := json.NewEncoder(conn).Encode(cmd)
	if err != nil {
		return nil, fmt.Errorf("failed to send command: %w", err)
	}

	var resp wire.Response

	err = json.NewDecoder(conn).Decode(&resp)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	return &resp, nil
}

func loadTLSConfig(cfg *ClientConfig) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("load client certificate: %w", err)
	}

	tlsConfig := &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: insecureSkipAllowed(cfg), // #nosec G402 — gated behind explicit env opt-in
		MinVersion:         tls.VersionTLS12,
	}

	if cfg.CAFile != "" {
		caCert, readErr := os.ReadFile(cfg.CAFile)
		if readErr != nil {
			return nil, fmt.Errorf("read CA file: %w", readErr)
		}

		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caCert)
		tlsConfig.RootCAs = caCertPool
	}

	return tlsConfig, nil
}

// insecureSkipAllowed reports whether server certificate verification may be
// skipped. InsecureSkipVerify must never be enabled by accident: cfg.SkipVerify
// is honored only when an operator has also set the explicit dev-only escape
// hatch.
func insecureSkipAllowed(cfg *ClientConfig) bool {
	return cfg.SkipVerify && os.Getenv(insecureSkipVerifyEnv) == "1"
}
