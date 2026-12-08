package nextcompile

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestResolveEngine_UnknownAndEmptyAutoDetect(t *testing.T) {
	webpack := t.TempDir()
	turbo := t.TempDir()
	writeScannerTestFile(t, turbo, ".next/server/chunks/[root-of-the-server]__abc.js", "")

	for _, requested := range []Engine{"", "bogus", EngineAuto} {
		if got := ResolveEngine(requested, webpack, ""); got != EngineLegacy {
			t.Errorf("ResolveEngine(%q, webpack) = %q, want legacy", requested, got)
		}

		if got := ResolveEngine(requested, turbo, ""); got != EngineNextServer {
			t.Errorf("ResolveEngine(%q, turbopack) = %q, want nextserver", requested, got)
		}
	}
}

func TestIsVFSExcludedDir(t *testing.T) {
	for _, name := range []string{"static", "cache", "standalone", "trace"} {
		if !isVFSExcludedDir(name) {
			t.Errorf("%s should be excluded", name)
		}
	}

	if isVFSExcludedDir("server") {
		t.Error("server must be walked")
	}
}

func TestShouldInlineInVFS(t *testing.T) {
	cases := map[string]bool{
		"BUILD_ID":             true,
		"package.json":         true,
		"routes-manifest.json": true,
		"page.meta":            true,
		"page.js.nft.json":     false,
		"manifest.json.map":    false,
		"page.js":              false,
	}
	for name, want := range cases {
		if got := shouldInlineInVFS(name); got != want {
			t.Errorf("shouldInlineInVFS(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestAddVFSFile(t *testing.T) {
	dir := t.TempDir()
	small := writeScannerTestFile(t, dir, "a.json", "{}")

	files := map[string]string{}
	for rel, abs := range map[string]string{filepath.Join("sub", "a.json"): small, "dir": dir} {
		err := addVFSFile(files, rel, abs)
		if err != nil {
			t.Fatalf("addVFSFile(%s): %v", rel, err)
		}
	}

	if want := map[string]string{"sub/a.json": "{}"}; !maps.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}

	err := addVFSFile(files, "missing.json", filepath.Join(dir, "missing.json"))
	if err == nil || !strings.Contains(err.Error(), "missing.json") {
		t.Errorf("missing file: want an error naming it, got %v", err)
	}
}

// NextNodeServer reads every manifest the VFS holds; one left out does not
// fail the build, it fails requests. A large site's prerender-manifest.json
// or a client-reference manifest easily passes 2 MiB, and the old size cap
// dropped it without a word: the fast path then ran with an empty exclude
// list and Next threw on the first route that needed the file.
func TestCollectVFSFiles_KeepsLargeManifests(t *testing.T) {
	dir := t.TempDir()
	big := `{"version":4,"routes":{"/a":{}},"pad":"` + strings.Repeat("x", 3<<20) + `"}`
	writeScannerTestFile(t, dir, testPrerenderKey, big)

	got, err := collectVFSFiles(dir, ".next")
	if err != nil {
		t.Fatal(err)
	}

	if got[testPrerenderKey] != big {
		t.Errorf("prerender-manifest.json (%d bytes) was dropped from the VFS", len(big))
	}
}

// A manifest that cannot be read fails the compile with its name, instead of
// shipping a Worker that is missing it.
func TestEmitVirtualFS_FailsOnUnreadableManifest(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads a 0o000 file")
	}

	std := t.TempDir()
	bad := writeScannerTestFile(t, std, ".next/server/app-paths-manifest.json", "{}")

	err := os.Chmod(bad, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		restoreErr := os.Chmod(bad, 0o600)
		if restoreErr != nil {
			t.Error(restoreErr)
		}
	})

	_, err = EmitVirtualFS(std, ".next", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "app-paths-manifest.json") {
		t.Errorf("want an error naming the manifest, got %v", err)
	}
}

