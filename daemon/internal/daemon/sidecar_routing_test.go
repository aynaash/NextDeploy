package daemon

import (
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func TestValidateSidecarInputs(t *testing.T) {
	release := t.TempDir()

	tests := []struct {
		name       string
		releaseDir string
		port       int
		meta       *nextcore.NextCorePayload
		wantErr    error
		wantText   string
	}{
		{name: "valid", releaseDir: release, port: 3000, meta: sidecarTestMeta(""), wantErr: nil, wantText: ""},
		{
			name: "nil metadata", releaseDir: release, port: 3000, meta: nil,
			wantErr: errSidecarMetadataRequired, wantText: "sidecar metadata is required",
		},
		{
			name: "port zero", releaseDir: release, port: 0, meta: sidecarTestMeta(""),
			wantErr: errSidecarInvalidNodePort, wantText: "invalid Node.js port 0",
		},
		{
			name: "port above range", releaseDir: release, port: 65536, meta: sidecarTestMeta(""),
			wantErr: errSidecarInvalidNodePort, wantText: "invalid Node.js port 65536",
		},
		{
			name: "relative release", releaseDir: "releases/1", port: 3000, meta: sidecarTestMeta(""),
			wantErr: errSidecarReleaseDirNotAbs, wantText: "release directory must be absolute",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateSidecarInputs(test.releaseDir, test.port, test.meta)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("err = %v, want %v", err, test.wantErr)
			}

			if test.wantErr != nil && err.Error() != test.wantText {
				t.Fatalf("err text = %q, want %q", err.Error(), test.wantText)
			}
		})
	}
}

func TestResolveSidecarDistDir(t *testing.T) {
	withCustom := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(withCustom, "build"))

	legacyOnly := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(legacyOnly, ".next"))

	empty := t.TempDir()

	tests := []struct {
		name     string
		release  string
		distDir  string
		want     string
		wantErr  error
		wantText string
	}{
		{
			name: "custom dist", release: withCustom, distDir: "build",
			want: filepath.Join(withCustom, "build"), wantErr: nil, wantText: "",
		},
		{
			name: "default dist", release: legacyOnly, distDir: "",
			want: filepath.Join(legacyOnly, ".next"), wantErr: nil, wantText: "",
		},
		{
			name: "missing custom falls back to .next", release: legacyOnly, distDir: "out",
			want: filepath.Join(legacyOnly, ".next"), wantErr: nil, wantText: "",
		},
		{
			name: "missing custom and legacy", release: empty, distDir: "out",
			want: "", wantErr: os.ErrNotExist, wantText: "is unavailable",
		},
		{
			name: "missing default", release: empty, distDir: "",
			want: "", wantErr: os.ErrNotExist, wantText: "stat Next.js dist directory",
		},
		{
			name: "escaping dist", release: empty, distDir: "../etc",
			want: "", wantErr: errSidecarInvalidDistDir, wantText: "invalid Next.js dist directory",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveSidecarDistDir(test.release, test.distDir)

			if test.want != "" {
				if err != nil || got != test.want {
					t.Fatalf("resolveSidecarDistDir = %q, %v; want %q", got, err, test.want)
				}

				return
			}

			if err == nil {
				t.Fatalf("resolveSidecarDistDir = %q, want an error", got)
			}

			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("err = %v, want %v", err, test.wantErr)
			}

			if !strings.Contains(err.Error(), test.wantText) {
				t.Fatalf("err = %v, want it to mention %q", err, test.wantText)
			}
		})
	}
}

func TestSidecarNodeOrigin(t *testing.T) {
	origin, err := sidecarNodeOrigin(3000)
	if err != nil {
		t.Fatal(err)
	}

	if origin.String() != "http://127.0.0.1:3000" || origin.Scheme != "http" || origin.Host != "127.0.0.1:3000" {
		t.Fatalf("origin = %#v", origin)
	}
}

