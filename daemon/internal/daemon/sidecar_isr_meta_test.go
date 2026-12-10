package daemon

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// Copied from a Next 16.4.6 build: a force-static page that calls notFound()
// and one that calls redirect('/').
const (
	isrMetaGone = `{"status":404,"headers":{"x-nextjs-stale-time":"300","x-nextjs-prerender":"1",` +
		`"x-next-cache-tags":"_N_T_/layout,_N_T_/gone/page"}}`
	isrMetaMoved = `{"status":307,"headers":{"location":"/","x-nextjs-stale-time":"300",` +
		`"x-nextjs-prerender":"1","x-next-cache-tags":"_N_T_/layout,_N_T_/moved/page"}}`
	isrMetaIndex = `{"headers":{"x-nextjs-stale-time":"300","x-nextjs-prerender":"1",` +
		`"x-next-cache-tags":"_N_T_/layout,_N_T_/page"}}`
	isrRoutesManifestNoRules = `{"basePath":"","headers":[],"redirects":[{"source":"/:path+/",` +
		`"destination":"/:path+","internal":true,"statusCode":308,` +
		`"regex":"^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))/$"}],` +
		`"rewrites":{"beforeFiles":[],"afterFiles":[],"fallback":[]}}`
)

// newISRMetaHandler builds a sidecar over a release whose app router output
// holds the given files (path relative to .next/server/app -> content), with
// the routes-manifest given (empty: none) and the routes indexed as SSG
// (revalidate 0) or ISR (revalidate > 0).
func newISRMetaHandler(
	t *testing.T, files map[string]string, routesManifest string, routes map[string]int,
) *SidecarHandler {
	t.Helper()

	distFiles := map[string]string{}
	if routesManifest != "" {
		distFiles[routesManifestName] = routesManifest
	}

	return newPrerenderFixtureHandler(t, files, distFiles, routes)
}

// newPrerenderFixtureHandler builds a sidecar over a release whose
// .next/server/app holds appFiles and whose .next holds distFiles (both
// relative path -> content), with the routes indexed as SSG (revalidate 0)
// or ISR (revalidate > 0). Node answers 418 with X-Test-Upstream: node.
func newPrerenderFixtureHandler(
	t *testing.T, appFiles, distFiles map[string]string, routes map[string]int,
) *SidecarHandler {
	t.Helper()

	release := t.TempDir()
	distDir := filepath.Join(release, ".next")

	for name, content := range appFiles {
		writeImageParityFile(t, filepath.Join(distDir, "server", "app"), name, []byte(content))
	}

	for name, content := range distFiles {
		writeImageParityFile(t, distDir, name, []byte(content))
	}

	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("X-Test-Upstream", "node")
		writer.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(node.Close)

	meta := new(nextcore.NextCorePayload)
	meta.DistDir = ".next"
	meta.GoSidecar = new(config.GoSidecarConfig)
	meta.GoSidecar.Enabled = true
	meta.RouteInfo.SSGRoutes = map[string]string{}
	meta.RouteInfo.ISRRoutes = map[string]string{}

	for route, revalidate := range routes {
		if revalidate == 0 {
			meta.RouteInfo.SSGRoutes[route] = ""

			continue
		}

		meta.RouteInfo.ISRRoutes[route] = ""
		meta.RouteInfo.ISRDetail = append(meta.RouteInfo.ISRDetail, nextcore.ISRRoute{Path: route, Revalidate: revalidate, Tags: nil})
	}

	handler, err := NewSidecarHandler(release, "", t.TempDir(), testHTTPPort(t, node), meta)
	if err != nil {
		t.Fatal(err)
	}

	handler.logger = log.New(io.Discard, "", 0)
	t.Cleanup(handler.Close)

	return handler
}

func isrMetaGet(t *testing.T, handler *SidecarHandler, target string) *httptest.ResponseRecorder {
	t.Helper()

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody))

	return recorder
}

