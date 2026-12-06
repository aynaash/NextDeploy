package caddy

import (
	"strings"
	"testing"
)

func TestGlobalOptionsTrustsOnlyCloudflare(t *testing.T) {
	g := GlobalOptions()
	for _, want := range []string{"order coraza_waf first", "trusted_proxies static", "173.245.48.0/20", "2606:4700::/32", GlobalOptionsMarker} {
		if !strings.Contains(g, want) {
			t.Errorf("GlobalOptions missing %q:\n%s", want, g)
		}
	}

	if strings.Count(g, "{") != strings.Count(g, "}") {
		t.Errorf("unbalanced braces:\n%s", g)
	}
}

func TestUpgradeGlobalOptions(t *testing.T) {
	legacy := "{\n\torder coraza_waf first\n}\n\nimport /etc/caddy/nextdeploy.d/*.caddy\n# note\n"

	up, ok := UpgradeGlobalOptions(legacy)
	if !ok || !strings.Contains(up, GlobalOptionsMarker) || !strings.Contains(up, "# note") {
		t.Fatalf("legacy block not upgraded (ok=%v):\n%s", ok, up)
	}

	if again, ok := UpgradeGlobalOptions(up); ok || again != up {
		t.Errorf("upgrade is not idempotent")
	}

	custom := "{\n\torder coraza_waf first\n\temail ops@example.com\n}\n"
	if got, ok := UpgradeGlobalOptions(custom); ok || got != custom {
		t.Errorf("hand-edited global block must be left alone, got:\n%s", got)
	}
}