func TestSidecarHasMiddleware(t *testing.T) {
	var matcher nextcore.MiddlewareRoute

	matcher.Pathname = "/admin"

	withMatchers := sidecarTestMeta("")
	withMatchers.Middleware = new(nextcore.MiddlewareConfig)
	withMatchers.Middleware.Matchers = []nextcore.MiddlewareRoute{matcher}

	emptyMatchers := sidecarTestMeta("")
	emptyMatchers.Middleware = new(nextcore.MiddlewareConfig)

	withRoutes := sidecarTestMeta("")
	withRoutes.RouteInfo.MiddlewareRoutes = []string{"/admin"}

	for name, test := range map[string]struct {
		meta *nextcore.NextCorePayload
		want bool
	}{
		"none":              {meta: sidecarTestMeta(""), want: false},
		"empty matchers":    {meta: emptyMatchers, want: false},
		"matchers":          {meta: withMatchers, want: true},
		"middleware routes": {meta: withRoutes, want: true},
	} {
		if got := sidecarHasMiddleware(test.meta); got != test.want {
			t.Errorf("%s: sidecarHasMiddleware = %v, want %v", name, got, test.want)
		}
	}
}

func TestSidecarImageWorkers(t *testing.T) {
	meta := sidecarTestMeta("")
	meta.GoSidecar = nil

	if got := sidecarImageWorkers(meta); got != sidecarDefaultImageWorkers {
		t.Fatalf("workers without go_sidecar = %d, want %d", got, sidecarDefaultImageWorkers)
	}

	meta.GoSidecar = new(config.GoSidecarConfig)
	meta.GoSidecar.MaxImageWorkers = 9

	if got := sidecarImageWorkers(meta); got != 9 {
		t.Fatalf("configured workers = %d, want 9", got)
	}
}

func TestSidecarDeviceSizes(t *testing.T) {
	sortedKeys := func(sizes map[int]struct{}) []int {
		keys := make([]int, 0, len(sizes))
		for size := range sizes {
			keys = append(keys, size)
		}

		slices.Sort(keys)

		return keys
	}

	nextDefaults := append(nextDefaultImageSizes(), sidecarDefaultDeviceSizes()...)

	defaults := sidecarTestMeta("")
	if got := sortedKeys(sidecarDeviceSizes(defaults)); !slices.Equal(got, nextDefaults) {
		t.Fatalf("default sizes = %v", got)
	}

	configured := sidecarTestMeta("")
	configured.ImageConfig = newSidecarFixtureImageConfig()
	configured.ImageConfig.DeviceSizes = []int{300, 0, -5}
	configured.ImageConfig.ImageSizes = []int{16, 300}

	if got := sortedKeys(sidecarDeviceSizes(configured)); !slices.Equal(got, []int{16, 300}) {
		t.Fatalf("configured sizes = %v, want [16 300]", got)
	}

	nonPositive := sidecarTestMeta("")
	nonPositive.ImageConfig = newSidecarFixtureImageConfig()
	nonPositive.ImageConfig.DeviceSizes = []int{0}

	if got := sortedKeys(sidecarDeviceSizes(nonPositive)); !slices.Equal(got, nextDefaults) {
		t.Fatalf("all-invalid sizes should fall back to defaults, got %v", got)
	}
}

func TestNewSidecarNodeProxyAnswersBadGatewayAndLogs(t *testing.T) {
	origin, err := sidecarNodeOrigin(freeSidecarFixturePort(t))
	if err != nil {
		t.Fatal(err)
	}

	var logs synchronizedBuffer

	logger := log.New(&logs, "", 0)

	transport, proxy := newSidecarNodeProxy(origin, logger.Printf)
	defer transport.CloseIdleConnections()

	if transport.MaxIdleConnsPerHost != sidecarNodeMaxIdleConns || proxy.Transport != transport {
		t.Fatal("proxy does not use the pooled Node.js transport")
	}

	recorder := httptest.NewRecorder()
	proxy.ServeHTTP(recorder, newSidecarFixtureRequest(t, http.MethodGet, "/"))

	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "upstream application unavailable") {
		t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
	}

	if !strings.Contains(logs.String(), "[gosidecar] proxy to Node.js failed") {
		t.Fatalf("proxy failure was not logged: %q", logs.String())
	}
}

