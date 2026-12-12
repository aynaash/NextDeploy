package daemon

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func TestSidecarServesIndexedPrerenderedRoute(t *testing.T) {
	release := t.TempDir()

	pageDir := filepath.Join(release, "dist-custom", "server", "pages")
	mustMkdirSidecarFixture(t, pageDir)
	mustWriteSidecarFixture(t, filepath.Join(pageDir, "index.html"), []byte("<html>prerendered</html>"))

	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unexpected Node request", http.StatusInternalServerError)
	}))
	defer node.Close()

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), testHTTPPort(t, node), sidecarTestMeta("dist-custom"))
	if err != nil {
		t.Fatal(err)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newSidecarFixtureRequest(t, http.MethodGet, "/"))

	if recorder.Code != http.StatusOK || recorder.Body.String() != "<html>prerendered</html>" {
		t.Fatalf("response = %d %q", recorder.Code, recorder.Body.String())
	}

	if recorder.Header().Get("X-Nextdeploy-Cache") != "HIT" {
		t.Fatalf("cache header = %q", recorder.Header().Get("X-Nextdeploy-Cache"))
	}

	if recorder.Header().Get("X-Nextdeploy-Handler") != "go-html" {
		t.Fatalf("handler header = %q, want go-html", recorder.Header().Get("X-Nextdeploy-Handler"))
	}

	stats := handler.stats.snapshot()
	if stats.Requests != 1 || stats.HTMLHits != 1 || stats.NodeFallbacks != 0 {
		t.Fatalf("sidecar stats = %+v, want one HTML hit and no Node fallback", stats)
	}
}

func TestSidecarRSCRequiresIndexedPayload(t *testing.T) {
	var nodeRequests atomic.Int32

	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		nodeRequests.Add(1)
		writeSidecarFixtureBody(t, writer, "node-rsc")
	}))
	defer node.Close()

	release := t.TempDir()

	pageDir := filepath.Join(release, ".next", "server", "pages")
	mustMkdirSidecarFixture(t, pageDir)
	mustWriteSidecarFixture(t, filepath.Join(pageDir, "index.html"), []byte("html"))

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), testHTTPPort(t, node), sidecarTestMeta(".next"))
	if err != nil {
		t.Fatal(err)
	}

	request := newSidecarFixtureRequest(t, http.MethodGet, "/?_rsc")
	request.Header.Set("Rsc", "1")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	if recorder.Body.String() != "node-rsc" || nodeRequests.Load() != 1 {
		t.Fatalf("RSC response = %q, Node requests = %d", recorder.Body.String(), nodeRequests.Load())
	}

	if recorder.Header().Get("X-Nextdeploy-Handler") != "node" ||
		recorder.Header().Get("X-Nextdeploy-Fallback") != "not-prerendered" {
		t.Fatalf("handler/fallback headers = %q/%q",
			recorder.Header().Get("X-Nextdeploy-Handler"),
			recorder.Header().Get("X-Nextdeploy-Fallback"))
	}

	stats := handler.stats.snapshot()
	if stats.Requests != 1 || stats.NodeFallbacks != 1 || stats.RSCHits != 0 {
		t.Fatalf("sidecar stats = %+v, want one Node fallback and no RSC hit", stats)
	}
}

