package nextcompile

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The fixtures under testdata/fixtures/middleware-builds are the
// server/middleware-manifest.json and server/functions-config-manifest.json
// of real `next build` runs (Next 16.0.10, 16.4.6 and 16.5.1; Turbopack and
// --webpack; an Edge middleware.ts and a proxy.ts), with the env values
// replaced by "fixture". Turbopack compiles an Edge middleware.ts to
// server/edge/chunks/* and never writes server/middleware.js.
const middlewareFixturesDir = "testdata/fixtures/middleware-builds"

// stageMiddlewareFixture builds a standalone tree from a fixture: its two
// manifests, a placeholder for every file the manifests list, and a page.
// skip names listed files to leave out.
func stageMiddlewareFixture(t *testing.T, fixture string, skip ...string) string {
	t.Helper()

	standalone := t.TempDir()
	server := filepath.Join(standalone, ".next", "server")

	for _, name := range []string{edgeMiddlewareManifestName, functionsConfigManifestName} {
		data, err := os.ReadFile(filepath.Join(middlewareFixturesDir, fixture, "server", name)) // #nosec G304 -- test fixture
		if err != nil {
			t.Fatalf("read fixture %s/%s: %v", fixture, name, err)
		}

		writeFile(t, filepath.Join(server, name), string(data))
	}

	build, err := DetectMiddlewareBuild(standalone, ".next")
	if err != nil {
		t.Fatalf("detect %s: %v", fixture, err)
	}

	for _, file := range build.Files {
		if slices.Contains(skip, file) {
			continue
		}

		// The manifest names the files; keep them inside the staged tree.
		rel := filepath.Clean(filepath.FromSlash(file))
		if !filepath.IsLocal(rel) {
			t.Fatalf("fixture %s lists a file outside the build: %q", fixture, file)
		}

		writeFile(t, filepath.Join(standalone, ".next", rel), "// placeholder for "+file)
	}

	writeFile(t, filepath.Join(standalone, "package.json"),
		`{"name":"mw-app","dependencies":{"next":"16.5.1","react":"19.3.1"}}`)
	writeFile(t, filepath.Join(server, "app", "page.js"), `export default function Home(){ return "home" }`)

	return standalone
}

func TestDetectMiddlewareBuildReadsNextsManifests(t *testing.T) {
	t.Parallel()

	turbopackEdge := map[string][]string{
		"16.0.10": {
			"server/edge/chunks/edge-wrapper_0b0266f1.js",
			"server/edge/chunks/[root-of-the-server]__db54bf8a._.js",
			"server/edge/chunks/turbopack-edge-wrapper_5b67d8fb.js",
		},
		"16.4.6": {
			"server/edge/chunks/node_modules_next_dist_esm_build_templates_edge-wrapper_0h-u1c1sve-7_.js",
			"server/edge/chunks/[root-of-the-server]__0ns4mr-xgqen9._.js",
			"server/edge/chunks/turbopack-node_modules_next_dist_esm_build_templates_edge-wrapper_1zwm8yfsvxzxn.js",
		},
	}
	turbopackEdge["16.5.1"] = turbopackEdge["16.4.6"]

	for _, version := range []string{"16.0.10", "16.4.6", "16.5.1"} {
		cases := []struct {
			fixture string
			want    MiddlewareBuild
		}{
			{fixture: "next" + version + "-turbopack-edge-middleware", want: MiddlewareBuild{
				Runtime: MiddlewareEdge, Name: "middleware", Files: turbopackEdge[version], Wasm: 0, Assets: 0,
			}},
			{fixture: "next" + version + "-webpack-edge-middleware", want: MiddlewareBuild{
				Runtime: MiddlewareEdge, Name: "middleware",
				Files: []string{"server/edge-runtime-webpack.js", "server/middleware.js"}, Wasm: 0, Assets: 0,
			}},
			{fixture: "next" + version + "-turbopack-proxy", want: MiddlewareBuild{
				Runtime: MiddlewareNode, Name: "", Files: []string{"server/middleware.js"}, Wasm: 0, Assets: 0,
			}},
			{fixture: "next" + version + "-webpack-proxy", want: MiddlewareBuild{
				Runtime: MiddlewareNode, Name: "", Files: []string{"server/middleware.js"}, Wasm: 0, Assets: 0,
			}},
		}
		for _, testCase := range cases {
			got, err := DetectMiddlewareBuild(filepath.Join(middlewareFixturesDir, testCase.fixture), ".")
			if err != nil {
				t.Errorf("%s: %v", testCase.fixture, err)

				continue
			}

			if got.Runtime != testCase.want.Runtime || got.Name != testCase.want.Name ||
				!slices.Equal(got.Files, testCase.want.Files) {
				t.Errorf("%s: got %+v, want %+v", testCase.fixture, got, testCase.want)
			}
		}
	}
}

