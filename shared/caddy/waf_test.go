package caddy

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestWAFModeFromConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		cfg  *config.WAFConfig
		want WAFMode
	}{
		{cfg: nil, want: WAFDetect},
		{cfg: &config.WAFConfig{Mode: ""}, want: WAFDetect},
		{cfg: &config.WAFConfig{Mode: "detect"}, want: WAFDetect},
		{cfg: &config.WAFConfig{Mode: "block"}, want: WAFBlock},
		{cfg: &config.WAFConfig{Mode: "off"}, want: WAFOff},
		{cfg: &config.WAFConfig{Mode: "bogus"}, want: WAFDetect},
	}
	for _, tt := range tests {
		if got := WAFModeFromConfig(tt.cfg); got != tt.want {
			t.Errorf("WAFModeFromConfig(%+v) = %q, want %q", tt.cfg, got, tt.want)
		}
	}
}

// TestWAFModeRendering pins what each mode puts in the site block. The full
// output is pinned by the standalone, standalone_waf_block and
// standalone_waf_off goldens.
func TestWAFModeRendering(t *testing.T) {
	t.Parallel()

	render := func(mode WAFMode) string {
		spec := standaloneSpec("example.com")
		spec.WAF = mode

		return GenerateCaddyfile(spec)
	}

	detect := render(WAFDetect)
	if !strings.Contains(detect, "SecRuleEngine DetectionOnly") || strings.Contains(detect, "SecRuleEngine On") ||
		!strings.Contains(detect, "Include @owasp_crs/*.conf") {
		t.Errorf("detect must load the CRS in DetectionOnly:\n%s", detect)
	}

	if zero := render(""); zero != detect {
		t.Errorf("an unset mode must render as detect:\n%s", zero)
	}

	block := render(WAFBlock)
	if !strings.Contains(block, "SecRuleEngine On") || strings.Contains(block, "DetectionOnly") ||
		!strings.Contains(block, "Include @owasp_crs/*.conf") {
		t.Errorf("block must load the CRS with the engine On:\n%s", block)
	}

	off := render(WAFOff)
	if strings.Contains(off, "coraza_waf") || strings.Contains(off, "SecRuleEngine") {
		t.Errorf("off must render no coraza_waf block:\n%s", off)
	}

	if !strings.Contains(off, "import "+BanSnippetName) || !strings.Contains(off, "?X-Frame-Options") {
		t.Errorf("off must keep the ban import and security headers:\n%s", off)
	}

	// Every mode leaves the global order directive alone: Caddy accepts
	// ordering a directive no site uses.
	if !strings.Contains(GlobalOptions(), "order coraza_waf first") {
		t.Error("the global options must keep order coraza_waf first")
	}
}
