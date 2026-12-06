package daemon

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// newSidecarLifecycleFixture builds a handler over a release with a
// prerendered index page, image optimization off, and a Node.js stand-in
// that echoes "node".
func newSidecarLifecycleFixture(t *testing.T, basePath string) (*SidecarHandler, *synchronizedBuffer) {
	t.Helper()

	release := t.TempDir()
	pageDir := filepath.Join(release, ".next", "server", "pages")
	mustMkdirSidecarFixture(t, pageDir)
	mustWriteSidecarFixture(t, filepath.Join(pageDir, "index.html"), []byte("index"))

	node := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writeSidecarFixtureBody(t, writer, "node")
	}))
	t.Cleanup(node.Close)

	meta := sidecarTestMeta(".next")
	meta.BasePath = basePath
	// Image optimization is off so /_next/image requests show the
	// image-disabled fallback.
	imageOptimization := false
	meta.GoSidecar.ImageOptimization = &imageOptimization

	handler, err := NewSidecarHandler(release, "", filepath.Join(t.TempDir(), "cache"), testHTTPPort(t, node), meta)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(handler.Close)

	logs := new(synchronizedBuffer)
	handler.logger = log.New(logs, "", 0)

	return handler, logs
}

func TestSidecarServeHTTPRoutesByBasePathAndRequestShape(t *testing.T) {
	handler, _ := newSidecarLifecycleFixture(t, "/docs/")

	if handler.basePath != "/docs" || handler.sharedStatic != filepath.Join(handler.distDir, "static") {
		t.Fatalf("basePath = %q, sharedStatic = %q", handler.basePath, handler.sharedStatic)
	}

	tests := []struct {
		method       string
		target       string
		wantHandler  string
		wantFallback string
	}{
		{method: http.MethodGet, target: "/docs", wantHandler: "go-html", wantFallback: ""},
		{method: http.MethodGet, target: "/docs/", wantHandler: "go-html", wantFallback: ""},
		{method: http.MethodPost, target: "/docs", wantHandler: "node", wantFallback: "request-not-cacheable"},
		{method: http.MethodGet, target: "/docs/_next/image?url=%2Fa.png&w=64", wantHandler: "node", wantFallback: "image-disabled"},
		{method: http.MethodGet, target: "/docs/missing", wantHandler: "node", wantFallback: "not-prerendered"},
	}

	for _, test := range tests {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, newSidecarFixtureRequest(t, test.method, test.target))

		if got := recorder.Header().Get("X-Nextdeploy-Handler"); got != test.wantHandler {
			t.Errorf("%s %s handler = %q, want %q", test.method, test.target, got, test.wantHandler)
		}

		if got := recorder.Header().Get("X-Nextdeploy-Fallback"); got != test.wantFallback {
			t.Errorf("%s %s fallback = %q, want %q", test.method, test.target, got, test.wantFallback)
		}

		if recorder.Header().Get("X-Nextdeploy-Sidecar") != "go" {
			t.Errorf("%s %s is missing the sidecar marker header", test.method, test.target)
		}
	}
}

func TestSidecarHealthCheckIsNotCounted(t *testing.T) {
	handler, _ := newSidecarLifecycleFixture(t, "")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, newSidecarFixtureRequest(t, http.MethodGet, sidecarHealthURI))

	if recorder.Code != http.StatusOK || recorder.Body.Len() != 0 {
		t.Fatalf("health response = %d %q", recorder.Code, recorder.Body.String())
	}

	if requests := handler.stats.snapshot().Requests; requests != 0 {
		t.Fatalf("health check counted as %d requests", requests)
	}
}

func TestSidecarLogsStatsEveryIntervalAndOnClose(t *testing.T) {
	handler, logs := newSidecarLifecycleFixture(t, "")
	handler.stats.requests.Store(sidecarStatsLogInterval - 1)

	handler.ServeHTTP(httptest.NewRecorder(), newSidecarFixtureRequest(t, http.MethodGet, "/"))

	if got := strings.Count(logs.String(), "[gosidecar] request stats: requests=100 "); got != 1 {
		t.Fatalf("stats log lines at the interval = %d, logs %q", got, logs.String())
	}

	handler.Close()
	handler.Close()

	if got := strings.Count(logs.String(), "[gosidecar] request stats:"); got != 3 {
		t.Fatalf("each Close should log the final stats once more, got %d lines: %q", got, logs.String())
	}
}