// next start answers a prerendered notFound() page 404 and a redirect() page
// 307 with its Location, both from the .meta next build wrote. The sidecar
// used to answer both 200 with no Location.
func TestSidecarPrerenderHonoursMetaStatusAndHeaders(t *testing.T) {
	handler := newISRMetaHandler(t, map[string]string{
		"gone.html": "<p>gone</p>", "gone.meta": isrMetaGone, "gone.rsc": "rsc-gone",
		"moved.html": "<p>moved</p>", "moved.meta": isrMetaMoved,
		"index.html": "<p>home</p>", "index.meta": isrMetaIndex,
	}, isrRoutesManifestNoRules, map[string]int{"/gone": 0, "/moved": 0, "/": 0})

	gone := isrMetaGet(t, handler, "/gone")
	if gone.Code != http.StatusNotFound || gone.Body.String() != "<p>gone</p>" {
		t.Errorf("/gone = %d %q, want 404 with the prerendered body", gone.Code, gone.Body.String())
	}

	moved := isrMetaGet(t, handler, "/moved")
	if moved.Code != http.StatusTemporaryRedirect || moved.Header().Get("Location") != "/" {
		t.Errorf("/moved = %d Location %q, want 307 to /", moved.Code, moved.Header().Get("Location"))
	}

	home := isrMetaGet(t, handler, "/")
	if home.Code != http.StatusOK || home.Header().Get("X-Nextjs-Stale-Time") != "300" ||
		home.Header().Get("X-Nextjs-Prerender") != "1" {
		t.Errorf("/ = %d headers %v, want 200 with the .meta headers", home.Code, home.Header())
	}

	// next start strips x-next-cache-tags outside minimal mode.
	for _, recorder := range []*httptest.ResponseRecorder{gone, moved, home} {
		if recorder.Header().Get("X-Next-Cache-Tags") != "" {
			t.Errorf("x-next-cache-tags leaked: %v", recorder.Header())
		}
	}

	// The RSC payload of a non-200 page is Node's to answer.
	rscRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/gone?_rsc", http.NoBody)
	rscRequest.Header.Set("Rsc", "1")

	rsc := httptest.NewRecorder()
	handler.ServeHTTP(rsc, rscRequest)

	if rsc.Header().Get("X-Test-Upstream") != "node" {
		t.Errorf("RSC /gone served by Go: %d", rsc.Code)
	}
}

// Cache-Control matches next start: s-maxage=31536000 for a static page,
// s-maxage=N, stale-while-revalidate=<expire-N> for ISR.
func TestSidecarPrerenderCacheControlMatchesNext(t *testing.T) {
	handler := newISRMetaHandler(t, map[string]string{
		"index.html": "<p>home</p>", "index.meta": isrMetaIndex,
		"blog.html": "<p>blog</p>",
	}, isrRoutesManifestNoRules, map[string]int{"/": 0, "/blog": 60})

	if got := isrMetaGet(t, handler, "/").Header().Get("Cache-Control"); got != "s-maxage=31536000" {
		t.Errorf("SSG Cache-Control = %q, want s-maxage=31536000", got)
	}

	if got := isrMetaGet(t, handler, "/blog").Header().Get("Cache-Control"); got != "s-maxage=60, stale-while-revalidate=31535940" {
		t.Errorf("ISR Cache-Control = %q, want s-maxage=60, stale-while-revalidate=31535940", got)
	}

	vary := isrMetaGet(t, handler, "/").Header().Get("Vary")
	if !strings.Contains(vary, "next-router-state-tree") {
		t.Errorf("Vary = %q, want Next's router headers", vary)
	}
}

