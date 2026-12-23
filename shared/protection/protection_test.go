package protection

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestBuildRuntime_NilOrDisabledReturnsNil(t *testing.T) {
	disabled := newConfig()
	disabled.Enabled = false

	disabledWithAuth := newConfig()
	disabledWithAuth.Enabled = false
	disabledWithAuth.Auth = newAuth()

	for _, cfg := range []*Config{nil, disabled, disabledWithAuth} {
		runtime, err := BuildRuntime(cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if runtime != nil {
			t.Errorf("expected nil runtime for %+v, got %+v", cfg, runtime)
		}
	}
}

func TestBuildRuntime_EnabledWithoutRulesErrors(t *testing.T) {
	_, err := BuildRuntime(newConfig())
	if !errors.Is(err, errNoRules) || !strings.Contains(err.Error(), "no rules set") {
		t.Fatalf("expected no-rules error, got %v", err)
	}
}

func TestBuildRuntime_AuthDefaultsApplied(t *testing.T) {
	cfg := newConfig()
	cfg.Auth = newAuth()

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	if runtime.Auth == nil {
		t.Fatal("auth runtime missing")
	}

	if runtime.Auth.SecretEnv != DefaultSecretEnv || runtime.Auth.CookieName != DefaultCookieName || runtime.Auth.LoginPath != DefaultLoginPath {
		t.Errorf("auth defaults wrong: %+v", runtime.Auth)
	}

	if len(runtime.Auth.ProtectedPaths) != 1 || runtime.Auth.ProtectedPaths[0] != "/*" {
		t.Errorf("protected paths default wrong: %v", runtime.Auth.ProtectedPaths)
	}
}

func TestBuildRuntime_AuthOverrides(t *testing.T) {
	cfg := newConfig()
	cfg.Auth = &Auth{
		SecretEnv:      "SESSION_KEY",
		CookieName:     "sid",
		LoginPath:      "/signin",
		ProtectedPaths: []string{"/app/*", "/account"},
	}

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	if runtime.Auth.SecretEnv != "SESSION_KEY" || runtime.Auth.CookieName != "sid" || runtime.Auth.LoginPath != "/signin" {
		t.Errorf("overrides not applied: %+v", runtime.Auth)
	}

	if len(runtime.Auth.ProtectedPaths) != 2 {
		t.Errorf("protected paths not honored: %v", runtime.Auth.ProtectedPaths)
	}
}

// A public path skips the IP rules and the rate limit, which the login page
// needs most: the guard exempts it from the session check alone.
func TestBuildRuntime_LoginPathIsNeverPublic(t *testing.T) {
	cfg := newConfig()
	cfg.PublicPaths = []string{"/docs", "/signin"}
	cfg.Auth = newAuth()
	cfg.Auth.LoginPath = "/signin"

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	if contains(runtime.PublicPaths, "/signin") || !contains(runtime.PublicPaths, "/docs") {
		t.Errorf("only the login path must leave publicPaths: %v", runtime.PublicPaths)
	}
}

func TestBuildRuntime_AlwaysPublicIncluded(t *testing.T) {
	cfg := newConfig()
	cfg.Deny = []string{"1.2.3.4"}

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	for _, p := range []string{"/_next/*", "/favicon.ico", "/robots.txt"} {
		if !contains(runtime.PublicPaths, p) {
			t.Errorf("always-public path %q missing: %v", p, runtime.PublicPaths)
		}
	}
}

func TestBuildRuntime_RateLimitDefaultsAndValidation(t *testing.T) {
	cfg := newConfig()
	cfg.RateLimit = newRateLimit()

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	if runtime.RateLimit.KVBinding != DefaultKVBinding || runtime.RateLimit.RequestsPerMinute != DefaultRequestsPerM {
		t.Errorf("rate-limit defaults wrong: %+v", runtime.RateLimit)
	}

	if len(runtime.RateLimit.Paths) != 1 || runtime.RateLimit.Paths[0] != "/*" {
		t.Errorf("rate-limit paths default wrong: %v", runtime.RateLimit.Paths)
	}

	cfg.RateLimit.RequestsPerMinute = -1

	_, err = BuildRuntime(cfg)
	if !errors.Is(err, errNegativeRPM) {
		t.Fatalf("expected errNegativeRPM for negative requests_per_minute, got %v", err)
	}

	if err.Error() != "rate_limit.requests_per_minute must be >= 0, got -1" {
		t.Errorf("error text changed: %q", err.Error())
	}
}

func TestBuildRuntime_PublicPathsDedupedAndSorted(t *testing.T) {
	cfg := newConfig()
	cfg.Deny = []string{"1.1.1.1"}
	cfg.PublicPaths = []string{"/about", "/about", "/", ""}

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}
	// dedup: "/about" appears once; blank dropped; sorted.
	count := 0

	for _, p := range runtime.PublicPaths {
		if p == "/about" {
			count++
		}

		if p == "" {
			t.Error("blank path leaked into publicPaths")
		}
	}

	if count != 1 {
		t.Errorf("publicPaths not deduped: %v", runtime.PublicPaths)
	}

	if !sortedAsc(runtime.PublicPaths) {
		t.Errorf("publicPaths not sorted: %v", runtime.PublicPaths)
	}
}