func TestSidecarReportsNodeFallbackReasons(t *testing.T) {
	release := t.TempDir()

	pageDir := filepath.Join(release, ".next", "server", "pages")
	mustMkdirSidecarFixture(t, pageDir)
	mustWriteSidecarFixture(t, filepath.Join(pageDir, "index.html"), []byte("prerendered"))

	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writeSidecarFixtureBody(t, writer, "node")
	}))
	defer node.Close()

	var adminMatcher nextcore.MiddlewareRoute

	adminMatcher.Pathname = "/admin/:path*"

	meta := sidecarTestMeta(".next")
	meta.Middleware = new(nextcore.MiddlewareConfig)
	meta.Middleware.Matchers = []nextcore.MiddlewareRoute{adminMatcher}

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), testHTTPPort(t, node), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	tests := []struct {
		path   string
		reason string
	}{
		{path: "/posts/1", reason: "not-prerendered"},
		{path: "/?preview=1", reason: "query-string"},
		{path: "/admin/users", reason: "middleware"},
	}
	for _, test := range tests {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, newSidecarFixtureRequest(t, http.MethodGet, test.path))

		if got := recorder.Header().Get("X-Nextdeploy-Handler"); got != "node" {
			t.Errorf("%s handler = %q, want node", test.path, got)
		}

		if got := recorder.Header().Get("X-Nextdeploy-Fallback"); got != test.reason {
			t.Errorf("%s fallback = %q, want %q", test.path, got, test.reason)
		}
	}

	if stats := handler.stats.snapshot(); stats.Requests != 3 || stats.NodeFallbacks != 3 {
		t.Errorf("sidecar stats = %+v, want 3 requests and 3 Node fallbacks", stats)
	}
}

func TestSidecarCountsRevalidationFailures(t *testing.T) {
	var logs synchronizedBuffer

	handler := new(SidecarHandler)
	handler.logger = log.New(&logs, "", 0)
	handler.recordRevalidationFailuref("failed to refresh route %q", "/news")

	if stats := handler.stats.snapshot(); stats.RevalidationFailures != 1 {
		t.Fatalf("revalidation failures = %d, want 1", stats.RevalidationFailures)
	}

	if !strings.Contains(logs.String(), `failed to refresh route "/news"`) {
		t.Fatalf("revalidation failure was not logged: %q", logs.String())
	}
}

