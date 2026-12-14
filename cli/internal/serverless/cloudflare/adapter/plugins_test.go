package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/aynaash/nextdeploy/v3/shared/nextcompile"
)

func TestBuiltinResolver_Resolve(t *testing.T) {
	t.Parallel()

	tracker := newCompatibilityTracker()
	resolver := newBuiltinResolver(tracker, workerNodeSupport{date: "2025-04-01", flags: nil})

	got := resolver.resolve("node:path", "/app/page.js", api.ResolveJSImportStatement)
	if got.Path != "node:path" || !got.External {
		t.Errorf("native import: %+v", got)
	}

	got = resolver.resolve("path", "/app/page.js", api.ResolveJSRequireCall)
	if got.Path != "node:path" || got.Namespace != nodeNativeRequireNamespace {
		t.Errorf("native require: %+v", got)
	}

	got = resolver.resolve("child_process", "/src/app/lib.js", api.ResolveJSImportStatement)
	if got.Path != "child_process" || got.Namespace != nodeStubNamespace {
		t.Errorf("stubbed import: %+v", got)
	}

	// The same app importer is recorded once.
	resolver.resolve("child_process", "/src/app/lib.js", api.ResolveJSImportStatement)

	got = resolver.resolve("node:some-future-module", "", api.ResolveJSRequireCall)
	if got.Namespace != nodeStubNamespace {
		t.Errorf("unknown node: require must be stubbed: %+v", got)
	}

	if got = resolver.resolve("lodash", "/app/page.js", api.ResolveJSImportStatement); got.Path != "" {
		t.Errorf("non-builtin must fall through: %+v", got)
	}

	snap := tracker.snapshot()
	if len(snap.stubApp) != 1 || snap.stubApp[0].Specifier != "child_process" {
		t.Errorf("app stubs = %+v", snap.stubApp)
	}

	if len(snap.stubFw) != 1 || snap.stubFw[0].Specifier != "some-future-module" {
		t.Errorf("framework stubs = %+v", snap.stubFw)
	}
}

func TestBuiltinResolver_NilLoggerAndNativeHTTP(t *testing.T) {
	t.Parallel()

	resolver := newBuiltinResolver(newCompatibilityTracker(), newWorkerNodeSupport(nil))

	got := resolver.resolve("http", "/app/page.js", api.ResolveJSImportStatement)
	if !got.External {
		t.Errorf("http must be native when nativeHTTP is set: %+v", got)
	}

	// Must not panic without a logger.
	resolver.recordStub("child_process", "/src/app/lib.js")
}