func TestCollectVFSFiles(t *testing.T) {
	dir := t.TempDir()
	writeScannerTestFile(t, dir, "package.json", `{"name":"x"}`)

	got, err := collectVFSFiles(dir, ".next")
	if err != nil || len(got) != 1 || got["package.json"] == "" {
		t.Fatalf("without dist dir: %v, %v", got, err)
	}

	writeScannerTestFile(t, dir, ".next/BUILD_ID", "b1")
	writeScannerTestFile(t, dir, ".next/server/pages-manifest.json", "{}")
	writeScannerTestFile(t, dir, ".next/static/chunks/manifest.json", "{}")
	writeScannerTestFile(t, dir, ".next/cache/x.json", "{}")
	writeScannerTestFile(t, dir, ".next/server/app/page.js", "")

	files, err := collectVFSFiles(dir, ".next")
	if err != nil {
		t.Fatal(err)
	}

	keys := slices.Sorted(maps.Keys(files))

	want := []string{".next/BUILD_ID", ".next/server/pages-manifest.json", "package.json"}
	if !slices.Equal(keys, want) {
		t.Errorf("got %v, want %v", keys, want)
	}
}

func TestBuildVFSDirectoryIndex(t *testing.T) {
	got := buildVFSDirectoryIndex(map[string]string{
		"package.json":        "",
		".next/BUILD_ID":      "",
		".next/server/b.json": "",
		".next/server/a.json": "",
	})

	want := map[string][]string{
		"":             {".next", "package.json"},
		".next":        {"BUILD_ID", "server"},
		".next/server": {"a.json", "b.json"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for dir, children := range want {
		if !slices.Equal(got[dir], children) {
			t.Errorf("dirs[%q] = %v, want %v", dir, got[dir], children)
		}
	}

	if empty := buildVFSDirectoryIndex(nil); len(empty) != 1 || len(empty[""]) != 0 {
		t.Errorf("empty index = %v, want only an empty root", empty)
	}
}

func TestEnsureVFSDirSet(t *testing.T) {
	dirSets := map[string]map[string]struct{}{}

	first := ensureVFSDirSet(dirSets, "a")
	first["x"] = struct{}{}

	if _, ok := ensureVFSDirSet(dirSets, "a")["x"]; !ok {
		t.Error("second call must return the same set")
	}
}

func TestExtractNextConfigFromVFS(t *testing.T) {
	key := ".next/required-server-files.json"

	cases := []struct {
		name  string
		files map[string]string
		want  int
	}{
		{name: "absent", files: map[string]string{}, want: 0},
		{name: "malformed", files: map[string]string{key: "{"}, want: 0},
		{name: "no config", files: map[string]string{key: `{"version":1}`}, want: 0},
		{name: "config", files: map[string]string{key: `{"config":{"a":1,"b":2}}`}, want: 2},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := extractNextConfigFromVFS(testCase.files, ".next")
			if got == nil || len(got) != testCase.want {
				t.Errorf("got %v, want %d keys (never nil)", got, testCase.want)
			}
		})
	}
}