func TestPrerenderReadsCannotEscapeRootThroughSymlinks(t *testing.T) {
	root := t.TempDir()

	outside := filepath.Join(t.TempDir(), "outside.html")
	mustWriteSidecarFixture(t, outside, []byte("outside"))

	err := os.Symlink(outside, filepath.Join(root, "page.html"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = readWithinRoot(root, "page.html")
	if err == nil {
		t.Fatal("prerender reader followed a symlink outside its root")
	}
}

func TestMiddlewareMatcherOnlyBypassesMatchingPaths(t *testing.T) {
	matches, known := middlewarePathMatches("/admin/:path*", "", "/admin/users/1")
	if !known || !matches {
		t.Fatalf("admin wildcard match = %v, known = %v", matches, known)
	}

	matches, known = middlewarePathMatches("/admin/:path*", "", "/public")
	if !known || matches {
		t.Fatalf("public route match = %v, known = %v", matches, known)
	}

	matches, known = middlewarePathMatches("", "[", "/anything")
	if known || !matches {
		t.Fatalf("invalid pattern should conservatively bypass: match=%v known=%v", matches, known)
	}
}

func TestNextNegativeLookaheadMiddlewareMatcherKeepsExcludedPathsEligible(t *testing.T) {
	matcher := `/((?!api|_next/static|_next/image|favicon.ico|icon|.*\.[\w]+$).*)`
	for _, path := range []string{"/", "/dashboard"} {
		matches, known := middlewarePathMatches(matcher, "", path)
		if !known || !matches {
			t.Errorf("middleware path %q = %v, known = %v; want matching", path, matches, known)
		}
	}

	for _, path := range []string{"/_next/image", "/_next/static/app.js", "/robots.txt", "/api/auth"} {
		matches, known := middlewarePathMatches(matcher, "", path)
		if !known || matches {
			t.Errorf("excluded path %q = %v, known = %v; want not matching", path, matches, known)
		}
	}
}

func TestParsedNextMiddlewareMatcherUsesRouteSpecificExclusions(t *testing.T) {
	projectDir := t.TempDir()

	source := `export const config = {
  matcher: ["/((?!_next/static|_next/image|favicon.ico|icon|.*\\.[\\w]+$).*)"],
};`
	mustWriteSidecarFixture(t, filepath.Join(projectDir, "middleware.ts"), []byte(source))

	middleware, err := nextcore.ParseMiddleware(projectDir)
	if err != nil {
		t.Fatal(err)
	}

	if middleware == nil || len(middleware.Matchers) != 1 {
		t.Fatalf("parsed middleware = %#v", middleware)
	}

	handler := new(SidecarHandler)
	handler.meta = new(nextcore.NextCorePayload)
	handler.meta.Middleware = middleware
	handler.hasMiddleware = true

	for path, want := range map[string]bool{
		"/":                    true,
		"/dashboard":           true,
		"/_next/image":         false,
		"/_next/static/app.js": false,
		"/robots.txt":          false,
		"/api/auth":            true,
	} {
		request := newSidecarFixtureRequest(t, http.MethodGet, path)
		if got := handler.middlewareMayMatch(request, path); got != want {
			t.Errorf("middleware match for %q = %v, want %v", path, got, want)
		}
	}
}

func TestSidecarImageOptimizationResizesLocalAsset(t *testing.T) {
	release := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(release, ".next"))

	publicDir := filepath.Join(release, "public")
	mustMkdirSidecarFixture(t, publicDir)

	source := image.NewRGBA(image.Rect(0, 0, 40, 20))

	for y := range 20 {
		for x := range 40 {
			source.Set(x, y, color.RGBA{R: 200, A: 255})
		}
	}

	var encoded bytes.Buffer

	err := jpeg.Encode(&encoded, source, &jpeg.Options{Quality: 90})
	if err != nil {
		t.Fatal(err)
	}

	mustWriteSidecarFixture(t, filepath.Join(publicDir, "sample.jpg"), encoded.Bytes())

	node := httptest.NewServer(http.NotFoundHandler())
	defer node.Close()

	meta := sidecarTestMeta(".next")
	imageOptimization := true
	meta.GoSidecar.ImageOptimization = &imageOptimization
	meta.ImageConfig = newSidecarFixtureImageConfig()
	meta.ImageConfig.DeviceSizes = []int{20}

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), testHTTPPort(t, node), meta)
	if err != nil {
		t.Fatal(err)
	}

	if handler.imageTransport.DialContext == nil {
		t.Fatal("remote image client is missing the public-IP dialer")
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newSidecarFixtureRequest(t, http.MethodGet, "/_next/image?url=%2Fsample.jpg&w=20&q=80"))

	if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("image response = %d, type %q, body %d bytes", recorder.Code, recorder.Header().Get("Content-Type"), recorder.Body.Len())
	}

	decoded, err := jpeg.Decode(bytes.NewReader(recorder.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}

	if decoded.Bounds().Dx() != 20 || decoded.Bounds().Dy() != 10 {
		t.Fatalf("optimized dimensions = %v", decoded.Bounds())
	}

	if recorder.Header().Get("X-Nextdeploy-Handler") != "go-image" {
		t.Fatalf("image handler header = %q, want go-image", recorder.Header().Get("X-Nextdeploy-Handler"))
	}

	if stats := handler.stats.snapshot(); stats.ImageHits != 1 {
		t.Fatalf("image hits = %d, want 1", stats.ImageHits)
	}
}

