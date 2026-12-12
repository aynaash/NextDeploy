package daemon

import (
	"net/http"
	"testing"
)

// pprTestPrerenderManifest is prerender-manifest.json as next build writes
// it (build/index.ts): with cacheComponents a PPR route's renderingMode is
// PARTIALLY_STATIC, older PPR builds only set experimentalPPR, and a fully
// static route is STATIC.
const pprTestPrerenderManifest = `{"version":4,"routes":{` +
	`"/shell":{"initialStatus":200,"renderingMode":"PARTIALLY_STATIC","experimentalPPR":true,` +
	`"initialRevalidateSeconds":false,"srcRoute":"/shell","dataRoute":"/shell.rsc"},` +
	`"/legacy":{"experimentalPPR":true,"initialRevalidateSeconds":false,"srcRoute":"/legacy"},` +
	`"/static":{"renderingMode":"STATIC","experimentalPPR":false,"initialRevalidateSeconds":false,` +
	`"srcRoute":"/static"},` +
	`"/isr-shell":{"renderingMode":"PARTIALLY_STATIC","initialRevalidateSeconds":60,"srcRoute":"/isr-shell"}` +
	`},"dynamicRoutes":{}}`

func newPPRTestHandler(t *testing.T, prerenderManifest string) *SidecarHandler {
	t.Helper()

	return newPrerenderFixtureHandler(t, map[string]string{
		"shell.html": "<p>shell</p>", "shell.rsc": "rsc-shell",
		"legacy.html": "<p>legacy</p>",
		"static.html": "<p>static</p>", "static.rsc": "rsc-static",
		"isr-shell.html": "<p>isr shell</p>",
	}, map[string]string{
		routesManifestName:    isrRoutesManifestNoRules,
		prerenderManifestName: prerenderManifest,
	}, map[string]int{"/shell": 0, "/legacy": 0, "/static": 0, "/isr-shell": 60})
}

// A PPR / cacheComponents route's prerendered HTML is only the static shell:
// next start resumes the dynamic holes into it per request. The sidecar used
// to serve the shell as the whole page; it now leaves those routes to Node,
// like the Cloudflare fast path (nextcompile ssgFastPathExclude).
func TestSidecarLeavesPPRShellsToNode(t *testing.T) {
	handler := newPPRTestHandler(t, pprTestPrerenderManifest)

	for _, route := range []string{"/shell", "/legacy", "/isr-shell"} {
		if _, cached := handler.routes[route]; cached {
			t.Errorf("%s is a PPR shell but was indexed", route)
		}

		recorder := isrMetaGet(t, handler, route)
		if recorder.Header().Get("X-Test-Upstream") != "node" {
			t.Errorf("%s served by %q: %q", route, recorder.Header().Get("X-Nextdeploy-Handler"), recorder.Body.String())
		}
	}

	// The RSC payload of a shell is partial too.
	rsc := serveRSCTest(handler, rscNavigation(t, "/shell", "auto"))
	if rsc.Header().Get("X-Test-Upstream") != "node" {
		t.Errorf("RSC /shell served by %q", rsc.Header().Get("X-Nextdeploy-Handler"))
	}

	static := isrMetaGet(t, handler, "/static")
	if static.Code != http.StatusOK || static.Body.String() != "<p>static</p>" ||
		static.Header().Get("X-Nextdeploy-Handler") != "go-html" {
		t.Errorf("/static = %d %q by %q, want the prerendered page from Go", static.Code, static.Body.String(),
			static.Header().Get("X-Nextdeploy-Handler"))
	}
}

// A prerender-manifest.json that exists but cannot be parsed cannot tell a
// shell from a page, so nothing is served from the prerender table.
func TestSidecarUnreadablePrerenderManifestCachesNothing(t *testing.T) {
	handler := newPPRTestHandler(t, "{not json")

	if len(handler.routes) != 0 {
		t.Errorf("indexed %d routes with an unreadable prerender manifest", len(handler.routes))
	}

	if recorder := isrMetaGet(t, handler, "/static"); recorder.Header().Get("X-Test-Upstream") != "node" {
		t.Errorf("/static served by %q", recorder.Header().Get("X-Nextdeploy-Handler"))
	}
}

func TestPrerenderRulesServedWhole(t *testing.T) {
	rules := loadPrerenderRules(t.TempDir())
	if !rules.servedWhole("/any") {
		t.Error("a release without prerender-manifest.json marked a route as a shell")
	}

	rules.shells["/shell"] = true
	if rules.servedWhole("/shell") || !rules.servedWhole("/page") {
		t.Error("servedWhole does not follow the shell set")
	}

	rules.manifestUnknown = true
	if rules.servedWhole("/page") {
		t.Error("an unreadable manifest still reports routes as whole")
	}
}

func TestPrerenderManifestRouteShellOnly(t *testing.T) {
	tests := map[string]struct {
		route prerenderManifestRoute
		want  bool
	}{
		"partially static": {route: prerenderManifestRoute{InitialExpireSeconds: nil, RenderingMode: "PARTIALLY_STATIC", ExperimentalPPR: false}, want: true},
		"experimental PPR": {route: prerenderManifestRoute{InitialExpireSeconds: nil, RenderingMode: "", ExperimentalPPR: true}, want: true},
		"static":           {route: prerenderManifestRoute{InitialExpireSeconds: nil, RenderingMode: "STATIC", ExperimentalPPR: false}, want: false},
		"no mode":          {route: prerenderManifestRoute{InitialExpireSeconds: nil, RenderingMode: "", ExperimentalPPR: false}, want: false},
	}

	for name, test := range tests {
		if got := test.route.shellOnly(); got != test.want {
			t.Errorf("%s: shellOnly = %v, want %v", name, got, test.want)
		}
	}
}
