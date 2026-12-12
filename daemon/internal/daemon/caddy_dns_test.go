package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// testDNSToken has the shape of a Cloudflare API token; it is not one.
const testDNSToken = "abcdefghijABCDEFGHIJ0123456789abcdefghij"

// Caddy validation failures for TestValidationErrorAboutTheDNSModuleSaysRunPrepare.
var (
	errTestModuleMissing = errors.New("caddy validation failed: module not registered: dns.providers.cloudflare")
	errTestOtherCaddy    = errors.New("caddy validation failed: unrecognized directive")
)

func dnsSafeConfig(provider string) *config.SafeConfig {
	return &config.SafeConfig{
		AppName: "shop", Domain: "shop.example.com", Port: 3000, Environment: "production",
		TargetType: "vps", HSTS: nil, BehindCloudflare: false, DNSProvider: provider,
		WAF: nil, CSP: nil, TrustedProxies: nil, ProxyProtocol: false, OriginCA: false,
	}
}

// dnsTestManager is newCaddyManagerForTest with the caddy group resolved to
// the test user's own group, so the chown works without root.
func dnsTestManager(t *testing.T) *CaddyManager {
	t.Helper()

	manager := newCaddyManagerForTest(t)
	manager.lookupCaddyGID = func() (int, error) { return os.Getgid(), nil }

	return manager
}

func TestGenerateConfigWithADNSProviderReadsTheTokenFromAFile(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := dnsTestManager(t)

	site := testAppSite("shop", filepath.Join(t.TempDir(), "releases", "r1"), ".next")
	site.DNSProvider, site.DNSToken = "cloudflare", testDNSToken+"\n"

	err := manager.GenerateConfig(site)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	tokenPath := filepath.Join(filepath.Dir(manager.configDir), "nextdeploy-dns", "shop.token")
	fragment := readCaddyTestFile(t, filepath.Join(manager.configDir, "shop.caddy"))

	if !strings.Contains(fragment, "dns cloudflare {file."+tokenPath+"}") {
		t.Errorf("fragment does not read the token file %s:\n%s", tokenPath, fragment)
	}

	if strings.Contains(fragment, testDNSToken) {
		t.Fatal("the token itself is in the fragment")
	}

	if got := readCaddyTestFile(t, tokenPath); got != testDNSToken+"\n" {
		t.Errorf("token file = %q", got)
	}

	for path, want := range map[string]os.FileMode{tokenPath: dnsTokenFilePerm, filepath.Dir(tokenPath): dnsTokenDirPerm} {
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatal(statErr)
		}

		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %o, want %o", path, info.Mode().Perm(), want)
		}
	}

	// Unsetting the token (or the provider) goes back to the HTTP challenge
	// and leaves no token behind.
	site.DNSToken = ""

	err = manager.GenerateConfig(site)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	if strings.Contains(readCaddyTestFile(t, filepath.Join(manager.configDir, "shop.caddy")), "dns cloudflare") {
		t.Error("fragment still uses DNS-01 without a token")
	}

	_, statErr := os.Stat(tokenPath)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("stale token file left behind: %v", statErr)
	}
}

func TestGenerateConfigIgnoresAnUnsupportedDNSProvider(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := dnsTestManager(t)

	site := testAppSite("shop", filepath.Join(t.TempDir(), "releases", "r1"), ".next")
	site.DNSProvider, site.DNSToken = "route53", testDNSToken

	err := manager.GenerateConfig(site)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	if strings.Contains(readCaddyTestFile(t, filepath.Join(manager.configDir, "shop.caddy")), "tls {") {
		t.Error("an unsupported provider got a tls block")
	}
}

func TestGenerateConfigFailsWhenTheTokenCannotBeWritten(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := dnsTestManager(t)

	site := testAppSite("shop", filepath.Join(t.TempDir(), "releases", "r1"), ".next")
	site.DNSProvider, site.DNSToken = "cloudflare", testDNSToken

	manager.lookupCaddyGID = func() (int, error) { return 0, errInjectedDNS }

	err := manager.GenerateConfig(site)
	if !errors.Is(err, errInjectedDNS) {
		t.Fatalf("GenerateConfig = %v, want the group lookup failure", err)
	}

	manager.lookupCaddyGID = func() (int, error) { return os.Getgid(), nil }
	blocker := filepath.Join(t.TempDir(), "file")
	writeCaddyTestFile(t, blocker, "x")
	manager.dnsTokenDir = filepath.Join(blocker, "sub")

	err = manager.GenerateConfig(site)
	if err == nil || !strings.Contains(err.Error(), "create") {
		t.Fatalf("GenerateConfig = %v, want the token dir failure", err)
	}
}

var errInjectedDNS = errors.New("injected")

func TestRemoveConfigRemovesTheDNSToken(t *testing.T) {
	manager := dnsTestManager(t)

	path, err := manager.syncDNSToken("shop", "cloudflare", testDNSToken)
	if err != nil {
		t.Fatal(err)
	}

	err = manager.RemoveConfig("shop")
	if err != nil {
		t.Fatalf("RemoveConfig: %v", err)
	}

	_, statErr := os.Stat(path)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("token file survived destroy: %v", statErr)
	}
}

func TestCaddyGIDLooksUpTheGroup(t *testing.T) {
	t.Parallel()

	manager := new(CaddyManager)

	_, err := manager.caddyGID()
	if err != nil && !strings.Contains(err.Error(), caddyGroupName) {
		t.Errorf("caddyGID error does not name the group: %v", err)
	}

	if manager.dnsTokenDirPath() != caddy.DNSTokenDir {
		t.Errorf("default token dir = %s, want %s", manager.dnsTokenDirPath(), caddy.DNSTokenDir)
	}
}

