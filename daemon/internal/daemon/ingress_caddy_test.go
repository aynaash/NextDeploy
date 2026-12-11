package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func proxiesOf(list ...string) caddy.ClientIP {
	return caddy.ClientIP{Source: caddy.ClientIPProxies, Proxies: list, ProxyProtocol: false}
}

// seedLiveApp writes a live release for app whose metadata says meta.
func seedLiveApp(t *testing.T, handler *CommandHandler, app string, meta *nextcore.NextCorePayload) {
	t.Helper()

	release := filepath.Join(handler.dirs().apps, app, "releases", "r1")

	encoded, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}

	writeCommandHandlerFile(t, filepath.Join(release, ".nextdeploy", "metadata.json"), string(encoded))

	err = os.Symlink(release, filepath.Join(handler.dirs().apps, app, "current"))
	if err != nil {
		t.Fatal(err)
	}
}

func TestReleaseClientIPCarriesTheProxies(t *testing.T) {
	meta := new(nextcore.NextCorePayload)
	meta.Config.TrustedProxies = []string{"10.0.0.0/16"}
	meta.Config.ProxyProtocol = true

	got := releaseClientIP(meta)
	if got.Source != caddy.ClientIPProxies || !slices.Equal(got.Proxies, []string{"10.0.0.0/16"}) || !got.ProxyProtocol {
		t.Fatalf("releaseClientIP = %+v", got)
	}

	if releaseClientIP(nil).Source != caddy.ClientIPDirect {
		t.Fatal("no metadata trusts no proxy")
	}
}

// Two apps behind provider load balancers share the global block: shipping
// one keeps the other's proxies trusted.
func TestHostClientIPTrustsEveryAppsProxies(t *testing.T) {
	handler := newSecretsTestHandler(t)

	other := new(nextcore.NextCorePayload)
	other.Config.TrustedProxies = []string{"192.168.0.0/24", "10.0.0.0/16"}
	seedLiveApp(t, handler, "blog", other)

	got, err := handler.hostClientIP("shop", proxiesOf("10.0.0.0/16"))
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"10.0.0.0/16", "192.168.0.0/24"}
	if got.Source != caddy.ClientIPProxies || !slices.Equal(got.Proxies, want) {
		t.Fatalf("hostClientIP = %+v, want proxies %v", got, want)
	}

	// A direct app shipped next to it keeps the load balancer trusted.
	got, err = handler.hostClientIP("docs", clientIPOf(caddy.ClientIPDirect))
	if err != nil || got.Source != caddy.ClientIPProxies {
		t.Fatalf("direct ship next to an external app = %+v, %v", got, err)
	}
}

func TestHostClientIPRefusesCloudflareNextToALoadBalancer(t *testing.T) {
	handler := newSecretsTestHandler(t)

	cloudflare := new(nextcore.NextCorePayload)
	cloudflare.Config.BehindCloudflare = true
	seedLiveApp(t, handler, "blog", cloudflare)

	_, err := handler.hostClientIP("shop", proxiesOf("10.0.0.0/16"))
	if !errors.Is(err, errClientIPConflict) || !strings.Contains(err.Error(), "blog behind Cloudflare, shop") {
		t.Fatalf("want a conflict naming both apps, got %v", err)
	}
}

func TestHostClientIPRefusesMixedProxyProtocol(t *testing.T) {
	handler := newSecretsTestHandler(t)

	other := new(nextcore.NextCorePayload)
	other.Config.TrustedProxies = []string{"10.0.0.0/16"}
	other.Config.ProxyProtocol = true
	seedLiveApp(t, handler, "blog", other)

	_, err := handler.hostClientIP("shop", proxiesOf("10.0.0.0/16"))
	if !errors.Is(err, errClientIPConflict) || !strings.Contains(err.Error(), "proxy_protocol") {
		t.Fatalf("want a proxy_protocol conflict, got %v", err)
	}
}

// A ship with ingress.type external writes the proxies block, and the next
// direct ship takes it out again.
func TestEnsureMainCaddyfileForProxies(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	err := manager.EnsureMainCaddyfileFor(proxiesOf("10.0.0.0/16"))
	if err != nil {
		t.Fatal(err)
	}

	got := readCaddyTestFile(t, manager.mainCaddyfile)
	if !strings.Contains(got, "trusted_proxies static 10.0.0.0/16\n") || !strings.Contains(got, "trusted_proxies_strict") {
		t.Fatalf("external ship did not trust the load balancer:\n%s", got)
	}

	err = manager.EnsureMainCaddyfile()
	if err != nil {
		t.Fatal(err)
	}

	if again := readCaddyTestFile(t, manager.mainCaddyfile); again != got {
		t.Errorf("daemon startup changed the proxies block:\n%s", again)
	}

	err = manager.EnsureMainCaddyfileFor(clientIPOf(caddy.ClientIPDirect))
	if err != nil {
		t.Fatal(err)
	}

	if direct := readCaddyTestFile(t, manager.mainCaddyfile); strings.Contains(direct, "\ttrusted_proxies") {
		t.Errorf("direct ship kept trusting the load balancer:\n%s", direct)
	}
}

func writeOriginCert(t *testing.T, manager *CaddyManager, app, crt, key string) {
	t.Helper()

	err := os.MkdirAll(manager.tlsDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	writeCaddyTestFile(t, filepath.Join(manager.tlsDir, app+".crt"), crt)
	writeCaddyTestFile(t, filepath.Join(manager.tlsDir, app+".key"), key)
}

func TestOriginCertNeedsBothFiles(t *testing.T) {
	manager := newCaddyManagerForTest(t)

	if _, _, ok := manager.originCert("shop"); ok {
		t.Fatal("no files: no certificate")
	}

	writeOriginCert(t, manager, "shop", "cert", "")

	if _, _, ok := manager.originCert("shop"); ok {
		t.Fatal("an empty key must not be used")
	}

	writeOriginCert(t, manager, "shop", "cert", "key")

	crt, key, ok := manager.originCert("shop")
	if !ok || crt != filepath.Join(manager.tlsDir, "shop.crt") || key != filepath.Join(manager.tlsDir, "shop.key") {
		t.Fatalf("originCert = %q %q %v", crt, key, ok)
	}
}

func TestWithOriginCertOnlyWhenTheReleaseAsks(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	site := testAppSite("shop", "/opt/nextdeploy/apps/shop/current", ".next")
	fragment := "example.com {\n\timport nextdeploy_bans\n}\n"

	writeOriginCert(t, manager, "shop", "cert", "key")

	// Files left over from an earlier ingress must not take over a release
	// that no longer asks for them: browsers do not trust Origin CA.
	if got := manager.withOriginCert(site, fragment); got != fragment {
		t.Fatalf("release without origin_ca got:\n%s", got)
	}

	site.OriginCA = true

	got := manager.withOriginCert(site, fragment)
	if !strings.Contains(got, "\ttls "+filepath.Join(manager.tlsDir, "shop.crt")+" "+filepath.Join(manager.tlsDir, "shop.key")+"\n") {
		t.Fatalf("origin_ca release did not use the installed certificate:\n%s", got)
	}

	site.AppName = "blog"
	if kept := manager.withOriginCert(site, fragment); kept != fragment {
		t.Fatalf("no certificate installed: keep Caddy's own, got:\n%s", kept)
	}
}
