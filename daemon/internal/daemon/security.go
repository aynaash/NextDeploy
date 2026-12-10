package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// rateLimiterMinIdleTTL is the shortest time a bucket stays after its
	// last use.
	rateLimiterMinIdleTTL = 10 * time.Minute
	// rateLimiterIdleRefills is how many full refills a bucket must sit idle
	// before it may be evicted.
	rateLimiterIdleRefills = 10
)

var (
	errReplayMissingTimestamp = errors.New("missing command timestamp")
	errReplayMissingNonce     = errors.New("missing command nonce")
	errReplayTimestampOutside = errors.New("command timestamp outside")
	errReplayNonceReused      = errors.New("replayed command nonce")
)

type RateLimiter struct {
	tokens map[string]float64
	last   map[string]time.Time
	mu     sync.Mutex
	rate   float64
	burst  float64
	// idleTTL is how long a bucket may sit untouched before it's evicted. Both
	// maps are keyed by client identity — on the TCP listener that's a peer
	// address, so without eviction a peer rotating source ports grows them
	// forever: a steady memory climb and a cheap exhaustion angle.
	idleTTL time.Duration
	// lastGC gates the sweep so the common path stays O(1).
	lastGC time.Time
	// now is swappable so tests can advance a fake clock instead of sleeping.
	now func() time.Time
}

func NewRateLimiter(rate, burst float64) *RateLimiter {
	// Evict a bucket only once it has been idle for several full refills
	// (burst/rate seconds is one full refill). By then a fresh bucket and the
	// idle one hold exactly the same value — burst — so dropping it is
	// behaviourally transparent.
	idleTTL := rateLimiterMinIdleTTL

	if rate > 0 {
		refill := time.Duration(burst/rate*float64(time.Second)) * rateLimiterIdleRefills
		idleTTL = max(idleTTL, refill)
	}

	limiter := &RateLimiter{
		tokens:  make(map[string]float64),
		last:    make(map[string]time.Time),
		mu:      sync.Mutex{},
		rate:    rate,
		burst:   burst,
		idleTTL: idleTTL,
		lastGC:  time.Time{},
		now:     time.Now,
	}
	limiter.lastGC = limiter.now()

	return limiter
}

func (rl *RateLimiter) Allow(clientID string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := rl.now()
	rl.gcLocked(now)

	// Initialize if not present.
	if _, ok := rl.tokens[clientID]; !ok {
		rl.tokens[clientID] = rl.burst
		rl.last[clientID] = now
	}

	// Refill tokens.
	elapsed := now.Sub(rl.last[clientID]).Seconds()

	rl.tokens[clientID] += elapsed * rl.rate
	if rl.tokens[clientID] > rl.burst {
		rl.tokens[clientID] = rl.burst
	}

	rl.last[clientID] = now

	if rl.tokens[clientID] >= 1.0 {
		rl.tokens[clientID] -= 1.0

		return true
	}

	return false
}

// gcLocked drops buckets that have been idle past idleTTL. Runs at most once per
// idleTTL: the sweep itself is O(n), but amortized it costs nothing on the hot
// path. Caller holds rl.mu.
func (rl *RateLimiter) gcLocked(now time.Time) {
	if now.Sub(rl.lastGC) < rl.idleTTL {
		return
	}

	rl.lastGC = now
	for id, last := range rl.last {
		if now.Sub(last) > rl.idleTTL {
			delete(rl.tokens, id)
			delete(rl.last, id)
		}
	}
}

func VerifySignature(payload []byte, signature, secret string) bool {
	if secret == "" {
		// Fail closed. An empty secret means the daemon is misconfigured —
		// it must never be treated as "authentication disabled". The daemon
		// generates and persists a random secret on startup
		// (config.EnsureSecuritySecret), so this branch only rejects.
		return false
	}

	h := hmac.New(sha256.New, []byte(secret))
	h.Write(payload)
	expected := hex.EncodeToString(h.Sum(nil))

	return hmac.Equal([]byte(signature), []byte(expected))
}

// ReplayGuard rejects commands whose signed timestamp is outside an allowed
// skew window, and commands whose nonce has already been seen within that
// window. Combined with the HMAC signature (which covers the timestamp and
// nonce), this prevents a captured command from being replayed.
type ReplayGuard struct {
	mu sync.Mutex
	// seen maps a nonce to its anchor: the later of the time it was seen
	// and its signed timestamp. A nonce is kept until anchor + window; by
	// then its timestamp no longer passes the skew check.
	seen   map[string]time.Time
	window time.Duration
	// path persists seen nonces so a restart inside the window does not
	// forget them. Empty keeps them in memory only (tests).
	path string
	// now is swappable so tests can drive a fake clock.
	now func() time.Time
}