func TestNewSidecarImageClientRedirectPolicy(t *testing.T) {
	transport, client := newSidecarImageClient(func(target *url.URL) bool {
		return target.Host == "images.example.com"
	})

	if transport.Proxy != nil || transport.DialContext == nil || client.Timeout != sidecarImageClientTimeout {
		t.Fatal("image client is missing its SSRF and timeout settings")
	}

	next := newSidecarFixtureRequest(t, http.MethodGet, "https://images.example.com/b.png")
	via := []*http.Request{newSidecarFixtureRequest(t, http.MethodGet, "https://images.example.com/a.png")}

	err := client.CheckRedirect(next, via)
	if err != nil {
		t.Fatalf("allowed redirect refused: %v", err)
	}

	other := newSidecarFixtureRequest(t, http.MethodGet, "https://evil.example.com/b.png")

	err = client.CheckRedirect(other, via)
	if !errors.Is(err, errSidecarImageRedirectBlocked) {
		t.Fatalf("redirect to an unlisted host: err = %v", err)
	}

	tooMany := slices.Repeat(via, sidecarImageMaxRedirects)

	err = client.CheckRedirect(next, tooMany)
	if !errors.Is(err, errSidecarImageRedirectBlocked) {
		t.Fatalf("redirect past the budget: err = %v", err)
	}
}

func TestSidecarStripBasePath(t *testing.T) {
	handler := new(SidecarHandler)
	handler.basePath = "/docs"

	for input, want := range map[string]string{
		"/docs":       "/",
		"/docs/":      "/",
		"/docs/intro": "/intro",
		"/docsearch":  "/docsearch",
		"/other":      "/other",
	} {
		if got := handler.stripBasePath(input); got != want {
			t.Errorf("stripBasePath(%q) = %q, want %q", input, got, want)
		}
	}

	handler.basePath = ""
	if got := handler.stripBasePath("/docs/intro"); got != "/docs/intro" {
		t.Errorf("empty basePath changed the path to %q", got)
	}
}

func TestSidecarRequestClassFallbackReason(t *testing.T) {
	tests := []struct {
		name  string
		class sidecarRequestClass
		want  string
	}{
		{
			name:  "middleware wins",
			class: sidecarRequestClass{path: "/", rscHeader: "", cacheable: false, middlewareMatch: true, hasQuery: true, rscPrefetch: false, rscKeyMismatch: false},
			want:  "middleware",
		},
		{
			name:  "not cacheable",
			class: sidecarRequestClass{path: "/", rscHeader: "", cacheable: false, middlewareMatch: false, hasQuery: false, rscPrefetch: false, rscKeyMismatch: false},
			want:  "request-not-cacheable",
		},
		{
			name: "image disabled",
			class: sidecarRequestClass{
				path: sidecarImageOptimizerPath, rscHeader: "", cacheable: true, middlewareMatch: false, hasQuery: true,
				rscPrefetch: false, rscKeyMismatch: false,
			},
			want: "image-disabled",
		},
		{
			name:  "query string",
			class: sidecarRequestClass{path: "/", rscHeader: "", cacheable: true, middlewareMatch: false, hasQuery: true, rscPrefetch: false, rscKeyMismatch: false},
			want:  "query-string",
		},
		{
			name:  "not prerendered",
			class: sidecarRequestClass{path: "/x", rscHeader: "", cacheable: true, middlewareMatch: false, hasQuery: false, rscPrefetch: false, rscKeyMismatch: false},
			want:  "not-prerendered",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.class.fallbackReason(); got != test.want {
				t.Fatalf("fallbackReason = %q, want %q", got, test.want)
			}

			wantServable := test.class.cacheable && !test.class.middlewareMatch
			if got := test.class.servableByGo(); got != wantServable {
				t.Fatalf("servableByGo = %v, want %v", got, wantServable)
			}
		})
	}
}

