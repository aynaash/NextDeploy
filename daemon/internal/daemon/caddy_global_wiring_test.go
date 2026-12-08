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

// When one app on a VPS is behind Cloudflare and another is direct, shipping
// the direct app must not strip trusted_proxies from the shared Caddyfile.
func TestHostClientIPSourcePreservesCloudflareAcrossApps(t *testing.T) {
	handler := newSecretsTestHandler(t)

	// Missing apps directory falls back to the shipping app's own mode.
	if got := handler.hostClientIPSource("direct", caddy.ClientIPDirect); got != caddy.ClientIPDirect {
		t.Fatalf("missing apps dir = %v, want direct", got)
	}

	if got := handler.hostClientIPSource("cf", caddy.ClientIPCloudflare); got != caddy.ClientIPCloudflare {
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

	if got := handler.hostClientIPSource("direct-app", caddy.ClientIPDirect); got != caddy.ClientIPCloudflare {
		t.Fatalf("with co-hosted cloudflare app = %v, want cloudflare", got)
	}

	// Once the Cloudflare app itself switches to direct, host reverts to direct.
	if got := handler.hostClientIPSource("cf-app", caddy.ClientIPDirect); got != caddy.ClientIPDirect {
		t.Fatalf("cloudflare app turning off = %v, want direct", got)
	}
}
