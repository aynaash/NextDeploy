package nextcompile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writeScannerTestFile writes content under root/rel, creating parents.
func writeScannerTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()

	abs := filepath.Join(root, filepath.FromSlash(rel))

	err := os.MkdirAll(filepath.Dir(abs), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(abs, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return abs
}

func TestScanCompiledServer_MissingServerDir(t *testing.T) {
	_, err := ScanCompiledServer(context.Background(), t.TempDir(), newScannerTestPayload("", nil))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want a wrapped ErrNotExist for a missing server dir, got %v", err)
	}

	if !strings.Contains(err.Error(), "server dir not found") {
		t.Errorf("error text changed: %v", err)
	}
}

func TestScanCompiledServer_CanceledContext(t *testing.T) {
	dir := t.TempDir()
	writeScannerTestFile(t, dir, ".next/server/app/page.js", "export default 1")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := ScanCompiledServer(ctx, dir, newScannerTestPayload("", nil))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
}

func TestAnalyzeModulesConcurrently_PreservesIndexOrder(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		writeScannerTestFile(t, dir, "server/app/b/page.js", "b"),
		writeScannerTestFile(t, dir, "server/app/a/page.js", "a"),
	}

	refs, err := analyzeModulesConcurrently(context.Background(), dir, dir, paths)
	if err != nil {
		t.Fatal(err)
	}

	got := []string{refs[0].RoutePath, refs[1].RoutePath}
	if want := []string{"/b", "/a"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v (index-aligned with paths)", got, want)
	}
}

func TestAnalyzeModulesConcurrently_MissingFile(t *testing.T) {
	dir := t.TempDir()

	_, err := analyzeModulesConcurrently(context.Background(), dir, dir, []string{filepath.Join(dir, "gone.js")})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want wrapped ErrNotExist, got %v", err)
	}
}