// next.config headers() apply to prerendered pages; conditional or
// parameterised rules, redirects and beforeFiles rewrites send the route to
// Node, which evaluates them exactly.
func TestSidecarPrerenderAppliesRoutesManifestRules(t *testing.T) {
	manifest := `{"basePath":"","headers":[
		{"source":"/:path*","regex":"^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$",
		 "headers":[{"key":"X-Frame-Options","value":"DENY"},{"key":"Cache-Control","value":"public, max-age=9"}]},
		{"source":"/cond","regex":"^/cond(?:/)?$","has":[{"type":"cookie","key":"a"}],
		 "headers":[{"key":"X-Cond","value":"1"}]},
		{"source":"/param/:slug","regex":"^/param(?:/([^/]+?))(?:/)?$",
		 "headers":[{"key":"X-Slug","value":":slug"}]}],
	 "redirects":[{"source":"/old","destination":"/","statusCode":308,"regex":"^/old(?:/)?$"}],
	 "rewrites":{"beforeFiles":[{"source":"/rw","destination":"/","regex":"^/rw(?:/)?$"}],"afterFiles":[],"fallback":[]}}`

	handler := newISRMetaHandler(t, map[string]string{
		"index.html": "<p>home</p>", "cond.html": "c", "param/x.html": "p", "old.html": "o", "rw.html": "r",
	}, manifest, map[string]int{"/": 0, "/cond": 0, "/param/x": 0, "/old": 0, "/rw": 0})

	home := isrMetaGet(t, handler, "/")
	if home.Header().Get("X-Test-Upstream") != "" || home.Header().Get("X-Frame-Options") != "DENY" ||
		home.Header().Get("Cache-Control") != "s-maxage=31536000" {
		t.Errorf("/ headers = %v, want next.config headers applied by Go (Next overwrites a page Cache-Control)", home.Header())
	}

	for _, route := range []string{"/cond", "/param/x", "/old", "/rw"} {
		if got := isrMetaGet(t, handler, route).Header().Get("X-Test-Upstream"); got != "node" {
			t.Errorf("%s served by Go; its next.config rule needs Node", route)
		}
	}
}

// A non-canonical spelling (trailing slash without trailingSlash: true) is
// redirected by Next; the sidecar must not serve it as the page.
func TestSidecarPrerenderLeavesTrailingSlashRedirectToNode(t *testing.T) {
	handler := newISRMetaHandler(t, map[string]string{"about.html": "a"}, isrRoutesManifestNoRules,
		map[string]int{"/about": 0})

	if got := isrMetaGet(t, handler, "/about/").Header().Get("X-Test-Upstream"); got != "node" {
		t.Error("/about/ served by Go; Next redirects it to /about")
	}

	if got := isrMetaGet(t, handler, "/about"); got.Code != http.StatusOK || got.Header().Get("X-Test-Upstream") != "" {
		t.Errorf("/about = %d upstream %q, want Go 200", got.Code, got.Header().Get("X-Test-Upstream"))
	}
}

// The release tree is writable by the app user and the sidecar runs as
// root: a planted symlink must not make it serve a file outside the release,
// nor follow an in-release symlink at the leaf.
func TestSidecarRefusesPlantedSymlinks(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "shadow")

	err := os.WriteFile(secret, []byte("root:secret"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	handler := newISRMetaHandler(t, map[string]string{"index.html": "home"}, "", map[string]int{"/": 0})
	appDir := filepath.Join(handler.distDir, "server", "app")

	err = os.Symlink(secret, filepath.Join(appDir, "leak.html"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink("index.html", filepath.Join(appDir, "inner.html"))
	if err != nil {
		t.Fatal(err)
	}

	if entry := handler.loadRouteFiles("/leak", 0); entry != nil {
		t.Errorf("prerender read through a symlink out of the release: %q", entry.htmlBody)
	}

	if entry := handler.loadRouteFiles("/inner", 0); entry != nil {
		t.Errorf("prerender read through a leaf symlink: %q", entry.htmlBody)
	}

	err = os.MkdirAll(handler.publicDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(secret, filepath.Join(handler.publicDir, "leak.jpg"))
	if err != nil {
		t.Fatal(err)
	}

	writeImageParityFile(t, handler.publicDir, "real.jpg", []byte("jpeg"))

	err = os.Symlink("real.jpg", filepath.Join(handler.publicDir, "inner.jpg"))
	if err != nil {
		t.Fatal(err)
	}

	for _, source := range []string{"/leak.jpg", "/inner.jpg"} {
		data, loadErr := handler.loadImageSource(t.Context(), source)
		if loadErr == nil {
			t.Errorf("image source %s read through a symlink: %q", source, data)
		}
	}

	// A file rewritten by revalidation is re-read through the same checks.
	entry := handler.routes["/"]
	if entry == nil {
		t.Fatal("index not indexed")
	}

	err = os.Remove(filepath.Join(appDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(secret, filepath.Join(appDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = readWithinRoot(appDir, "index.html")
	if err == nil {
		t.Error("readWithinRoot followed a leaf symlink out of the release")
	}
}
