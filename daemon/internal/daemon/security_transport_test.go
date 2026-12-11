package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
)

// signedCommand builds a command that passes signature + replay verification, so
// a test can reach the authz checks that come before dispatch.
func signedCommand(t *testing.T, secret, nonce string) wire.Command {
	t.Helper()

	cmd := wire.Command{
		Type:      "status",
		Args:      map[string]any{},
		Signature: "",
		Timestamp: time.Now().Unix(),
		Nonce:     nonce,
	}

	payload, err := json.Marshal(map[string]any{
		"type":      cmd.Type,
		"args":      cmd.Args,
		"timestamp": cmd.Timestamp,
		"nonce":     cmd.Nonce,
	})
	if err != nil {
		t.Fatal(err)
	}

	h := hmac.New(sha256.New, []byte(secret))
	h.Write(payload)
	cmd.Signature = hex.EncodeToString(h.Sum(nil))

	return cmd
}

func newTestHandler(t *testing.T, whitelist []string) *CommandHandler {
	t.Helper()

	cfg := new(wire.DaemonConfig)
	cfg.SecuritySecret = "test-secret"
	cfg.IPWhitelist = whitelist

	// Only the authz path is wired. The managers stay nil: these tests send
	// commands whose handlers never touch them.
	return &CommandHandler{
		config:           cfg,
		caddyManager:     nil,
		processManager:   nil,
		sidecarManager:   nil,
		stateManager:     nil,
		auditLogger:      NewAuditLogger(filepath.Join(t.TempDir(), "audit.log")),
		rateLimiter:      NewRateLimiter(100, 100),
		replayGuard:      NewReplayGuard(5 * time.Minute),
		deployLocks:      newAppLocker(),
		paths:            sandboxPaths(t.TempDir()),
		secretsDir:       t.TempDir(),
		selfUpdate:       nil,
		serviceOwner:     nil,
		restartUnit:      nil,
		restartIdleWait:  0,
		lockdownWarnings: nil,
	}
}

func TestHandleCommandUnixSocketBypassesIPWhitelist(t *testing.T) {
	// The Unix socket is gated by filesystem permissions and carries no IP.
	// Adding ip_whitelist to lock down TCP must not lock out the primary local
	// control channel.
	ch := newTestHandler(t, []string{"203.0.113.0/24"})
	cmd := signedCommand(t, "test-secret", "nonce-local")

	resp := ch.HandleCommand(cmd, localSocketIdentity, TransportUnix)
	if !resp.Success && resp.Message == "IP not whitelisted" {
		t.Fatal("unix-socket command was rejected by the IP whitelist")
	}
}

func TestHandleCommandTCPStillEnforcesIPWhitelist(t *testing.T) {
	handler := newTestHandler(t, []string{"203.0.113.0/24"})

	offList := signedCommand(t, "test-secret", "nonce-tcp-denied")

	resp := handler.HandleCommand(offList, "198.51.100.7:5555", TransportTCP)
	if resp.Success || resp.Message != "IP not whitelisted" {
		t.Fatalf("off-whitelist TCP peer should be refused, got %+v", resp)
	}

	onList := signedCommand(t, "test-secret", "nonce-tcp-allowed")

	resp = handler.HandleCommand(onList, "203.0.113.9:5555", TransportTCP)
	if !resp.Success && resp.Message == "IP not whitelisted" {
		t.Fatal("whitelisted TCP peer was refused")
	}
}

// An unset PeerTransport must get the stricter TCP checks, never the Unix
// socket's relaxed IP gate.
func TestPeerTransportZeroValueIsTCP(t *testing.T) {
	var unset PeerTransport
	if unset != TransportTCP {
		t.Fatalf("zero PeerTransport = %d, want TransportTCP", unset)
	}

	handler := newTestHandler(t, []string{"203.0.113.9"})
	cmd := signedCommand(t, "test-secret", "nonce-zero-transport")

	resp := handler.HandleCommand(cmd, "198.51.100.7:5555", unset)
	if resp.Success || resp.Message != "IP not whitelisted" {
		t.Fatalf("unset transport bypassed the IP gate: %+v", resp)
	}
}

func TestHandleCommandLocalFlagDoesNotBypassSignature(t *testing.T) {
	// TransportUnix relaxes the IP gate only. Filesystem permissions decide who may
	// open the socket; the HMAC still decides whether a command is authentic.
	ch := newTestHandler(t, nil)
	cmd := signedCommand(t, "wrong-secret", "nonce-badsig")

	resp := ch.HandleCommand(cmd, localSocketIdentity, TransportUnix)
	if resp.Success || resp.Message != "invalid command signature" {
		t.Fatalf("local peer with a bad signature should be refused, got %+v", resp)
	}
}

func TestRateLimiterEvictsIdleBuckets(t *testing.T) {
	limiter := NewRateLimiter(10, 20)
	clock := time.Now()
	limiter.now = func() time.Time { return clock }
	limiter.lastGC = clock

	for i := range 10000 {
		limiter.Allow(fmt.Sprintf("10.0.0.1:%d", 1024+i))
	}

	if len(limiter.last) != 10000 {
		t.Fatalf("setup: len(last) = %d, want 10000", len(limiter.last))
	}

	// Advance past idleTTL so every bucket above is stale, then touch one id.
	clock = clock.Add(limiter.idleTTL + time.Second)
	limiter.Allow("active-peer")

	if len(limiter.last) != 1 {
		t.Errorf("after sweep len(last) = %d, want 1 (only the active peer)", len(limiter.last))
	}

	if len(limiter.tokens) != 1 {
		t.Errorf("after sweep len(tokens) = %d, want 1", len(limiter.tokens))
	}

	if _, ok := limiter.last["active-peer"]; !ok {
		t.Error("the active peer's bucket was swept")
	}
}

func TestRateLimiterKeepsActiveBuckets(t *testing.T) {
	limiter := NewRateLimiter(10, 20)
	clock := time.Now()
	limiter.now = func() time.Time { return clock }
	limiter.lastGC = clock

	// A peer touched just before the sweep must survive it.
	limiter.Allow("busy")
	clock = clock.Add(limiter.idleTTL + time.Second)
	limiter.Allow("busy")
	limiter.Allow("other")

	if _, ok := limiter.last["busy"]; !ok {
		t.Error("recently-active bucket was evicted")
	}
}

func TestRateLimiterEvictionIsBehaviourallyTransparent(t *testing.T) {
	// Eviction is only safe because a fresh bucket starts full. Prove an evicted
	// id gets exactly the same allowance as one that merely refilled.
	limiter := NewRateLimiter(10, 20)
	clock := time.Now()
	limiter.now = func() time.Time { return clock }
	limiter.lastGC = clock

	// Drain "drained" to empty.
	for limiter.Allow("drained") {
	}

	clock = clock.Add(limiter.idleTTL + time.Second)

	allowed := 0
	for limiter.Allow("drained") {
		allowed++
	}

	if allowed != int(limiter.burst) {
		t.Errorf("post-eviction allowance = %d, want a full burst of %d", allowed, int(limiter.burst))
	}
}
