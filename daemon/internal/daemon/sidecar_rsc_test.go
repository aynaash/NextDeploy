package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A Next 16 router state tree header for "/" (encodeURIComponent'd JSON).
const rscTestStateTree = "%5B%22%22%2C%7B%22children%22%3A%5B%22__PAGE__%22%2C%7B%7D%5D%7D%2Cnull%2Cnull%2Ctrue%5D"

// rscTestRoutesManifest is routes-manifest.json for a build with a
// deploymentId: next build puts x-nextjs-deployment-id in onMatchHeaders for
// "rsc: 1" requests (regex from path-to-regexp for "/:path*").
const rscTestRoutesManifest = `{"headers":[],"redirects":[],` +
	`"rewrites":{"beforeFiles":[],"afterFiles":[],"fallback":[]},` +
	`"onMatchHeaders":[{"source":"/:path*","has":[{"type":"header","key":"rsc","value":"1"}],` +
	`"headers":[{"key":"x-nextjs-deployment-id","value":"dpl_test"}],` +
	`"regex":"^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$"}]}`

// rscTestMeta is a static page's .meta with the HTML-only prelude marker.
const rscTestMeta = `{"headers":{"x-nextjs-stale-time":"300","x-nextjs-prerender":"1",` +
	`"x-next-prelude-metadata":"0"}}`

// The _rsc values Next's own computeCacheBustingSearchParam and
// computeLegacyCacheBustingSearchParam produce
// (shared/lib/router/utils/cache-busting-search-param.ts at next.js
// 148f62f0bc, run under Node 26 for these inputs).
func TestExpectedRSCUnionQueryMatchesNext(t *testing.T) {
	tests := []struct {
		name, stateTree, nextURL string
		wantCurrent, wantLegacy  string
	}{
		{name: "no headers", stateTree: "", nextURL: "", wantCurrent: "", wantLegacy: ""},
		{name: "tree and url", stateTree: rscTestStateTree, nextURL: "/", wantCurrent: "OGAgF-wVMNcgqdQf", wantLegacy: "r2qkj"},
		{name: "tree only", stateTree: "%5B%22%22%5D", nextURL: "", wantCurrent: "WCzv4JOXuLb8w6j7", wantLegacy: "1ch7l"},
		{name: "url only", stateTree: "", nextURL: "/blog", wantCurrent: "ybIJyhzmvyt-98Ql", wantLegacy: "1t0wq"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			header := http.Header{}
			if test.stateTree != "" {
				header.Set(nextRouterStateTreeHeader, test.stateTree)
			}

			if test.nextURL != "" {
				header.Set(nextURLHeader, test.nextURL)
			}

			current, legacy, ok := expectedRSCUnionQuery(header)
			if !ok || current != test.wantCurrent || legacy != test.wantLegacy {
				t.Errorf("expectedRSCUnionQuery = %q, %q, %v; want %q, %q", current, legacy, ok, test.wantCurrent, test.wantLegacy)
			}
		})
	}
}

func TestExpectedRSCUnionQueryRefusesAmbiguousHeaders(t *testing.T) {
	repeated := http.Header{}
	repeated.Add(nextURLHeader, "/a")
	repeated.Add(nextURLHeader, "/b")

	nonASCII := http.Header{}
	nonASCII.Set(nextURLHeader, "/caf\xc3\xa9")

	for name, header := range map[string]http.Header{"repeated": repeated, "non-ASCII": nonASCII} {
		if _, _, ok := expectedRSCUnionQuery(header); ok {
			t.Errorf("%s header: ok = true, want false", name)
		}
	}
}

func TestRSCUnionQueryValue(t *testing.T) {
	tests := []struct {
		rawQuery         string
		value            string
		onlyRSC, present bool
	}{
		{rawQuery: "", value: "", onlyRSC: true, present: false},
		{rawQuery: "_rsc", value: "", onlyRSC: true, present: true},
		{rawQuery: "_rsc=abc", value: "abc", onlyRSC: true, present: true},
		{rawQuery: "&_rsc=a%2Db&", value: "a-b", onlyRSC: true, present: true},
		{rawQuery: "_rsc=%zz", value: "", onlyRSC: false, present: false},
		{rawQuery: "q=1&_rsc=abc", value: "", onlyRSC: false, present: false},
		{rawQuery: "_rsc=a&_rsc=b", value: "", onlyRSC: false, present: false},
		{rawQuery: "x=1", value: "", onlyRSC: false, present: false},
	}

	for _, test := range tests {
		value, onlyRSC, present := rscUnionQueryValue(test.rawQuery)
		if value != test.value || onlyRSC != test.onlyRSC || present != test.present {
			t.Errorf("rscUnionQueryValue(%q) = %q, %v, %v; want %q, %v, %v",
				test.rawQuery, value, onlyRSC, present, test.value, test.onlyRSC, test.present)
		}
	}
}