func TestIsServerChunkFile(t *testing.T) {
	for name, want := range map[string]bool{
		"a.js": true, "a.CJS": true, "a.mjs": true, "a.json": false, "a.js.map": false,
	} {
		if got := isServerChunkFile(name); got != want {
			t.Errorf("isServerChunkFile(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestCollectServerChunkPaths(t *testing.T) {
	dir := t.TempDir()

	got, err := collectServerChunkPaths(dir, ".next")
	if err != nil || got != nil {
		t.Fatalf("missing server dir: got (%v, %v), want (nil, nil)", got, err)
	}

	writeScannerTestFile(t, dir, ".next/server/b.mjs", "")
	writeScannerTestFile(t, dir, ".next/server/a/A.JS", "")
	writeScannerTestFile(t, dir, ".next/server/a/x.json", "")

	got, err = collectServerChunkPaths(dir, ".next")
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{".next/server/a/A.JS", ".next/server/b.mjs"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// blockedOutDir returns an outDir whose _nextdeploy child cannot be created
// because outDir itself is a regular file.
func blockedOutDir(t *testing.T) string {
	t.Helper()

	return writeScannerTestFile(t, t.TempDir(), "not-a-dir", "")
}

func TestNextServerEmitters_MkdirFailure(t *testing.T) {
	outDir := blockedOutDir(t)
	std := t.TempDir()

	_, err := EmitVirtualFS(std, "", outDir)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("EmitVirtualFS: want mkdir error, got %v", err)
	}

	_, err = EmitChunkRegistry(std, "", outDir)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("EmitChunkRegistry: want mkdir error, got %v", err)
	}

	_, err = EmitNextServerEntry(outDir)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("EmitNextServerEntry: want mkdir error, got %v", err)
	}
}

func TestEmitVirtualFS_DefaultsDistDir(t *testing.T) {
	std := t.TempDir()
	writeScannerTestFile(t, std, ".next/BUILD_ID", "abc")

	path, err := EmitVirtualFS(std, "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`export const distDir = ".next";`, `export const nextConfig = {};`, `"abc"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("vfs.mjs missing %q", want)
		}
	}
}

func TestEmitChunkRegistry_Header(t *testing.T) {
	path, err := EmitChunkRegistry(t.TempDir(), "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"// Static server chunk registry enabling synchronous dynamic require() for Turbopack & Webpack.\n\n",
		`const DIST_PREFIX = ".next/";`,
		`const SERVER_PREFIX = ".next/server/";`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("chunks.mjs missing %q", want)
		}
	}
}

func TestEmitNextServerEntry_Extensions(t *testing.T) {
	path, err := EmitNextServerEntry(t.TempDir(), " ./ext/do.ts ", "", "./ext/wf.ts")
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	src := string(body)
	if strings.Count(src, "export * from ") != 2 {
		t.Errorf("want 2 extension re-exports, got:\n%s", src)
	}

	if !strings.Contains(src, `export * from "./ext/do.ts";`) {
		t.Errorf("extension path must be trimmed and quoted:\n%s", src)
	}
}

// The queue error line is split across two Go source lines purely for lll;
// the emitted JS must still be the original single line.
func TestNextServerEntryTemplate_QueueErrorLineIntact(t *testing.T) {
	want := `      throw new Error("Queue handler /api/queue/" + (batch.queue || "") + " failed (" + res.status + "): ` +
		`" + body.slice(0, 200));` + "\n"
	if !strings.Contains(nextServerEntryTemplate, want) {
		t.Error("queue error line changed in nextServerEntryTemplate")
	}
}

const (
	testRoutesKey      = ".next/routes-manifest.json"
	testEdgeMWKey      = ".next/server/middleware-manifest.json"
	testFunctionsKey   = ".next/server/functions-config-manifest.json"
	testPrerenderKey   = ".next/prerender-manifest.json"
	testServerFilesKey = ".next/required-server-files.json"
	// What `next build` writes for an app with no rules of its own: only
	// Next's internal trailing-slash redirect.
	testPlainRoutes = `{"version":3,"headers":[],` +
		`"redirects":[{"source":"/:path+/","destination":"/:path+","internal":true,"statusCode":308}],` +
		`"rewrites":{"beforeFiles":[],"afterFiles":[],"fallback":[]}}`
	// What `next build` writes for an app with no prerendered routes.
	testPlainPrerender = `{"version":4,"routes":{},"dynamicRoutes":{},"notFoundRoutes":[]}`
)

