package adapter

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
)

// stubRoutesFixture lays out a Turbopack-shaped standalone app: route
// entries that list their chunks with R.c(...), the chunks, and a
// node_modules package that requires a built-in two files down.
func stubRoutesFixture(t *testing.T) string {
	t.Helper()

	appDir := t.TempDir()
	files := map[string]string{
		".next/server/app-paths-manifest.json": `{
  "/page": "app/page.js",
  "/admin/agent/page": "app/admin/agent/page.js",
  "/api/agent/webhook/route": "app/api/agent/webhook/route.js",
  "/rss.xml/route": "app/rss.xml/route.js",
  "/(auth)/api/auth/[...all]/route": "app/(auth)/api/auth/[...all]/route.js",
  "/_not-found/page": "app/_not-found/page.js"
}`,
		".next/server/pages-manifest.json": `{"/404": "pages/404.html", "/legacy": "pages/legacy.js"}`,
		".next/server/app/page.js":         `R.c("server/chunks/ssr/home._.js")`,
		".next/server/app/admin/agent/page.js": "var R=require(\"../../../chunks/ssr/[turbopack]_runtime.js\")(\"server/app/admin/agent/page.js\")\n" +
			"R.c(\"server/chunks/ssr/[root-of-the-server]__agent._.js\")\nR.m(1)\n",
		".next/server/app/api/agent/webhook/route.js":        `R.c("server/chunks/[root-of-the-server]__agent._.js")`,
		".next/server/app/rss.xml/route.js":                  `R.c("server/chunks/rss._.js")`,
		".next/server/app/(auth)/api/auth/[...all]/route.js": `R.c("server/chunks/auth._.js")`,
		".next/server/app/_not-found/page.js":                `R.c("server/chunks/ssr/[root-of-the-server]__agent._.js")`,
		".next/server/pages/legacy.js":                       `R.c("server/chunks/ssr/legacy._.js")`,

		".next/server/chunks/ssr/home._.js":                        `module.exports = "home";`,
		".next/server/chunks/ssr/[root-of-the-server]__agent._.js": `module.exports = require("child_process");`,
		".next/server/chunks/[root-of-the-server]__agent._.js":     `module.exports = require("node:child_process");`,
		".next/server/chunks/rss._.js":                             `module.exports = require("feedlib");`,
		".next/server/chunks/auth._.js":                            `module.exports = require("worker_threads");`,
		".next/server/chunks/ssr/legacy._.js":                      `module.exports = require("v8");`,
		".next/server/chunks/lazy._.js":                            `module.exports = require("repl");`,

		"node_modules/feedlib/package.json": `{"name":"feedlib","main":"index.js"}`,
		// Two paths from index.js to prompt.js: the walk reaches index.js twice.
		"node_modules/feedlib/index.js":      `module.exports = [require("./lib/a.js"), require("./lib/b.js")];`,
		"node_modules/feedlib/lib/a.js":      `module.exports = require("./prompt.js");`,
		"node_modules/feedlib/lib/b.js":      `module.exports = require("./prompt.js");`,
		"node_modules/feedlib/lib/prompt.js": `module.exports = require("readline");`,

		"entry.js": `
require("./.next/server/chunks/ssr/home._.js");
require("./.next/server/chunks/ssr/[root-of-the-server]__agent._.js");
require("./.next/server/chunks/[root-of-the-server]__agent._.js");
require("./.next/server/chunks/rss._.js");
require("./.next/server/chunks/auth._.js");
require("./.next/server/chunks/ssr/legacy._.js");
require("./.next/server/chunks/lazy._.js");
`,
	}

	for name, body := range files {
		writeTestFile(t, filepath.Join(appDir, filepath.FromSlash(name)), body)
	}

	return appDir
}

