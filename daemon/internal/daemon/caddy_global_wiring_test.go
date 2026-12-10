package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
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

	err = manager.EnsureMainCaddyfileFor(clientIPOf(caddy.ClientIPCloudflare))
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

	err = manager.EnsureMainCaddyfileFor(clientIPOf(caddy.ClientIPDirect))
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

	if releaseWAF(nil) != nil || releaseWAF(meta) != nil {
		t.Error("no app.waf must stay nil (detect)")
	}

	meta.Config.WAF = &config.WAFConfig{Mode: config.WAFModeOff}
	if got := releaseWAF(meta); got == nil || got.Mode != config.WAFModeOff {
		t.Errorf("releaseWAF = %+v", got)
	}
}

// When one app on a VPS is behind Cloudflare and another is direct, shipping
// the direct app must not strip trusted_proxies from the shared Caddyfile.
func TestHostClientIPSourcePreservesCloudflareAcrossApps(t *testing.T) {
	handler := newSecretsTestHandler(t)

	// Missing apps directory falls back to the shipping app's own mode.
	if got := hostClientIPSourceOf(t, handler, "direct", caddy.ClientIPDirect); got != caddy.ClientIPDirect {
		t.Fatalf("missing apps dir = %v, want direct", got)
	}

	if got := hostClientIPSourceOf(t, handler, "cf", caddy.ClientIPCloudflare); got != caddy.ClientIPCloudflare {
		t.Fatalf("shipping cloudflare = %v, want cloudflare", got)
	}

	// Seed a co-hosted app with behind_cloudflare: true.
	cfRelease := filepath.Join(handler.dirs().apps, "cf-app", "releases", "r1")
	meta := new(nextcore.NextCorePayload)
	meta.Config.BehindCloudflare = true

	encoded, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}

	writeCommandHandlerFile(t, filepath.Join(cfRelease, ".nextdeploy", "metadata.json"), string(encoded))

	err = os.Symlink(cfRelease, filepath.Join(handler.dirs().apps, "cf-app", "current"))
	if err != nil {
		t.Fatal(err)
	}

	// A stray app dir without a current symlink must be skipped cleanly.
	err = os.MkdirAll(filepath.Join(handler.dirs().apps, "orphan"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	if got := hostClientIPSourceOf(t, handler, "direct-app", caddy.ClientIPDirect); got != caddy.ClientIPCloudflare {
		t.Fatalf("with co-hosted cloudflare app = %v, want cloudflare", got)
	}

	// Once the Cloudflare app itself switches to direct, host reverts to direct.
	if got := hostClientIPSourceOf(t, handler, "cf-app", caddy.ClientIPDirect); got != caddy.ClientIPDirect {
		t.Fatalf("cloudflare app turning off = %v, want direct", got)
	}
}

// clientIPOf is a ClientIP with no proxies.
func clientIPOf(source caddy.ClientIPSource) caddy.ClientIP {
	return caddy.ClientIP{Source: source, Proxies: nil, ProxyProtocol: false}
}

// hostClientIPSourceOf is hostClientIP for a shipping app without proxies,
// reduced to its source.
func hostClientIPSourceOf(t *testing.T, handler *CommandHandler, app string, source caddy.ClientIPSource) caddy.ClientIPSource {
	t.Helper()

	got, err := handler.hostClientIP(app, clientIPOf(source))
	if err != nil {
		t.Fatal(err)
	}

	return got.Source
}