func TestSidecarRejectsUnlistedRemoteImageHosts(t *testing.T) {
	meta := sidecarTestMeta(".next")
	searchPattern := newSidecarFixtureRemotePattern("https", "images.example.com", "/assets/**")
	searchPattern.Search = "v=1"
	searchPattern.SearchConfigured = true
	meta.ImageConfig = newSidecarFixtureImageConfig()
	meta.ImageConfig.RemotePatterns = []nextcore.ImageRemotePattern{searchPattern}

	release := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(release, ".next"))

	node := httptest.NewServer(http.NotFoundHandler())
	defer node.Close()

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), testHTTPPort(t, node), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	allowed := mustParseSidecarFixtureURL(t, "https://images.example.com/assets/a.png?v=1")
	denied := mustParseSidecarFixtureURL(t, "https://other.example.com/assets/a.png")
	deniedSearch := mustParseSidecarFixtureURL(t, "https://images.example.com/assets/a.png?v=2")

	if !handler.remoteImageAllowed(allowed) {
		t.Fatal("configured remote image host was rejected")
	}

	if handler.remoteImageAllowed(denied) {
		t.Fatal("unconfigured remote image host was allowed")
	}

	if handler.remoteImageAllowed(deniedSearch) {
		t.Fatal("remote pattern search mismatch was allowed")
	}

	initial := newSidecarFixtureRequest(t, http.MethodGet, "https://images.example.com/assets/a.png?v=1")
	redirected := newSidecarFixtureRequest(t, http.MethodGet, "https://images.example.com/private/a.png?v=1")

	err = handler.imageClient.CheckRedirect(redirected, []*http.Request{initial})
	if err == nil {
		t.Fatal("redirect outside the configured path was allowed")
	}

	if hostnameMatches("*.example.com", "a.b.example.com") {
		t.Fatal("single-level hostname wildcard matched multiple subdomains")
	}

	if !hostnameMatches("*.example.com", "a.example.com") {
		t.Fatal("single-level hostname wildcard rejected one subdomain")
	}

	if !hostnameMatches("**.example.com", "a.b.example.com") ||
		!hostnameMatches("**.example.com", "example.com") {
		t.Fatal("multi-level hostname wildcard did not match expected hosts")
	}

	domainsHandler := new(SidecarHandler)
	domainsHandler.meta = new(nextcore.NextCorePayload)
	domainsHandler.meta.ImageConfig = newSidecarFixtureImageConfig()
	domainsHandler.meta.ImageConfig.Domains = []string{"*.example.com"}

	domainURL := mustParseSidecarFixtureURL(t, "https://a.example.com/image.jpg")
	if domainsHandler.remoteImageAllowed(domainURL) {
		t.Fatal("domains entry unexpectedly accepted a wildcard")
	}

	portHandler := new(SidecarHandler)
	portHandler.meta = new(nextcore.NextCorePayload)
	portHandler.meta.ImageConfig = newSidecarFixtureImageConfig()
	portHandler.meta.ImageConfig.RemotePatterns = []nextcore.ImageRemotePattern{
		newSidecarFixtureRemotePattern("https", "images.example.com", "/assets/**"),
	}

	arbitraryPort := mustParseSidecarFixtureURL(t, "https://images.example.com:8443/assets/a.png")
	if !portHandler.remoteImageAllowed(arbitraryPort) {
		t.Fatal("pattern with omitted port did not match Next.js's any-port semantics")
	}

	portHandler.meta.ImageConfig.RemotePatterns[0].Port = "443"
	if portHandler.remoteImageAllowed(arbitraryPort) {
		t.Fatal("explicit remote pattern port accepted a different port")
	}

	conn, err := dialPublicImageHost(t.Context(), "tcp", "127.0.0.1:80")
	if err == nil {
		closeErr := conn.Close()
		t.Fatalf("private remote image address was allowed (close: %v)", closeErr)
	}

	for _, address := range []string{"100.64.0.1", "192.0.2.1", "198.18.0.1", "2001:db8::1", "fc00::1"} {
		if isPublicImageIP(netip.MustParseAddr(address)) {
			t.Errorf("reserved IP %s was allowed", address)
		}
	}

	for _, address := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !isPublicImageIP(netip.MustParseAddr(address)) {
			t.Errorf("public IP %s was rejected", address)
		}
	}
}

