package adapter

import (
	"reflect"
	"slices"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcompile"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// newRemotePattern returns an image remote pattern for protocol://hostname.
func newRemotePattern(protocol, hostname string) nextcore.ImageRemotePattern {
	var pattern nextcore.ImageRemotePattern

	pattern.Protocol = protocol
	pattern.Hostname = hostname

	return pattern
}

// newMatcher returns a middleware matcher with pathname and pattern set.
func newMatcher(pathname, pattern string) nextcore.MiddlewareRoute {
	var matcher nextcore.MiddlewareRoute

	matcher.Pathname = pathname
	matcher.Pattern = pattern

	return matcher
}

// newMiddleware returns a middleware config with the given matchers.
func newMiddleware(path, runtime string, matchers ...nextcore.MiddlewareRoute) *nextcore.MiddlewareConfig {
	mw := new(nextcore.MiddlewareConfig)
	mw.Path = path
	mw.Runtime = runtime
	mw.Matchers = matchers

	return mw
}

func TestToCompilePayload_MapsAllFields(t *testing.T) {
	meta := newStandaloneMeta("demo", "build-id-42")
	meta.GitCommit = "abc123"
	meta.AssetVersion = "content-hash-42"
	meta.RouteInfo.StaticRoutes = []string{"/", "/about"}
	meta.RouteInfo.DynamicRoutes = []string{"/blog/[slug]"}
	meta.RouteInfo.SSGRoutes = map[string]string{"/about": "/about.html"}
	meta.RouteInfo.ISRRoutes = map[string]string{"/news": "/news.html"}
	meta.RouteInfo.ISRDetail = []nextcore.ISRRoute{{Path: "/news", Tags: []string{"t1"}, Revalidate: 60}}
	meta.RouteInfo.APIRoutes = []string{"/api/x"}
	meta.RouteInfo.SSRRoutes = []string{"/dashboard"}
	meta.RouteInfo.MiddlewareRoutes = []string{"/"}
	meta.RouteInfo.FallbackRoutes = map[string]string{}
	meta.Middleware = newMiddleware("middleware.ts", "edge", newMatcher("/api/:path*", "^/api/.*"))
	meta.ImageConfig = new(nextcore.ImageConfig)
	meta.ImageConfig.RemotePatterns = []nextcore.ImageRemotePattern{newRemotePattern("https", "cdn.example.com")}
	meta.ImageConfig.Domains = []string{"images.example.com"}
	meta.ImageConfig.Formats = []string{"image/avif"}
	meta.ImageConfig.DeviceSizes = []int{640, 1080}
	meta.ImageConfig.ImageSizes = []int{64}
	meta.ImageConfig.Qualities = []int{50, 75}
	meta.ImageConfig.RemotePatterns[0].Search = "?v=1"
	meta.ImageConfig.RemotePatterns[0].SearchConfigured = true
	meta.ImageConfig.LocalPatterns = []nextcore.ImageLocalPattern{{Pathname: "/assets/**", Search: "", SearchConfigured: true}}
	meta.ImageConfig.LocalPatternsConfigured = true

	got := toCompilePayload(meta, nil)

	if got.AppName != "demo" {
		t.Errorf("AppName: got %q", got.AppName)
	}

	if got.DistDir != ".next" {
		t.Errorf("DistDir: got %q", got.DistDir)
	}

	if got.OutputMode != "standalone" {
		t.Errorf("OutputMode: got %q", got.OutputMode)
	}

	if !got.HasAppRouter {
		t.Error("HasAppRouter lost")
	}

	if got.BuildID != "build-id-42" {
		t.Errorf("BuildID: got %q", got.BuildID)
	}

	if got.AssetVersion != "content-hash-42" {
		t.Errorf("AssetVersion: got %q", got.AssetVersion)
	}

	if got.GitCommit != "abc123" {
		t.Errorf("GitCommit: got %q", got.GitCommit)
	}

	// Routes passed through (same shape).
	if len(got.Routes.StaticRoutes) != 2 {
		t.Errorf("StaticRoutes: got %v", got.Routes.StaticRoutes)
	}

	if got.Routes.SSGRoutes["/about"] != "/about.html" {
		t.Error("SSGRoutes lost entry")
	}

	if len(got.Routes.ISRDetail) != 1 || got.Routes.ISRDetail[0].Revalidate != 60 {
		t.Errorf("ISRDetail lost: %+v", got.Routes.ISRDetail)
	}

	// Middleware retained (lossy matcher conversion).
	if got.Middleware == nil {
		t.Fatal("Middleware nil")
	}

	if got.Middleware.Runtime != "edge" {
		t.Errorf("Middleware runtime: got %q", got.Middleware.Runtime)
	}

	if len(got.Middleware.Matchers) != 1 {
		t.Fatalf("expected 1 matcher, got %d", len(got.Middleware.Matchers))
	}

	if got.Middleware.Matchers[0].Pathname != "/api/:path*" {
		t.Errorf("matcher pathname: %+v", got.Middleware.Matchers[0])
	}

	// Image config is preserved into the manifest payload for the runtime SSRF guard.
	if got.ImageConfig == nil {
		t.Fatal("ImageConfig nil")
	}

	if len(got.ImageConfig.RemotePatterns) != 1 {
		t.Fatalf("expected 1 remote pattern, got %d", len(got.ImageConfig.RemotePatterns))
	}

	if got.ImageConfig.RemotePatterns[0].Hostname != "cdn.example.com" {
		t.Errorf("remote pattern hostname: got %q", got.ImageConfig.RemotePatterns[0].Hostname)
	}

	// The ?w= / ?q= allowlists reach the runtime's /_next/image handler.
	if !slices.Equal(got.ImageConfig.DeviceSizes, []int{640, 1080}) || !slices.Equal(got.ImageConfig.ImageSizes, []int{64}) ||
		!slices.Equal(got.ImageConfig.Qualities, []int{50, 75}) {
		t.Errorf("image size allowlists: %v %v %v", got.ImageConfig.DeviceSizes, got.ImageConfig.ImageSizes, got.ImageConfig.Qualities)
	}

	// localPatterns and a remote pattern's search reach the handler, with
	// "declared" and "search set" kept apart from their absence.
	remote := got.ImageConfig.RemotePatterns[0]
	if remote.Search != "?v=1" || !remote.SearchConfigured {
		t.Errorf("remote pattern search: %+v", remote)
	}

	wantLocal := []nextcompile.ImageLocalPattern{{Pathname: "/assets/**", Search: "", SearchConfigured: true}}
	if !got.ImageConfig.LocalPatternsConfigured || !slices.Equal(got.ImageConfig.LocalPatterns, wantLocal) {
		t.Errorf("local patterns: %+v configured %v", got.ImageConfig.LocalPatterns, got.ImageConfig.LocalPatternsConfigured)
	}
}

func TestToCompilePayload_NilSafe(t *testing.T) {
	// Converter must never panic on nil inputs — DeployCompute gates on
	// static-export mode but defensive programming covers every call path.
	got := toCompilePayload(nil, nil)
	if got.AppName != "" {
		t.Errorf("expected zero payload, got %+v", got)
	}

	if got.Middleware != nil {
		t.Errorf("expected nil middleware, got %+v", got.Middleware)
	}
}

func TestToCompilePayload_NoMiddleware(t *testing.T) {
	meta := newTestMeta("nomw")
	meta.DistDir = ".next"

	got := toCompilePayload(meta, nil)
	if got.Middleware != nil {
		t.Errorf("expected nil middleware when nextcore has none; got %+v", got.Middleware)
	}

	if got.Proxy != nil {
		t.Errorf("expected nil proxy when nextcore has none; got %+v", got.Proxy)
	}
}

func TestToCompilePayload_ForwardsProxyAndPublicFiles(t *testing.T) {
	meta := newTestMeta("proxy-app")
	meta.Proxy = newMiddleware("proxy.ts", "nodejs", newMatcher("/:path*", "^/.*"))
	meta.StaticAssets = new(nextcore.StaticAssets)
	meta.StaticAssets.PublicDir = make([]nextcore.StaticAsset, 2)
	meta.StaticAssets.PublicDir[0].Path = "public/favicon.ico"
	meta.StaticAssets.PublicDir[0].PublicPath = "/favicon.ico"
	meta.StaticAssets.PublicDir[1].Path = "public/robots.txt"
	meta.StaticAssets.PublicDir[1].PublicPath = "/robots.txt"

	got := toCompilePayload(meta, nil)
	if got.Proxy == nil || got.Proxy.Path != "proxy.ts" || got.Proxy.Runtime != "nodejs" || len(got.Proxy.Matchers) != 1 {
		t.Fatalf("proxy not forwarded: %+v", got.Proxy)
	}

	if len(got.PublicFiles) != 2 || got.PublicFiles[0] != "favicon.ico" || got.PublicFiles[1] != "robots.txt" {
		t.Fatalf("public files not forwarded: %v", got.PublicFiles)
	}
}

// The runtime looks a request key up in publicFiles to serve extensionless
// public files, so each entry must be the R2 key the packager uploads the file
// under (its path below public/), not the project-relative path.
func TestPublicFileKeys_AreR2Keys(t *testing.T) {
	t.Parallel()

	assets := new(nextcore.StaticAssets)
	assets.PublicDir = make([]nextcore.StaticAsset, 2)
	assets.PublicDir[0].Path = "public/.well-known/apple-app-site-association"
	assets.PublicDir[0].PublicPath = "/.well-known/apple-app-site-association"
	assets.PublicDir[1].Path = "public/CNAME"
	assets.PublicDir[1].PublicPath = "/CNAME"

	got := publicFileKeys(assets)
	want := []string{".well-known/apple-app-site-association", "CNAME"}

	if !slices.Equal(got, want) {
		t.Fatalf("publicFileKeys = %q, want %q", got, want)
	}
}

func TestPublicFileKeys_EmptyIsNil(t *testing.T) {
	t.Parallel()

	if got := publicFileKeys(nil); got != nil {
		t.Errorf("nil assets: got %v", got)
	}

	if got := publicFileKeys(new(nextcore.StaticAssets)); got != nil {
		t.Errorf("no public files: got %v", got)
	}
}

func TestToCompilePayload_ForwardsNextConfig(t *testing.T) {
	meta := newTestMeta("app")
	meta.BasePath = "/docs"
	meta.AssetPrefix = "https://cdn.example.com"
	meta.TrailingSlash = true
	meta.SkipTrailingSlashRedirect = true
	meta.I18n = new(nextcore.I18nConfig)
	meta.I18n.Locales = []string{"en", "fr"}
	meta.I18n.DefaultLocale = "en"
	meta.I18n.LocaleDetection = true
	meta.I18n.Domains = []nextcore.Domain{{Domain: "example.nl", Locales: []string{"nl-BE"}, DefaultLocale: "nl-NL"}}
	meta.ImageConfig = new(nextcore.ImageConfig)
	meta.ImageConfig.Domains = []string{"img.example.com"}
	meta.ImageConfig.RemotePatterns = []nextcore.ImageRemotePattern{newRemotePattern("https", "cdn.example.com")}

	payload := toCompilePayload(meta, nil)

	if payload.BasePath != "/docs" {
		t.Errorf("BasePath = %q, want /docs", payload.BasePath)
	}

	if payload.AssetPrefix != "https://cdn.example.com" {
		t.Errorf("AssetPrefix = %q, want https://cdn.example.com", payload.AssetPrefix)
	}

	// trailingSlash decides which spelling of a path the Worker 308s to; it
	// was dropped here, so a deployed Worker always used the default.
	if !payload.TrailingSlash || !payload.SkipTrailingSlashRedirect {
		t.Errorf("trailingSlash not forwarded: %v / %v", payload.TrailingSlash, payload.SkipTrailingSlashRedirect)
	}

	if payload.I18n == nil || payload.I18n.DefaultLocale != "en" || len(payload.I18n.Locales) != 2 {
		t.Fatalf("I18n not forwarded: %+v", payload.I18n)
	}

	if !payload.I18n.LocaleDetection {
		t.Error("LocaleDetection not forwarded")
	}

	// Domain locales are path prefixes too: the edge guard strips them, so
	// dropping them here let "/nl-nl/admin" past an "/admin" rule.
	wantDomains := []nextcompile.I18nDomain{{Domain: "example.nl", Locales: []string{"nl-BE"}, DefaultLocale: "nl-NL"}}
	if !reflect.DeepEqual(payload.I18n.Domains, wantDomains) {
		t.Errorf("I18n.Domains = %+v, want %+v", payload.I18n.Domains, wantDomains)
	}

	if payload.ImageConfig == nil || len(payload.ImageConfig.RemotePatterns) != 1 {
		t.Fatalf("ImageConfig not forwarded: %+v", payload.ImageConfig)
	}

	if payload.ImageConfig.RemotePatterns[0].Hostname != "cdn.example.com" {
		t.Errorf("remote pattern hostname = %q", payload.ImageConfig.RemotePatterns[0].Hostname)
	}
}

// A payload built from an app with no next.config (ParseNextConfigFile is
// non-fatal and yields nil) must produce zero values, not a panic.
func TestToCompilePayload_NilNextConfigProjectionIsSafe(t *testing.T) {
	payload := toCompilePayload(newTestMeta("app"), nil)
	if payload.BasePath != "" || payload.AssetPrefix != "" || payload.I18n != nil || payload.ImageConfig != nil {
		t.Errorf("expected zero next.config projection, got %+v", payload)
	}
}

func TestConvertMiddlewareMatchers_CarriesConditions(t *testing.T) {
	matcher := newMatcher("/dashboard/:path*", "^/dashboard/.*")
	matcher.Has = []nextcore.MiddlewareCondition{{Type: "header", Key: "x-env", Value: "prod"}}
	matcher.Missing = []nextcore.MiddlewareCondition{{Type: "cookie", Key: "session", Value: ""}}

	out := convertMiddlewareMatchers([]nextcore.MiddlewareRoute{matcher})

	if len(out) != 1 {
		t.Fatalf("want 1 matcher, got %d", len(out))
	}

	if len(out[0].Has) != 1 || out[0].Has[0].Value != "prod" {
		t.Fatalf("has not forwarded: %+v", out[0].Has)
	}

	if len(out[0].Missing) != 1 || out[0].Missing[0].Key != "session" {
		t.Fatalf("missing not forwarded: %+v", out[0].Missing)
	}
}

func TestConvertMiddlewareMatchers_NoConditionsStayNil(t *testing.T) {
	out := convertMiddlewareMatchers([]nextcore.MiddlewareRoute{newMatcher("/a", "")})
	if out[0].Has != nil || out[0].Missing != nil {
		t.Errorf("expected nil condition slices, got %+v", out[0])
	}
}

// TestToCompilePayload_TrailingSlashAndPreview: the bridge carries
// trailingSlash and the draft-mode secret to the compiler. Without them the
// Worker answered both spellings of a path, and draft mode never turned on
// (no previewModeId to match the __prerender_bypass cookie against).
func TestToCompilePayload_TrailingSlashAndPreview(t *testing.T) {
	meta := newStandaloneMeta("demo", "b1")
	meta.TrailingSlash = true
	meta.SkipTrailingSlashRedirect = true
	meta.NextBuildMetadata.PrerenderManifest = map[string]any{
		"preview": map[string]any{"previewModeId": "abc123", "previewModeSigningKey": "k"},
	}

	got := toCompilePayload(meta, nil)
	if !got.TrailingSlash || !got.SkipTrailingSlashRedirect || got.PreviewModeID != "abc123" {
		t.Errorf("payload: trailingSlash %v skip %v previewModeId %q", got.TrailingSlash, got.SkipTrailingSlashRedirect, got.PreviewModeID)
	}

	for _, manifest := range []any{nil, "x", map[string]any{"preview": "x"}, map[string]any{"preview": map[string]any{"previewModeId": 7}}} {
		meta.NextBuildMetadata.PrerenderManifest = manifest
		if id := toCompilePayload(meta, nil).PreviewModeID; id != "" {
			t.Errorf("prerender manifest %#v: previewModeId %q, want empty", manifest, id)
		}
	}
}

func TestConvertRoutes_ForwardsInitialStatus(t *testing.T) {
	t.Parallel()

	var routes nextcore.RouteInfo

	routes.InitialStatus = map[string]int{"/_not-found": 404}

	got := convertRoutes(&routes)
	if got.InitialStatus["/_not-found"] != 404 {
		t.Fatalf("initialStatus not forwarded: %v", got.InitialStatus)
	}
}

func TestConvertRoutes_ForwardsInitialHeaders(t *testing.T) {
	t.Parallel()

	var routes nextcore.RouteInfo

	routes.InitialHeaders = map[string]map[string]string{"/go": {"location": "/"}}

	got := convertRoutes(&routes)
	if got.InitialHeaders["/go"]["location"] != "/" {
		t.Fatalf("initialHeaders not forwarded: %v", got.InitialHeaders)
	}
}

// next.config serverActions reaches the compiler, which writes it into
// manifest.json for the runtime's action handler.
func TestToCompilePayload_ForwardsServerActions(t *testing.T) {
	meta := newStandaloneMeta("demo", "b1")
	meta.ServerActions = &nextcore.ServerActionsConfig{BodySizeLimit: 5 << 20, AllowedOrigins: []string{"*.example.com"}}

	got := toCompilePayload(meta, nil)
	if got.ServerActions == nil || got.ServerActions.BodySizeLimit != 5<<20 ||
		len(got.ServerActions.AllowedOrigins) != 1 || got.ServerActions.AllowedOrigins[0] != "*.example.com" {
		t.Fatalf("serverActions not forwarded: %+v", got.ServerActions)
	}

	meta.ServerActions.AllowedOrigins[0] = "changed"
	if got.ServerActions.AllowedOrigins[0] != "*.example.com" {
		t.Error("the payload must not alias the metadata's slice")
	}

	if toCompilePayload(newStandaloneMeta("demo", "b1"), nil).ServerActions != nil {
		t.Error("absent serverActions must stay nil")
	}
}