// compileMiddlewareFixture runs Compile for the nextserver engine over a
// staged fixture.
func compileMiddlewareFixture(t *testing.T, standalone string, payload *Payload) (*CompiledBundle, error) {
	t.Helper()

	opts := compilerTestOpts(standalone, filepath.Join(standalone, "out"), payload, TargetCloudflareWorker)
	opts.Engine = EngineNextServer

	return Compile(context.Background(), opts)
}

// compiledFeatures reads the features from the emitted manifest.json.
func compiledFeatures(t *testing.T, bundle *CompiledBundle) ManifestFeatures {
	t.Helper()

	data, err := os.ReadFile(bundle.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}

	var manifest Manifest

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		t.Fatal(err)
	}

	return manifest.Features
}

// Smoke repro: a Next 16.5.1 Turbopack app with an Edge middleware.ts
// compiled with `Features: middleware:off`, because only server/middleware.js
// counted as middleware and Turbopack never writes it. The same holds for
// 16.0.10 and 16.4.6 Turbopack builds.
func TestCompileTurbopackEdgeMiddlewareIsDetected(t *testing.T) {
	t.Parallel()

	for _, fixture := range []string{
		"next16.0.10-turbopack-edge-middleware",
		"next16.4.6-turbopack-edge-middleware",
		"next16.5.1-turbopack-edge-middleware",
		"next16.5.1-turbopack-proxy",
	} {
		standalone := stageMiddlewareFixture(t, fixture)
		payload := compilerTestPayload("mw-app", true, new(RouteInfo))

		bundle, err := compileMiddlewareFixture(t, standalone, &payload)
		if err != nil {
			t.Fatalf("%s: compile: %v", fixture, err)
		}

		if !compiledFeatures(t, bundle).Middleware {
			t.Errorf("%s: Features.Middleware = false; the middleware would be reported (and fast-pathed) as absent",
				fixture)
		}
	}
}

func TestCompileProxyTSCountsAsProxy(t *testing.T) {
	t.Parallel()

	standalone := stageMiddlewareFixture(t, "next16.5.1-turbopack-proxy")
	payload := compilerTestPayload("mw-app", true, new(RouteInfo))
	payload.Proxy = &MiddlewareConfig{Path: "proxy.ts", Matchers: nil, Runtime: "nodejs"}

	bundle, err := compileMiddlewareFixture(t, standalone, &payload)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	if features := compiledFeatures(t, bundle); !features.Proxy {
		t.Errorf("features = %+v, want proxy on", features)
	}
}

func TestCompileFailsWhenTheMiddlewareCannotBeLoaded(t *testing.T) {
	t.Parallel()

	payload := compilerTestPayload("mw-app", true, new(RouteInfo))

	missing := stageMiddlewareFixture(t, "next16.5.1-turbopack-edge-middleware",
		"server/edge/chunks/[root-of-the-server]__0ns4mr-xgqen9._.js")

	_, err := compileMiddlewareFixture(t, missing, &payload)
	if !errors.Is(err, ErrMiddlewareNotLoadable) || !strings.Contains(err.Error(), "root-of-the-server") {
		t.Errorf("a listed chunk missing from the build must fail the build, got %v", err)
	}

	noNodeModule := stageMiddlewareFixture(t, "next16.5.1-turbopack-proxy", "server/middleware.js")

	_, err = compileMiddlewareFixture(t, noNodeModule, &payload)
	if !errors.Is(err, ErrMiddlewareNotLoadable) {
		t.Errorf("a proxy without server/middleware.js must fail the build, got %v", err)
	}

	// The app has a middleware.ts but Next's manifests list none.
	empty := stageMiddlewareFixture(t, "next16.5.1-turbopack-edge-middleware")
	writeFile(t, filepath.Join(empty, ".next", "server", edgeMiddlewareManifestName), `{"version":3,"middleware":{}}`)

	withSource := payload
	withSource.Middleware = &MiddlewareConfig{Path: "/app/middleware.ts", Matchers: nil, Runtime: ""}

	_, err = compileMiddlewareFixture(t, empty, &withSource)
	if !errors.Is(err, ErrMiddlewareNotLoadable) || !strings.Contains(err.Error(), "/app/middleware.ts") {
		t.Errorf("a middleware.ts the manifests do not list must fail the build, got %v", err)
	}

	// An unreadable manifest is not "no middleware".
	broken := stageMiddlewareFixture(t, "next16.5.1-turbopack-edge-middleware")
	writeFile(t, filepath.Join(broken, ".next", "server", edgeMiddlewareManifestName), `{not json`)

	_, err = compileMiddlewareFixture(t, broken, &payload)
	if !errors.Is(err, ErrMiddlewareNotLoadable) {
		t.Errorf("an unparsable middleware manifest must fail the build, got %v", err)
	}
}