func TestSiblingRuntime(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"next/dist/compiled/next-server/app-page-turbo.runtime.prod.js": "next/dist/compiled/next-server/app-page.runtime.prod.js",
		"next/dist/compiled/next-server/app-page.runtime.prod.js":       "next/dist/compiled/next-server/app-page-turbo.runtime.prod.js",
	}
	for in, want := range cases {
		if got := siblingRuntime(in); got != want {
			t.Errorf("siblingRuntime(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveNextServerRuntime(t *testing.T) {
	t.Parallel()

	nodeModules := filepath.Join(t.TempDir(), "node_modules")
	turbo := filepath.Join(nodeModules, "next", "dist", "compiled", "next-server", "app-page-turbo.runtime.prod.js")
	writeTestFile(t, turbo, "// turbo")

	tracker := newCompatibilityTracker()
	nodePaths := []string{nodeModules}

	const base = "next/dist/compiled/next-server/"

	if got := resolveNextServerRuntime(base+"app-page-turbo.runtime.prod.js", "imp", nodePaths, tracker); got.Path != turbo {
		t.Errorf("direct hit: %+v", got)
	}

	if got := resolveNextServerRuntime(base+"app-page.runtime.prod.js", "imp", nodePaths, tracker); got.Path != turbo {
		t.Errorf("sibling redirect: %+v", got)
	}

	got := resolveNextServerRuntime(base+"pages.runtime.prod.js", "imp", nodePaths, tracker)
	if got.Namespace != trimStubNamespace {
		t.Errorf("missing runtime must be stubbed: %+v", got)
	}

	got = resolveNextServerRuntime(base+"app-page-experimental.runtime.prod.js", "imp", nodePaths, tracker)
	if got.Namespace != trimStubNamespace {
		t.Errorf("experimental runtime must be stubbed: %+v", got)
	}

	if trimmed := tracker.snapshot().trimmed; len(trimmed) != 2 {
		t.Errorf("trimmed = %+v", trimmed)
	}
}

func TestResolveNextCompiledReactServer(t *testing.T) {
	t.Parallel()

	nodeModules := filepath.Join(t.TempDir(), "node_modules")
	target := filepath.Join(nodeModules, "next", "dist", "compiled", "react-server-dom-webpack", "client.edge.js")
	writeTestFile(t, target, "")

	if got := resolveNextCompiledReactServer("react-server-dom-webpack/client", []string{nodeModules}); got != target {
		t.Errorf("got %q, want %q", got, target)
	}

	if got := resolveNextCompiledReactServer("react-server-dom-webpack/server", []string{nodeModules}); got != "" {
		t.Errorf("missing module resolved to %q", got)
	}
}

func TestNextServerModuleShimAndPatchSelection(t *testing.T) {
	t.Parallel()

	src, ok := nextServerModuleShim("/x/node_modules/next/dist/server/require-hook.js")
	if !ok || src != requireHookShimJS {
		t.Error("require-hook shim not selected")
	}

	if _, ok = nextServerModuleShim("/x/node_modules/next/dist/server/base-server.js"); ok {
		t.Error("unexpected shim for base-server.js")
	}

	cases := map[string]bool{
		"/x/.next/server/chunks/[turbopack]_runtime.js":        true,
		"/x/node_modules/next/dist/server/base-server.js":      true,
		"/x/node_modules/next/dist/server/compiled/foo.js":     false,
		"/x/node_modules/react/index.js":                       false,
		"/x/node_modules/next/dist/compiled/next-server/a.js":  false,
		"/x/node_modules/next/dist/server/lib/router-utils.js": true,
	}
	for path, want := range cases {
		if got := needsDynamicRequirePatch(path); got != want {
			t.Errorf("needsDynamicRequirePatch(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestLoadWithDynamicRequirePatch(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	shimPath := filepath.Join(root, "node_modules", "next", "dist", "server", "node-environment.js")

	got, err := loadWithDynamicRequirePatch(shimPath)
	if err != nil || got.Contents == nil || *got.Contents != nodeEnvironmentShimJS {
		t.Fatalf("shim load: %+v %v", got, err)
	}

	got, err = loadWithDynamicRequirePatch(filepath.Join(root, "node_modules", "react", "index.js"))
	if err != nil || got.Contents != nil {
		t.Fatalf("untouched module: %+v %v", got, err)
	}

	serverDir := filepath.Join(root, "node_modules", "next", "dist", "server")

	plain := filepath.Join(serverDir, "plain.js")
	writeTestFile(t, plain, `module.exports = require("./static");`)

	got, err = loadWithDynamicRequirePatch(plain)
	if err != nil || got.Contents != nil {
		t.Fatalf("static requires need no patch: %+v %v", got, err)
	}

	dynamic := filepath.Join(serverDir, "dynamic.js")
	writeTestFile(t, dynamic, `const mod = require(name);`)

	got, err = loadWithDynamicRequirePatch(dynamic)
	if err != nil || got.Contents == nil || !strings.HasPrefix(*got.Contents, dynamicRequireHelper+"\n") {
		t.Fatalf("dynamic require not patched: %+v %v", got, err)
	}

	broken := filepath.Join(serverDir, "broken.js")
	writeTestFile(t, broken, `const mod = require(name;`)

	got, err = loadWithDynamicRequirePatch(broken)
	if err != nil || len(got.Errors) != 1 || !strings.Contains(got.Errors[0].Text, "dynamic require rewrite failed") {
		t.Fatalf("unbalanced source must yield a plugin error: %+v %v", got, err)
	}

	_, err = loadWithDynamicRequirePatch(filepath.Join(serverDir, "absent.js"))
	if err == nil || !strings.HasPrefix(err.Error(), "read module for dynamic require rewrite: ") {
		t.Fatalf("missing file: %v", err)
	}
}

func TestResolveReactImport(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	ssrReact := filepath.Join(root, "vendor", "react", "index.js")
	writeTestFile(t, ssrReact, "")

	const ssrImporter = "/x/vendor/react-dom/server.js"

	if got := resolveReactImport(ssrImporter, ssrReact, "/rs/react.js"); got.Path != ssrReact {
		t.Errorf("SSR importer: %+v", got)
	}

	missing := filepath.Join(root, "missing.js")
	if got := resolveReactImport(ssrImporter, missing, "/rs/react.js"); len(got.Errors) != 1 {
		t.Errorf("SSR without vendored React must error: %+v", got)
	}

	if got := resolveReactImport(ssrImporter, missing, ""); got.Path != "" || len(got.Errors) != 0 {
		t.Errorf("no react-server build: %+v", got)
	}

	if got := resolveReactImport("/x/app/page.js", ssrReact, "/rs/react.js"); got.Path != "/rs/react.js" {
		t.Errorf("RSC importer: %+v", got)
	}

	if !isSSRImporter(`C:/x/runtime/ssr.mjs`) || isSSRImporter("/x/app/page.js") {
		t.Error("isSSRImporter misclassified")
	}
}

func TestPluginAdapters(t *testing.T) {
	t.Parallel()

	result, err := resolveTo("/fixed.js")(api.OnResolveArgs{})
	if err != nil || result.Path != "/fixed.js" {
		t.Fatalf("resolveTo: %+v %v", result, err)
	}

	load, err := loadCallback(func(args api.OnLoadArgs) api.OnLoadResult {
		return pluginError(nativeAddonMessage(args.Path))
	})(api.OnLoadArgs{Path: "addon.node"})
	if err != nil || len(load.Errors) != 1 || !strings.Contains(load.Errors[0].Text, `"addon.node"`) {
		t.Fatalf("loadCallback: %+v %v", load, err)
	}
}

func TestWriteMetafile(t *testing.T) {
	t.Parallel()

	log, buf := newCapturingLogger(t)
	dir := t.TempDir()

	metaPath := filepath.Join(dir, "sub", "meta.json")
	writeMetafile(log, metaPath, "")

	if fileOrDirExists(metaPath) {
		t.Fatal("empty metafile must not be written")
	}

	writeMetafile(log, metaPath, "{}")

	if got := readTestFile(t, metaPath); got != "{}" {
		t.Fatalf("metafile = %q", got)
	}

	// A regular file where the directory should be makes MkdirAll fail.
	blocker := filepath.Join(dir, "blocker")
	writeTestFile(t, blocker, "")
	writeMetafile(log, filepath.Join(blocker, "meta.json"), "{}")

	if !strings.Contains(buf.String(), "Could not create metafile directory") {
		t.Errorf("mkdir failure not logged: %s", buf.String())
	}

	buf.Reset()
	writeMetafile(log, filepath.Join(dir, "sub"), "{}")

	if !strings.Contains(buf.String(), "Could not write esbuild metafile") {
		t.Errorf("write failure not logged: %s", buf.String())
	}
}

func TestLogEsbuildWarnings(t *testing.T) {
	t.Parallel()

	log, buf := newCapturingLogger(t)

	logEsbuildWarnings(nil, []api.Message{{Text: "ignored"}})
	logEsbuildWarnings(log, nil)

	if buf.Len() != 0 {
		t.Fatalf("unexpected output: %s", buf.String())
	}

	logEsbuildWarnings(log, []api.Message{{Text: "suspicious import"}})

	if !strings.Contains(buf.String(), "esbuild warning:") || !strings.Contains(buf.String(), "suspicious import") {
		t.Errorf("warning not logged: %s", buf.String())
	}
}

// Warnings inside node_modules are summed up; the app's own are shown.
func TestLogEsbuildWarnings_DependencyWarningsAreCounted(t *testing.T) {
	t.Parallel()

	log, buf := newCapturingLogger(t)

	logEsbuildWarnings(log, []api.Message{
		{Text: "comparison with -0", Location: &api.Location{File: "node_modules/html2canvas/dist/x.js"}},
		{Text: "duplicate case", Location: &api.Location{File: "/abs/app/node_modules/pkg/y.js"}},
		{Text: "suspicious import", Location: &api.Location{File: "src/app/page.tsx"}},
	})

	out := buf.String()
	if strings.Contains(out, "-0") || strings.Contains(out, "duplicate case") {
		t.Errorf("dependency warnings must not be printed one by one:\n%s", out)
	}

	if !strings.Contains(out, "suspicious import") || !strings.Contains(out, "2 warnings inside node_modules") {
		t.Errorf("want the app warning and a count of 2:\n%s", out)
	}
}

func TestBuildWithContext_Canceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	opts := api.BuildOptions{
		Stdin:  &api.StdinOptions{Contents: "export const x = 1;"},
		Write:  false,
		Bundle: false,
	}

	_, err := buildWithContext(ctx, &opts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestEmitCompatibilityReport(t *testing.T) {
	t.Parallel()

	log, buf := newCapturingLogger(t)
	dir := t.TempDir()

	report := new(CompatibilityReport)
	report.Engine = string(nextcompile.EngineNextServer)

	reportPath := filepath.Join(dir, "out", "compat.json")
	emitCompatibilityReport(report, reportPath, log)

	var decoded CompatibilityReport

	err := json.Unmarshal([]byte(readTestFile(t, reportPath)), &decoded)
	if err != nil || decoded.Engine != report.Engine {
		t.Fatalf("report round-trip: %+v %v", decoded, err)
	}

	blocker := filepath.Join(dir, "blocker")
	writeTestFile(t, blocker, "")
	emitCompatibilityReport(report, filepath.Join(blocker, "compat.json"), log)

	if !strings.Contains(buf.String(), "Could not create compatibility report directory") {
		t.Errorf("mkdir failure not logged: %s", buf.String())
	}

	buf.Reset()
	emitCompatibilityReport(report, filepath.Join(dir, "out"), log)

	if !strings.Contains(buf.String(), "Could not write compatibility report") {
		t.Errorf("write failure not logged: %s", buf.String())
	}
}

func TestResolveExtensionPathAndWorkerExports(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	ext := filepath.Join(root, "cf", "index.ts")
	writeTestFile(t, ext, "export class A {}")

	got, err := resolveExtensionPath(ext, nil)
	if err != nil || got != ext {
		t.Fatalf("absolute path: %q %v", got, err)
	}

	_, err = resolveExtensionPath(filepath.Join(root, "absent.ts"), nil)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing absolute path: %v", err)
	}

	got, err = resolveExtensionPath("cf/index.ts", []string{filepath.Join(root, "other"), root})
	if err != nil || got != ext {
		t.Fatalf("relative path: %q %v", got, err)
	}

	_, err = resolveExtensionPath("cf/absent.ts", []string{root})
	if !errors.Is(err, errExtensionNotFound) {
		t.Fatalf("missing relative path: %v", err)
	}

	if absOrSelf(ext) != ext {
		t.Error("absOrSelf changed an absolute path")
	}

	metaPath := filepath.Join(root, "meta.json")
	writeTestFile(t, metaPath, `{"outputs":{"out/worker.mjs":{"exports":["default","MyDO"]},"x.map":{}}}`)

	exports, err := workerExports(metaPath)
	if err != nil || len(exports) != 2 || exports[1] != "MyDO" {
		t.Fatalf("workerExports: %v %v", exports, err)
	}

	writeTestFile(t, metaPath, `{"outputs":{}}`)

	exports, err = workerExports(metaPath)
	if err != nil || exports != nil {
		t.Fatalf("no worker output: %v %v", exports, err)
	}

	writeTestFile(t, metaPath, `{`)

	_, err = workerExports(metaPath)
	if err == nil || !strings.Contains(err.Error(), "parse esbuild metafile") {
		t.Fatalf("malformed metafile: %v", err)
	}

	_, err = workerExports(filepath.Join(root, "absent.json"))
	if err == nil || !strings.Contains(err.Error(), "read esbuild metafile") {
		t.Fatalf("missing metafile: %v", err)
	}
}

func TestResolveRouterDevOnly(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	nodeModules := filepath.Join(root, "node_modules")
	libDir := filepath.Join(nodeModules, "next", "dist", "server", "lib")
	importer := filepath.Join(libDir, "router-server.js")
	present := filepath.Join(libDir, "router-utils", "setup-dev-bundler.js")

	tracker := newCompatibilityTracker()
	nodePaths := []string{nodeModules}

	// Missing from the standalone build, imported by Next.js: stubbed.
	got := resolveRouterDevOnly("../../lib/upgrade/nudge", importer, libDir, nodePaths, tracker)
	if got.Namespace != trimStubNamespace {
		t.Errorf("missing dev-only module must be stubbed: %+v", got)
	}

	got = resolveRouterDevOnly("next/dist/compiled/browserslist", importer, libDir, nodePaths, tracker)
	if got.Namespace != trimStubNamespace {
		t.Errorf("missing browserslist must be stubbed: %+v", got)
	}

	// Present on disk: deferred to esbuild's own resolution.
	writeTestFile(t, present, "// dev bundler")

	got = resolveRouterDevOnly("./router-utils/setup-dev-bundler", importer, libDir, nodePaths, tracker)
	if got.Path != "" || got.Namespace != "" {
		t.Errorf("present module must resolve normally: %+v", got)
	}

	// Same specifier from application code: never stubbed.
	appImporter := filepath.Join(root, "src", "lib", "x.js")

	got = resolveRouterDevOnly("./dev/next-dev-server", appImporter, filepath.Dir(appImporter), nodePaths, tracker)
	if got.Path != "" || got.Namespace != "" {
		t.Errorf("app importer must not be stubbed: %+v", got)
	}

	if trimmed := tracker.snapshot().trimmed; len(trimmed) != 2 {
		t.Errorf("trimmed = %+v", trimmed)
	}
}

func TestNextServerModuleShimRouterLayer(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]string{
		"/x/node_modules/next/dist/build/next-config-ts/require-hook.js": configTSRequireHookShimJS,
		"/x/node_modules/next/dist/server/serve-static.js":               serveStaticShimJS,
	} {
		if src, ok := nextServerModuleShim(path); !ok || src != want {
			t.Errorf("shim for %s not selected", path)
		}
	}
}

// TestRouterLayerShimsRunInNode executes the serve-static and next.config.ts
// require-hook shims: the mime helpers answer from their table, serveStatic
// rejects with ENOENT without the driver and otherwise delegates to
// the runtime's serveStatic, and the require hook
// loads without touching require.extensions.
func TestRouterLayerShimsRunInNode(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "serve-static.js"), serveStaticShimJS)
	writeTestFile(t, filepath.Join(dir, "require-hook.js"), configTSRequireHookShimJS)

	script := `
const s = require("./serve-static.js");
const h = require("./require-hook.js");
const fail = (m) => { console.error(m); process.exit(1); };
if (s.getContentType("avif") !== "image/avif") fail("avif");
if (s.getContentType("PNG") !== "image/png") fail("png");
if (s.getContentType("nope") !== null) fail("unknown type");
if (s.getExtension("image/jpeg") !== "jpeg") fail("jpeg");
if (s.getExtension("text/html; charset=utf-8") !== "html") fail("html");
try { h.registerHook(); fail("registerHook must throw"); } catch (e) { if (!/next.config.ts/.test(e.message)) fail(e.message); }
s.serveStatic().then(() => fail("serveStatic must reject"), async (e) => {
  if (e.code !== "ENOENT") fail("code " + e.code);
  // With the driver installed, serveStatic hands the request to the runtime's
  // send-compatible implementation, with the shim's Content-Type table.
  globalThis.__nextdeployServeStatic = (req, res, p, o, ct) => Promise.resolve([req, res, p, o.root, ct("txt")]);
  const got = await s.serveStatic("req", "res", "/robots.txt", { root: "/public" });
  if (got.join("|") !== "req|res|/robots.txt|/public|text/plain") fail("delegation " + got.join("|"));
  console.log("OK");
});
`
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script) // #nosec G204
	cmd.Dir = dir

	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("shim run failed: %v\n%s", err, out)
	}
}