func TestDJB2HashMatchesNext(t *testing.T) {
	// Next's hexHash("0,0,0,/blog") is "1t0wq" (see above): djb2 then base 36.
	if got := djb2Hash(""); got != djb2Seed {
		t.Errorf("djb2Hash(\"\") = %d, want the seed", got)
	}

	current, legacy, ok := expectedRSCUnionQuery(http.Header{nextURLHeader: {"/blog"}})
	if !ok || current == "" || legacy != "1t0wq" {
		t.Errorf("legacy hash = %q (current %q, ok %v)", legacy, current, ok)
	}
}

// newRSCTestHandler serves /blog (HTML + RSC) as SSG under the deploymentId
// routes-manifest above.
func newRSCTestHandler(t *testing.T, routesManifest string) *SidecarHandler {
	t.Helper()

	distFiles := map[string]string{}
	if routesManifest != "" {
		distFiles[routesManifestName] = routesManifest
	}

	return newPrerenderFixtureHandler(t, map[string]string{
		"blog.html": "<p>blog</p>", "blog.rsc": "rsc-blog", "blog.meta": rscTestMeta,
	}, distFiles, map[string]int{"/blog": 0})
}

// rscNavigation is the request the app router sends for a client-side
// navigation to target: rsc, state tree and Next-Url headers, and _rsc set
// to their hash (or to rscValue when it is not "auto").
func rscNavigation(t *testing.T, target, rscValue string) *http.Request {
	t.Helper()

	header := http.Header{}
	header.Set(nextRSCHeader, "1")
	header.Set(nextRouterStateTreeHeader, rscTestStateTree)
	header.Set(nextURLHeader, "/")

	if rscValue == "auto" {
		current, _, ok := expectedRSCUnionQuery(header)
		if !ok {
			t.Fatal("no expected _rsc")
		}

		rscValue = current
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target+"?_rsc="+rscValue, http.NoBody)
	req.Header = header

	return req
}

func serveRSCTest(handler *SidecarHandler, req *http.Request) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	return recorder
}

// The app router always adds ?_rsc= to an RSC fetch. The sidecar used to send
// every request with a query to Node, so no navigation ever hit its RSC
// cache. A navigation whose _rsc is the hash of its headers is now answered
// from the prerendered .rsc, as next start answers it from rscData.
func TestSidecarServesRSCNavigationFromCache(t *testing.T) {
	handler := newRSCTestHandler(t, rscTestRoutesManifest)

	recorder := serveRSCTest(handler, rscNavigation(t, "/blog", "auto"))

	if recorder.Body.String() != "rsc-blog" || recorder.Header().Get("X-Nextdeploy-Handler") != "go-rsc" {
		t.Fatalf("RSC navigation = %d %q handler %q fallback %q", recorder.Code, recorder.Body.String(),
			recorder.Header().Get("X-Nextdeploy-Handler"), recorder.Header().Get("X-Nextdeploy-Fallback"))
	}

	if recorder.Header().Get("Content-Type") != sidecarRSCContentType {
		t.Errorf("Content-Type = %q", recorder.Header().Get("Content-Type"))
	}

	// next start adds the onMatchHeaders for rsc requests and drops the
	// HTML-only prelude marker from a cached RSC answer.
	if recorder.Header().Get("X-Nextjs-Deployment-Id") != "dpl_test" {
		t.Errorf("x-nextjs-deployment-id = %q, want dpl_test", recorder.Header().Get("X-Nextjs-Deployment-Id"))
	}

	if recorder.Header().Get(nextPreludeMetadataHeader) != "" {
		t.Errorf("prelude marker on an RSC answer: %v", recorder.Header())
	}

	// The legacy short hash is accepted too.
	_, legacy, _ := expectedRSCUnionQuery(rscNavigation(t, "/blog", "x").Header)
	if got := serveRSCTest(handler, rscNavigation(t, "/blog", legacy)); got.Body.String() != "rsc-blog" {
		t.Errorf("legacy _rsc = %d %q", got.Code, got.Body.String())
	}

	// The HTML keeps its prelude marker and gets no RSC-only header.
	html := isrMetaGet(t, handler, "/blog")
	if html.Body.String() != "<p>blog</p>" || html.Header().Get(nextPreludeMetadataHeader) != "0" ||
		html.Header().Get("X-Nextjs-Deployment-Id") != "" {
		t.Errorf("HTML = %q headers %v", html.Body.String(), html.Header())
	}

	if stats := handler.stats.snapshot(); stats.RSCHits != 2 || stats.NodeFallbacks != 0 {
		t.Errorf("stats = %+v, want two RSC hits", stats)
	}
}

