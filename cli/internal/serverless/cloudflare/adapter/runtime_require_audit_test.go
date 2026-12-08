package adapter

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// runtimeMetafile is an esbuild metafile whose only Next runtime input is
// pages-turbo.runtime.prod.js with the given imports JSON.
func runtimeMetafile(input, imports string) string {
	return `{"inputs":{
		"node_modules/next/dist/server/next-server.js":{"imports":[{"path":"@next/safe-image-optimization","external":true}]},
		"` + input + `":{"imports":` + imports + `}
	}}`
}

func TestAuditNextRuntimeRequires(t *testing.T) {
	const pagesTurbo = "node_modules/next/dist/compiled/next-server/pages-turbo.runtime.prod.js"

	tests := []struct {
		name      string
		input     string
		imports   string
		externals []string
		wantErr   []string // Substrings; nil means the audit passes.
	}{
		{
			name:  "bundled requires, builtins and known exceptions pass",
			input: pagesTurbo,
			imports: `[
				{"path":"node_modules/react-dom/server.edge.js","kind":"require-call"},
				{"path":"node:crypto","kind":"require-call","external":true},
				{"path":"cloudflare:sockets","kind":"require-call","external":true},
				{"path":"critters","kind":"require-call","external":true},
				{"path":"next-trim-stub:next/dist/build/adapter/setup-node-env.external.js","kind":"require-call"}
			]`,
			externals: nil,
			wantErr:   nil,
		},
		{
			// The shipped bug: react-dom/server.edge left external in the
			// Pages runtime threw "Dynamic require ... is not supported".
			name:    "external react-dom/server.edge in the pages runtime fails",
			input:   pagesTurbo,
			imports: `[{"path":"react-dom/server.edge","kind":"require-call","external":true}]`,
			wantErr: []string{
				`next/dist/compiled/next-server/pages-turbo.runtime.prod.js: require("react-dom/server.edge") is left external`,
			},
			externals: nil,
		},
		{
			name:      "webpack pages runtime at an absolute path is audited too",
			input:     "/tmp/app/node_modules/next/dist/compiled/next-server/pages.runtime.prod.js",
			imports:   `[{"path":"styled-jsx","kind":"require-call","external":true}]`,
			wantErr:   []string{`next/dist/compiled/next-server/pages.runtime.prod.js: require("styled-jsx") is left external`},
			externals: nil,
		},
		{
			name:      "an unknown trim stub inside a runtime fails",
			input:     pagesTurbo,
			imports:   `[{"path":"next-trim-stub:react-dom/static","kind":"require-call"}]`,
			wantErr:   []string{`require("react-dom/static") is replaced by an empty stub`},
			externals: nil,
		},
		{
			name:      "an app's own bundle.external entry is its choice",
			input:     pagesTurbo,
			imports:   `[{"path":"react-dom/server.edge","kind":"require-call","external":true}]`,
			externals: []string{"react-dom/server.edge"},
			wantErr:   nil,
		},
		{
			name:      "non-runtime Next files are not audited",
			input:     "node_modules/next/dist/server/image-optimizer/nsio.js",
			imports:   `[{"path":"@next/safe-image-optimization","kind":"require-call","external":true}]`,
			externals: nil,
			wantErr:   nil,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := auditNextRuntimeRequires(runtimeMetafile(testCase.input, testCase.imports), testCase.externals)
			if testCase.wantErr == nil {
				if err != nil {
					t.Fatalf("audit failed: %v", err)
				}

				return
			}

			if !errors.Is(err, errUnresolvableRuntimeRequire) {
				t.Fatalf("err = %v, want errUnresolvableRuntimeRequire", err)
			}

			for _, want := range testCase.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestAuditNextRuntimeRequires_ReportsEachRequireOnce(t *testing.T) {
	meta := `{"inputs":{
		"node_modules/next/dist/compiled/next-server/pages-turbo.runtime.prod.js":{"imports":[
			{"path":"react-dom/server.edge","external":true},{"path":"react-dom/server.edge","external":true},
			{"path":"styled-jsx","external":true}]}
	}}`

	err := auditNextRuntimeRequires(meta, nil)
	if err == nil {
		t.Fatal("audit passed, want two problems")
	}

	if got := strings.Count(err.Error(), "react-dom/server.edge"); got != 1 {
		t.Errorf("react-dom/server.edge reported %d times, want 1:\n%v", got, err)
	}

	if !strings.Contains(err.Error(), "styled-jsx") {
		t.Errorf("styled-jsx missing from %v", err)
	}
}

func TestAuditNextRuntimeRequires_RejectsBadMetafile(t *testing.T) {
	err := auditNextRuntimeRequires("{", nil)
	if err == nil || !strings.Contains(err.Error(), "decode esbuild metafile") {
		t.Fatalf("err = %v, want a decode error", err)
	}
}

func TestWorkerExternals_ReactDOMServerEdgeOnlyExternalInLegacy(t *testing.T) {
	if slices.Contains(workerExternals(nil), "react-dom/server.edge") {
		t.Error("react-dom/server.edge is external for the nextserver engine; its Pages runtime needs it bundled")
	}

	if !slices.Contains(legacyOnlyExternalPackages(), "react-dom/server.edge") {
		t.Error("legacy engine lost its react-dom/server.edge external")
	}
}

// TestBuildWorkerBundle_NextServerPagesRuntimeLoads bundles a Turbopack tree
// whose page loads Next's Pages runtime, which requires react-dom/server.edge
// (as pages-turbo.runtime.prod.js does in Next 16.0–16.5), and runs the
// Worker. Before the fix the require was left external and loading the
// runtime threw "Dynamic require of "react-dom/server.edge" is not
// supported": every Pages Router render, /404, /500 and the error page
// answered 500. It also checks the entry gives router-server a port, so an
// error page rendered for a request (a listed dotfile's 400) can parse its
// initURL.
func TestBuildWorkerBundle_NextServerPagesRuntimeLoads(t *testing.T) {
	dir := t.TempDir()

	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"pages-runtime-e2e","dependencies":{"next":"16.5.1"}}`)
	writeTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), `pages-runtime-1`)
	writeTestFile(t, filepath.Join(dir, ".next", "routes-manifest.json"), `{"version":3,"basePath":""}`)
	writeTestFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{}}`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "[turbopack]_runtime.js"),
		`exports.externalRequire = function(id) { return require(id); };`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "pages", "ppage.js"), `
const runtime = require("next/dist/compiled/next-server/pages-turbo.runtime.prod.js");
exports.render = function() { return runtime.renderToHTML(); };
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "compiled", "next-server",
		"pages-turbo.runtime.prod.js"), `
const edge = require("react-dom/server.edge");
let optimizeCss = null;
try { optimizeCss = require("critters"); } catch {}
exports.renderToHTML = function() { return edge.renderToString() + (optimizeCss ? "+critters" : ""); };
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "react-dom", "package.json"),
		`{"name":"react-dom","exports":{"./server.edge":"./server.edge.js"}}`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "react-dom", "server.edge.js"),
		`exports.renderToString = function() { return "<main>PAGES-RUNTIME-OK</main>"; };`)
	// router-server builds initURL the way Next's resolve-routes does, and
	// /_error reads it the way the Pages Router's _error.getInitialProps
	// does (new URL(initURL).hostname): a relative initURL (port 0) threw
	// "Invalid URL" and the error page answered a bare 500.
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "lib", "router-server.js"), `
const NextNodeServer = require("../next-server.js");
exports.initialize = async function initialize(opts) {
  const server = new NextNodeServer();
  const handler = server.getRequestHandler();
  return {
    requestHandler: (req, res) => {
      const protocol = req.socket.encrypted ? "https" : "http";
      req.initURL = opts.port ? protocol + "://" + (opts.hostname || "localhost") + ":" + opts.port + req.url : req.url;
      return handler(req, res);
    },
  };
};
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "next-server.js"), `
class NextNodeServer {
  getRequestHandler() {
    return async (req, res) => {
      if (req.url === "/.env") {
        res.statusCode = 400;
        res.setHeader("content-type", "text/html");
        res.end("<h1>400 on " + new URL(req.initURL).hostname + "</h1>");
        return;
      }
      const page = require("../../../../.next/server/pages/ppage.js");
      res.statusCode = 200;
      res.setHeader("content-type", "text/html");
      res.end(page.render());
    };
  }
}
module.exports = NextNodeServer;
`)

	workerOut, err := BuildWorkerBundle(context.Background(), dir, newStandaloneMeta("pages-runtime-e2e", "pages-runtime-1"),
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
for (const p of ["/ppage", "/.env"]) {
  const res = await worker.fetch(new Request("https://app.example.com" + p), {}, { waitUntil() {} });
  console.log("STATUS", res.status, await res.text());
}
`

	out, err := exec.CommandContext(t.Context(), nodeBin, "--input-type=module", "-e", script).CombinedOutput() // #nosec G204
	if err != nil {
		t.Fatalf("executing worker.mjs failed: %v\n%s", err, out)
	}

	if !strings.Contains(string(out), "STATUS 200 <main>PAGES-RUNTIME-OK</main>") {
		t.Errorf("Pages runtime did not render:\n%s", out)
	}

	if !strings.Contains(string(out), "STATUS 400 <h1>400 on localhost</h1>") {
		t.Errorf("error page could not read an absolute initURL:\n%s", out)
	}
}
