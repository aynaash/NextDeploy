package cloudflare

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"
)

// cfConfigWithObservability returns an otherwise-empty Cloudflare block.
func cfConfigWithObservability(enabled *bool, sampling float64) *config.CloudflareConfig {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Observability = &config.CFObservability{Enabled: enabled, HeadSamplingRate: sampling}

	return cfBlock
}

func TestBuildObservability_DefaultsEnabled(t *testing.T) {
	got := mustJSON(t, buildObservability(nil))
	for _, frag := range []string{`"enabled":true`, `"head_sampling_rate":1`, `"invocation_logs":true`} {
		if !strings.Contains(got, frag) {
			t.Errorf("default observability missing %q\n%s", frag, got)
		}
	}
}

func TestBuildObservability_ExplicitDisable(t *testing.T) {
	got := mustJSON(t, buildObservability(cfConfigWithObservability(new(false), 0)))
	if !strings.Contains(got, `"enabled":false`) {
		t.Errorf("expected disabled observability:\n%s", got)
	}
}

func TestBuildObservability_SamplingRateClampedAndApplied(t *testing.T) {
	obs := buildObservability(cfConfigWithObservability(new(true), 0.25))
	if !strings.Contains(mustJSON(t, obs), `"head_sampling_rate":0.25`) {
		t.Errorf("sampling rate not applied:\n%s", mustJSON(t, obs))
	}

	// Out-of-range clamps to 1.
	high := buildObservability(cfConfigWithObservability(nil, 5))
	if !strings.Contains(mustJSON(t, high), `"head_sampling_rate":1`) {
		t.Errorf("rate >1 should clamp to 1:\n%s", mustJSON(t, high))
	}
}

// Observability must land in the uploaded script metadata by default.
func TestBuildScriptMetadata_IncludesObservability(t *testing.T) {
	meta, err := buildScriptMetadata(nil, "auto-bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw := mustJSON(t, meta)
	if !strings.Contains(raw, `"observability"`) || !strings.Contains(raw, `"invocation_logs":true`) {
		t.Errorf("script metadata missing observability:\n%s", raw)
	}
}

func TestMustJSON(t *testing.T) {
	if got := mustJSON(t, map[string]int{"a": 1}); got != `{"a":1}` {
		t.Errorf("mustJSON = %q", got)
	}
}

// mustJSON marshals value or fails the test.
func mustJSON(t *testing.T, value any) string {
	t.Helper()

	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return string(raw)
}
