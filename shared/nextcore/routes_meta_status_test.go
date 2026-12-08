package nextcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// webpackRedirectBuildDir is a trimmed copy of a real `next build --webpack`
// (Next 16.0.10) of an app whose /go page calls redirect("/"): its
// prerender-manifest.json (preview keys replaced, three routes kept) and the
// .meta and .html files beside the prerendered pages. Next records the
// redirect only in go.meta ("status": 307 and a location header); the
// prerender-manifest entry for /go has no initialStatus.
const webpackRedirectBuildDir = "testdata/next-16.0.10-webpack-redirect"

func readWebpackRedirectBuildMetadata(t *testing.T) *NextBuildMetadata {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(webpackRedirectBuildDir, "prerender-manifest.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var prerender any

	err = json.Unmarshal(raw, &prerender)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}

	meta := new(NextBuildMetadata)
	meta.PrerenderManifest = prerender
	meta.HasAppRouter = true

	return meta
}

// Round 6 #8: a page that called redirect() while it was prerendered was
// served by the legacy engine as a 200 with no Location, because only
// prerender-manifest initialStatus was read. The status and headers come
// from the route's .meta file.
func TestGetRoutesFromManifests_RedirectStatusComesFromMetaFile(t *testing.T) {
	t.Parallel()

	info := getRoutesFromManifests(readWebpackRedirectBuildMetadata(t), webpackRedirectBuildDir)

	wantStatus := map[string]int{"/go": 307, "/_not-found": 404}
	if !reflect.DeepEqual(info.InitialStatus, wantStatus) {
		t.Errorf("InitialStatus = %v, want %v", info.InitialStatus, wantStatus)
	}

	// Every header Next stored except x-next-cache-tags, which Next strips
	// from responses outside minimal mode. A 200 page needs none.
	wantHeaders := map[string]map[string]string{
		"/go":         {"location": "/", "x-nextjs-prerender": "1", "x-nextjs-stale-time": "300"},
		"/_not-found": {"x-nextjs-prerender": "1", "x-nextjs-stale-time": "300"},
	}
	if !reflect.DeepEqual(info.InitialHeaders, wantHeaders) {
		t.Errorf("InitialHeaders = %v, want %v", info.InitialHeaders, wantHeaders)
	}

	if _, isSSG := info.SSGRoutes["/go"]; !isSSG {
		t.Errorf("/go must stay a prerendered route: %v", info.SSGRoutes)
	}
}

func TestReadRouteMeta(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	app := filepath.Join(dir, "server", "app")

	err := os.MkdirAll(app, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for name, body := range map[string]string{
		"bad.meta":    `{"status":`,
		"text.meta":   `{"status":"307","headers":{"location":7,"x-a":"b"}}`,
		"index.meta":  `{"headers":{"x-nextjs-prerender":"1"}}`,
		"plain.meta":  `{"status":200,"headers":{"location":"/"}}`,
		"strict.meta": `{"status":308,"headers":{"location":"/x","x-next-cache-tags":"_N_T_/x"}}`,
	} {
		err = os.WriteFile(filepath.Join(app, name), []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	for route, want := range map[string]struct {
		status  int
		headers map[string]string
	}{
		"/missing": {0, nil},
		"/bad":     {0, nil},
		"/text":    {0, nil},
		"/":        {0, nil},
		"/plain":   {0, nil},
		"/strict":  {308, map[string]string{"location": "/x"}},
	} {
		got := metaInitialResponse(dir, route)
		if got.status != want.status || !reflect.DeepEqual(got.headers, want.headers) {
			t.Errorf("metaInitialResponse(%q) = %d %v, want %d %v", route, got.status, got.headers, want.status, want.headers)
		}
	}
}