func TestSidecarJPEGFallbackRespectsConfiguredFormats(t *testing.T) {
	tests := []struct {
		name     string
		accept   string
		config   *nextcore.ImageConfig
		wantJPEG bool
	}{
		{name: "default webp negotiation", accept: "image/avif,image/webp,image/*,*/*", config: newSidecarFixtureImageConfig(), wantJPEG: false},
		{name: "jpeg only accepted", accept: "image/jpeg", config: newSidecarFixtureImageConfig(), wantJPEG: true},
		// ["image/webp"] is Next's default (the build's resolved config always
		// spells it out): a JPEG-only client gets the JPEG source format.
		{name: "configured webp only", accept: "image/jpeg", config: newSidecarFixtureImageConfig("image/webp"), wantJPEG: true},
		{name: "configured avif only", accept: "image/jpeg", config: newSidecarFixtureImageConfig("image/avif"), wantJPEG: false},
		{name: "configured jpeg and webp jpeg accepted", accept: "image/jpeg", config: newSidecarFixtureImageConfig("image/jpeg", "image/webp"), wantJPEG: true},
		{name: "configured jpeg and webp accepted", accept: "image/webp,image/jpeg", config: newSidecarFixtureImageConfig("image/jpeg", "image/webp"), wantJPEG: false},
		{name: "webp explicitly rejected", accept: "image/webp;q=0,image/jpeg", config: newSidecarFixtureImageConfig(), wantJPEG: true},
		{name: "long zero quality is rejected", accept: "image/webp;q=0.000000,image/jpeg", config: newSidecarFixtureImageConfig(), wantJPEG: true},
		{name: "explicit zero beats wildcard", accept: "image/webp;q=0,*/*;q=1", config: newSidecarFixtureImageConfig(), wantJPEG: true},
		{name: "positive quality is accepted", accept: "image/webp;q=0.0001,image/jpeg", config: newSidecarFixtureImageConfig(), wantJPEG: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := sidecarCanServeJPEG(test.accept, test.config); got != test.wantJPEG {
				t.Fatalf("sidecarCanServeJPEG(%q) = %v, want %v", test.accept, got, test.wantJPEG)
			}
		})
	}
}

func TestSidecarImageLimitsAndQualities(t *testing.T) {
	if got := memoryAwareImageWorkers(64); got != 2 {
		t.Fatalf("memory-aware worker count = %d, want 2 for the configured memory budget", got)
	}

	for _, test := range []struct {
		width, height, limit int
		want                 bool
	}{
		{width: 4096, height: 2048, limit: maxImagePixels, want: true},
		{width: maxImagePixels + 1, height: 1, limit: maxImagePixels, want: false},
		{width: 1, height: 0, limit: maxImagePixels, want: false},
		{width: 1, height: -1, limit: maxImagePixels, want: false},
	} {
		if got := imagePixelCountWithin(test.width, test.height, test.limit); got != test.want {
			t.Errorf("imagePixelCountWithin(%d, %d, %d) = %v, want %v", test.width, test.height, test.limit, got, test.want)
		}
	}

	cfg := newSidecarFixtureImageConfig()
	cfg.Qualities = []int{50, 75}

	if !imageQualityAllowed(75, cfg) || imageQualityAllowed(80, cfg) {
		t.Fatal("configured image qualities were not enforced")
	}

	if !imageQualityAllowed(80, newSidecarFixtureImageConfig()) {
		t.Fatal("empty configured qualities should preserve Next.js defaults")
	}
}

func TestSidecarImageCacheHitDoesNotUseOptimizationSemaphore(t *testing.T) {
	release := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(release, ".next"))

	node := httptest.NewServer(http.NotFoundHandler())
	defer node.Close()

	meta := sidecarTestMeta(".next")
	imageOptimization := true
	meta.GoSidecar.ImageOptimization = &imageOptimization
	meta.ImageConfig = newSidecarFixtureImageConfig()
	meta.ImageConfig.DeviceSizes = []int{20}
	cacheDir := t.TempDir()

	handler, err := NewSidecarHandler(release, "", cacheDir, testHTTPPort(t, node), meta)
	if err != nil {
		t.Fatal(err)
	}
	defer handler.Close()

	sourceURL := "/sample.jpg"

	plan, err := handler.planImageSource(sourceURL)
	if err != nil {
		t.Fatal(err)
	}

	cached := []byte("cached-jpeg")
	params := imageOptimizationRequest{sourceURL: sourceURL, width: 20, quality: 75}
	mustWriteSidecarFixture(t, imageCachePath(cacheDir, params, plan), cached)

	for range cap(handler.imageSem) {
		handler.imageSem <- struct{}{}
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newSidecarFixtureRequest(t, http.MethodGet, "/_next/image?url=%2Fsample.jpg&w=20"))

	if recorder.Code != http.StatusOK || !bytes.Equal(recorder.Body.Bytes(), cached) {
		t.Fatalf("cached response = %d %q", recorder.Code, recorder.Body.Bytes())
	}

	if len(handler.imageSem) != cap(handler.imageSem) {
		t.Fatal("cache hit acquired an image processing slot")
	}

	if recorder.Header().Get("Vary") != "Accept" {
		t.Fatalf("Vary = %q, want Accept", recorder.Header().Get("Vary"))
	}

	head := httptest.NewRecorder()
	handler.ServeHTTP(head, newSidecarFixtureRequest(t, http.MethodHead, "/_next/image?url=%2Fsample.jpg&w=20"))

	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(len(cached)) {
		t.Fatalf("HEAD response = %d, bytes=%d, length=%q", head.Code, head.Body.Len(), head.Header().Get("Content-Length"))
	}
}