// bundleStubRoutesFixture bundles the fixture like the Worker build does
// (esbuild + nodeBuiltinsPlugin) and writes the metafile.
func bundleStubRoutesFixture(t *testing.T, appDir string) (tracker *compatibilityTracker, metaPath string) {
	t.Helper()

	tracker = newCompatibilityTracker()
	opts := api.BuildOptions{
		EntryPoints:   []string{"entry.js"},
		Bundle:        true,
		Write:         false,
		Metafile:      true,
		Platform:      api.PlatformNode,
		Format:        api.FormatESModule,
		AbsWorkingDir: appDir,
		LogLevel:      api.LogLevelSilent,
		Plugins:       []api.Plugin{nodeBuiltinsPlugin(tracker, newWorkerNodeSupport(nil))},
	}

	result := api.Build(opts)
	if len(result.Errors) > 0 {
		t.Fatalf("esbuild: %+v", result.Errors)
	}

	metaPath = filepath.Join(t.TempDir(), "esbuild-meta.json")

	err := os.WriteFile(metaPath, []byte(result.Metafile), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return tracker, metaPath
}

// TestStubRouteIndex_MapsBuiltinsToRoutes is #177: each stubbed built-in is
// traced from its chunk (or node_modules file) to the routes that load it.
func TestStubRouteIndex_MapsBuiltinsToRoutes(t *testing.T) {
	t.Parallel()

	appDir := stubRoutesFixture(t)
	tracker, metaPath := bundleStubRoutesFixture(t, appDir)

	snap := tracker.snapshot()
	smoke := newStubRouteIndex(appDir, "", metaPath).withStubRoutes(snap.stubApp)

	got := map[string][]string{}
	for _, stubbed := range snap.stubApp {
		got[stubbed.Specifier] = stubbed.Routes
	}

	want := map[string][]string{
		// Both the ssr and the route-handler chunk; /_not-found is Next's own.
		"child_process": {"/admin/agent", "/api/agent/webhook"},
		// node_modules/feedlib/lib/prompt.js → a.js, b.js → index.js → rss chunk.
		"readline":       {"/rss.xml"},
		"worker_threads": {"/api/auth/[...all]"},
		"v8":             {"/legacy"},
		// Only reachable through an import() no entry lists.
		"repl": nil,
	}

	for spec, routes := range want {
		if !slices.Equal(got[spec], routes) {
			t.Errorf("%s routes = %v, want %v", spec, got[spec], routes)
		}
	}

	// Pages without dynamic segments only: never an API route or handler.
	if !slices.Equal(smoke, []string{"/admin/agent", "/legacy"}) {
		t.Errorf("smoke paths = %v", smoke)
	}

	warning := stubbedModulesWarning(snap.stubApp)
	if !strings.Contains(warning, "child_process stubbed. Used by: /admin/agent, /api/agent/webhook.") ||
		!strings.Contains(warning, "repl stubbed (1 file, no route found).") {
		t.Errorf("warning = %q", warning)
	}
}

func TestStubRouteIndex_MissingInputs(t *testing.T) {
	t.Parallel()

	index := newStubRouteIndex(t.TempDir(), "", filepath.Join(t.TempDir(), "none.json"))
	stubApp := []ModuleClassification{{
		Specifier: "os", Category: categoryStubbedBuiltin, FrameworkInternal: false,
		Importers: []string{".next/server/chunks/a.js"}, Routes: nil,
	}}

	if smoke := index.withStubRoutes(stubApp); smoke != nil || stubApp[0].Routes != nil {
		t.Errorf("no manifests: smoke=%v routes=%v", smoke, stubApp[0].Routes)
	}

	var nilIndex *stubRouteIndex
	if nilIndex.withStubRoutes(stubApp) != nil || nilIndex.routes([]string{"x"}) != nil {
		t.Error("a nil index must map nothing")
	}
}

// TestStubRouteIndex_DegradesOnBadInputs: an input that is corrupt, missing
// or unreadable drops only the routes it would have mapped.
func TestStubRouteIndex_DegradesOnBadInputs(t *testing.T) {
	t.Parallel()

	// routesOf maps each stubbed built-in to its routes after damage(appDir,
	// metaPath) runs on a freshly bundled fixture.
	routesOf := func(t *testing.T, damage func(appDir, metaPath string)) map[string][]string {
		t.Helper()

		appDir := stubRoutesFixture(t)
		tracker, metaPath := bundleStubRoutesFixture(t, appDir)
		damage(appDir, metaPath)

		snap := tracker.snapshot()
		newStubRouteIndex(appDir, "", metaPath).withStubRoutes(snap.stubApp)

		got := map[string][]string{}
		for _, stubbed := range snap.stubApp {
			got[stubbed.Specifier] = stubbed.Routes
		}

		return got
	}

	serverFile := func(appDir, rel string) string {
		return filepath.Join(appDir, ".next", "server", filepath.FromSlash(rel))
	}

	t.Run("corrupt app-paths manifest keeps the pages router", func(t *testing.T) {
		t.Parallel()

		got := routesOf(t, func(appDir, _ string) {
			writeTestFile(t, serverFile(appDir, appPathsManifestName), "{not json")
		})

		if got["child_process"] != nil || got["readline"] != nil || !slices.Equal(got["v8"], []string{"/legacy"}) {
			t.Errorf("routes = %v", got)
		}
	})

	t.Run("corrupt metafile loses only node_modules walks", func(t *testing.T) {
		t.Parallel()

		got := routesOf(t, func(_, metaPath string) {
			writeTestFile(t, metaPath, "{not json")
		})

		if got["readline"] != nil || !slices.Equal(got["worker_threads"], []string{"/api/auth/[...all]"}) {
			t.Errorf("routes = %v", got)
		}
	})

	t.Run("missing entry drops its route", func(t *testing.T) {
		t.Parallel()

		got := routesOf(t, func(appDir, _ string) {
			err := os.Remove(serverFile(appDir, "app/rss.xml/route.js"))
			if err != nil {
				t.Fatal(err)
			}
		})

		if got["readline"] != nil || !slices.Equal(got["v8"], []string{"/legacy"}) {
			t.Errorf("routes = %v", got)
		}
	})

	t.Run("unreadable entry drops its route", func(t *testing.T) {
		t.Parallel()

		got := routesOf(t, func(appDir, _ string) {
			entry := serverFile(appDir, "app/(auth)/api/auth/[...all]/route.js")

			err := os.Chmod(entry, 0)
			if err != nil {
				t.Fatal(err)
			}

			_, err = os.ReadFile(filepath.Clean(entry))
			if err == nil {
				t.Skip("file permissions are not enforced for this user")
			}
		})

		if got["worker_threads"] != nil || !slices.Equal(got["v8"], []string{"/legacy"}) {
			t.Errorf("routes = %v", got)
		}
	})
}

func TestAppRoute(t *testing.T) {
	t.Parallel()

	cases := map[string]stubRoute{
		"/page":                       {path: "/", page: true},
		"/(shop)/cart/page":           {path: "/cart", page: true},
		"/@modal/(.)photo/[id]/page":  {path: "/(.)photo/[id]", page: true},
		"/api/auth/[...all]/route":    {path: "/api/auth/[...all]", page: false},
		"/sitemap.xml/route":          {path: "/sitemap.xml", page: false},
		"/dashboard/(overview)/route": {path: "/dashboard", page: false},
	}

	for key, want := range cases {
		got, ok := appRoute(key)
		if !ok || got != want {
			t.Errorf("appRoute(%q) = %+v, %v; want %+v", key, got, ok, want)
		}
	}

	for _, skipped := range []string{"/_not-found/page", "/_global-error/page", "/layout", "/blog/default"} {
		if _, ok := appRoute(skipped); ok {
			t.Errorf("appRoute(%q) must be skipped", skipped)
		}
	}
}

func TestPagesRoute(t *testing.T) {
	t.Parallel()

	if got, ok := pagesRoute("/about", "pages/about.js"); !ok || got != (stubRoute{path: "/about", page: true}) {
		t.Errorf("page = %+v, %v", got, ok)
	}

	if got, ok := pagesRoute("/api/hook", "pages/api/hook.js"); !ok || got.page {
		t.Errorf("api route = %+v, %v", got, ok)
	}

	for key, entry := range map[string]string{"/404": "pages/404.html", "/_app": "pages/_app.js", "/500": "pages/500.js"} {
		if _, ok := pagesRoute(key, entry); ok {
			t.Errorf("pagesRoute(%q) must be skipped", key)
		}
	}
}

func TestStubRouteSmokePaths(t *testing.T) {
	t.Parallel()

	outDir := t.TempDir()
	bundlePath := filepath.Join(outDir, workerBundleName)

	if got := StubRouteSmokePaths(bundlePath); got != nil {
		t.Errorf("no report: %v", got)
	}

	reportPath := filepath.Join(outDir, internalDirName, compatReportName)
	writeTestFile(t, reportPath, `{"stub_route_smoke_paths":["/admin/agent","/legacy"]}`)

	if got := StubRouteSmokePaths(bundlePath); !slices.Equal(got, []string{"/admin/agent", "/legacy"}) {
		t.Errorf("paths = %v", got)
	}

	writeTestFile(t, reportPath, "{broken")

	if got := StubRouteSmokePaths(bundlePath); got != nil {
		t.Errorf("corrupt report: %v", got)
	}
}