func TestValidationErrorAboutTheDNSModuleSaysRunPrepare(t *testing.T) {
	t.Parallel()

	got := explainDNSModuleError(fmt.Errorf("validate: %w", errTestModuleMissing))
	if !errors.Is(got, errCaddyDNSModule) || !errors.Is(got, errTestModuleMissing) {
		t.Errorf("explainDNSModuleError = %v", got)
	}

	got = explainDNSModuleError(errTestOtherCaddy)
	if !errors.Is(got, errTestOtherCaddy) || errors.Is(got, errCaddyDNSModule) {
		t.Errorf("unrelated error changed: %v", got)
	}

	if explainDNSModuleError(nil) != nil {
		t.Error("nil error became non-nil")
	}
}

func TestDNSSiteReadsTheTokenSecret(t *testing.T) {
	handler := newSecretsTestHandler(t)

	provider, token := handler.dnsSite("shop", dnsSafeConfig("route53"))
	if provider != "" || token != "" {
		t.Errorf("unsupported provider = %q, %q", provider, token)
	}

	provider, token = handler.dnsSite("shop", nil)
	if provider != "" || token != "" {
		t.Errorf("no config = %q, %q", provider, token)
	}

	safe := dnsSafeConfig("cloudflare")

	provider, token = handler.dnsSite("shop", safe)
	if provider != "cloudflare" || token != "" {
		t.Errorf("no token secret = %q, %q", provider, token)
	}

	err := handler.saveSecrets("shop", map[string]string{caddy.DNSTokenSecret: testDNSToken, "OTHER": "x"})
	if err != nil {
		t.Fatal(err)
	}

	_, token = handler.dnsSite("shop", safe)
	if token != testDNSToken {
		t.Errorf("token = %q", token)
	}

	// The app's own environment never gets it.
	releaseDir := t.TempDir()

	err = handler.renderEnvFile("shop", releaseDir, nil)
	if err != nil {
		t.Fatal(err)
	}

	env := readSecretsTestFile(t, handler.renderedEnvPath("shop", filepath.Base(releaseDir)))
	if strings.Contains(env, caddy.DNSTokenSecret) || !strings.Contains(env, "OTHER") {
		t.Errorf("app env file = %q", env)
	}

	writeCaddyTestFile(t, filepath.Join(handler.secretsDir, "broken.json"), "{")

	provider, token = handler.dnsSite("broken", safe)
	if provider != "cloudflare" || token != "" {
		t.Errorf("unreadable secrets = %q, %q", provider, token)
	}
}

// A restore re-renders the fragment from the release, with or without the
// sidecar; it must keep the DNS-01 challenge the deploy set up.
func TestRestoredAppSiteKeepsTheDNSChallenge(t *testing.T) {
	handler := newSecretsTestHandler(t)

	err := handler.saveSecrets("shop", map[string]string{caddy.DNSTokenSecret: testDNSToken})
	if err != nil {
		t.Fatal(err)
	}

	meta := enabledSidecarMeta()
	meta.Config = *dnsSafeConfig("cloudflare")
	meta.Config.OriginCA = true

	for _, sidecarPort := range []int{0, 4000} {
		site := handler.restoredAppSite("shop", "/opt/nextdeploy/apps/shop/releases/r1", 3000, sidecarPort, meta)
		if site.DNSProvider != "cloudflare" || site.DNSToken != testDNSToken {
			t.Errorf("sidecar %d: DNS = %q, %q", sidecarPort, site.DNSProvider, site.DNSToken)
		}

		if !site.OriginCA || site.SidecarPort != sidecarPort {
			t.Errorf("sidecar %d: site = %+v", sidecarPort, site)
		}
	}
}

// An installed Origin CA certificate needs no ACME challenge, so it wins over
// ssl_config.dns_provider: one tls directive, and no token file on disk.
// Without the certificate the site keeps DNS-01.
func TestOriginCertificateWinsOverDNS01(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := dnsTestManager(t)

	site := testAppSite("store", filepath.Join(t.TempDir(), "releases", "r1"), ".next")
	site.DNSProvider, site.DNSToken, site.OriginCA = "cloudflare", testDNSToken, true
	tokenPath := manager.dnsTokenPath("store")

	err := manager.GenerateConfig(site)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	fragment := readCaddyTestFile(t, filepath.Join(manager.configDir, "store.caddy"))
	if !strings.Contains(fragment, "dns cloudflare {file."+tokenPath+"}") {
		t.Fatalf("no certificate installed: want DNS-01, got:\n%s", fragment)
	}

	writeOriginCert(t, manager, "store", "origin certificate", "key")

	err = manager.GenerateConfig(site)
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	fragment = readCaddyTestFile(t, filepath.Join(manager.configDir, "store.caddy"))
	if strings.Contains(fragment, "dns cloudflare") || strings.Count(fragment, "\ttls ") != 1 ||
		!strings.Contains(fragment, "\ttls "+filepath.Join(manager.tlsDir, "store.crt")+" ") {
		t.Errorf("origin_ca with a certificate must serve it, with no DNS-01:\n%s", fragment)
	}

	_, statErr := os.Stat(tokenPath)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("token file kept with the Origin CA certificate: %v", statErr)
	}
}