func NewReplayGuard(window time.Duration) *ReplayGuard {
	return &ReplayGuard{
		mu:     sync.Mutex{},
		seen:   make(map[string]time.Time),
		window: window,
		path:   "",
		now:    time.Now,
	}
}

// NewPersistentReplayGuard is a ReplayGuard whose seen nonces survive a
// daemon restart. In memory only, a captured signed command could be
// replayed right after a self-update or crash, still inside its window.
// Entries older than the window are dropped on load; an unreadable or corrupt
// file is logged and treated as empty (the timestamp window still applies).
func NewPersistentReplayGuard(window time.Duration, path string) *ReplayGuard {
	guard := NewReplayGuard(window)
	guard.path = path

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("[security] Warning: read replay nonces %s: %v", path, err)
		}

		return guard
	}

	var stored map[string]int64

	err = json.Unmarshal(data, &stored)
	if err != nil {
		log.Printf("[security] Warning: parse replay nonces %s: %v", path, err)

		return guard
	}

	now := guard.now()

	for nonce, anchor := range stored {
		at := time.Unix(anchor, 0)
		if !guard.expired(at, now) {
			guard.seen[nonce] = at
		}
	}

	return guard
}

// Check validates freshness and uniqueness. timestamp is a Unix timestamp
// (seconds) and nonce is a per-command random value; both are part of the
// signed payload.
func (rg *ReplayGuard) Check(timestamp int64, nonce string) error {
	if timestamp == 0 {
		return errReplayMissingTimestamp
	}

	if nonce == "" {
		return errReplayMissingNonce
	}

	now := rg.now()
	signedAt := time.Unix(timestamp, 0)

	skew := now.Sub(signedAt)
	if skew < 0 {
		skew = -skew
	}

	if skew > rg.window {
		return fmt.Errorf("%w %s window", errReplayTimestampOutside, rg.window)
	}

	rg.mu.Lock()
	defer rg.mu.Unlock()

	for n, anchor := range rg.seen {
		if rg.expired(anchor, now) {
			delete(rg.seen, n)
		}
	}

	if _, ok := rg.seen[nonce]; ok {
		return errReplayNonceReused
	}

	// A timestamp ahead of the clock stays acceptable until signedAt +
	// window, so the nonce must be remembered that long too. Anchoring on
	// the receive time alone dropped it at now + window and let a command
	// stamped in the future be replayed in between.
	rg.seen[nonce] = laterOf(now, signedAt)
	rg.persist()

	return nil
}

// expired reports whether a nonce anchored at anchor can be forgotten: its
// timestamp no longer passes the skew check at now.
func (rg *ReplayGuard) expired(anchor, now time.Time) bool {
	return now.Sub(anchor) > rg.window
}

// laterOf returns the later of a and b.
func laterOf(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}

	return a
}

// persist writes the seen nonces to rg.path (temp file + rename, 0600).
// Callers hold rg.mu. A failure is logged: refusing every command because
// the state dir is full would be worse than a narrower replay window.
func (rg *ReplayGuard) persist() {
	if rg.path == "" {
		return
	}

	stored := make(map[string]int64, len(rg.seen))
	for nonce, at := range rg.seen {
		stored[nonce] = at.Unix()
	}

	data, err := json.Marshal(stored)
	if err != nil {
		log.Printf("[security] Warning: encode replay nonces: %v", err)

		return
	}

	err = writeRootOnlyFile(rg.path, data)
	if err != nil {
		log.Printf("[security] Warning: persist replay nonces: %v", err)
	}
}

func IsIPAllowed(ipStr string, whitelist []string) bool {
	if len(whitelist) == 0 {
		return true // No whitelist means all are allowed (standard behavior for local deployments).
	}

	// Remove port if present.
	host, _, err := net.SplitHostPort(ipStr)
	if err == nil {
		ipStr = host
	}

	clientIP := net.ParseIP(ipStr)
	if clientIP == nil {
		return false
	}

	for _, cidr := range whitelist {
		_, ipNet, parseErr := net.ParseCIDR(cidr)
		if parseErr != nil {
			// Try exact IP match if not a CIDR.
			if cidr == ipStr {
				return true
			}

			continue
		}

		if ipNet.Contains(clientIP) {
			return true
		}
	}

	return false
}