func TestSSGFastPathSafe(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{name: "plain app", files: map[string]string{testRoutesKey: testPlainRoutes}, want: true},
		{
			name: "plain app with empty middleware and functions manifests",
			files: map[string]string{
				testRoutesKey:    testPlainRoutes,
				testEdgeMWKey:    `{"version":3,"middleware":{},"functions":{}}`,
				testFunctionsKey: `{"version":1,"functions":{"/api/orders":{}}}`,
			},
			want: true,
		},
		{name: "no routes manifest", files: map[string]string{}, want: false},
		{name: "malformed routes manifest", files: map[string]string{testRoutesKey: "{"}, want: false},
		{
			name:  "next.config headers",
			files: map[string]string{testRoutesKey: `{"headers":[{"source":"/(.*)"}],"redirects":[],"rewrites":[]}`},
			want:  false,
		},
		{
			name: "user redirect",
			files: map[string]string{
				testRoutesKey: `{"headers":[],"redirects":[{"source":"/old","destination":"/new"}],"rewrites":[]}`,
			},
			want: false,
		},
		{
			name: "rewrites array (Next 14)",
			files: map[string]string{
				testRoutesKey: `{"headers":[],"redirects":[],"rewrites":[{"source":"/a","destination":"/b"}]}`,
			},
			want: false,
		},
		{
			name: "rewrites afterFiles",
			files: map[string]string{
				testRoutesKey: `{"headers":[],"redirects":[],` +
					`"rewrites":{"beforeFiles":[],"afterFiles":[{"source":"/a"}],"fallback":[]}}`,
			},
			want: false,
		},
		{
			name:  "malformed rewrites",
			files: map[string]string{testRoutesKey: `{"headers":[],"redirects":[],"rewrites":"x"}`},
			want:  false,
		},
		{
			name: "i18n",
			files: map[string]string{
				testRoutesKey: `{"headers":[],"redirects":[],"rewrites":[],"i18n":{"locales":["en","fr"]}}`,
			},
			want: false,
		},
		{
			name: "edge middleware.ts",
			files: map[string]string{
				testRoutesKey: testPlainRoutes,
				testEdgeMWKey: `{"version":3,"middleware":{"/":{"name":"middleware"}}}`,
			},
			want: false,
		},
		{
			name: "node proxy.ts (Next 16)",
			files: map[string]string{
				testRoutesKey:    testPlainRoutes,
				testFunctionsKey: `{"version":1,"functions":{"/_middleware":{"runtime":"nodejs"}}}`,
			},
			want: false,
		},
		{
			name:  "malformed middleware manifest",
			files: map[string]string{testRoutesKey: testPlainRoutes, testEdgeMWKey: "{"},
			want:  false,
		},
		{
			name:  "malformed functions manifest",
			files: map[string]string{testRoutesKey: testPlainRoutes, testFunctionsKey: "{"},
			want:  false,
		},
		{
			// With trailingSlash, Next 308s "/about" to "/about/" through its
			// internal redirect: the fast path would answer 200 instead.
			name:  "trailingSlash",
			files: map[string]string{testRoutesKey: testPlainRoutes, testServerFilesKey: `{"config":{"trailingSlash":true}}`},
			want:  false,
		},
		{
			name:  "trailingSlash false",
			files: map[string]string{testRoutesKey: testPlainRoutes, testServerFilesKey: `{"config":{"trailingSlash":false}}`},
			want:  true,
		},
		{
			name:  "malformed prerender manifest",
			files: map[string]string{testRoutesKey: testPlainRoutes, testPrerenderKey: "{"},
			want:  false,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			// Every case is a real build, which always has a prerender
			// manifest: the plain one unless the case sets its own.
			files := maps.Clone(testCase.files)
			if _, set := files[testPrerenderKey]; !set {
				files[testPrerenderKey] = testPlainPrerender
			}

			got := ssgFastPathSafe(files, ".next")
			if got != testCase.want {
				t.Errorf("ssgFastPathSafe = %v, want %v", got, testCase.want)
			}
		})
	}
}

// Without prerender-manifest.json the exclude list (PPR shells, error pages,
// non-200 routes) is empty, so the fast path would answer all of them 200.
func TestSSGFastPathSafe_NoPrerenderManifest(t *testing.T) {
	if ssgFastPathSafe(map[string]string{testRoutesKey: testPlainRoutes}, ".next") {
		t.Error("ssgFastPathSafe = true without prerender-manifest.json, want false")
	}
}