func TestSidecarOnlyOptimizesSourcesWithSupportedSemantics(t *testing.T) {
	jpegSource := image.NewRGBA(image.Rect(0, 0, 2, 2))

	var encodedJPEG bytes.Buffer

	err := jpeg.Encode(&encodedJPEG, jpegSource, nil)
	if err != nil {
		t.Fatal(err)
	}

	if !sidecarSupportsImageSource(encodedJPEG.Bytes(), "jpeg") {
		t.Fatal("plain JPEG should be supported")
	}

	withEXIF := append(append([]byte(nil), encodedJPEG.Bytes()[:2]...), []byte{0xff, 0xe1, 0x00, 0x0c, 'E', 'x', 'i', 'f', 0x00, 0x00, 0x00, 0x00}...)

	withEXIF = append(withEXIF, encodedJPEG.Bytes()[2:]...)
	for _, metadata := range [][]byte{[]byte("Exif\x00\x00"), []byte("ICC_PROFILE\x00")} {
		withMetadata := append(append([]byte(nil), encodedJPEG.Bytes()...), metadata...)
		if sidecarSupportsImageSource(withMetadata, "jpeg") {
			t.Errorf("JPEG with metadata %q should be delegated to Node", metadata)
		}
	}

	if sidecarSupportsImageSource(withEXIF, "jpeg") {
		t.Fatal("JPEG with EXIF metadata should be delegated to Node")
	}

	transparent := image.NewNRGBA(image.Rect(0, 0, 2, 2))

	var encodedPNG bytes.Buffer

	err = png.Encode(&encodedPNG, transparent)
	if err != nil {
		t.Fatal(err)
	}

	if sidecarSupportsImageSource(encodedPNG.Bytes(), "png") {
		t.Fatal("potentially transparent PNG should be delegated to Node")
	}

	opaquePNG := image.NewGray(image.Rect(0, 0, 2, 2))

	encodedPNG.Reset()

	err = png.Encode(&encodedPNG, opaquePNG)
	if err != nil {
		t.Fatal(err)
	}

	if sidecarSupportsImageSource(append(encodedPNG.Bytes(), []byte("acTL")...), "png") {
		t.Fatal("animated PNG should be delegated to Node")
	}

	if sidecarSupportsImageSource([]byte("gif data"), "gif") {
		t.Fatal("potentially animated formats should be delegated to Node")
	}
}

