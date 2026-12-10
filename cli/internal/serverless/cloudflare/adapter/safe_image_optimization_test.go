package adapter

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// safeImageOptimization is the package Next 16.5 added as a dependency and
// requires (try/catch'd) only under experimental.imgOptSafeMode.
const safeImageOptimization = "@next/safe-image-optimization"

// The runtime audit accepts a Next runtime leaving the package root external,
// and only the root: one of its platform packages left external is still an
// unresolvable require.
func TestAuditNextRuntimeRequires_SafeImageOptimizationRootOnly(t *testing.T) {
	const appPage = "node_modules/next/dist/compiled/next-server/app-page-turbo.runtime.prod.js"

	err := auditNextRuntimeRequires(runtimeMetafile(appPage,
		`[{"path":"`+safeImageOptimization+`","kind":"require-call","external":true}]`), nil)
	if err != nil {
		t.Fatalf("audit rejected the %s root: %v", safeImageOptimization, err)
	}

	err = auditNextRuntimeRequires(runtimeMetafile(appPage,
		`[{"path":"`+safeImageOptimization+`-freebsd-wasm","kind":"require-call","external":true}]`), nil)
	if !errors.Is(err, errUnresolvableRuntimeRequire) {
		t.Errorf("a platform package left external passed the audit: %v", err)
	}
}

// Regression: Next 16.5.1 depends on @next/safe-image-optimization, whose
// dist/wasm.js requires platform packages that are optional and, for
// -wasm32, an optional peer. esbuild followed Next's try/catch'd require into
// it and failed with `Could not resolve "@next/safe-image-optimization-
// freebsd-wasm"`, so no app on Next 16.5+ could compile for Cloudflare. The
// root is now external: esbuild never opens the package, and the Worker's
// require throws inside Next's catch, as it does without the opt-in.
func TestBuildWorkerBundle_LeavesSafeImageOptimizationExternal(t *testing.T) {
	dir := t.TempDir()

	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"sio-e2e","dependencies":{"next":"16.5.1"}}`)
	writeTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), `sio-1`)
	writeTestFile(t, filepath.Join(dir, ".next", "routes-manifest.json"), `{"version":3,"basePath":""}`)
	writeTestFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{}}`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "[turbopack]_runtime.js"),
		`exports.externalRequire = function(id) { return require(id); };`)

	// The package as 0.0.5 ships it: index.js loads wasm.js, which requires
	// platform packages that are not installed.
	sioDir := filepath.Join(dir, "node_modules", "@next", "safe-image-optimization")
	writeTestFile(t, filepath.Join(sioDir, "package.json"),
		`{"name":"@next/safe-image-optimization","main":"dist/index.js"}`)
	writeTestFile(t, filepath.Join(sioDir, "dist", "index.js"), `module.exports = require("./wasm.js");`)
	writeTestFile(t, filepath.Join(sioDir, "dist", "wasm.js"), `
const candidates = [
  () => require("@next/safe-image-optimization-freebsd-wasm"),
  () => require("@next/safe-image-optimization-webcontainers-wasm"),
  () => require("@next/safe-image-optimization-wasm32"),
];
exports.Pool = class Pool { constructor() { candidates[0](); } };
`)

	// Next's nsio.js and the app-page runtime require only the root, inside
	// a try/catch.
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "compiled", "next-server",
		"app-page-turbo.runtime.prod.js"), `
let nsio = "off";
try { require("@next/safe-image-optimization"); nsio = "loaded"; } catch { nsio = "unavailable"; }
exports.render = function() { return "<main>SIO-" + nsio + "</main>"; };
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "lib", "router-server.js"), `
const NextNodeServer = require("../next-server.js");
exports.initialize = async function initialize() {
  const server = new NextNodeServer();
  return { requestHandler: server.getRequestHandler() };
};
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "next-server.js"), `
const runtime = require("../compiled/next-server/app-page-turbo.runtime.prod.js");
class NextNodeServer {
  getRequestHandler() {
    return async (req, res) => {
      res.statusCode = 200;
      res.setHeader("content-type", "text/html");
      res.end(runtime.render());
    };
  }
}
module.exports = NextNodeServer;
`)

	workerOut, err := BuildWorkerBundle(context.Background(), dir, newStandaloneMeta("sio-e2e", "sio-1"),
		nil, shared.PackageLogger("test", "TEST"))
	if err != nil {
		t.Fatalf("BuildWorkerBundle: %v", err)
	}

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH; skipping runtime execution check")
	}

	script := `
import worker from "` + filepath.ToSlash(workerOut) + `";
const res = await worker.fetch(new Request("https://app.example.com/"), {}, { waitUntil() {} });
console.log("STATUS", res.status, await res.text());
`

	out, err := exec.CommandContext(t.Context(), nodeBin, "--input-type=module", "-e", script).CombinedOutput() // #nosec G204
	if err != nil {
		t.Fatalf("executing worker.mjs failed: %v\n%s", err, out)
	}

	if !strings.Contains(string(out), "STATUS 200 <main>SIO-unavailable</main>") {
		t.Errorf("the page did not render with nsio unavailable:\n%s", out)
	}
}
