package caddy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// emptyRoutesManifest is what `next build` writes for an app with no
// next.config headers, redirects, rewrites, i18n or basePath: only Next's own
// internal trailing-slash redirect.
const emptyRoutesManifest = `{"version":3,"basePath":"","redirects":[{"source":"/:path+/",` +
	`"destination":"/:path+","internal":true,"statusCode":308,"regex":"^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))/$"}],` +
	`"headers":[],"rewrites":{"beforeFiles":[],"afterFiles":[],"fallback":[]}}`

const emptyEdgeManifest = `{"version":3,"middleware":{},"functions":{},"sortedMiddleware":[]}`

// nodeProxyManifest is the functions-config-manifest.json of a Next 16 app
// whose proxy.ts has no matcher: Next runs it for every path, /_next/static
// included.
const nodeProxyManifest = `{"version":1,"functions":{"/_middleware":{"runtime":"nodejs",` +
	`"matchers":[{"regexp":"^.*$","originalSource":"/:path*"}]}}}`

// releaseDir writes a fake release with the given build manifests (relative to
// .next) and returns its path under a releases/ directory.
func releaseDir(tb testing.TB, files map[string]string) string {
	tb.Helper()

	dir := filepath.Join(tb.TempDir(), "apps", "demo", "releases", "7")
	for name, body := range files {
		full := filepath.Join(dir, ".next", filepath.FromSlash(name))

		err := os.MkdirAll(filepath.Dir(full), 0o750)
		if err != nil {
			tb.Fatal(err)
		}

		err = os.WriteFile(full, []byte(body), 0o600)
		if err != nil {
			tb.Fatal(err)
		}
	}

	return dir
}

// plainBuild is a build with nothing in Next's router layer.
func plainBuild() map[string]string {
	return map[string]string{
		"routes-manifest.json":                  emptyRoutesManifest,
		"server/middleware-manifest.json":       emptyEdgeManifest,
		"server/functions-config-manifest.json": `{"version":1,"functions":{}}`,
	}
}

func siteFor(appDir string) *SiteSpec {
	return &SiteSpec{
		Domain: "example.com", OutputMode: "standalone", AppDir: appDir, ExportDir: "", DistDir: "",
		Features: nil, Port: 3000, SidecarPort: 0, HSTS: HSTS{IncludeSubdomains: false, Preload: false},
		DNSProvider:  "",
		DNSTokenFile: "",
		WAF:          WAFDetect,
		CSP:          CSP{Enforce: false, Allow: nil},
	}
}

func TestPublicServedFromDiskOnlyWhenRouterLayerIsEmpty(t *testing.T) {
	t.Parallel()

	got := GenerateCaddyfile(siteFor(releaseDir(t, plainBuild())))
	if !strings.Contains(got, "file_server @publicAsset") {
		t.Fatalf("a build with no proxy/headers/rewrites should serve public/ from disk:\n%s", got)
	}

	if !strings.Contains(got, "handle_path /_next/static/*") {
		t.Fatalf("hashed assets should stay on Caddy:\n%s", got)
	}
}

func TestPublicIsProxiedWhenTheRouterLayerHasWork(t *testing.T) {
	t.Parallel()

	withHeaders := plainBuild()
	withHeaders["routes-manifest.json"] = strings.Replace(emptyRoutesManifest, `"headers":[]`,
		`"headers":[{"source":"/secret/:path*","headers":[{"key":"X-Robots-Tag","value":"noindex"}]}]`, 1)

	withProxy := plainBuild()
	withProxy["server/functions-config-manifest.json"] = nodeProxyManifest

	withEdge := plainBuild()
	withEdge["server/middleware-manifest.json"] = `{"version":3,"middleware":{"/":{"matchers":` +
		`[{"regexp":"^/secret(?:/.*)?$"}]}}}`

	withBasePath := plainBuild()
	withBasePath["routes-manifest.json"] = strings.Replace(emptyRoutesManifest, `"basePath":""`, `"basePath":"/docs"`, 1)

	withRewrite := plainBuild()
	withRewrite["routes-manifest.json"] = strings.Replace(emptyRoutesManifest, `"beforeFiles":[]`,
		`"beforeFiles":[{"source":"/logo.png","destination":"/api/logo"}]`, 1)

	cases := map[string]map[string]string{
		"next.config headers": withHeaders,
		"node proxy.ts":       withProxy,
		"edge middleware":     withEdge,
		"basePath":            withBasePath,
		"rewrite":             withRewrite,
		"no build manifests":  {},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := GenerateCaddyfile(siteFor(releaseDir(t, files)))
			if strings.Contains(got, "@publicAsset") || strings.Contains(got, "/public\n") {
				t.Fatalf("public/ must go through Next when its router layer has work, got:\n%s", got)
			}

			if !strings.Contains(got, "reverse_proxy 127.0.0.1:3000") {
				t.Fatalf("no proxy to Next:\n%s", got)
			}
		})
	}
}

func TestDotfilesNeverServedFromDisk(t *testing.T) {
	t.Parallel()

	got := GenerateCaddyfile(siteFor(releaseDir(t, plainBuild())))
	if !strings.Contains(got, "not path */.*") {
		t.Fatalf("dot-segment paths (/.env, /.git/config) must fall through to Next:\n%s", got)
	}

	if !strings.Contains(got, "hide .*") {
		t.Fatalf("file_server must hide dotfiles as a second line of defense:\n%s", got)
	}
}

