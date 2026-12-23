// Package protection builds the edge-guard runtime config from a user's
// protection spec. It is deliberately decoupled from the config (YAML) layer —
// callers map config.CFProtection → protection.Config — so the normalizer and
// the emitted JSON contract can be unit-tested in isolation and reused by the
// nextcompile runtime without importing the whole config package.
//
// The output (Runtime) is serialized to _nextdeploy/protection.json and read by
// runtime_src/guard.mjs at the edge. All defaults are resolved here so the JS
// side never has to guess.
package protection

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Config is the decoupled mirror of config.CFProtection.
type Config struct {
	Enabled     bool
	PublicPaths []string
	Auth        *Auth
	RateLimit   *RateLimit
	Allow       []string
	Deny        []string
	// TrustForwardedFor opts into believing x-forwarded-for / x-real-ip when
	// cf-connecting-ip is absent. See config.CFProtection.TrustForwardedFor —
	// off-Cloudflare those headers are client-controlled.
	TrustForwardedFor bool
}

type Auth struct {
	SecretEnv      string
	CookieName     string
	ProtectedPaths []string
	LoginPath      string
}

type RateLimit struct {
	KVBinding         string
	Binding           string // Optional native CF ratelimit binding name.
	RequestsPerMinute int
	Paths             []string
}

// Defaults applied when the user leaves a field blank.
const (
	DefaultSecretEnv    = "AUTH_SECRET"
	DefaultCookieName   = "session"
	DefaultLoginPath    = "/login"
	DefaultKVBinding    = "RATE_LIMIT"
	DefaultRequestsPerM = 60
)

// alwaysPublicPaths must never be guarded — the guard runs ahead of static
// asset serving, so blocking these would break the app shell itself.
func alwaysPublicPaths() []string {
	return []string{"/_next/*", "/favicon.ico", "/robots.txt"}
}

// Validation errors returned by BuildRuntime.
var (
	errNoRules     = errors.New("protection enabled but no rules set (configure auth, rate_limit, allow, or deny)")
	errNegativeRPM = errors.New("rate_limit.requests_per_minute must be >= 0")
)

// Runtime is the normalized, fully-defaulted shape guard.mjs consumes.
type Runtime struct {
	Version     int          `json:"version"`
	PublicPaths []string     `json:"publicPaths"`
	Allow       []string     `json:"allow,omitempty"`
	Deny        []string     `json:"deny,omitempty"`
	Auth        *AuthRT      `json:"auth,omitempty"`
	RateLimit   *RateLimitRT `json:"rateLimit,omitempty"`
	// TrustForwardedFor is emitted only when true, so an existing
	// protection.json stays byte-identical unless the operator opts in.
	TrustForwardedFor bool `json:"trustForwardedFor,omitempty"`
}

type AuthRT struct {
	SecretEnv      string   `json:"secretEnv"`
	CookieName     string   `json:"cookieName"`
	LoginPath      string   `json:"loginPath"`
	ProtectedPaths []string `json:"protectedPaths"`
}

type RateLimitRT struct {
	KVBinding         string   `json:"kvBinding,omitempty"`
	Binding           string   `json:"binding,omitempty"`
	RequestsPerMinute int      `json:"requestsPerMinute"`
	Paths             []string `json:"paths"`
}

// BuildRuntime validates cfg and resolves defaults. Returns (nil, nil) when
// protection is absent or disabled (caller emits no guard). Returns an error
// when Enabled but no actual rule (auth / rate-limit / allow / deny) is set —
// a guard that does nothing is almost always a config mistake.
func BuildRuntime(cfg *Config) (*Runtime, error) {
	if cfg == nil || !cfg.Enabled {
		//nolint:nilnil // documented contract: "no guard" is (nil, nil); callers outside this package rely on it.
		return nil, nil
	}

	if !hasRules(cfg) {
		return nil, errNoRules
	}

	rateLimit, err := buildRateLimit(cfg.RateLimit)
	if err != nil {
		return nil, err
	}

	auth := buildAuth(cfg.Auth)

	public := append(alwaysPublicPaths(), nonEmpty(cfg.PublicPaths)...)
	if auth != nil {
		// The login page skips the session check only (guard.mjs). A public
		// path also skips the IP rules and the rate limit, so the login path
		// is never one, even when public_paths lists it.
		public = slices.DeleteFunc(public, func(path string) bool { return path == auth.LoginPath })
	}

	return &Runtime{
		Version:           1,
		PublicPaths:       dedup(public),
		Allow:             nonEmpty(cfg.Allow),
		Deny:              nonEmpty(cfg.Deny),
		Auth:              auth,
		RateLimit:         rateLimit,
		TrustForwardedFor: cfg.TrustForwardedFor,
	}, nil
}

// hasRules reports whether cfg sets at least one rule the guard can enforce.
func hasRules(cfg *Config) bool {
	return cfg.Auth != nil || cfg.RateLimit != nil || len(nonEmpty(cfg.Allow)) > 0 || len(nonEmpty(cfg.Deny)) > 0
}

// buildAuth resolves auth defaults. A nil spec yields a nil runtime block.
func buildAuth(spec *Auth) *AuthRT {
	if spec == nil {
		return nil
	}

	return &AuthRT{
		SecretEnv:      defaultStr(spec.SecretEnv, DefaultSecretEnv),
		CookieName:     defaultStr(spec.CookieName, DefaultCookieName),
		LoginPath:      defaultStr(spec.LoginPath, DefaultLoginPath),
		ProtectedPaths: defaultSlice(nonEmpty(spec.ProtectedPaths), []string{"/*"}),
	}
}

// buildRateLimit validates and resolves rate-limit defaults. A nil spec yields
// a nil runtime block. The KV binding defaults only when no native binding is
// set.
func buildRateLimit(spec *RateLimit) (*RateLimitRT, error) {
	if spec == nil {
		return nil, nil //nolint:nilnil // nil spec means "no rate limit", which is not an error.
	}

	rpm := spec.RequestsPerMinute
	if rpm < 0 {
		return nil, fmt.Errorf("%w, got %d", errNegativeRPM, rpm)
	}

	if rpm == 0 {
		rpm = DefaultRequestsPerM
	}

	kvBinding := spec.KVBinding
	if spec.Binding == "" {
		kvBinding = defaultStr(spec.KVBinding, DefaultKVBinding)
	}

	return &RateLimitRT{
		KVBinding:         kvBinding,
		Binding:           spec.Binding,
		RequestsPerMinute: rpm,
		Paths:             defaultSlice(nonEmpty(spec.Paths), []string{"/*"}),
	}, nil
}

// JSON renders the runtime config deterministically (stable key order via the
// struct field order; slices are already deduped/sorted where it matters).
func (r *Runtime) JSON() ([]byte, error) {
	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal protection runtime: %w", err)
	}

	return out, nil
}

// --- helpers -----------------------------------------------------------------.

func defaultStr(v, def string) string {
	if v == "" {
		return def
	}

	return v
}

func defaultSlice(v, def []string) []string {
	if len(v) == 0 {
		return def
	}

	return v
}

// nonEmpty returns the input with blank entries removed (nil if none remain).
func nonEmpty(in []string) []string {
	var out []string

	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}

	return out
}

// dedup removes duplicates and sorts for a stable, deterministic emission.
func dedup(in []string) []string {
	seen := map[string]bool{}

	var out []string

	for _, entry := range in {
		if entry == "" || seen[entry] {
			continue
		}

		seen[entry] = true
		out = append(out, entry)
	}

	slices.Sort(out)

	return out
}
