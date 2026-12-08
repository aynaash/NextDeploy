package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// A .meta header is a string or a list of strings; anything else is dropped,
// and the cache-tags header never reaches a response.
func TestPrerenderMetaHeaderShapes(t *testing.T) {
	meta := prerenderMeta{Status: 0, Headers: map[string]json.RawMessage{
		"X-Single":          json.RawMessage(`"one"`),
		"X-List":            json.RawMessage(`["a","b"]`),
		"X-Number":          json.RawMessage(`42`),
		nextCacheTagsHeader: json.RawMessage(`"tag"`),
	}}

	got := meta.header()

	if got.Get("X-Single") != "one" {
		t.Errorf("X-Single = %q", got.Get("X-Single"))
	}

	if !slices.Equal(got.Values("X-List"), []string{"a", "b"}) {
		t.Errorf("X-List = %v", got.Values("X-List"))
	}

	if got.Get("X-Number") != "" || got.Get(nextCacheTagsHeader) != "" {
		t.Errorf("unexpected headers kept: %v", got)
	}
}

// writeDistFile writes name under dist, failing the test on error.
func writeDistFile(t *testing.T, dist, name, body string) {
	t.Helper()

	err := os.WriteFile(filepath.Join(dist, name), []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadPrerenderRulesReadsExpireAndFlagsUnreadableRoutes(t *testing.T) {
	dist := t.TempDir()
	writeDistFile(t, dist, prerenderManifestName,
		`{"routes": {"/a": {"initialExpireSeconds": 600}, "/b": {"initialExpireSeconds": false}, "/c": {"initialExpireSeconds": 0}}}`)

	// routes-manifest.json that is a directory cannot be read: no route is
	// safe to serve without Node.
	err := os.Mkdir(filepath.Join(dist, routesManifestName), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	rules := loadPrerenderRules(dist)

	if !rules.unknown {
		t.Error("unreadable routes-manifest.json should make the rules unknown")
	}

	if len(rules.expire) != 1 || rules.expire["/a"] != 600 {
		t.Errorf("expire = %v, want only /a: 600", rules.expire)
	}

	if _, ok := rules.headersFor("/a"); ok {
		t.Error("headersFor must refuse when the rules are unknown")
	}
}

func TestLoadPrerenderRulesCorruptRoutesManifest(t *testing.T) {
	dist := t.TempDir()
	writeDistFile(t, dist, routesManifestName, "{not json")
	writeDistFile(t, dist, prerenderManifestName, "{not json")

	rules := loadPrerenderRules(dist)
	if !rules.unknown || len(rules.expire) != 0 {
		t.Errorf("rules = %+v, want unknown with no expire", rules)
	}
}

func TestRoutesManifestRuleMatches(t *testing.T) {
	bad := routesManifestRule{Regex: "(", Internal: false, Has: nil, Missing: nil, Headers: nil}

	matches, exact := bad.matches("/x")
	if !matches || exact {
		t.Errorf("uncompilable regex = (%v, %v), want (true, false)", matches, exact)
	}

	cond := routesManifestRule{Regex: "^/x$", Internal: false, Has: []json.RawMessage{json.RawMessage(`{}`)}, Missing: nil, Headers: nil}

	matches, exact = cond.matches("/x")
	if !matches || exact {
		t.Errorf("rule with has = (%v, %v), want (true, false)", matches, exact)
	}
}

func TestReadPrerenderMetaErrors(t *testing.T) {
	root := t.TempDir()

	meta, err := readPrerenderMeta(root, "missing")
	if err != nil || meta.Status != 0 {
		t.Errorf("missing .meta = %+v, %v; want zero, nil", meta, err)
	}

	writeDistFile(t, root, "bad.meta", "{not json")

	_, err = readPrerenderMeta(root, "bad")
	if err == nil || !strings.Contains(err.Error(), "parse bad.meta") {
		t.Errorf("corrupt .meta err = %v", err)
	}

	err = os.Mkdir(filepath.Join(root, "dir.meta"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, err = readPrerenderMeta(root, "dir")
	if err == nil || isNotExist(err) {
		t.Errorf("directory .meta err = %v, want a read error", err)
	}
}

func TestCanonicalPrerenderPathTrailingSlash(t *testing.T) {
	handler := new(SidecarHandler)
	handler.meta = new(nextcore.NextCorePayload)
	handler.meta.TrailingSlash = true

	for path, want := range map[string]bool{
		"/":           true,
		"/page.rsc":   true,
		"/about/":     true,
		"/about":      false,
		"/robots.txt": true,
	} {
		if got := handler.canonicalPrerenderPath(path); got != want {
			t.Errorf("trailingSlash canonical(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestPlanImageSourceRefusals(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)

	_, err := handler.planImageSource("/%zz.jpg")
	if !errors.Is(err, errImageLocalPathInvalid) {
		t.Errorf("unparsable source err = %v", err)
	}

	_, err = handler.planImageSource("/_next/image?url=/a.jpg")
	if !errors.Is(err, errImageRecursive) {
		t.Errorf("recursive source err = %v", err)
	}
}

func TestPlanImageSourceUnknownGlobGoesToNode(t *testing.T) {
	cfg := imageTestConfig(func(cfg *nextcore.ImageConfig) {
		cfg.LocalPatternsConfigured = true
		cfg.LocalPatterns = []nextcore.ImageLocalPattern{{Pathname: "/img/{a,b}.jpg", Search: "", SearchConfigured: false}}
	})
	handler, _ := newImageTestHandler(t, cfg)

	plan, err := handler.planImageSource("/img/a.jpg")
	if err != nil || plan.nodeReason != "image-local-pattern" {
		t.Errorf("plan = %+v, %v; want node image-local-pattern", plan, err)
	}
}

func TestPlanImageSourceBasePath(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)
	handler.basePath = "/docs"

	plan, err := handler.planImageSource("/other/a.jpg")
	if err != nil || plan.nodeReason != "image-base-path" {
		t.Errorf("outside basePath plan = %+v, %v", plan, err)
	}

	plan, err = handler.planImageSource("/docs/a.jpg")
	if err != nil || plan.remote || plan.relative != "a.jpg" {
		t.Errorf("inside basePath plan = %+v, %v", plan, err)
	}
}

func TestLocalImagePatternsAllow(t *testing.T) {
	source, err := url.Parse("/img/a.jpg?v=1")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		patterns       []nextcore.ImageLocalPattern
		allowed, known bool
	}{
		{"empty pathname means any path", []nextcore.ImageLocalPattern{{Pathname: "", Search: "", SearchConfigured: false}}, true, true},
		{"search mismatch skips the pattern", []nextcore.ImageLocalPattern{{Pathname: "", Search: "?v=2", SearchConfigured: true}}, false, true},
		{"search match", []nextcore.ImageLocalPattern{{Pathname: "/img/*", Search: "?v=1", SearchConfigured: true}}, true, true},
		{"unknown glob", []nextcore.ImageLocalPattern{{Pathname: "/img/[ab].jpg", Search: "", SearchConfigured: false}}, false, false},
	}
	for _, testCase := range cases {
		cfg := imageTestConfig(func(cfg *nextcore.ImageConfig) {
			cfg.LocalPatternsConfigured = true
			cfg.LocalPatterns = testCase.patterns
		})

		allowed, known := localImagePatternsAllow(cfg, source)
		if allowed != testCase.allowed || known != testCase.known {
			t.Errorf("%s: (%v, %v), want (%v, %v)", testCase.name, allowed, known, testCase.allowed, testCase.known)
		}
	}
}

func TestLocalImageGlobMatchesDoubleStarInsideSegment(t *testing.T) {
	_, ok := localImageGlobMatches("/img/a**b.jpg", "/img/axb.jpg")
	if ok {
		t.Error("a ** inside a segment is not implemented and must be unknown")
	}
}

func TestReadLocalImageRefusals(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, nil)

	target := filepath.Join(t.TempDir(), "real.jpg")
	writeDistFile(t, filepath.Dir(target), "real.jpg", "jpeg")
	writeDistFile(t, publicDir, "inside.jpg", "jpeg")

	err := os.Symlink("inside.jpg", filepath.Join(publicDir, "link.jpg"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = handler.readLocalImage(publicDir, "link.jpg")
	if !errors.Is(err, errImageLocalNotRegular) {
		t.Errorf("symlinked leaf err = %v", err)
	}

	big, err := os.Create(filepath.Clean(filepath.Join(publicDir, "big.jpg")))
	if err != nil {
		t.Fatal(err)
	}

	err = big.Truncate(maxImageBytes + 1)
	if err != nil {
		t.Fatal(err)
	}

	err = big.Close()
	if err != nil {
		t.Fatal(err)
	}

	_, err = handler.readLocalImage(publicDir, "big.jpg")
	if !errors.Is(err, errImageSourceTooLarge) {
		t.Errorf("oversized image err = %v", err)
	}
}

func TestImageSourceErrorResponseCases(t *testing.T) {
	cases := []struct {
		err    error
		status int
		body   string
	}{
		{errImageRecursive, http.StatusBadRequest, imageBodyRecursive},
		{fmt.Errorf("wrapped: %w", errImageRemoteURLInvalid), http.StatusBadRequest, errImageRemoteURLInvalid.Error()},
		{fmt.Errorf("wrapped: %w", errImageHostNoAddresses), http.StatusBadGateway, errImageHostNoAddresses.Error()},
		{fmt.Errorf("wrapped: %w", errSidecarImageRedirectBlocked), http.StatusBadGateway, errSidecarImageRedirectBlocked.Error()},
		{errImageNeedsNode, imageSourceErrorStatus(errImageNeedsNode), imageBodyUpstreamInvalid},
	}
	for _, testCase := range cases {
		status, body := imageSourceErrorResponse(testCase.err)
		if status != testCase.status || body != testCase.body {
			t.Errorf("%v: (%d, %q), want (%d, %q)", testCase.err, status, body, testCase.status, testCase.body)
		}
	}

	got := sentinelImageError(errImageTestClose)
	if !errors.Is(got, errImageNeedsNode) {
		t.Errorf("sentinelImageError(unrelated) = %v, want errImageNeedsNode", got)
	}
}

func TestLoadImageSourceNeedsNode(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)
	handler.basePath = "/docs"

	_, err := handler.loadImageSource(t.Context(), "/other/a.jpg")
	if !errors.Is(err, errImageNeedsNode) || !strings.Contains(err.Error(), "image-base-path") {
		t.Errorf("err = %v, want errImageNeedsNode for image-base-path", err)
	}
}

func TestServeCachedImageUnreadableEntries(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)

	var logs strings.Builder

	handler.logger = log.New(&logs, "", 0)

	base := t.TempDir()
	blocker := filepath.Join(base, "file")
	writeDistFile(t, base, "file", "x")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_next/image", http.NoBody)

	if handler.serveCachedImage(httptest.NewRecorder(), req, filepath.Join(blocker, "entry"), "", 60) {
		t.Error("an entry under a file must not be served")
	}

	// A fresh directory at the cache path stats fine but cannot be read.
	if handler.serveCachedImage(httptest.NewRecorder(), req, base, "", 60) {
		t.Error("a directory must not be served as a cached image")
	}

	for _, want := range []string{"inspect optimized image cache", "read optimized image cache"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q: %s", want, logs.String())
		}
	}
}

// errWriteRecorder is a ResponseRecorder whose body writes fail.
type errWriteRecorder struct{ *httptest.ResponseRecorder }

func (errWriteRecorder) Write([]byte) (int, error) { return 0, errImageTestClose }

func TestWriteOptimizedImageLogsWriteFailure(t *testing.T) {
	handler, _ := newImageTestHandler(t, nil)

	var logs strings.Builder

	handler.logger = log.New(&logs, "", 0)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_next/image", http.NoBody)
	handler.writeOptimizedImage(errWriteRecorder{httptest.NewRecorder()}, req, []byte("jpeg"), "public")

	if !strings.Contains(logs.String(), "write optimized image") {
		t.Errorf("log = %s", logs.String())
	}
}

func TestImageOversizedLocalSourceGoesToNode(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, nil)

	big, err := os.Create(filepath.Clean(filepath.Join(publicDir, "big.jpg")))
	if err != nil {
		t.Fatal(err)
	}

	err = big.Truncate(maxImageBytes + 1)
	if err != nil {
		t.Fatal(err)
	}

	err = big.Close()
	if err != nil {
		t.Fatal(err)
	}

	recorder := imageParityResponse(t, handler, "url=%2Fbig.jpg&w=64&q=75")
	if recorder.Header().Get("X-Test-Upstream") != "node" {
		t.Errorf("status %d headers %v; want Node to answer", recorder.Code, recorder.Header())
	}
}

func TestSidecarLogfDefaultLogger(t *testing.T) {
	captured := captureCommandHandlerLog(t)

	new(SidecarHandler).logf("hello %s", "sidecar")

	if !strings.Contains(captured.String(), "hello sidecar") {
		t.Errorf("log = %s", captured.String())
	}
}