func TestSidecarCloseStopsRevalidationsAndCancelsInFlightRequests(t *testing.T) {
	handler, _ := newSidecarLifecycleFixture(t, "")

	bound, release := handler.bindRequestToHandlerLifetime(newSidecarFixtureRequest(t, http.MethodGet, "/"))
	defer release()

	stoppedByClose := make(chan struct{})

	stop := handler.cancelWhenClosed(func() { close(stoppedByClose) })
	defer stop()

	handler.Close()

	select {
	case <-bound.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("closing the handler did not cancel an in-flight request")
	}

	if !errors.Is(bound.Context().Err(), context.Canceled) {
		t.Fatalf("bound request err = %v", bound.Context().Err())
	}

	if handler.startRevalidation(func() { t.Error("revalidation ran after Close") }) {
		t.Fatal("startRevalidation accepted work after Close")
	}

	select {
	case <-stoppedByClose:
	case <-time.After(time.Second):
		t.Fatal("cancelWhenClosed callback did not run on Close")
	}
}

func TestSidecarCancelWhenClosedWithoutLifetimeIsNoop(t *testing.T) {
	handler := new(SidecarHandler)

	stop := handler.cancelWhenClosed(func() { t.Error("cancel ran without a handler lifetime") })
	if stop() {
		t.Fatal("stop reported detaching a callback that was never attached")
	}

	bound, release := handler.bindRequestToHandlerLifetime(newSidecarFixtureRequest(t, http.MethodGet, "/"))
	if bound.Context().Err() != nil {
		t.Fatal("bound request canceled before release")
	}

	release()

	if bound.Context().Err() == nil {
		t.Fatal("release did not cancel the bound request context")
	}
}

func TestNewSidecarHandlerRejectsUnusableImageCache(t *testing.T) {
	release := t.TempDir()
	mustMkdirSidecarFixture(t, filepath.Join(release, ".next"))

	blocker := filepath.Join(t.TempDir(), "file")
	mustWriteSidecarFixture(t, blocker, []byte("x"))

	_, err := NewSidecarHandler(release, "", filepath.Join(blocker, "cache"), 3000, sidecarTestMeta(".next"))
	if err == nil || !strings.Contains(err.Error(), "create image cache directory") {
		t.Fatalf("err = %v, want image cache failure", err)
	}

	_, err = NewSidecarHandler(release, "", t.TempDir(), 0, sidecarTestMeta(".next"))
	if !errors.Is(err, errSidecarInvalidNodePort) {
		t.Fatalf("err = %v, want invalid port", err)
	}

	_, err = NewSidecarHandler(t.TempDir(), "", t.TempDir(), 3000, sidecarTestMeta(".next"))
	if err == nil {
		t.Fatal("missing dist directory was accepted")
	}
}

func TestRouteFileName(t *testing.T) {
	for route, want := range map[string]string{
		"/":          "index",
		"":           "index",
		"/blog/post": filepath.Join("blog", "post"),
	} {
		got, err := routeFileName(route)
		if err != nil || got != want {
			t.Errorf("routeFileName(%q) = %q, %v; want %q", route, got, err, want)
		}
	}

	_, err := routeFileName("/../etc/passwd")
	if !errors.Is(err, errSidecarRouteEscapesRoot) {
		t.Fatalf("escaping route err = %v", err)
	}
}

func TestReadWithinRoot(t *testing.T) {
	root := t.TempDir()
	mustWriteSidecarFixture(t, filepath.Join(root, "page.html"), []byte("page"))
	mustMkdirSidecarFixture(t, filepath.Join(root, "dir.html"))

	large := filepath.Join(root, "large.html")
	mustWriteSidecarFixture(t, large, nil)

	err := os.Truncate(large, maxRouteBody+1)
	if err != nil {
		t.Fatal(err)
	}

	file, err := readWithinRoot(root, "page.html")
	if err != nil || string(file.body) != "page" || file.path != filepath.Join(root, "page.html") || file.modTime.IsZero() {
		t.Fatalf("readWithinRoot = %+v, %v", file, err)
	}

	for name, test := range map[string]struct {
		root     string
		relative string
		wantErr  error
	}{
		"not local":    {root: root, relative: "../page.html", wantErr: errSidecarPathNotLocal},
		"directory":    {root: root, relative: "dir.html", wantErr: errSidecarPrerenderNotRegular},
		"too large":    {root: root, relative: "large.html", wantErr: errSidecarPrerenderTooLarge},
		"missing file": {root: root, relative: "missing.html", wantErr: os.ErrNotExist},
		"missing root": {root: filepath.Join(root, "nope"), relative: "page.html", wantErr: os.ErrNotExist},
	} {
		_, readErr := readWithinRoot(test.root, test.relative)
		if !errors.Is(readErr, test.wantErr) {
			t.Errorf("%s: err = %v, want %v", name, readErr, test.wantErr)
		}
	}
}

