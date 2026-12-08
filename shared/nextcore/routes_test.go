package nextcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

// writeRoutesTestFile writes body to path, creating its directory.
func writeRoutesTestFile(t *testing.T, path, body string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// writeRoutesTestHTML creates distDir/server/<router>/<rel>.html.
func writeRoutesTestHTML(t *testing.T, distDir, router, rel string) {
	t.Helper()

	path := filepath.Join(distDir, "server", router, rel+".html")

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte("<html></html>"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestResolveSSGR2Key(t *testing.T) {
	t.Parallel()

	distDir := t.TempDir()
	writeRoutesTestHTML(t, distDir, "app", "index")
	writeRoutesTestHTML(t, distDir, "app", "about")
	writeRoutesTestHTML(t, distDir, "pages", "blog/post")

	tests := []struct {
		name  string
		route string
		want  string
	}{
		{name: "root", route: "/", want: "index.html"},
		{name: "empty route is root", route: "", want: "index.html"},
		{name: "app router page", route: "/about", want: "about.html"},
		{name: "pages router nested page", route: "/blog/post", want: "blog/post.html"},
		{name: "no prerendered html", route: "/missing", want: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := resolveSSGR2Key(distDir, testCase.route)
			if got != testCase.want {
				t.Errorf("resolveSSGR2Key(%q) = %q, want %q", testCase.route, got, testCase.want)
			}
		})
	}
}

func TestPrerenderedHTMLExists(t *testing.T) {
	t.Parallel()

	distDir := t.TempDir()
	writeRoutesTestHTML(t, distDir, "pages", "index")

	if !prerenderedHTMLExists(distDir, "/") {
		t.Error("root should map to pages/index.html")
	}

	if prerenderedHTMLExists(distDir, "/nope") {
		t.Error("missing page reported as existing")
	}
}

func TestIsrRevalidateSeconds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		detail   map[string]any
		wantSecs float64
		wantISR  bool
	}{
		{name: "positive number is ISR", detail: map[string]any{"initialRevalidateSeconds": 60.0}, wantSecs: 60, wantISR: true},
		{name: "zero is SSG", detail: map[string]any{"initialRevalidateSeconds": 0.0}, wantSecs: 0, wantISR: false},
		{name: "false is SSG", detail: map[string]any{"initialRevalidateSeconds": false}, wantSecs: 0, wantISR: false},
		{name: "missing is SSG", detail: map[string]any{}, wantSecs: 0, wantISR: false},
		{name: "negative is SSG", detail: map[string]any{"initialRevalidateSeconds": -5.0}, wantSecs: 0, wantISR: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			secs, isISR := isrRevalidateSeconds(testCase.detail)
			if secs != testCase.wantSecs || isISR != testCase.wantISR {
				t.Errorf("got (%v, %v), want (%v, %v)", secs, isISR, testCase.wantSecs, testCase.wantISR)
			}
		})
	}
}

func TestRoutesManifestPages(t *testing.T) {
	t.Parallel()

	manifest := map[string]any{
		"staticRoutes": []any{
			map[string]any{"page": "/"},
			"garbage",
			map[string]any{"page": 42},
			map[string]any{"page": "/about"},
		},
		"dynamicRoutes": "not-a-list",
	}

	if got := routesManifestPages(manifest, "staticRoutes"); !slices.Equal(got, []string{"/", "/about"}) {
		t.Errorf("staticRoutes = %v", got)
	}

	if got := routesManifestPages(manifest, "dynamicRoutes"); got != nil {
		t.Errorf("non-list key should yield nil, got %v", got)
	}

	if got := routesManifestPages(nil, "staticRoutes"); got != nil {
		t.Errorf("nil manifest should yield nil, got %v", got)
	}
}

func TestAddFallbackRoutes(t *testing.T) {
	t.Parallel()

	info := &RouteInfo{
		StaticRoutes:     nil,
		DynamicRoutes:    nil,
		SSGRoutes:        nil,
		SSRRoutes:        nil,
		ISRRoutes:        nil,
		ISRDetail:        nil,
		APIRoutes:        nil,
		FallbackRoutes:   map[string]string{},
		MiddlewareRoutes: nil,
		InitialStatus:    nil,
		InitialHeaders:   nil,
	}
	addFallbackRoutes(info, map[string]any{
		"/blog/[slug]": map[string]any{"fallback": "/blog/[slug].html"},
		"/empty":       map[string]any{"fallback": ""},
		"/bool":        map[string]any{"fallback": false},
		"/bad":         "nope",
	})

	want := map[string]string{"/blog/[slug]": "/blog/[slug].html"}
	if !reflect.DeepEqual(info.FallbackRoutes, want) {
		t.Errorf("FallbackRoutes = %v, want %v", info.FallbackRoutes, want)
	}
}

func TestBuildManifestMiddlewareRoutes(t *testing.T) {
	t.Parallel()

	got := buildManifestMiddlewareRoutes(map[string]any{
		"middleware": map[string]any{"/a": true, "/b": true},
	})
	slices.Sort(got)

	if !slices.Equal(got, []string{"/a", "/b"}) {
		t.Errorf("middleware routes = %v", got)
	}

	if notMap := buildManifestMiddlewareRoutes("not-a-map"); notMap != nil {
		t.Errorf("non-map manifest should yield nil, got %v", notMap)
	}

	if noMiddleware := buildManifestMiddlewareRoutes(map[string]any{}); noMiddleware != nil {
		t.Errorf("manifest without middleware should yield nil, got %v", noMiddleware)
	}
}