func TestEmitVirtualFS_ExportsSSGFastPath(t *testing.T) {
	cases := []struct {
		name   string
		routes string
		want   string
	}{
		{name: "safe", routes: testPlainRoutes, want: `export const ssgFastPath = true;`},
		{
			name:   "headers",
			routes: `{"headers":[{"source":"/x"}],"redirects":[],"rewrites":[]}`,
			want:   `export const ssgFastPath = false;`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			std := t.TempDir()
			writeScannerTestFile(t, std, testRoutesKey, testCase.routes)
			writeScannerTestFile(t, std, testPrerenderKey, testPlainPrerender)

			path, err := EmitVirtualFS(std, ".next", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			body, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatal(err)
			}

			if !strings.Contains(string(body), testCase.want) {
				t.Errorf("vfs.mjs missing %q", testCase.want)
			}
		})
	}
}

// TestSSGFastPathExclude: prerendered routes whose R2 HTML is not the whole
// answer never take the fast path: PPR / cacheComponents shells (the HTML is
// only the static shell), error pages and any route Next answers with a
// status other than 200.
func TestSSGFastPathExclude(t *testing.T) {
	prerender := `{"version":4,"routes":{` +
		`"/":{"initialRevalidateSeconds":false},` +
		`"/about":{"initialRevalidateSeconds":false,"renderingMode":"STATIC","experimentalPPR":false},` +
		`"/shell":{"initialRevalidateSeconds":false,"renderingMode":"PARTIALLY_STATIC"},` +
		`"/ppr":{"initialRevalidateSeconds":false,"experimentalPPR":true},` +
		`"/_not-found":{"initialStatus":404,"initialRevalidateSeconds":false},` +
		`"/_global-error":{"initialRevalidateSeconds":false},` +
		`"/404":{"initialRevalidateSeconds":false},` +
		`"/500":{"initialRevalidateSeconds":false},` +
		`"/_error":{"initialRevalidateSeconds":false},` +
		`"/gone":{"initialStatus":410,"initialRevalidateSeconds":false},` +
		`"/ok":{"initialStatus":200,"initialRevalidateSeconds":false}` +
		`}}`

	got := ssgFastPathExclude(map[string]string{testPrerenderKey: prerender}, ".next")
	want := []string{"/404", "/500", "/_error", "/_global-error", "/_not-found", "/gone", "/ppr", "/shell"}

	if !slices.Equal(got, want) {
		t.Errorf("ssgFastPathExclude = %v, want %v", got, want)
	}

	if none := ssgFastPathExclude(map[string]string{}, ".next"); len(none) != 0 {
		t.Errorf("no prerender manifest: got %v, want none", none)
	}
}

func TestEmitVirtualFS_ExportsSSGFastPathExclude(t *testing.T) {
	std := t.TempDir()
	writeScannerTestFile(t, std, testRoutesKey, testPlainRoutes)
	writeScannerTestFile(t, std, testPrerenderKey, `{"routes":{"/shell":{"renderingMode":"PARTIALLY_STATIC"},"/a":{}}}`)

	path, err := EmitVirtualFS(std, ".next", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(body), `export const ssgFastPathExclude = ["/shell"];`) {
		t.Errorf("vfs.mjs missing ssgFastPathExclude:\n%s", body[:min(len(body), 400)])
	}
}

func TestNextServerEntryTemplate_PassesSSGFastPath(t *testing.T) {
	for _, want := range []string{
		`import { vfs, nextConfig, distDir, ssgFastPath, ssgFastPathExclude } from "./vfs.mjs";`,
		"  ssgFastPath,\n",
		"  ssgFastPathExclude,\n",
	} {
		if !strings.Contains(nextServerEntryTemplate, want) {
			t.Errorf("nextServerEntryTemplate missing %q", want)
		}
	}
}