func TestSidecarManagerKeepsReleaseListenerPortsAcrossRestart(t *testing.T) {
	appsRoot := t.TempDir()

	releases := []string{t.TempDir(), t.TempDir()}
	for _, release := range releases {
		err := os.MkdirAll(filepath.Join(release, ".next"), 0o750)
		if err != nil {
			t.Fatal(err)
		}
	}

	nodePort := freeSidecarFixturePort(t)

	manager := newSidecarManagerAt(appsRoot)

	var logs synchronizedBuffer
	manager.SetLogger(log.New(&logs, "", 0))

	first, err := manager.Upsert("demo-app", releases[0], "", nodePort, sidecarTestMeta(".next"))
	if err != nil {
		t.Fatal(err)
	}

	firstAgain, err := manager.Upsert("demo-app", releases[0], "", nodePort, sidecarTestMeta(".next"))
	if err != nil {
		t.Fatal(err)
	}

	if first != firstAgain {
		t.Fatalf("same release changed port from %d to %d", first, firstAgain)
	}

	second, err := manager.Upsert("demo-app", releases[1], "", nodePort, sidecarTestMeta(".next"))
	if err != nil {
		t.Fatal(err)
	}

	if first == second {
		t.Fatalf("different releases share listener port %d", first)
	}

	if !strings.Contains(logs.String(), "hot-swapped route table for demo-app") {
		t.Fatalf("sidecar manager did not use configured logger: %q", logs.String())
	}

	err = manager.StopRelease("demo-app", releases[0])
	if err != nil {
		t.Fatal(err)
	}

	restored, err := manager.Upsert("demo-app", releases[0], "", nodePort, sidecarTestMeta(".next"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Shutdown()

	// Another process may take the port between StopRelease and Upsert. The
	// manager then moves and says so; otherwise it must reuse the port.
	moved := fmt.Sprintf("persisted port %d for demo-app is taken; moved to %d", first, restored)
	if restored != first && !strings.Contains(logs.String(), moved) {
		t.Fatalf("restored port = %d, want persisted port %d", restored, first)
	}

	err = manager.StopRelease("demo-app", releases[0])
	if err != nil {
		t.Fatal(err)
	}

	response, err := getSidecarFixture(t, "http://127.0.0.1:"+strconv.Itoa(restored)+sidecarHealthURI)
	if err == nil {
		closeSidecarFixtureBody(t, response)
		t.Fatal("retired release listener remained active")
	}

	response, err = getSidecarFixture(t, "http://127.0.0.1:"+strconv.Itoa(second)+sidecarHealthURI)
	if err != nil {
		t.Fatalf("other release listener was interrupted: %v", err)
	}

	closeSidecarFixtureBody(t, response)

	if response.StatusCode != http.StatusOK {
		t.Fatalf("other release health status = %d", response.StatusCode)
	}
}

func TestISRRevalidationPublishesOnlyConfirmedNodeResponse(t *testing.T) {
	var requests atomic.Int32

	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			writer.Header().Set("X-Nextjs-Cache", "STALE")
			writeSidecarFixtureBody(t, writer, "stale")

			return
		}

		writer.Header().Set("X-Nextjs-Cache", "REVALIDATED")
		writeSidecarFixtureBody(t, writer, "fresh")
	}))
	defer node.Close()

	port := testHTTPPort(t, node)

	transport := new(http.Transport)
	defer transport.CloseIdleConnections()

	handler := new(SidecarHandler)
	handler.nodeOrigin = mustParseSidecarFixtureURL(t, "http://127.0.0.1:"+strconv.Itoa(port))
	handler.nodeTransport = transport

	entry := new(cachedEntry)
	entry.htmlBody = []byte("old")
	entry.htmlUpdated = time.Now().Add(-time.Hour)
	entry.revalidate = time.Second
	request := newSidecarFixtureRequest(t, http.MethodGet, "/page")
	handler.triggerBackgroundRevalidation(request, "/page", entry, prerenderHTML)

	handler.revalidations.Wait()

	if body := string(entry.variant(prerenderHTML).body); body != "fresh" {
		t.Fatalf("revalidated body = %q after %d requests", body, requests.Load())
	}
}