func TestGetRoutesFromManifests(t *testing.T) {
	t.Parallel()

	distDir := t.TempDir()
	writeRoutesTestHTML(t, distDir, "app", "index")
	writeRoutesTestHTML(t, distDir, "app", "blog")
	writeRoutesTestHTML(t, distDir, "app", "static-false")
	// The tags live in the .meta file beside the HTML, as `next build`
	// writes them (see testdata/next-16.4.6-build), not in the manifest.
	writeRoutesTestFile(t, filepath.Join(distDir, "server", "app", "blog.meta"),
		`{"headers":{"x-nextjs-prerender":"1","x-next-cache-tags":"_N_T_/layout,_N_T_/blog/layout,_N_T_/blog/page,_N_T_/blog,posts"}}`)

	buildMeta := &NextBuildMetadata{
		BuildID: "build-1",
		BuildManifest: map[string]any{
			"middleware": map[string]any{"/dashboard": true},
		},
		AppBuildManifest: nil,
		PrerenderManifest: map[string]any{
			"routes": map[string]any{
				"/":             map[string]any{"initialRevalidateSeconds": false},
				"/static-false": map[string]any{"initialRevalidateSeconds": 0.0},
				"/blog":         map[string]any{"initialRevalidateSeconds": 30.0},
				"/no-html":      map[string]any{"initialRevalidateSeconds": 10.0},
				"/malformed":    "x",
			},
			"dynamicRoutes": map[string]any{
				"/p/[id]": map[string]any{"fallback": "/p/[id].html"},
			},
		},
		RoutesManifest: map[string]any{
			"staticRoutes":  []any{map[string]any{"page": "/"}},
			"dynamicRoutes": []any{map[string]any{"page": "/p/[id]"}},
		},
		ImagesManifest:        nil,
		AppPathRoutesManifest: nil,
		ReactLoadableManifest: nil,
		Diagnostics:           nil,
		HasAppRouter:          true,
	}

	info := getRoutesFromManifests(buildMeta, distDir)

	if !slices.Equal(info.StaticRoutes, []string{"/"}) {
		t.Errorf("StaticRoutes = %v", info.StaticRoutes)
	}

	if !slices.Equal(info.DynamicRoutes, []string{"/p/[id]"}) {
		t.Errorf("DynamicRoutes = %v", info.DynamicRoutes)
	}

	wantSSG := map[string]string{"/": "index.html", "/static-false": "static-false.html"}
	if !reflect.DeepEqual(info.SSGRoutes, wantSSG) {
		t.Errorf("SSGRoutes = %v, want %v", info.SSGRoutes, wantSSG)
	}

	wantISR := map[string]string{"/blog": "blog.html"}
	if !reflect.DeepEqual(info.ISRRoutes, wantISR) {
		t.Errorf("ISRRoutes = %v, want %v", info.ISRRoutes, wantISR)
	}

	wantDetail := []ISRRoute{{Path: "/blog", Tags: []string{"posts"}, Revalidate: 30}}
	if !reflect.DeepEqual(info.ISRDetail, wantDetail) {
		t.Errorf("ISRDetail = %+v, want %+v", info.ISRDetail, wantDetail)
	}

	if info.FallbackRoutes["/p/[id]"] != "/p/[id].html" {
		t.Errorf("FallbackRoutes = %v", info.FallbackRoutes)
	}

	if !slices.Equal(info.MiddlewareRoutes, []string{"/dashboard"}) {
		t.Errorf("MiddlewareRoutes = %v", info.MiddlewareRoutes)
	}
}

func TestGetRoutesFromManifests_EmptyMetadataUsesDefaultDistDir(t *testing.T) {
	t.Parallel()

	var buildMeta NextBuildMetadata

	info := getRoutesFromManifests(&buildMeta, "")

	if info.SSGRoutes == nil || info.ISRRoutes == nil || info.FallbackRoutes == nil {
		t.Fatal("route maps must be non-nil so they marshal as {} not null")
	}

	if info.StaticRoutes != nil || info.MiddlewareRoutes != nil || info.ISRDetail != nil {
		t.Errorf("slices should stay nil without manifests: %+v", info)
	}
}

// prerender-manifest.json's /_not-found entry from a real Next 16.0.10 build
// (nextdeployfrontend): its HTML is prerendered with initialStatus 404.
const realNotFoundPrerenderRoute = `{
  "initialStatus": 404,
  "experimentalBypassFor": [
    {"type": "header", "key": "next-action"},
    {"type": "header", "key": "content-type", "value": "multipart/form-data;.*"}
  ],
  "initialRevalidateSeconds": 3600,
  "initialExpireSeconds": 31536000,
  "srcRoute": "/_not-found",
  "dataRoute": "/_not-found.rsc",
  "prefetchDataRoute": null
}`

func TestGetRoutesFromManifests_RecordsNon200InitialStatus(t *testing.T) {
	t.Parallel()

	distDir := t.TempDir()
	writeRoutesTestHTML(t, distDir, "app", "index")
	writeRoutesTestHTML(t, distDir, "app", "_not-found")

	var notFound map[string]any

	err := json.Unmarshal([]byte(realNotFoundPrerenderRoute), &notFound)
	if err != nil {
		t.Fatal(err)
	}

	var buildMeta NextBuildMetadata

	buildMeta.PrerenderManifest = map[string]any{
		"routes": map[string]any{
			"/":           map[string]any{"initialRevalidateSeconds": false, "initialStatus": 200.0},
			"/_not-found": notFound,
		},
	}

	info := getRoutesFromManifests(&buildMeta, distDir)

	want := map[string]int{"/_not-found": 404}
	if !reflect.DeepEqual(info.InitialStatus, want) {
		t.Errorf("InitialStatus = %v, want %v", info.InitialStatus, want)
	}

	if info.ISRRoutes["/_not-found"] != "_not-found.html" {
		t.Errorf("/_not-found must still be served from its prerendered HTML: %v", info.ISRRoutes)
	}
}
