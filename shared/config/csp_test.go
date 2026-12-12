package config

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

// TestValidateCSPConfig accepts the documented shapes and refuses an unknown
// mode, an unknown directive and sources that would break the header.
func TestValidateCSPConfig(t *testing.T) {
	t.Parallel()

	valid := []*CSPConfig{
		nil,
		{Mode: "", Allow: nil},
		{Mode: CSPModeEnforce, Allow: map[string][]string{"script-src": {"https://plausible.io", "'unsafe-eval'"}}},
		{Mode: CSPModeReportOnly, Allow: map[string][]string{"frame-src": {"https://player.vimeo.com"}}},
	}
	for _, csp := range valid {
		err := ValidateCSPConfig(csp)
		if err != nil {
			t.Errorf("ValidateCSPConfig(%+v) = %v, want nil", csp, err)
		}
	}

	invalid := []*CSPConfig{
		{Mode: "block", Allow: nil},
		{Mode: "", Allow: map[string][]string{"frame-ancestors": {"https://a.example"}}},
		{Mode: "", Allow: map[string][]string{"script-src": {"https://a.example; script-src *"}}},
		{Mode: "", Allow: map[string][]string{"script-src": {"https://a.example\nX-Evil: 1"}}},
		{Mode: "", Allow: map[string][]string{"script-src": {"https://a.example https://b.example"}}},
		{Mode: "", Allow: map[string][]string{"img-src": {""}}},
	}
	for _, csp := range invalid {
		err := ValidateCSPConfig(csp)
		if !errors.Is(err, ErrInvalidCSP) {
			t.Errorf("ValidateCSPConfig(%+v) = %v, want ErrInvalidCSP", csp, err)
		}
	}
}

// TestCSPConfigResolvedMode: unset or unknown modes resolve to report-only,
// so a bad value never starts blocking.
func TestCSPConfigResolvedMode(t *testing.T) {
	t.Parallel()

	var unset *CSPConfig
	if got := unset.ResolvedMode(); got != CSPModeReportOnly {
		t.Errorf("nil ResolvedMode = %q", got)
	}

	if got := (&CSPConfig{Mode: "bogus", Allow: nil}).ResolvedMode(); got != CSPModeReportOnly {
		t.Errorf("bogus ResolvedMode = %q", got)
	}

	if got := (&CSPConfig{Mode: CSPModeEnforce, Allow: nil}).ResolvedMode(); got != CSPModeEnforce {
		t.Errorf("enforce ResolvedMode = %q", got)
	}
}

// TestCSPConfigModeSet reports a mode only when app.csp.mode is written.
func TestCSPConfigModeSet(t *testing.T) {
	t.Parallel()

	cases := []struct {
		csp  *CSPConfig
		name string
		want bool
	}{
		{name: "unset", csp: nil, want: false},
		{name: "empty mode", csp: &CSPConfig{Mode: "", Allow: map[string][]string{"script-src": {"https://a.example"}}}, want: false},
		{name: "enforce", csp: &CSPConfig{Mode: CSPModeEnforce, Allow: nil}, want: true},
		{name: "report-only", csp: &CSPConfig{Mode: CSPModeReportOnly, Allow: nil}, want: true},
	}

	for _, tt := range cases {
		if got := tt.csp.ModeSet(); got != tt.want {
			t.Errorf("%s: ModeSet() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestCSPConfigAllowSources returns app.csp.allow as written, and nil when
// app.csp is unset.
func TestCSPConfigAllowSources(t *testing.T) {
	t.Parallel()

	var unset *CSPConfig
	if got := unset.AllowSources(); got != nil {
		t.Errorf("nil CSPConfig: AllowSources() = %v, want nil", got)
	}

	empty := &CSPConfig{Mode: CSPModeEnforce, Allow: nil}
	if got := empty.AllowSources(); got != nil {
		t.Errorf("no allow: AllowSources() = %v, want nil", got)
	}

	allow := map[string][]string{"script-src": {"https://plausible.io"}, "frame-src": {"https://player.vimeo.com"}}

	csp := &CSPConfig{Mode: "", Allow: allow}

	got := csp.AllowSources()
	if len(got) != len(allow) {
		t.Fatalf("AllowSources() = %v, want %v", got, allow)
	}

	for directive, sources := range allow {
		if !slices.Equal(got[directive], sources) {
			t.Errorf("AllowSources()[%q] = %v, want %v", directive, got[directive], sources)
		}
	}
}

// TestLoadRejectsBadCSPConfig checks that LoadFromPath refuses an app.csp
// that ValidateCSPConfig refuses, before anything else reads the config.
func TestLoadRejectsBadCSPConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\n  csp:\n    mode: block\n")

	_, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if !errors.Is(err, ErrInvalidCSP) {
		t.Fatalf("err = %v, want ErrInvalidCSP", err)
	}

	writeConfigFile(t, dir, "app:\n  name: demo-app\n  csp:\n    mode: enforce\n    allow:\n      script-src: [https://plausible.io]\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatalf("valid app.csp: %v", err)
	}

	if !cfg.App.CSP.ModeSet() || cfg.App.CSP.ResolvedMode() != CSPModeEnforce {
		t.Errorf("app.csp = %+v, want enforce", cfg.App.CSP)
	}

	if got := cfg.App.CSP.AllowSources()["script-src"]; !slices.Equal(got, []string{"https://plausible.io"}) {
		t.Errorf("script-src sources = %v, want [https://plausible.io]", got)
	}
}
