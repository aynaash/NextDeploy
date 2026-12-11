package config

import (
	"errors"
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