// Round 6 #8: a page that called redirect() while it was prerendered is
// recorded only in its .meta file (status 307 + location); its
// prerender-manifest entry has no initialStatus. The fast path served its
// HTML from R2 as a 200, so the nextserver driver must leave it to Next.
func TestSSGFastPathExclude_MetaStatus(t *testing.T) {
	t.Parallel()

	prerender := `{"version":4,"routes":{` +
		`"/":{"initialRevalidateSeconds":false},` +
		`"/go":{"initialRevalidateSeconds":false},` +
		`"/about":{"initialRevalidateSeconds":false},` +
		`"/broken":{"initialRevalidateSeconds":false}` +
		`}}`
	files := map[string]string{
		testPrerenderKey:               prerender,
		".next/server/app/go.meta":     `{"status":307,"headers":{"location":"/"}}`,
		".next/server/app/index.meta":  `{"headers":{"x-nextjs-prerender":"1"}}`,
		".next/server/app/about.meta":  `{"status":200}`,
		".next/server/app/broken.meta": `{"status":`,
	}

	got := ssgFastPathExclude(files, ".next")
	// An unreadable .meta counts against the fast path too.
	if want := []string{"/broken", "/go"}; !slices.Equal(got, want) {
		t.Errorf("ssgFastPathExclude = %v, want %v", got, want)
	}
}

// Next's requirePage reads a Pages Router page prerendered without
// getStaticProps (/404, /500, an automatically static page, per locale) from
// the .html file pages-manifest.json names, and answers 500
// (MissingStaticPage) when it is absent. The VFS must carry exactly those.
func TestCollectVFSFiles_InlinesStaticPagesHTML(t *testing.T) {
	dir := t.TempDir()
	writeScannerTestFile(t, dir, ".next/server/pages-manifest.json", `{
		"/_error": "pages/_error.js",
		"/404": "pages/404.html",
		"/en/404": "pages/404.html",
		"/en/500": "pages/en/500.html",
		"/en/about": "pages/en/about.html",
		"/escape": "../../../secret.html"
	}`)
	writeScannerTestFile(t, dir, ".next/server/pages/404.html", "<h1>404</h1>")
	writeScannerTestFile(t, dir, ".next/server/pages/en/500.html", "<h1>500</h1>")
	writeScannerTestFile(t, dir, ".next/server/pages/en/about.html", "<main>about</main>")
	writeScannerTestFile(t, dir, ".next/server/pages/en/isr/1.html", "<main>gsp</main>")
	writeScannerTestFile(t, dir, ".next/server/app/index.html", "<main>app</main>")

	got, err := collectVFSFiles(dir, ".next")
	if err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]string{
		".next/server/pages/404.html":      "<h1>404</h1>",
		".next/server/pages/en/500.html":   "<h1>500</h1>",
		".next/server/pages/en/about.html": "<main>about</main>",
	} {
		if got[key] != want {
			t.Errorf("VFS[%s] = %q, want %q", key, got[key], want)
		}
	}

	for _, key := range []string{".next/server/pages/en/isr/1.html", ".next/server/app/index.html", "secret.html"} {
		if _, ok := got[key]; ok {
			t.Errorf("VFS holds %s; only pages-manifest .html files belong there", key)
		}
	}
}

func TestCollectVFSFiles_StaticPagesHTMLErrors(t *testing.T) {
	t.Run("a bad pages-manifest.json fails the compile", func(t *testing.T) {
		dir := t.TempDir()
		writeScannerTestFile(t, dir, ".next/server/pages-manifest.json", `{"/404": 404}`)

		_, err := collectVFSFiles(dir, ".next")
		if err == nil || !strings.Contains(err.Error(), "pages-manifest.json") {
			t.Fatalf("err = %v, want a pages-manifest.json parse error", err)
		}
	})

	t.Run("a listed .html file that is missing fails the compile", func(t *testing.T) {
		dir := t.TempDir()
		writeScannerTestFile(t, dir, ".next/server/pages-manifest.json", `{"/404": "pages/404.html"}`)

		_, err := collectVFSFiles(dir, ".next")
		if err == nil || !strings.Contains(err.Error(), "pages/404.html") {
			t.Fatalf("err = %v, want an error naming pages/404.html", err)
		}
	})
}
