package nextcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// realBuildDir is a trimmed copy of a real `next build` (Next 16.4.6): its
// prerender-manifest.json and the .meta files beside the prerendered HTML,
// for five routes. The HTML bodies are placeholders; the preview keys are
// replaced. Next writes no "tags" key in prerender-manifest.json routes;
// a page's cache tags are the x-next-cache-tags header in its .meta file.
const realBuildDir = "testdata/next-16.4.6-build"

func readRealBuildMetadata(t *testing.T) *NextBuildMetadata {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(realBuildDir, "prerender-manifest.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var prerender any

	err = json.Unmarshal(raw, &prerender)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}

	return &NextBuildMetadata{
		BuildID:               "",
		BuildManifest:         nil,
		AppBuildManifest:      nil,
		PrerenderManifest:     prerender,
		RoutesManifest:        nil,
		ImagesManifest:        nil,
		AppPathRoutesManifest: nil,
		ReactLoadableManifest: nil,
		Diagnostics:           nil,
		HasAppRouter:          true,
	}
}

func TestGetRoutesFromManifests_RealBuildTagsComeFromMetaFiles(t *testing.T) {
	t.Parallel()

	info := getRoutesFromManifests(readRealBuildMetadata(t), realBuildDir)

	wantSSG := map[string]string{"/nextdeploy/test/isr-tag": "nextdeploy/test/isr-tag.html"}
	if !reflect.DeepEqual(info.SSGRoutes, wantSSG) {
		t.Errorf("SSGRoutes = %v, want %v", info.SSGRoutes, wantSSG)
	}

	wantISR := map[string]string{"/": "index.html", "/blog": "blog.html", "/blog/vps-deployment": "blog/vps-deployment.html"}
	if !reflect.DeepEqual(info.ISRRoutes, wantISR) {
		t.Errorf("ISRRoutes = %v, want %v", info.ISRRoutes, wantISR)
	}

	// Only the tags the app gave (fetch next.tags, cacheTag): Next's implicit
	// _N_T_ path tags are what revalidatePath uses, which the runtimes
	// resolve from the route itself. A pure SSG page with a tag is listed,
	// with no interval, so revalidateTag reaches it.
	got := map[string]ISRRoute{}
	for _, detail := range info.ISRDetail {
		got[detail.Path] = detail
	}

	want := map[string]ISRRoute{
		"/":                        {Path: "/", Tags: nil, Revalidate: 60},
		"/blog":                    {Path: "/blog", Tags: nil, Revalidate: 60},
		"/blog/vps-deployment":     {Path: "/blog/vps-deployment", Tags: nil, Revalidate: 60},
		"/nextdeploy/test/isr-tag": {Path: "/nextdeploy/test/isr-tag", Tags: []string{"isr-tag"}, Revalidate: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ISRDetail = %+v\nwant %+v", got, want)
	}

	tagMap := BuildTagMap(info.ISRDetail)
	if !reflect.DeepEqual(tagMap.Tags, map[string][]string{"isr-tag": {"/nextdeploy/test/isr-tag"}}) {
		t.Errorf("tag map = %v", tagMap.Tags)
	}

	if _, listed := tagMap.Intervals["/nextdeploy/test/isr-tag"]; listed {
		t.Error("a pure SSG page has no revalidate interval")
	}
}

func TestPageCacheTags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		header string
		want   []string
	}{
		{"implicit only", "_N_T_/layout,_N_T_/blog/page,_N_T_/blog", nil},
		{"explicit kept in order", "_N_T_/layout,posts, author:7 ,posts", []string{"posts", "author:7"}},
		{"empty", "", nil},
	}

	for _, tc := range cases {
		if got := explicitCacheTags(tc.header); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: explicitCacheTags(%q) = %v, want %v", tc.name, tc.header, got, tc.want)
		}
	}
}

func TestPageCacheTags_RouteHandlerFallsBackToInitialHeaders(t *testing.T) {
	t.Parallel()

	// A route handler's .meta is missing here; prerender-manifest.json's
	// initialHeaders carries the same header (real shape: /sitemap.xml).
	detail := map[string]any{"initialHeaders": map[string]any{"x-next-cache-tags": "_N_T_/feed.xml,feed"}}
	if got := pageCacheTags(t.TempDir(), "/feed.xml", detail); !reflect.DeepEqual(got, []string{"feed"}) {
		t.Errorf("pageCacheTags = %v", got)
	}
}