func TestSortModuleRefsByRoute(t *testing.T) {
	refs := []ModuleRef{
		newScannerTestModuleRef("/z", RouteKindPage, "z"),
		newScannerTestModuleRef("/", RouteKindPage, "root"),
		newScannerTestModuleRef("/m", RouteKindAPI, "m"),
	}
	sortModuleRefsByRoute(refs)

	got := []string{refs[0].RoutePath, refs[1].RoutePath, refs[2].RoutePath}
	if want := []string{"/", "/m", "/z"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestClientManifestBase(t *testing.T) {
	got := clientManifestBase("std", "server/app/blog/page.js")

	want := filepath.Join("std", "server", "app", "blog", "page_client-reference-manifest")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestEnsureClientManifestJSON(t *testing.T) {
	const jsManifest = `globalThis.__RSC_MANIFEST["/page"]={"clientModules":{}}`

	cases := []struct {
		name     string
		jsonBody string // "" = no .json on disk.
		jsBody   string // "" = no .js on disk.
		want     bool
		wantJSON string
	}{
		{name: "json already present", jsonBody: `{"a":1}`, jsBody: "", want: true, wantJSON: `{"a":1}`},
		{name: "materialized from js", jsonBody: "", jsBody: jsManifest, want: true, wantJSON: `{"clientModules":{}}`},
		{name: "neither present", jsonBody: "", jsBody: "", want: false, wantJSON: ""},
		{name: "js without manifest payload", jsonBody: "", jsBody: "module.exports = {}", want: false, wantJSON: ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			jsonPath := filepath.Join(dir, "page_client-reference-manifest.json")
			jsPath := filepath.Join(dir, "page_client-reference-manifest.js")

			if testCase.jsonBody != "" {
				writeScannerTestFile(t, dir, filepath.Base(jsonPath), testCase.jsonBody)
			}

			if testCase.jsBody != "" {
				writeScannerTestFile(t, dir, filepath.Base(jsPath), testCase.jsBody)
			}

			got := ensureClientManifestJSON(jsonPath, jsPath)
			if got != testCase.want {
				t.Fatalf("ensureClientManifestJSON = %v, want %v", got, testCase.want)
			}

			if !testCase.want {
				return
			}

			data, err := os.ReadFile(filepath.Clean(jsonPath))
			if err != nil {
				t.Fatal(err)
			}

			if string(data) != testCase.wantJSON {
				t.Errorf("json = %s, want %s", data, testCase.wantJSON)
			}
		})
	}
}

func TestEnsureClientManifestJSON_UnwritableTarget(t *testing.T) {
	dir := t.TempDir()
	jsPath := writeScannerTestFile(t, dir, "page_client-reference-manifest.js",
		`globalThis.__RSC_MANIFEST["/page"]={"clientModules":{}}`)

	// The .json's parent is missing, so the write fails and we report false.
	jsonPath := filepath.Join(dir, "missing-dir", "page_client-reference-manifest.json")
	if ensureClientManifestJSON(jsonPath, jsPath) {
		t.Error("want false when the .json cannot be written")
	}
}

func TestAppendUnseenString(t *testing.T) {
	seen := map[string]struct{}{}

	var out []string
	for _, value := range []string{"a", "b", "a", "c", "b"} {
		out = appendUnseenString(out, seen, value)
	}

	if want := []string{"a", "b", "c"}; !slices.Equal(out, want) {
		t.Errorf("got %v, want %v", out, want)
	}
}

func TestParseEntryCSSFiles_ErrorPaths(t *testing.T) {
	cases := map[string]string{
		"bad value type":     `{"entryCSSFiles":{"/abs/app/page":"x.css"}}`,
		"bad entry object":   `{"entryCSSFiles":{"/abs/app/page":[{"path":1}]}}`,
		"bad entry string":   `{"entryCSSFiles":{"/abs/app/page":["\x"]}}`,
		"truncated after {":  `{"entryCSSFiles":{"/abs/app/page"`,
		"empty object entry": `{"entryCSSFiles":{"/abs/app/page":[{}]}}`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := parseEntryCSSFiles([]byte(src))
			if name == "empty object entry" {
				if err != nil || len(got) != 0 {
					t.Fatalf("pathless entry must be skipped, got %v, %v", got, err)
				}

				return
			}

			if err == nil {
				t.Fatalf("want an error, got %v", got)
			}
		})
	}
}

