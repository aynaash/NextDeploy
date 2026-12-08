package caddy

import (
	"strings"
	"testing"
)

func TestGlobalOptionsTrustsOnlyCloudflare(t *testing.T) {
	t.Parallel()

	global := GlobalOptionsFor(ClientIPCloudflare)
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

func TestCloudflareProxyRangesReturnsAFreshCopy(t *testing.T) {
	t.Parallel()

	first := CloudflareProxyRanges()
	if len(first) == 0 {
		t.Fatal("CloudflareProxyRanges returned no ranges")
	}

	want := first[0]
	first[0] = "0.0.0.0/0"
	_ = append(first[:1], "10.0.0.0/8")

	second := CloudflareProxyRanges()
	if second[0] != want || len(second) != len(first) {
		t.Fatalf("mutating one result leaked into the next call: got %q (len %d), want %q (len %d)",
			second[0], len(second), want, len(first))
	}

	if strings.Contains(GlobalOptions(), "0.0.0.0/0") {
		t.Fatal("a caller's mutation widened the trusted proxy set in GlobalOptions")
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

// v130Global is the block v1.3.0 wrote: it trusted X-Forwarded-For from any
// Cloudflare address, and a free Cloudflare Worker can set that header.
func v130Global() string {
	return "{\n\torder coraza_waf first\n\tservers {\n\t\ttrusted_proxies static " +
		strings.Join(CloudflareProxyRanges(), " ") +
		"\n\t\tclient_ip_headers CF-Connecting-IP X-Forwarded-For\n\t}\n}\n"
}

func TestGlobalOptionsTrustCloudflareOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	direct := GlobalOptionsFor(ClientIPDirect)
	if strings.Contains(direct, "trusted_proxies") || !strings.Contains(direct, GlobalOptionsMarker) {
		t.Fatalf("without behind_cloudflare no proxy is trusted (marker kept as a comment):\n%s", direct)
	}

	cloudflare := GlobalOptionsFor(ClientIPCloudflare)
	if !strings.Contains(cloudflare, "trusted_proxies static 173.245.48.0/20") ||
		!strings.Contains(cloudflare, "\t\tclient_ip_headers CF-Connecting-IP\n") {
		t.Fatalf("behind_cloudflare trusts Cloudflare's CF-Connecting-IP:\n%s", cloudflare)
	}

	for _, block := range []string{direct, cloudflare} {
		if strings.Contains(block, "X-Forwarded-For") {
			t.Fatalf("X-Forwarded-For is client-settable through a Cloudflare Worker:\n%s", block)
		}
	}
}

func TestUpgradeDropsForwardedForFromTheV130Block(t *testing.T) {
	t.Parallel()

	got, changed := UpgradeGlobalOptions(v130Global() + "import /etc/caddy/nextdeploy.d/*.caddy\n")
	if !changed || strings.Contains(got, "X-Forwarded-For") || !strings.Contains(got, "trusted_proxies") ||
		!strings.HasSuffix(got, "import /etc/caddy/nextdeploy.d/*.caddy\n") {
		t.Fatalf("v1.3.0 block should keep its Cloudflare trust but lose X-Forwarded-For:\n%s", got)
	}
}

func TestConvergeGlobalOptionsFollowsTheConfig(t *testing.T) {
	t.Parallel()

	tail := "import /etc/caddy/nextdeploy.d/*.caddy\n"
	starts := []string{
		"{\n\torder coraza_waf first\n}\n", v130Global(), GlobalOptionsFor(ClientIPDirect), GlobalOptionsFor(ClientIPCloudflare),
	}

	for _, start := range starts {
		for _, source := range []ClientIPSource{ClientIPDirect, ClientIPCloudflare} {
			got, _ := ConvergeGlobalOptions(start+tail, source)
			if got != GlobalOptionsFor(source)+tail {
				t.Fatalf("source=%v from\n%s\ngot\n%s", source, start, got)
			}
		}
	}

	custom := "{\n\torder coraza_waf first\n\t# client_ip_headers CF-Connecting-IP  (hand-edited)\n}\n" + tail
	if got, changed := ConvergeGlobalOptions(custom, ClientIPCloudflare); changed || got != custom {
		t.Fatalf("a hand-edited block is the operator's:\n%s", got)
	}
}
