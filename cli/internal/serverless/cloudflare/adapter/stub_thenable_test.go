package adapter

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestStubsAreNotThenable awaits the trimmed-package stub and a stubbed
// built-in. Both are proxies that returned themselves for every property,
// "then" included, so await called stub.then(resolve, reject), which never
// settled: the request hung instead of going on or failing.
func TestStubsAreNotThenable(t *testing.T) {
	t.Parallel()

	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}

	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "trim.js"), trimStubJS)
	writeTestFile(t, filepath.Join(dir, "child_process.js"), nodeStubSource("child_process"))

	script := `
const settle = (label, value) => Promise.race([
  Promise.resolve(value).then(() => label + " settled", () => label + " settled"),
  new Promise((r) => setTimeout(() => r(label + " HUNG"), 500)),
]);
(async () => {
  const trim = require("./trim.js");
  const cp = require("./child_process.js");
  const got = await Promise.all([
    settle("trim()", trim()),
    settle("trim.default.build()", trim.default.build()),
    settle("child_process.exec()", cp.exec("ls")),
  ]);
  console.log(got.join("\n"));
})();
`
	cmd := exec.CommandContext(t.Context(), nodeBin, "-e", script) // #nosec G204 -- test-only, fixed binary.
	cmd.Dir = dir

	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), "HUNG") || strings.Count(string(out), "settled") != 3 {
		t.Fatalf("awaiting a stub must settle: %v\n%s", err, out)
	}
}