func TestLoadRouteFilesPrefersAppRouterAndReadsRSC(t *testing.T) {
	dist := t.TempDir()
	appDir := filepath.Join(dist, "server", "app")
	pagesDir := filepath.Join(dist, "server", "pages")
	mustMkdirSidecarFixture(t, filepath.Join(appDir, "blog"))
	mustMkdirSidecarFixture(t, pagesDir)
	mustWriteSidecarFixture(t, filepath.Join(appDir, "blog", "post.html"), []byte("app-html"))
	mustWriteSidecarFixture(t, filepath.Join(appDir, "blog", "post.rsc"), []byte("app-rsc"))
	mustWriteSidecarFixture(t, filepath.Join(pagesDir, "about.html"), []byte("pages-html"))

	var logs synchronizedBuffer

	handler := new(SidecarHandler)
	handler.distDir = dist
	handler.meta = sidecarTestMeta("")
	handler.logger = log.New(&logs, "", 0)

	entry := handler.loadRouteFiles("/blog/post", time.Minute)
	if entry == nil || string(entry.htmlBody) != "app-html" || string(entry.rscBody) != "app-rsc" || entry.revalidate != time.Minute {
		t.Fatalf("app router entry = %+v", entry)
	}

	if entry.rscPath != filepath.Join(appDir, "blog", "post.rsc") || entry.rscUpdated.IsZero() {
		t.Fatalf("RSC path/time = %q, %v", entry.rscPath, entry.rscUpdated)
	}

	pages := handler.loadRouteFiles("/about", 0)
	if pages == nil || string(pages.htmlBody) != "pages-html" || pages.rscBody != nil {
		t.Fatalf("pages router entry = %+v", pages)
	}

	if handler.loadRouteFiles("/missing", 0) != nil {
		t.Fatal("missing route produced an entry")
	}

	if handler.loadRouteFiles("/../escape", 0) != nil || !strings.Contains(logs.String(), "ignoring unsafe prerender route") {
		t.Fatalf("unsafe route was not refused and logged: %q", logs.String())
	}
}

func TestIndexPrerenderedRoutesSkipsISRRoutesWithoutTTL(t *testing.T) {
	dist := t.TempDir()
	pagesDir := filepath.Join(dist, "server", "pages")
	mustMkdirSidecarFixture(t, pagesDir)

	for _, name := range []string{"index", "news", "draft"} {
		mustWriteSidecarFixture(t, filepath.Join(pagesDir, name+".html"), []byte(name))
	}

	meta := sidecarTestMeta("")
	meta.RouteInfo.ISRRoutes = map[string]string{"/news": "news.html", "/draft": "draft.html"}
	meta.RouteInfo.ISRDetail = []nextcore.ISRRoute{{Path: "/news", Tags: nil, Revalidate: 60}}

	handler := new(SidecarHandler)
	handler.distDir = dist
	handler.meta = meta
	handler.routes = make(map[string]*cachedEntry)
	handler.indexPrerenderedRoutes()

	if len(handler.routes) != 2 || handler.routes["/"] == nil || handler.routes["/news"] == nil {
		t.Fatalf("indexed routes = %v", handler.routes)
	}

	if handler.routes["/news"].revalidate != time.Minute || handler.routes["/"].revalidate != 0 {
		t.Fatal("ISR TTL was not applied to the ISR route only")
	}
}

func TestCachedEntryClampUpdatedTo(t *testing.T) {
	generated := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := generated.Add(time.Hour)
	earlier := generated.Add(-time.Hour)

	entry := new(cachedEntry)
	entry.htmlUpdated = later
	entry.rscUpdated = later
	entry.clampUpdatedTo(generated.Format(time.RFC3339))

	if !entry.htmlUpdated.Equal(generated) || !entry.rscUpdated.Equal(generated) {
		t.Fatalf("copied files were not clamped to build time: %v / %v", entry.htmlUpdated, entry.rscUpdated)
	}

	older := new(cachedEntry)
	older.htmlUpdated = earlier
	older.clampUpdatedTo(generated.Format(time.RFC3339))

	if !older.htmlUpdated.Equal(earlier) || !older.rscUpdated.IsZero() {
		t.Fatalf("older times changed: %v / %v", older.htmlUpdated, older.rscUpdated)
	}

	older.clampUpdatedTo("not a time")

	if !older.htmlUpdated.Equal(earlier) {
		t.Fatal("unparsable build time changed freshness")
	}
}