func TestLayoutChainForDir(t *testing.T) {
	layoutByDir := map[string]string{
		"server/app":           "server/app/layout.js",
		"server/app/blog":      "server/app/blog/layout.js",
		"server/app/blog/[id]": "server/app/blog/layout.js", // duplicate path must not repeat.
	}

	got := layoutChainForDir("server/app/blog/[id]", layoutByDir)

	want := []string{"server/app/layout.js", "server/app/blog/layout.js"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	if outside := layoutChainForDir("server/pages", layoutByDir); outside != nil {
		t.Errorf("want nil chain outside app tree, got %v", outside)
	}
}

func TestAttachLayoutChains(t *testing.T) {
	std := t.TempDir()
	classifyRoot := filepath.Join(std, ".next")
	refs := []ModuleRef{
		newScannerTestModuleRef("/_root_layout", RouteKindLayout, ".next/server/app/layout.js"),
		newScannerTestModuleRef("/blog/_layout", RouteKindLayout, ".next/server/app/blog/layout.js"),
		newScannerTestModuleRef("/blog/[id]", RouteKindPage, ".next/server/app/blog/[id]/page.js"),
		newScannerTestModuleRef("/api/x", RouteKindAPI, ".next/server/app/api/x/route.js"),
	}

	index := indexLayoutsByDir(refs, std, classifyRoot)
	if index["server/app/blog"] != ".next/server/app/blog/layout.js" {
		t.Fatalf("layout index = %v", index)
	}

	refs = attachLayoutChains(refs, std, classifyRoot)

	want := []string{".next/server/app/layout.js", ".next/server/app/blog/layout.js"}
	if !slices.Equal(refs[2].LayoutChain, want) {
		t.Errorf("page chain = %v, want %v", refs[2].LayoutChain, want)
	}

	if refs[3].LayoutChain != nil {
		t.Errorf("API route must have no layout chain, got %v", refs[3].LayoutChain)
	}
}

func TestPayloadDistDir(t *testing.T) {
	if got := payloadDistDir(newScannerTestPayload("", nil)); got != ".next" {
		t.Errorf("default dist dir = %q", got)
	}

	if got := payloadDistDir(newScannerTestPayload("build", nil)); got != "build" {
		t.Errorf("configured dist dir = %q", got)
	}
}

func TestCollectCompiledFiles(t *testing.T) {
	serverDir := t.TempDir()
	writeScannerTestFile(t, serverDir, "app/page.js", "")
	writeScannerTestFile(t, serverDir, "app/chunks/page.mjs", "") // user route named chunks.
	writeScannerTestFile(t, serverDir, "chunks/internal.js", "")  // Next's build dir: skipped.
	writeScannerTestFile(t, serverDir, "app/page.js.map", "")

	got, err := collectCompiledFiles(serverDir)
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		filepath.Join(serverDir, "app", "chunks", "page.mjs"),
		filepath.Join(serverDir, "app", "page.js"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	_, err = collectCompiledFiles(filepath.Join(serverDir, "nope"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("want wrapped ErrNotExist, got %v", err)
	}
}

func TestAnalyzeModule_MissingFile(t *testing.T) {
	dir := t.TempDir()

	_, err := analyzeModule(dir, dir, filepath.Join(dir, "absent.js"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want wrapped ErrNotExist, got %v", err)
	}
}

func TestModuleUsesRSC(t *testing.T) {
	cases := []struct {
		name string
		kind RouteKind
		rel  string
		src  string
		want bool
	}{
		{name: "app page", kind: RouteKindPage, rel: "server/app/page.js", src: "", want: true},
		{name: "app layout", kind: RouteKindLayout, rel: "server/app/layout.js", src: "", want: true},
		{name: "pages page", kind: RouteKindPage, rel: "server/pages/index.js", src: "", want: false},
		{name: "app route handler", kind: RouteKindAPI, rel: "server/app/api/route.js", src: "", want: false},
		{
			name: "marker in source", kind: RouteKindAPI, rel: "server/pages/api/x.js",
			src: `require("react-server-dom-webpack/server")`, want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := moduleUsesRSC(tc.kind, tc.rel, tc.src); got != tc.want {
				t.Errorf("moduleUsesRSC = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCompiledFileMatchers(t *testing.T) {
	if !compiledFileIs("middleware.mjs", "middleware") || compiledFileIs("app/middleware.js", "middleware") {
		t.Error("compiledFileIs must match only the exact root file")
	}

	if !compiledFileEndsWith("app/x/route.mjs", "/route") || compiledFileEndsWith("app/x/route.ts", "/route") {
		t.Error("compiledFileEndsWith must accept only .js/.mjs")
	}
}

func TestClassifyRefs(t *testing.T) {
	payload := newScannerTestPayload("", []string{"/api/users", "/_middleware"})
	refs := []ModuleRef{
		newScannerTestModuleRef("/api/users", RouteKindPage, "server/pages/api/users.js"),
		newScannerTestModuleRef("/_middleware", RouteKindMiddleware, "server/middleware.js"),
		newScannerTestModuleRef("/home", RouteKindPage, "server/app/home/page.js"),
	}

	refs = classifyRefs(refs, &payload)

	got := []RouteKind{refs[0].Kind, refs[1].Kind, refs[2].Kind}
	if want := []RouteKind{RouteKindAPI, RouteKindMiddleware, RouteKindPage}; !slices.Equal(got, want) {
		t.Errorf("kinds = %v, want %v", got, want)
	}
}

func TestApplyAppBuildManifest(t *testing.T) {
	cases := []struct {
		name string
		body string // "" = no file.
		want bool
	}{
		{name: "absent", body: "", want: false},
		{name: "malformed", body: "{", want: false},
		{name: "no pages", body: `{"pages":{}}`, want: false},
		{name: "has pages", body: `{"pages":{"/page":["a.js"]}}`, want: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			if testCase.body != "" {
				writeScannerTestFile(t, dir, "app-build-manifest.json", testCase.body)
			}

			refs := []ModuleRef{
				newScannerTestModuleRef("/", RouteKindPage, "server/app/page.js"),
				newScannerTestModuleRef("/api", RouteKindAPI, "server/app/api/route.js"),
			}

			got := applyAppBuildManifest(refs, dir)
			if got != testCase.want {
				t.Fatalf("applyAppBuildManifest = %v, want %v", got, testCase.want)
			}

			if testCase.want && !slices.Equal(refs[0].BootstrapChunks, []string{"a.js"}) {
				t.Errorf("page chunks = %v", refs[0].BootstrapChunks)
			}

			if refs[1].BootstrapChunks != nil {
				t.Errorf("API chunks = %v, want nil", refs[1].BootstrapChunks)
			}
		})
	}
}

func TestBuildManifestCandidates(t *testing.T) {
	if got := buildManifestCandidates("cls", ""); !slices.Equal(got, []string{filepath.Join("cls", "build-manifest.json")}) {
		t.Errorf("without standalone = %v", got)
	}

	got := buildManifestCandidates("cls", "std")

	want := []string{
		filepath.Join("cls", "build-manifest.json"),
		filepath.Join("std", ".next", "build-manifest.json"),
		filepath.Join("std", "build-manifest.json"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("with standalone = %v, want %v", got, want)
	}
}

func TestReadRootMainFiles(t *testing.T) {
	dir := t.TempDir()
	empty := writeScannerTestFile(t, dir, "empty.json", `{"rootMainFiles":[]}`)
	broken := writeScannerTestFile(t, dir, "broken.json", `{`)
	good := writeScannerTestFile(t, dir, "good.json", `{"rootMainFiles":["main.js","app.js"]}`)
	later := writeScannerTestFile(t, dir, "later.json", `{"rootMainFiles":["other.js"]}`)

	got := readRootMainFiles([]string{filepath.Join(dir, "missing.json"), empty, broken, good, later})
	if want := []string{"main.js", "app.js"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v (first usable candidate)", got, want)
	}

	if none := readRootMainFiles(nil); none != nil {
		t.Errorf("no candidates = %v, want nil", none)
	}
}

func TestClientManifestCandidates(t *testing.T) {
	ref := newScannerTestModuleRef("/", RouteKindPage, "server/app/page.js")
	if got := clientManifestCandidates(&ref, ""); got != nil {
		t.Errorf("without standalone = %v, want nil", got)
	}

	base := filepath.Join("std", "server", "app", "page_client-reference-manifest")
	if got := clientManifestCandidates(&ref, "std"); !slices.Equal(got, []string{base + ".json", base + ".js"}) {
		t.Errorf("unattached = %v", got)
	}

	ref.ClientManifestPath = "server/app/attached.json"

	want := []string{filepath.Join("std", "server", "app", "attached.json"), base + ".json", base + ".js"}
	if got := clientManifestCandidates(&ref, "std"); !slices.Equal(got, want) {
		t.Errorf("attached = %v, want %v", got, want)
	}
}

func TestFirstClientManifestChunks(t *testing.T) {
	dir := t.TempDir()
	noModules := writeScannerTestFile(t, dir, "none.json", `{"clientModules":{}}`)
	jsForm := writeScannerTestFile(t, dir, "page_client-reference-manifest.js",
		`globalThis.__RSC_MANIFEST["/page"]={"clientModules":{`+
			`"b":{"chunks":["2","static/chunks/b.js"]},"a":{"chunks":["static/chunks/a.js","x.css"]}}}`)
	later := writeScannerTestFile(t, dir, "later.json", `{"clientModules":{"c":{"chunks":["c.js"]}}}`)

	got := firstClientManifestChunks([]string{filepath.Join(dir, "missing.json"), noModules, jsForm, later})

	// Modules visited in sorted key order: a then b; non-.js and non-string skipped.
	if want := []string{"static/chunks/a.js", "static/chunks/b.js"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	if none := firstClientManifestChunks(nil); none != nil {
		t.Errorf("no candidates = %v, want nil", none)
	}
}

func TestClientModuleJSChunks_SkipsNonStringChunks(t *testing.T) {
	manifest := clientRefManifestData{ClientModules: map[string]struct {
		Chunks []any `json:"chunks"`
	}{
		"m": {Chunks: []any{float64(1), "one.js", "two.css", "three.js"}},
	}}

	got := clientModuleJSChunks(&manifest)
	if want := []string{"one.js", "three.js"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestFallbackBootstrapChunks(t *testing.T) {
	dir := t.TempDir()
	manifest := writeScannerTestFile(t, dir, "m.json",
		`{"clientModules":{"a":{"chunks":["main.js","page.js"]}}}`)

	got := fallbackBootstrapChunks([]string{"main.js", "webpack.js", "main.js"}, []string{manifest})
	if want := []string{"main.js", "webpack.js", "page.js"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	if none := fallbackBootstrapChunks(nil, nil); none != nil {
		t.Errorf("empty inputs = %v, want nil", none)
	}
}

// Next 16 standalone builds ship no app-build-manifest.json; the fallback
// must synthesize chunks from build-manifest + the page's client manifest.
func TestAttachBootstrapChunks_Next16Fallback(t *testing.T) {
	std := t.TempDir()
	classifyRoot := filepath.Join(std, ".next")
	writeScannerTestFile(t, std, ".next/build-manifest.json", `{"rootMainFiles":["static/chunks/main.js"]}`)
	writeScannerTestFile(t, std, ".next/server/app/page_client-reference-manifest.json",
		`{"clientModules":{"x":{"chunks":["static/chunks/page.js"]}}}`)

	preset := newScannerTestModuleRef("/kept", RouteKindPage, ".next/server/app/kept/page.js")
	preset.BootstrapChunks = []string{"already.js"}
	refs := []ModuleRef{
		newScannerTestModuleRef("/", RouteKindPage, ".next/server/app/page.js"),
		preset,
		newScannerTestModuleRef("/api", RouteKindAPI, ".next/server/app/api/route.js"),
	}

	refs = attachBootstrapChunks(refs, classifyRoot, std)

	if want := []string{"static/chunks/main.js", "static/chunks/page.js"}; !slices.Equal(refs[0].BootstrapChunks, want) {
		t.Errorf("page chunks = %v, want %v", refs[0].BootstrapChunks, want)
	}

	if !slices.Equal(refs[1].BootstrapChunks, []string{"already.js"}) {
		t.Errorf("pre-populated chunks overwritten: %v", refs[1].BootstrapChunks)
	}

	if refs[2].BootstrapChunks != nil {
		t.Errorf("API chunks = %v, want nil", refs[2].BootstrapChunks)
	}
}

func TestCSSEntryUnmarshalJSON(t *testing.T) {
	var entry cssEntry

	err := entry.UnmarshalJSON([]byte(` "a.css"`))
	if err != nil || entry.Path != "a.css" {
		t.Fatalf("string form: %q, %v", entry.Path, err)
	}

	err = entry.UnmarshalJSON([]byte(`{"path":"b.css","inlined":true}`))
	if err != nil || entry.Path != "b.css" {
		t.Fatalf("object form: %q, %v", entry.Path, err)
	}

	if entry.UnmarshalJSON([]byte(`"unterminated`)) == nil {
		t.Error("want an error for a broken string")
	}

	if entry.UnmarshalJSON([]byte(`[1]`)) == nil {
		t.Error("want an error for a non-object, non-string entry")
	}
}
