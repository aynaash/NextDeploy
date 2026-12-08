package adapter

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNextServerModuleShim_RawBody(t *testing.T) {
	t.Parallel()

	src, ok := nextServerModuleShim("/x/node_modules/next/dist/compiled/raw-body/index.js")
	if !ok || src != rawBodyShimJS {
		t.Fatal("raw-body shim not selected for next/dist/compiled/raw-body/index.js")
	}

	if _, ok = nextServerModuleShim("/x/node_modules/raw-body/index.js"); ok {
		t.Error("an app's own raw-body must not be replaced")
	}
}

// TestRawBodyShimRunsWithoutCodegen runs the raw-body shim under Node with
// code generation from strings disallowed, as in workerd (where the compiled
// raw-body's depd threw on load and pages/api answered 400 "Invalid body"):
// it loads, delegates to globalThis.__nextdeployRawBody in both the promise
// and the callback form, and without the driver fails the read loudly.
func TestRawBodyShimRunsWithoutCodegen(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "raw-body.js"), rawBodyShimJS)

	script := `
const getRawBody = require("./raw-body.js");
const fail = (m) => { console.error(m); process.exit(1); };
try { new Function("return 1"); fail("codegen must be disallowed"); } catch (e) { if (!(e instanceof EvalError)) fail(String(e)); }
(async () => {
  const noDriver = await getRawBody("s", { encoding: "utf-8" }).then(() => "resolved", (e) => e.message);
  if (!/raw-body is not installed/.test(noDriver)) fail("promise without driver: " + noDriver);
  const cbErr = await new Promise((r) => getRawBody("s", (e) => r(e && e.message)));
  if (!/raw-body is not installed/.test(cbErr)) fail("callback without driver: " + cbErr);
  globalThis.__nextdeployRawBody = (stream, options, callback) => {
    if (callback) { callback(null, "cb:" + stream); return undefined; }
    return Promise.resolve(stream + ":" + options.encoding + ":" + options.limit);
  };
  const body = await getRawBody("req", { encoding: "utf-8", limit: "1mb" });
  if (body !== "req:utf-8:1mb") fail("delegation " + body);
  const viaCb = await new Promise((r) => getRawBody("req", {}, (e, b) => r(b)));
  if (viaCb !== "cb:req") fail("callback delegation " + viaCb);
  console.log("OK");
})();
`
	cmd := exec.CommandContext(t.Context(), nodeBin, "--disallow-code-generation-from-strings", "-e", script) // #nosec G204
	cmd.Dir = dir

	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("raw-body shim run failed: %v\n%s", err, out)
	}
}
