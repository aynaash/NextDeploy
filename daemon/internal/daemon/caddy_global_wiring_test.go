package daemon

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// A ship converges the shared global block to the app's
// app.behind_cloudflare; daemon startup (no config) leaves it alone.
func TestEnsureMainCaddyfileForFollowsBehindCloudflare(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	err := manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	err = manager.EnsureMainCaddyfileFor(caddy.ClientIPCloudflare)
	if err != nil {
		t.Fatal(err)
	}

	got := readCaddyTestFile(t, manager.mainCaddyfile)
	if !strings.Contains(got, "CF-Connecting-IP") || strings.Contains(got, "X-Forwarded-For") {
		t.Fatalf("cloudflare ship did not trust CF-Connecting-IP only:\n%s", got)
	}

	err = manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	if again := readCaddyTestFile(t, manager.mainCaddyfile); again != got {
		t.Errorf("startup changed the Cloudflare trust:\n%s", again)
	}

	err = manager.EnsureMainCaddyfileFor(caddy.ClientIPDirect)
	if err != nil {
		t.Fatal(err)
	}

	if direct := readCaddyTestFile(t, manager.mainCaddyfile); strings.Contains(direct, "trusted_proxies") {
		t.Errorf("direct ship kept trusting Cloudflare:\n%s", direct)
	}
}

func TestReleaseCaddyOptionsFromMetadata(t *testing.T) {
	if releaseHSTS(nil) != nil || releaseClientIPSource(nil) != caddy.ClientIPDirect {
		t.Fatal("nil metadata must mean defaults")
	}

	meta := new(nextcore.NextCorePayload)
	meta.Config.HSTS = &config.HSTSConfig{IncludeSubdomains: true, Preload: false}
	meta.Config.BehindCloudflare = true

	if got := releaseHSTS(meta); got == nil || !got.IncludeSubdomains {
		t.Errorf("releaseHSTS = %+v", got)
	}

	if releaseClientIPSource(meta) != caddy.ClientIPCloudflare {
		t.Error("behind_cloudflare not mapped")
	}
}
