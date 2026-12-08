package nextcompile

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// manifestGoldenPath is the manifest.json the JS runtime tests load as their
// fixture (runtime_src/**/*.test.mjs read it), so the shape the Worker reads
// at request time is the shape Go emits. It lives outside runtime_src: that
// tree is embedded and shipped, testdata is not.
const manifestGoldenPath = "testdata/manifest.golden.json"

// manifestGoldenPayload is one payload that exercises every manifest field
// the runtime reads: basePath, trailing-slash settings, the draft-mode
// secret, every route class, ISR tags and intervals, middleware and proxy
// matchers, images, i18n, serverActions and features.
func manifestGoldenPayload() Payload {
	payload := manifestTestPayload("golden")
	payload.BasePath = "/docs"
	payload.AssetPrefix = "https://cdn.example.com"
	payload.TrailingSlash = true
	payload.SkipTrailingSlashRedirect = true
	payload.PreviewModeID = "preview-secret"
	payload.BuildID = "build-golden"
	payload.AssetVersion = "v1"
	payload.GitCommit = "abc123"
	payload.OutputMode = "standalone"
	payload.HasAppRouter = true
	payload.PublicFiles = []string{"robots.txt", "favicon.ico"}
	isrDetail := []ISRRoute{
		{Path: "/tagged", Tags: []string{"posts"}, Revalidate: 0},
		{Path: "/timed", Tags: nil, Revalidate: 60},
		{Path: "/blog/fresh", Tags: []string{"posts", "blog"}, Revalidate: 30},
	}
	payload.Routes = RouteInfo{
		StaticRoutes:     []string{"/", "/about"},
		DynamicRoutes:    []string{"/blog/[slug]"},
		SSGRoutes:        map[string]string{"/docs/intro": "/docs/intro.html", "/tagged": "/tagged.html", "/timed": "/timed.html"},
		SSRRoutes:        []string{"/dashboard"},
		ISRRoutes:        map[string]string{"/blog/fresh": "/blog/fresh.html"},
		ISRDetail:        isrDetail,
		APIRoutes:        []string{"/api/users"},
		FallbackRoutes:   map[string]string{"/blog/[slug]": "/blog/[slug].html"},
		MiddlewareRoutes: []string{"/dashboard"},
		InitialStatus:    map[string]int{"/timed": 404},
		InitialHeaders:   map[string]map[string]string{"/timed": {"x-nextjs-prerender": "1"}},
	}
	payload.Middleware = &MiddlewareConfig{
		Path:     "middleware.js",
		Runtime:  "edge",
		Matchers: []MiddlewareMatcher{{Pathname: "/dashboard/:path*", Pattern: "^/docs/dashboard(?:/(.*))?/?$", Has: []MiddlewareCondition{{Type: "cookie", Key: "session", Value: ""}}, Missing: []MiddlewareCondition{{Type: "header", Key: "x-skip", Value: "1"}}}},
	}
	payload.ImageConfig = &ImageConfig{
		RemotePatterns: []ImageRemotePattern{{
			Protocol: "https", Hostname: "images.example.com", Port: "", PortConfigured: true,
			Pathname: "/**", Search: "", SearchConfigured: false,
		}},
		Domains:                 nil,
		Unoptimized:             false,
		Formats:                 []string{"image/webp"},
		DeviceSizes:             []int{640, 1080},
		ImageSizes:              []int{32, 64},
		Qualities:               []int{75},
		LocalPatterns:           []ImageLocalPattern{{Pathname: "/assets/**", Search: "", SearchConfigured: false}},
		LocalPatternsConfigured: true,
		DangerouslyAllowSVG:     true,
		ContentSecurityPolicy:   "default-src 'none'",
		ContentDispositionType:  "inline",
		MinimumCacheTTL:         new(14400),
		MaximumRedirects:        new(3),
		MaximumResponseBody:     new(int64(50_000_000)),
	}
	payload.I18n = &I18nConfig{
		Locales:         []string{"en", "fr"},
		DefaultLocale:   "en",
		LocaleDetection: false,
		Domains:         []I18nDomain{{Domain: "example.fr", Locales: []string{"fr"}, DefaultLocale: "fr"}},
	}
	payload.ServerActions = &ServerActionsConfig{BodySizeLimit: 5 * 1024 * 1024, AllowedOrigins: []string{"proxy.example.com", "*.example.com"}}

	return payload
}

// TestManifestGolden pins manifest.json's JSON shape. The JS tests read the
// same file, so a Go rename (the old isr.pathTags drift: Go emitted
// isr.tags, the driver read isr.pathTags and never found a tagged route)
// fails one side or the other. Regenerate after an intended change with
// NEXTDEPLOY_UPDATE_GOLDEN=1 go test ./shared/nextcompile/ -run TestManifestGolden
// and update the JS that reads the changed field.
func TestManifestGolden(t *testing.T) {
	payload := manifestGoldenPayload()
	manifest := BuildManifest(&payload, manifestTestNext("16.4.6"), manifestTestReact("19.2.9"), nil, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	// Compile stamps this from the build dir (PrerenderedAt); the end-to-end
	// compile test covers that it does.
	manifest.PrerenderedAt = "2026-11-30T23:00:00Z"

	got, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	got = append(got, '\n')

	if os.Getenv("NEXTDEPLOY_UPDATE_GOLDEN") == "1" {
		writeFile(t, manifestGoldenPath, string(got))

		return
	}

	want, err := os.ReadFile(manifestGoldenPath)
	if err != nil {
		t.Fatalf("read golden (regenerate with NEXTDEPLOY_UPDATE_GOLDEN=1): %v", err)
	}

	if !bytes.Equal(got, want) {
		t.Errorf("manifest.json shape changed; regenerate %s with NEXTDEPLOY_UPDATE_GOLDEN=1 and update the runtime JS that reads it.\n--- got ---\n%s", manifestGoldenPath, got)
	}
}
