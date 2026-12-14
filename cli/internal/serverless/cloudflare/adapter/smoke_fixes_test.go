package adapter

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"
)

// bundleAndRunInNode bundles entry (CommonJS source) with plugins, the way the
// Worker build does, and runs the bundle in node. It returns node's combined
// output and whether node exited 0.
func bundleAndRunInNode(t *testing.T, entry string, plugins ...api.Plugin) (string, bool) {
	t.Helper()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	dir := t.TempDir()
	entryPath := filepath.Join(dir, "entry.js")
	outPath := filepath.Join(dir, "out.mjs")

	writeTestFile(t, entryPath, entry)

	result := api.Build(api.BuildOptions{
		EntryPoints:   []string{entryPath},
		Bundle:        true,
		Platform:      api.PlatformNode,
		Format:        api.FormatESModule,
		Outfile:       outPath,
		Write:         true,
		AbsWorkingDir: dir,
		Plugins:       plugins,
		LogLevel:      api.LogLevelSilent,
	})
	if len(result.Errors) > 0 {
		t.Fatalf("esbuild: %+v", result.Errors)
	}

	cmd := exec.CommandContext(t.Context(), nodeBin, outPath) // #nosec G204 -- test-only, fixed binary.
	cmd.Dir = dir
	out, runErr := cmd.CombinedOutput()

	return string(out), runErr == nil
}

// Smoke repro (Next 16.5.1): config-shared.js calls
// _os.default.availableParallelism() when router-server loads. The bundled
// node:os stub returned a chainable proxy for it, so every request on the
// deployed Worker was a 500 "Cannot convert object to primitive value".
// The os stub applies before compatibility_date 2025-09-15, when workerd
// ships node:os.
func TestBundledOSStubAnswersAvailableParallelism(t *testing.T) {
	t.Parallel()

	entry := `
const _os = { default: require("os") };
const workers = Math.max(1, _os.default.availableParallelism() - 1);
const cpus = _os.default.cpus().length;
let named = "";
try { _os.default.someFutureApi(); } catch (e) { named = e.message; }
console.log(JSON.stringify({ workers, cpus, named, home: require("node:os").homedir() }));
`

	out, ok := bundleAndRunInNode(t, entry, nodeBuiltinsPlugin(newCompatibilityTracker(), workerNodeSupport{date: "2025-09-14", flags: nil}))
	if !ok {
		t.Fatalf("bundle failed in node:\n%s", out)
	}

	for _, want := range []string{
		`"workers":1`, `"cpus":1`, `"home":"/"`,
		`os.someFutureApi() is not available in Cloudflare Workers`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output %s lacks %s", out, want)
		}
	}
}

// Every other stubbed built-in names itself when a stubbed value is used as a
// number or string, instead of V8's "Cannot convert object to primitive value".
func TestBundledNodeStubNamesItsModule(t *testing.T) {
	t.Parallel()

	entry := `
const vm = require("vm");
try { console.log(1 + vm.someValue()); } catch (e) { console.log(e.message); }
`

	out, ok := bundleAndRunInNode(t, entry, nodeBuiltinsPlugin(newCompatibilityTracker(), newWorkerNodeSupport(nil)))
	if !ok {
		t.Fatalf("bundle failed in node:\n%s", out)
	}

	if !strings.Contains(out, "node:vm is not available in Cloudflare Workers") {
		t.Errorf("stub error does not name node:vm: %s", out)
	}
}

// Smoke repro (Next 16.5.1): next-server.js requires
// ./lib/native-route.external (route.go / proxy.go), which standalone tracing
// leaves out, so esbuild failed with `Could not resolve
// "./lib/native-route.external"` and nothing deployed.
func TestNativeRouteRuntimeIsStubbedWithAClearError(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	root := t.TempDir()
	serverDir := filepath.Join(root, "node_modules", "next", "dist", "server")
	writeTestFile(t, filepath.Join(serverDir, "next-server.js"), `
exports.invokeGoRoute = () => {
  const { NativeRouteManager } = require('./lib/native-route.external');
  return new NativeRouteManager("/.next", false);
};
`)
	entry := filepath.Join(root, "entry.js")
	writeTestFile(t, entry, `
const s = require("./node_modules/next/dist/server/next-server.js");
try { s.invokeGoRoute(); console.log("NO ERROR"); } catch (e) { console.log(e.message); }
`)

	tracker := newCompatibilityTracker()
	out := filepath.Join(root, "out.mjs")

	result := api.Build(api.BuildOptions{
		EntryPoints: []string{entry}, Bundle: true, Platform: api.PlatformNode, Format: api.FormatESModule,
		Outfile: out, Write: true, AbsWorkingDir: root, LogLevel: api.LogLevelSilent,
		Plugins: []api.Plugin{nextServerTrimPlugin(filepath.Join(root, "runtime"), nil, tracker)},
	})
	if len(result.Errors) > 0 {
		t.Fatalf("esbuild could not bundle next-server.js: %+v", result.Errors)
	}

	cmd := exec.CommandContext(t.Context(), nodeBin, out) // #nosec G204 -- test-only, fixed binary.

	got, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("node: %v\n%s", runErr, got)
	}

	if !strings.Contains(string(got), "Cloudflare Workers cannot start") {
		t.Errorf("reaching a Go route must fail with a clear error, got %s", got)
	}

	if trimmed := tracker.snapshot().trimmed; len(trimmed) != 1 {
		t.Errorf("the stubbed native-route runtime must be reported as trimmed: %+v", trimmed)
	}

	// The same specifier from application code is not intercepted.
	if res := resolveNativeRoute("./lib/native-route.external", filepath.Join(root, "src", "x.js"), tracker); res.Namespace != "" {
		t.Errorf("app importer must resolve normally: %+v", res)
	}
}

// Smoke repro (Next 16.x Turbopack): NextNodeServer runs an Edge middleware.ts
// through next/dist/server/web/sandbox, whose edge-runtime VM the bundle
// trims, so the middleware never ran. The shim hands run() to the runtime's
// edge sandbox, and rejects (never skips) when that is not installed.
func TestEdgeSandboxShimDelegatesOrRejects(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	if src, ok := nextServerModuleShim("/x/node_modules/next/dist/server/web/sandbox/index.js"); !ok || src != edgeSandboxShimJS {
		t.Fatal("web/sandbox/index.js is not shimmed")
	}

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "sandbox.js"), edgeSandboxShimJS)

	script := `
const s = require("./sandbox.js");
const fail = (m) => { console.error(m); process.exit(1); };
s.clearModuleContext();
try { s.getRuntimeContext(); fail("getRuntimeContext must throw"); } catch (e) { if (!/not available/.test(e.message)) fail(e.message); }
s.run({ name: "middleware" }).then(() => fail("run must reject without the driver"), async (e) => {
  if (!/middleware cannot run/.test(e.message)) fail(e.message);
  globalThis.__nextdeployEdgeSandbox = (p) => Promise.resolve("ran " + p.name);
  if ((await s.run({ name: "middleware" })) !== "ran middleware") fail("delegation");
  console.log("OK");
});
`
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script) // #nosec G204 -- test-only, fixed binary.
	cmd.Dir = dir

	out, runErr := cmd.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("edge sandbox shim: %v\n%s", runErr, out)
	}
}