func TestBuildRuntime_AllowDenyBlankStripped(t *testing.T) {
	cfg := newConfig()
	cfg.Allow = []string{"9.9.9.9", ""}
	cfg.Deny = []string{""}

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	if len(runtime.Allow) != 1 || runtime.Allow[0] != "9.9.9.9" {
		t.Errorf("allow not stripped: %v", runtime.Allow)
	}

	if len(runtime.Deny) != 0 {
		t.Errorf("deny should be empty after stripping blanks: %v", runtime.Deny)
	}
}

func TestRuntimeJSON_ShapeAndKeys(t *testing.T) {
	cfg := newConfig()
	cfg.Auth = newAuth()
	cfg.RateLimit = newRateLimit()
	cfg.Deny = []string{"6.6.6.6"}

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	raw, err := runtime.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	// Must be valid JSON and round-trip back to the same camelCase keys guard.mjs reads.
	var back map[string]any

	err = json.Unmarshal(raw, &back)
	if err != nil {
		t.Fatalf("emitted invalid JSON: %v\n%s", err, raw)
	}

	for _, frag := range []string{
		`"version": 1`, `"publicPaths"`, `"secretEnv": "AUTH_SECRET"`,
		`"cookieName": "session"`, `"kvBinding": "RATE_LIMIT"`,
		`"requestsPerMinute": 60`, `"deny"`,
	} {
		if !strings.Contains(string(raw), frag) {
			t.Errorf("emitted JSON missing %q\n%s", frag, raw)
		}
	}
}

func TestRuntimeJSON_Deterministic(t *testing.T) {
	cfg := newConfig()
	cfg.Auth = newAuth()
	cfg.PublicPaths = []string{"/b", "/a"}

	j1 := mustJSON(t, cfg)

	j2 := mustJSON(t, cfg)
	if !bytes.Equal(j1, j2) {
		t.Errorf("JSON not deterministic:\n%s\nvs\n%s", j1, j2)
	}
}

// --- helpers -----------------------------------------------------------------.

// newConfig returns an enabled Config with every field zeroed; tests set only
// what they exercise.
func newConfig() *Config {
	return &Config{
		Enabled:           true,
		PublicPaths:       nil,
		Auth:              nil,
		RateLimit:         nil,
		Allow:             nil,
		Deny:              nil,
		TrustForwardedFor: false,
	}
}

func newAuth() *Auth {
	return &Auth{SecretEnv: "", CookieName: "", ProtectedPaths: nil, LoginPath: ""}
}

func newRateLimit() *RateLimit {
	return &RateLimit{KVBinding: "", Binding: "", RequestsPerMinute: 0, Paths: nil}
}

func mustJSON(t *testing.T, cfg *Config) []byte {
	t.Helper()

	runtime, err := BuildRuntime(cfg)
	if err != nil {
		t.Fatalf("BuildRuntime: %v", err)
	}

	raw, err := runtime.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}

	return raw
}

func contains(ss []string, want string) bool {
	return slices.Contains(ss, want)
}

func sortedAsc(ss []string) bool {
	for i := 1; i < len(ss); i++ {
		if ss[i-1] > ss[i] {
			return false
		}
	}

	return true
}