func TestVerifyLoadableRefusesWhatTheSandboxCannotRun(t *testing.T) {
	t.Parallel()

	standalone := stageMiddlewareFixture(t, "next16.5.1-turbopack-edge-middleware")
	manifestPath := filepath.Join(standalone, ".next", "server", edgeMiddlewareManifestName)

	var manifest map[string]any

	data, err := os.ReadFile(manifestPath) // #nosec G304 -- test fixture
	if err != nil {
		t.Fatal(err)
	}

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		t.Fatal(err)
	}

	entry, ok := manifest["middleware"].(map[string]any)["/"].(map[string]any)
	if !ok {
		t.Fatal("fixture has no root middleware")
	}

	entry["wasm"] = []any{map[string]any{"name": "wasm_x", "filePath": "server/edge/chunks/x.wasm"}}

	out, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, manifestPath, string(out))

	build, err := DetectMiddlewareBuild(standalone, "")
	if err != nil {
		t.Fatal(err)
	}

	err = build.VerifyLoadable(standalone, "")
	if !errors.Is(err, ErrMiddlewareNotLoadable) || !strings.Contains(err.Error(), "WebAssembly") {
		t.Errorf("a wasm-binding middleware must be refused, got %v", err)
	}

	goProxy := MiddlewareBuild{Runtime: MiddlewareGo, Name: "", Files: nil, Wasm: 0, Assets: 0}

	err = goProxy.VerifyLoadable(standalone, "")
	if !errors.Is(err, ErrMiddlewareNotLoadable) {
		t.Errorf("proxy.go must be refused, got %v", err)
	}

	outside := MiddlewareBuild{Runtime: MiddlewareNode, Name: "", Files: []string{"../secrets.js"}, Wasm: 0, Assets: 0}

	err = outside.VerifyLoadable(standalone, "")
	if !errors.Is(err, ErrMiddlewareNotLoadable) {
		t.Errorf("a file outside server/ must be refused, got %v", err)
	}

	none := MiddlewareBuild{Runtime: MiddlewareNone, Name: "", Files: nil, Wasm: 0, Assets: 0}

	err = none.VerifyLoadable(standalone, "")
	if err != nil {
		t.Errorf("no middleware: %v", err)
	}

	unknown := MiddlewareBuild{Runtime: "wasm", Name: "", Files: nil, Wasm: 0, Assets: 0}
	if !errors.Is(unknown.VerifyLoadable(standalone, ""), ErrMiddlewareNotLoadable) {
		t.Error("an unknown runtime must be refused")
	}
}

func TestDetectMiddlewareBuildGoProxyAndNoManifests(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	build, err := DetectMiddlewareBuild(dir, "")
	if err != nil || build.Present() {
		t.Errorf("no manifests: %+v, %v", build, err)
	}

	writeFile(t, filepath.Join(dir, ".next", "server", functionsConfigManifestName),
		`{"version":1,"functions":{"/_middleware":{"runtime":"go"}}}`)

	build, err = DetectMiddlewareBuild(dir, "")
	if err != nil || build.Runtime != MiddlewareGo {
		t.Errorf("proxy.go: %+v, %v", build, err)
	}

	writeFile(t, filepath.Join(dir, ".next", "server", edgeMiddlewareManifestName),
		`{"version":3,"middleware":{"/":{"name":"","files":[]}}}`)

	_, err = DetectMiddlewareBuild(dir, "")
	if !errors.Is(err, ErrMiddlewareNotLoadable) {
		t.Errorf("an entry without name or files must be an error, got %v", err)
	}
}
