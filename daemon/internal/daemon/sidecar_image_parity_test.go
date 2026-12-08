package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// imageParityResponse runs one /_next/image request through handler.
func imageParityResponse(t *testing.T, handler *SidecarHandler, query string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_next/image?"+query, http.NoBody)
	req.Header.Set("Accept", "image/jpeg")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	return recorder
}

// writeImageParityFile writes data to root/relative, creating parents.
func writeImageParityFile(t *testing.T, root, relative string, data []byte) {
	t.Helper()

	target := filepath.Join(root, filepath.FromSlash(relative))

	err := os.MkdirAll(filepath.Dir(target), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(target, data, 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// Next answers 400 `"url" parameter is not allowed` for a local source no
// images.localPatterns entry matches; the sidecar must not serve it.
func TestImageSidecarEnforcesLocalPatterns(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, imageTestConfig(func(cfg *nextcore.ImageConfig) {
		cfg.LocalPatterns = []nextcore.ImageLocalPattern{{Pathname: "/allowed/**", Search: "", SearchConfigured: false}}
		cfg.LocalPatternsConfigured = true
	}))
	jpg := imageTestJPEG(t, 64, 64)
	writeImageParityFile(t, publicDir, "other.jpg", jpg)
	writeImageParityFile(t, publicDir, "allowed/x/ok.jpg", jpg)

	rec := imageParityResponse(t, handler, "url=%2Fother.jpg&w=640&q=75")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"url" parameter is not allowed`) {
		t.Fatalf("unlisted local source: status %d body %q, want 400 not allowed", rec.Code, rec.Body.String())
	}

	rec = imageParityResponse(t, handler, "url=%2Fallowed%2Fx%2Fok.jpg&w=640&q=75")
	if rec.Code != http.StatusOK {
		t.Fatalf("listed local source: status %d body %q, want 200", rec.Code, rec.Body.String())
	}
}

// Next 16's default localPatterns entry has search "": a query string on a
// local source is refused. With no localPatterns (Next 15) the query is
// allowed and the public file is served without it.
func TestImageSidecarLocalSourceQueryFollowsSearch(t *testing.T) {
	strict, strictPublic := newImageTestHandler(t, imageTestConfig(func(cfg *nextcore.ImageConfig) {
		cfg.LocalPatterns = []nextcore.ImageLocalPattern{{Pathname: "**", Search: "", SearchConfigured: true}}
		cfg.LocalPatternsConfigured = true
	}))
	open, openPublic := newImageTestHandler(t, nil)
	jpg := imageTestJPEG(t, 64, 64)
	writeImageParityFile(t, strictPublic, "a.jpg", jpg)
	writeImageParityFile(t, openPublic, "a.jpg", jpg)

	rec := imageParityResponse(t, strict, "url=%2Fa.jpg%3Fv%3D1&w=640&q=75")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("search \"\" with a query: status %d body %q, want 400", rec.Code, rec.Body.String())
	}

	rec = imageParityResponse(t, strict, "url=%2Fa.jpg&w=640&q=75")
	if rec.Code != http.StatusOK {
		t.Fatalf("search \"\" without a query: status %d body %q, want 200", rec.Code, rec.Body.String())
	}

	rec = imageParityResponse(t, open, "url=%2Fa.jpg%3Fv%3D1&w=640&q=75")
	if rec.Code != http.StatusOK {
		t.Fatalf("no localPatterns with a query: status %d body %q, want 200", rec.Code, rec.Body.String())
	}
}

// Next loads a local source through its own router, so middleware/proxy runs
// for the source path. A source the middleware matcher covers must go to Node.
func TestImageSidecarHandsMiddlewareMatchedSourceToNode(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, nil)
	handler.hasMiddleware = true

	var matcher nextcore.MiddlewareRoute

	matcher.Pathname = "/secret/:path*"
	handler.meta.Middleware = new(nextcore.MiddlewareConfig)
	handler.meta.Middleware.Matchers = []nextcore.MiddlewareRoute{matcher}

	writeImageParityFile(t, publicDir, "secret/logo.jpg", imageTestJPEG(t, 64, 64))
	writeImageParityFile(t, publicDir, "open.jpg", imageTestJPEG(t, 64, 64))

	rec := imageParityResponse(t, handler, "url=%2Fsecret%2Flogo.jpg&w=640&q=75")
	if rec.Header().Get("X-Test-Upstream") != "node" || rec.Header().Get("X-Nextdeploy-Fallback") != "middleware-source" {
		t.Fatalf("protected source served by Go: status %d fallback %q", rec.Code, rec.Header().Get("X-Nextdeploy-Fallback"))
	}

	rec = imageParityResponse(t, handler, "url=%2Fopen.jpg&w=640&q=75")
	if rec.Code != http.StatusOK || rec.Header().Get("X-Test-Upstream") != "" {
		t.Fatalf("unprotected source: status %d upstream %q, want Go 200", rec.Code, rec.Header().Get("X-Test-Upstream"))
	}
}

// Static imports point next/image at /_next/static/media/...; Next serves
// them from the build output with an immutable Cache-Control.
func TestImageSidecarServesStaticMediaFromBuild(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)
	writeImageParityFile(t, handler.sharedStatic, "media/hero.abc.jpg", imageTestJPEG(t, 64, 64))

	rec := imageParityResponse(t, handler, "url=%2F_next%2Fstatic%2Fmedia%2Fhero.abc.jpg&w=640&q=75")
	if rec.Code != http.StatusOK {
		t.Fatalf("static media: status %d body %q, want 200", rec.Code, rec.Body.String())
	}

	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=315360000, immutable" {
		t.Errorf("static media Cache-Control = %q", got)
	}

	rec = imageParityResponse(t, handler, "url=%2F_next%2Fstatic%2F..%2F..%2Fpublic%2Fa.jpg&w=640&q=75")
	if rec.Code == http.StatusOK {
		t.Fatal("static media path escaped the static directory")
	}
}

// Error bodies are fixed strings: no file system paths or syscall names.
func TestImageSidecarErrorBodiesCarryNoPaths(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, nil)

	rec := imageParityResponse(t, handler, "url=%2Fmissing.jpg&w=640&q=75")
	body := rec.Body.String()

	if rec.Code != http.StatusNotFound {
		t.Errorf("missing source: status %d, want 404", rec.Code)
	}

	for _, leak := range []string{"openat", "missing.jpg", publicDir, "no such file"} {
		if strings.Contains(body, leak) {
			t.Errorf("error body %q leaks %q", body, leak)
		}
	}
}

// next.config images only overrides what it names; Next's defaults fill the
// rest, so imageSizes stay allowed when only deviceSizes is configured.
func TestImageSidecarMergesNextDefaultSizes(t *testing.T) {
	onlyDeviceMeta := new(nextcore.NextCorePayload)
	onlyDeviceMeta.ImageConfig = imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.DeviceSizes = []int{500} })
	onlyDevice := sidecarDeviceSizes(onlyDeviceMeta)

	for _, width := range []int{500, 32, 384} {
		if _, ok := onlyDevice[width]; !ok {
			t.Errorf("width %d not allowed with only deviceSizes configured", width)
		}
	}

	if _, ok := onlyDevice[640]; ok {
		t.Error("configured deviceSizes should replace the default deviceSizes")
	}

	defaults := sidecarDeviceSizes(new(nextcore.NextCorePayload))
	for _, width := range []int{16, 32, 48, 64, 96, 128, 256, 384, 640, 3840} {
		_, ok := defaults[width]
		if ok != (width != 16) {
			t.Errorf("default width %d allowed = %v", width, ok)
		}
	}
}

// The build's required-server-files.json carries the images config Next
// resolved for the installed version (Next 16: qualities [75], localPatterns
// [{pathname:"**",search:""}]); it beats the evaluated next.config.
func TestImageSidecarUsesBuildResolvedImageConfig(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, nil)
	writeImageParityFile(t, publicDir, "a.jpg", imageTestJPEG(t, 64, 64))
	writeImageParityFile(t, handler.distDir, "required-server-files.json", []byte(`{"config":{"images":{
		"deviceSizes":[640],"imageSizes":[32],"qualities":[75],"minimumCacheTTL":14400,
		"formats":["image/webp"],"localPatterns":[{"pathname":"**","search":""}],"remotePatterns":[]}}}`))

	resolved := sidecarImageConfig(handler.meta, handler.distDir)
	if resolved == nil || len(resolved.Qualities) != 1 || !resolved.LocalPatternsConfigured {
		t.Fatalf("resolved image config = %+v", resolved)
	}

	handler.applyImageConfig(resolved)

	for query, want := range map[string]int{
		"url=%2Fa.jpg&w=640&q=75":         http.StatusOK,
		"url=%2Fa.jpg&w=640&q=80":         http.StatusBadRequest,
		"url=%2Fa.jpg&w=750&q=75":         http.StatusBadRequest,
		"url=%2Fa.jpg%3Fv%3D1&w=640&q=75": http.StatusBadRequest,
		"url=%2Fa.jpg&w=32&q=75":          http.StatusOK,
	} {
		rec := imageParityResponse(t, handler, query)
		if rec.Code != want {
			t.Errorf("%s: status %d body %q, want %d", query, rec.Code, rec.Body.String(), want)
		}
	}

	rec := imageParityResponse(t, handler, "url=%2Fa.jpg&w=640&q=75")
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=14400, must-revalidate" {
		t.Errorf("Cache-Control = %q, want Next's public, max-age=14400, must-revalidate", got)
	}
}

func TestLocalImagePatternGlob(t *testing.T) {
	cases := []struct {
		glob, path string
		want, ok   bool
	}{
		{"/allowed/**", "/allowed", true, true},
		{"/allowed/**", "/allowed/a.jpg", true, true},
		{"/allowed/**", "/allowed/x/a.jpg", true, true},
		{"/allowed/*", "/allowed/x/a.jpg", false, true},
		{"**", "/a.jpg", true, true},
		{"**", "/.hidden/a.jpg", true, true},
		{"/a?.jpg", "/ab.jpg", true, true},
		{"/allowed/**", "/allowedx", false, true},
		{"/x/**/y.jpg", "/x/y.jpg", true, true},
		{"/img/{a,b}.jpg", "/img/a.jpg", false, false},
	}
	for _, testCase := range cases {
		got, ok := localImageGlobMatches(testCase.glob, testCase.path)
		if got != testCase.want || ok != testCase.ok {
			t.Errorf("glob %q path %q = (%v,%v), want (%v,%v)", testCase.glob, testCase.path, got, ok, testCase.want, testCase.ok)
		}
	}
}
