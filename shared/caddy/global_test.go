package caddy

import (
	"strings"
	"testing"
)

func TestGlobalOptionsTrustsOnlyCloudflare(t *testing.T) {
	t.Parallel()

	global := GlobalOptions()
	for _, want := range []string{
		"order coraza_waf first", "trusted_proxies static", "173.245.48.0/20", "2606:4700::/32", GlobalOptionsMarker,
	} {
		if !strings.Contains(global, want) {
			t.Errorf("GlobalOptions missing %q:\n%s", want, global)
		}
	}

	if strings.Count(global, "{") != strings.Count(global, "}") {
		t.Errorf("unbalanced braces:\n%s", global)
	}
}

func TestUpgradeGlobalOptions(t *testing.T) {
	t.Parallel()

	legacy := "{\n\torder coraza_waf first\n}\n\nimport /etc/caddy/nextdeploy.d/*.caddy\n# note\n"

	upgraded, changed := UpgradeGlobalOptions(legacy)
	if !changed || !strings.Contains(upgraded, GlobalOptionsMarker) || !strings.Contains(upgraded, "# note") {
		t.Fatalf("legacy block not upgraded (changed=%v):\n%s", changed, upgraded)
	}

	again, changedAgain := UpgradeGlobalOptions(upgraded)
	if changedAgain || again != upgraded {
		t.Error("upgrade is not idempotent")
	}

	custom := "{\n\torder coraza_waf first\n\temail ops@example.com\n}\n"

	got, changedCustom := UpgradeGlobalOptions(custom)
	if changedCustom || got != custom {
		t.Errorf("hand-edited global block must be left alone, got:\n%s", got)
	}
}