func TestSidecarRequestClassPrerenderLookup(t *testing.T) {
	tests := []struct {
		path      string
		rscHeader string
		wantRoute string
		wantKind  prerenderKind
	}{
		{path: "/", rscHeader: "", wantRoute: "/", wantKind: prerenderHTML},
		{path: "/blog/", rscHeader: "", wantRoute: "/blog", wantKind: prerenderHTML},
		// next start does not expose .rsc paths outside minimal mode.
		{path: "/blog.rsc", rscHeader: "", wantRoute: "/blog.rsc", wantKind: prerenderHTML},
		{path: "/blog", rscHeader: "1", wantRoute: "/blog", wantKind: prerenderRSC},
		{path: "/blog", rscHeader: "0", wantRoute: "/blog", wantKind: prerenderHTML},
	}

	for _, test := range tests {
		class := sidecarRequestClass{
			path: test.path, rscHeader: test.rscHeader, cacheable: true, middlewareMatch: false, hasQuery: false,
			rscPrefetch: false, rscKeyMismatch: false,
		}

		route, kind := class.prerenderLookup()
		if route != test.wantRoute || kind != test.wantKind {
			t.Errorf("prerenderLookup(%q, Rsc=%q) = %q, %v; want %q, %v",
				test.path, test.rscHeader, route, kind, test.wantRoute, test.wantKind)
		}
	}
}

func TestIsSidecarCacheableRequest(t *testing.T) {
	withBody := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", strings.NewReader("x"))

	preview := newSidecarFixtureRequest(t, http.MethodGet, "/")
	preview.AddCookie(newSidecarFixtureCookie("__prerender_bypass", "1"))

	action := newSidecarFixtureRequest(t, http.MethodGet, "/")
	action.Header.Set("Next-Action", "abc")

	for name, test := range map[string]struct {
		req  *http.Request
		want bool
	}{
		"GET":           {req: newSidecarFixtureRequest(t, http.MethodGet, "/"), want: true},
		"HEAD":          {req: newSidecarFixtureRequest(t, http.MethodHead, "/"), want: true},
		"POST":          {req: newSidecarFixtureRequest(t, http.MethodPost, "/"), want: false},
		"GET body":      {req: withBody, want: false},
		"preview":       {req: preview, want: false},
		"server action": {req: action, want: false},
	} {
		if got := isSidecarCacheableRequest(test.req); got != test.want {
			t.Errorf("%s: cacheable = %v, want %v", name, got, test.want)
		}
	}
}

func TestHasBypassCookie(t *testing.T) {
	for name, test := range map[string]struct {
		cookie *http.Cookie
		want   bool
	}{
		"none":             {cookie: nil, want: false},
		"prerender bypass": {cookie: newSidecarFixtureCookie("__prerender_bypass", "x"), want: true},
		"preview data":     {cookie: newSidecarFixtureCookie("__next_preview_data", "x"), want: true},
		"empty value":      {cookie: newSidecarFixtureCookie("__next_preview_data", ""), want: false},
		"unrelated":        {cookie: newSidecarFixtureCookie("session", "x"), want: false},
	} {
		req := newSidecarFixtureRequest(t, http.MethodGet, "/")
		if test.cookie != nil {
			req.AddCookie(test.cookie)
		}

		if got := hasBypassCookie(req); got != test.want {
			t.Errorf("%s: hasBypassCookie = %v, want %v", name, got, test.want)
		}
	}
}

// newSidecarFixtureCookie builds a cookie with hardened attributes; only the
// name and value matter to the sidecar.
func newSidecarFixtureCookie(name, value string) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	}
}