func TestSidecarRSCRequestsNodeMustAnswer(t *testing.T) {
	handler := newRSCTestHandler(t, rscTestRoutesManifest)

	missing := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/blog", http.NoBody)
	missing.Header = rscNavigation(t, "/blog", "auto").Header

	prefetch := rscNavigation(t, "/blog", "auto")
	prefetch.Header.Set(nextRouterPrefetchHeader, "1")

	segment := rscNavigation(t, "/blog", "auto")
	segment.Header.Set(nextRouterSegmentPrefetchHeader, "/_tree")

	extra := rscNavigation(t, "/blog", "auto")
	extra.URL.RawQuery += "&q=1"

	suffix := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/blog.rsc", http.NoBody)

	tests := map[string]struct {
		req    *http.Request
		reason string
	}{
		// next start redirects a wrong or missing _rsc (307); Node does it.
		"wrong _rsc":      {req: rscNavigation(t, "/blog", "nope"), reason: "rsc-cache-key"},
		"missing _rsc":    {req: missing, reason: "rsc-cache-key"},
		"prefetch":        {req: prefetch, reason: "rsc-prefetch"},
		"segment":         {req: segment, reason: "rsc-prefetch"},
		"other parameter": {req: extra, reason: "query-string"},
		// .rsc paths are not exposed by next start outside minimal mode.
		".rsc path": {req: suffix, reason: "not-prerendered"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := serveRSCTest(handler, test.req)
			if recorder.Header().Get("X-Test-Upstream") != "node" ||
				recorder.Header().Get("X-Nextdeploy-Fallback") != test.reason {
				t.Errorf("served %d by %q, fallback %q; want Node with %q", recorder.Code,
					recorder.Header().Get("X-Nextdeploy-Handler"), recorder.Header().Get("X-Nextdeploy-Fallback"), test.reason)
			}
		})
	}
}

// An onMatchHeaders rule the sidecar cannot evaluate leaves the RSC answer
// to Node; the HTML, which no rsc-gated rule touches, stays in Go.
func TestSidecarRSCUnevaluableOnMatchHeadersGoesToNode(t *testing.T) {
	manifest := `{"headers":[],"redirects":[],"onMatchHeaders":[{"source":"/:path*",` +
		`"has":[{"type":"cookie","key":"beta"}],"headers":[{"key":"x-beta","value":"1"}],` +
		`"regex":"^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$"}]}`
	handler := newRSCTestHandler(t, manifest)

	if got := serveRSCTest(handler, rscNavigation(t, "/blog", "auto")); got.Header().Get("X-Test-Upstream") != "node" {
		t.Errorf("RSC with an unevaluable onMatchHeaders rule served by %q", got.Header().Get("X-Nextdeploy-Handler"))
	}

	if html := isrMetaGet(t, handler, "/blog"); html.Body.String() != "<p>blog</p>" {
		t.Errorf("HTML = %d %q", html.Code, html.Body.String())
	}
}

func TestRSCHeadersFor(t *testing.T) {
	anyPath := "^(?:/((?:[^/]+?)(?:/(?:[^/]+?))*))?(?:/)?$"
	rscOnly := routesManifestRule{
		Regex: anyPath, Internal: false, Missing: nil,
		Has:     []json.RawMessage{json.RawMessage(`{"type":"header","key":"RSC","value":"1"}`)},
		Headers: []routesManifestHeader{{Key: "x-nextjs-deployment-id", Value: "d1"}},
	}
	otherPath := rscOnly
	otherPath.Regex = "^/other$"
	paramValue := rscOnly
	paramValue.Headers = []routesManifestHeader{{Key: "x-id", Value: ":path"}}
	badRegex := rscOnly
	badRegex.Regex = "(?<"
	missing := rscOnly
	missing.Missing = []json.RawMessage{json.RawMessage(`{"type":"header","key":"x"}`)}
	badHas := rscOnly
	badHas.Has = []json.RawMessage{json.RawMessage(`[]`)}

	tests := map[string]struct {
		rules  []routesManifestRule
		want   string
		wantOK bool
	}{
		"none":          {rules: nil, want: "", wantOK: true},
		"rsc rule":      {rules: []routesManifestRule{rscOnly}, want: "d1", wantOK: true},
		"no match":      {rules: []routesManifestRule{otherPath}, want: "", wantOK: true},
		":param value":  {rules: []routesManifestRule{paramValue}, want: "", wantOK: false},
		"bad regex":     {rules: []routesManifestRule{badRegex}, want: "", wantOK: false},
		"missing cond":  {rules: []routesManifestRule{missing}, want: "", wantOK: false},
		"malformed has": {rules: []routesManifestRule{badHas}, want: "", wantOK: false},
	}

	for name, test := range tests {
		rules := new(prerenderRules)
		rules.manifest.OnMatchHeaders = test.rules

		header, ok := rules.rscHeadersFor("/blog")
		if ok != test.wantOK || header.Get("X-Nextjs-Deployment-Id") != test.want {
			t.Errorf("%s: rscHeadersFor = %v, %v; want %q, %v", name, header, ok, test.want, test.wantOK)
		}
	}
}

func TestSidecarFallbackReasonForRSC(t *testing.T) {
	prefetch := sidecarRequestClass{
		path: "/x", rscHeader: "1", cacheable: true, middlewareMatch: false, hasQuery: false,
		rscPrefetch: true, rscKeyMismatch: false,
	}
	if got := prefetch.fallbackReason(); got != "rsc-prefetch" {
		t.Errorf("prefetch reason = %q", got)
	}

	mismatch := prefetch
	mismatch.rscPrefetch, mismatch.rscKeyMismatch = false, true

	if got := mismatch.fallbackReason(); got != "rsc-cache-key" {
		t.Errorf("mismatch reason = %q", got)
	}
}