func TestStaticGoesThroughNodeWhenTheProxyMatchesIt(t *testing.T) {
	t.Parallel()

	files := plainBuild()
	files["server/functions-config-manifest.json"] = nodeProxyManifest
	got := GenerateCaddyfile(siteFor(releaseDir(t, files)))

	if strings.Contains(got, "handle_path /_next/static/*") {
		t.Fatalf("proxy.ts matches /_next/static, so Caddy must not answer it alone:\n%s", got)
	}

	for _, want := range []string{"handle /_next/static/*", "handle_response @staleAsset", "uri strip_prefix /_next/static"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q (Node first, shared_static for older releases' assets):\n%s", want, got)
		}
	}
}

func TestStaticStaysOnCaddyWhenNoMatcherCoversIt(t *testing.T) {
	t.Parallel()

	files := plainBuild()
	files["server/functions-config-manifest.json"] = `{"version":1,"functions":{"/_middleware":` +
		`{"runtime":"nodejs","matchers":[{"regexp":"^/secret(?:/.*)?$"}]}}}`
	got := GenerateCaddyfile(siteFor(releaseDir(t, files)))

	if !strings.Contains(got, "handle_path /_next/static/*") {
		t.Fatalf("a /secret-only matcher never sees /_next/static:\n%s", got)
	}

	if strings.Contains(got, "@publicAsset") {
		t.Fatalf("but public/ must still go through the proxy:\n%s", got)
	}
}

func TestUnparseableMatcherCountsAsMatching(t *testing.T) {
	t.Parallel()

	// Next's negative matchers use lookaheads, which Go's regexp cannot
	// compile. Unknown means "might run", so the asset goes through Node.
	files := plainBuild()
	files["server/functions-config-manifest.json"] = `{"version":1,"functions":{"/_middleware":` +
		`{"runtime":"nodejs","matchers":[{"regexp":"^(?:\\/((?!_next\\/static).*))$"}]}}}`
	got := GenerateCaddyfile(siteFor(releaseDir(t, files)))

	if strings.Contains(got, "handle_path /_next/static/*") {
		t.Fatalf("an uncompilable matcher must be treated as matching:\n%s", got)
	}
}

func TestNoCSPWhenTheAppDefinesOne(t *testing.T) {
	t.Parallel()

	spec := siteFor(releaseDir(t, plainBuild()))

	var features nextcore.DetectedFeatures

	features.UserDefinedCSP = true
	spec.Features = &features

	got := GenerateCaddyfile(spec)
	if strings.Contains(got, "Content-Security-Policy") {
		t.Fatalf("the app's own CSP must not be joined by a second one from Caddy:\n%s", got)
	}
}

func TestSecurityHeadersNeverOverrideTheApp(t *testing.T) {
	t.Parallel()

	got := GenerateCaddyfile(siteFor(releaseDir(t, plainBuild())))
	for _, name := range []string{
		"Content-Security-Policy-Report-Only", "Strict-Transport-Security", "X-Frame-Options", "X-Content-Type-Options",
		"Referrer-Policy", "Permissions-Policy",
	} {
		if !strings.Contains(got, "\t?"+name+" ") {
			t.Errorf("%s must be a default (?), set only when the response has none:\n%s", name, got)
		}
	}
}

func TestHSTSSubdomainsAndPreloadAreOptIn(t *testing.T) {
	t.Parallel()

	got := GenerateCaddyfile(siteFor(releaseDir(t, plainBuild())))
	if !strings.Contains(got, `?Strict-Transport-Security "max-age=31536000"`) {
		t.Fatalf("default HSTS must be max-age only:\n%s", got)
	}

	spec := siteFor(releaseDir(t, plainBuild()))
	spec.HSTS.Preload = true

	got = GenerateCaddyfile(spec)
	if !strings.Contains(got, `?Strict-Transport-Security "max-age=31536000; includeSubDomains; preload"`) {
		t.Fatalf("preload implies includeSubDomains (the preload list requires it):\n%s", got)
	}

	spec.HSTS = HSTS{IncludeSubdomains: true, Preload: false}

	got = GenerateCaddyfile(spec)
	if !strings.Contains(got, `?Strict-Transport-Security "max-age=31536000; includeSubDomains"`) {
		t.Fatalf("include_subdomains alone:\n%s", got)
	}
}

func TestEveryFragmentHasBalancedBraces(t *testing.T) {
	t.Parallel()

	proxied := plainBuild()
	proxied["server/functions-config-manifest.json"] = nodeProxyManifest

	for _, files := range []map[string]string{plainBuild(), proxied, {}} {
		for _, sidecar := range []int{0, 4000} {
			spec := siteFor(releaseDir(t, files))
			spec.SidecarPort = sidecar

			got := GenerateCaddyfile(spec)
			if strings.Count(got, "{")-strings.Count(got, "{path}") != strings.Count(got, "}")-strings.Count(got, "{path}") {
				t.Fatalf("unbalanced braces (sidecar=%d) — the next imported fragment would land inside this site:\n%s",
					sidecar, got)
			}
		}
	}
}

func TestConfigMapping(t *testing.T) {
	t.Parallel()

	if got := HSTSFromConfig(nil); got.IncludeSubdomains || got.Preload {
		t.Fatalf("unset app.hsts = %+v", got)
	}

	if got := HSTSFromConfig(&config.HSTSConfig{IncludeSubdomains: false, Preload: true}); !got.Preload {
		t.Fatalf("preload lost: %+v", got)
	}

	if ClientIPSourceFromConfig(nil) != ClientIPDirect {
		t.Fatal("no config trusts no proxy")
	}

	safe := config.SafeConfig{
		AppName: "", Domain: "", Port: 0, Environment: "", TargetType: "", HSTS: nil, BehindCloudflare: true,
		DNSProvider:    "",
		WAF:            nil,
		CSP:            nil,
		TrustedProxies: nil, ProxyProtocol: false, OriginCA: false,
	}
	if ClientIPSourceFromConfig(&safe) != ClientIPCloudflare {
		t.Fatal("behind_cloudflare trusts Cloudflare")
	}
}