func TestISRTracksHTMLAndRSCFreshnessIndependently(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("X-Nextjs-Cache", "REVALIDATED")
		writeSidecarFixtureBody(t, writer, "new-html")
	}))
	defer node.Close()

	transport := new(http.Transport)
	defer transport.CloseIdleConnections()

	handler := new(SidecarHandler)
	handler.nodeOrigin = mustParseSidecarFixtureURL(t, node.URL)
	handler.nodeTransport = transport

	old := time.Now().Add(-time.Hour)
	fresh := time.Now()
	entry := new(cachedEntry)
	entry.htmlBody = []byte("old-html")
	entry.rscBody = []byte("fresh-rsc")
	entry.htmlUpdated = old
	entry.rscUpdated = fresh
	entry.revalidate = time.Second

	rscRecorder := httptest.NewRecorder()
	if !handler.servePrerendered(rscRecorder, newSidecarFixtureRequest(t, http.MethodGet, "/page"), "/page", entry, prerenderRSC) {
		t.Fatal("fresh RSC representation was not served")
	}

	if rscRecorder.Body.String() != "fresh-rsc" || rscRecorder.Header().Get("X-Nextdeploy-Cache") != "HIT" {
		t.Fatalf("RSC response = %q, cache = %q", rscRecorder.Body.String(), rscRecorder.Header().Get("X-Nextdeploy-Cache"))
	}

	etag := `"` + fmt.Sprintf("%x", sha256.Sum256(entry.htmlBody)) + `"`
	htmlRequest := newSidecarFixtureRequest(t, http.MethodGet, "/page")
	htmlRequest.Header.Set("If-None-Match", etag)

	htmlRecorder := httptest.NewRecorder()
	if !handler.servePrerendered(htmlRecorder, htmlRequest, "/page", entry, prerenderHTML) {
		t.Fatal("stale HTML representation was not served conditionally")
	}

	if htmlRecorder.Code != http.StatusNotModified || htmlRecorder.Header().Get("X-Nextdeploy-Cache") != "STALE" {
		t.Fatalf("stale conditional response = %d, cache = %q", htmlRecorder.Code, htmlRecorder.Header().Get("X-Nextdeploy-Cache"))
	}

	handler.revalidations.Wait()

	html, rsc := entry.variant(prerenderHTML), entry.variant(prerenderRSC)
	if string(html.body) != "new-html" {
		t.Fatalf("stale HTML was not refreshed: %q", html.body)
	}

	if !html.lastUpdated.After(old) || string(rsc.body) != "fresh-rsc" || !rsc.lastUpdated.Equal(fresh) {
		t.Fatalf("representation state after refresh: html=%q @ %v, RSC=%q @ %v",
			html.body, html.lastUpdated, rsc.body, rsc.lastUpdated)
	}
}

func TestPruneSharedStaticRetainsReferencedFilesAndLeavesSymlinks(t *testing.T) {
	appDir := t.TempDir()

	for id, asset := range map[string]string{"1-old": "old.js", "2-new": "new.js"} {
		release := filepath.Join(appDir, "releases", id)
		static := filepath.Join(release, ".next", "static")

		mustMkdirSidecarFixture(t, static)
		mustMkdirSidecarFixture(t, filepath.Join(release, ".nextdeploy"))
		mustWriteSidecarFixture(t, filepath.Join(release, ".nextdeploy", "metadata.json"), []byte(`{"dist_dir":".next"}`))
		mustWriteSidecarFixture(t, filepath.Join(static, asset), []byte(asset))
	}

	shared := filepath.Join(appDir, "shared_static")
	mustMkdirSidecarFixture(t, shared)

	for _, name := range []string{"old.js", "new.js", "orphan.js"} {
		mustWriteSidecarFixture(t, filepath.Join(shared, name), []byte(name))
	}

	err := os.Symlink("orphan.js", filepath.Join(shared, "keep-link"))
	if err != nil {
		t.Fatal(err)
	}

	err = pruneSharedStaticAt(appDir, 1, "")
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(filepath.Join(shared, "new.js"))
	if err != nil {
		t.Fatal("retained release asset was removed")
	}

	for _, name := range []string{"old.js", "orphan.js"} {
		_, statErr := os.Stat(filepath.Join(shared, name))
		if !os.IsNotExist(statErr) {
			t.Fatalf("unreferenced asset %q still exists or stat failed: %v", name, statErr)
		}
	}

	_, err = os.Lstat(filepath.Join(shared, "keep-link"))
	if err != nil {
		t.Fatalf("symlink was removed: %v", err)
	}
}
