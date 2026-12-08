package nextcompile

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestCompile_EndToEnd exercises the full pipeline against a synthetic
// standalone tree. It's the load-bearing test — if this passes, every
// phase wires correctly and the output is deployable-shaped.
func TestCompile_EndToEnd(t *testing.T) {
	// The standalone tree sits in its project's dist dir, like `next build`
	// leaves it, so the compile can date the build's prerenders.
	project := t.TempDir()
	dir := filepath.Join(project, ".next", "standalone")
	compiledAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	writeFile(t, filepath.Join(project, ".next", "BUILD_ID"), "e2e-build")
	writeFile(t, filepath.Join(dir, ".next", "BUILD_ID"), "e2e-build")
	writeFile(t, filepath.Join(project, ".next", "server", "app", "page.js"), "x")
	setMtime(t, filepath.Join(project, ".next", "server", "app", "page.js"), compiledAt)

	// Simulated standalone tree: app package.json, a root page, a dynamic
	// blog page, an API route, and a middleware.
	writeFile(t, filepath.Join(dir, "package.json"), `{
		"name": "demo-app",
		"dependencies": { "next": "14.2.3", "react": "18.3.1" }
	}`)
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"),
		`export default function Home(){ return "<h1>home</h1>" }`)
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "blog", "[slug]", "page.js"),
		`export default function Post(){ return "<h1>post</h1>" }`)
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "api", "users", "route.js"),
		`export async function GET(){ return Response.json({ok:true, key: process.env.API_KEY}) }`)
	writeFile(t, filepath.Join(dir, ".next", "server", "middleware.js"),
		`export default function mw(){}`)
	// proxy.ts (Next 15+) lands alongside middleware.js.
	writeFile(t, filepath.Join(dir, ".next", "server", "proxy.js"),
		`export default function proxy(){}`)
	// A Server Components page — scanner must flag usesRSC from content.
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "dashboard", "page.js"),
		`"use client";
import { fn } from "react-server-dom-webpack/client";
export default function Dashboard(){ return null }`)

	// Minimal node_modules fixture so the vendoring phase succeeds. Real
	// builds include react-server-dom-webpack automatically when RSC is on;
	// the SSR layer additionally needs client.edge + react-dom/server.edge.
	writeFile(t, filepath.Join(dir, "node_modules", "react-server-dom-webpack", "package.json"),
		`{"name":"react-server-dom-webpack","version":"18.3.1"}`)
	writeFile(t, filepath.Join(dir, "node_modules", "react-server-dom-webpack", "esm",
		"react-server-dom-webpack-server.edge.production.js"),
		`// vendored stub for test
export function renderToReadableStream(){ return new ReadableStream() }`)
	writeFile(t, filepath.Join(dir, "node_modules", "react-server-dom-webpack", "esm",
		"react-server-dom-webpack-client.edge.production.js"),
		`// vendored stub for test
export function createFromReadableStream(){}`)
	writeFile(t, filepath.Join(dir, "node_modules", "react-dom", "package.json"),
		`{"name":"react-dom","version":"18.3.1"}`)
	writeFile(t, filepath.Join(dir, "node_modules", "react-dom", "esm",
		"react-dom-server.edge.production.js"),
		`// vendored stub for test
export function renderToReadableStream(){ return new ReadableStream() }`)

	// Draft mode's secret lives in prerender-manifest.json.
	writeFile(t, filepath.Join(dir, ".next", "prerender-manifest.json"),
		`{"version":4,"routes":{},"preview":{"previewModeId":"draft-secret"}}`)

	// Next's resolved config: images here beat the evaluated next.config.
	writeFile(t, filepath.Join(dir, ".next", "required-server-files.json"), next16ResolvedImages)

	// Next-emitted Server Action manifest. Two actions across two modules.
	writeFile(t, filepath.Join(dir, ".next", "server", "server-reference-manifest.json"),
		`{
			"node": {
				"7f3a1b": { "workers": { "app/actions/page": "createPost" } },
				"9c2d4e": { "workers": { "app/dashboard/page": "deleteItem" } }
			},
			"edge": {},
			"encryption": { "key": "00" }
		}`)

	outDir := filepath.Join(dir, "build-output")

	routes := RouteInfo{
		StaticRoutes:  []string{"/", "/about"},
		DynamicRoutes: []string{"/blog/[slug]"},
		SSGRoutes:     map[string]string{"/about": "/about.html"},
		SSRRoutes:     nil,
		ISRRoutes:     map[string]string{"/news": "/news.html"},
		ISRDetail: []ISRRoute{
			{Path: "/news", Tags: []string{"news"}, Revalidate: 60},
		},
		APIRoutes:        []string{"/api/users"},
		FallbackRoutes:   nil,
		MiddlewareRoutes: []string{"/"},
		InitialStatus:    nil,
		InitialHeaders:   nil,
	}
	payload := compilerTestPayload("demo-app", true, &routes)

	bundle, err := Compile(context.Background(), compilerTestOpts(dir, outDir, &payload, TargetCloudflareWorker))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	// Sanity on the bundle metadata.
	if bundle.DetectedVersion.Raw != "14.2.3" {
		t.Errorf("next version not detected: %+v", bundle.DetectedVersion)
	}

	if bundle.Stats.RouteCount == 0 {
		t.Error("expected RouteCount > 0")
	}

	if bundle.Stats.ContentHash == "" {
		t.Error("empty ContentHash")
	}

	if bundle.Stats.BundleBytes == 0 {
		t.Error("zero BundleBytes")
	}

	// Every advertised path must exist.
	for name, path := range map[string]string{
		"manifest":       bundle.ManifestPath,
		"dispatch":       bundle.DispatchPath,
		"entry":          bundle.EntryPath,
		"actionManifest": bundle.ActionManifest,
	} {
		_, statErr := os.Stat(path)
		if statErr != nil {
			t.Errorf("%s missing: %v", name, statErr)
		}
	}

	// Manifest is valid JSON and has the right shape.
	data, err := os.ReadFile(bundle.ManifestPath) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	var manifest Manifest

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		t.Fatalf("manifest not valid JSON: %v\n%s", err, data)
	}

	if manifest.SchemaVersion != manifestSchemaVersion {
		t.Errorf("schema version: %s", manifest.SchemaVersion)
	}

	if manifest.ISR.Intervals["/news"] != 60 {
		t.Error("ISR interval missing")
	}

	if manifest.Images == nil || !slices.Equal(manifest.Images.Qualities, []int{75}) ||
		manifest.Images.LocalPatterns == nil || len(manifest.Images.RemotePatterns) != 1 {
		t.Errorf("images: got %+v, want the resolved config from required-server-files.json", manifest.Images)
	}

	if manifest.PrerenderedAt != "2026-12-01T10:00:00Z" {
		t.Errorf("prerenderedAt: got %q, want the build's earliest server chunk", manifest.PrerenderedAt)
	}

	if manifest.PreviewModeID != "draft-secret" {
		t.Errorf("previewModeId: got %q, want it read from prerender-manifest.json", manifest.PreviewModeID)
	}

	// action_manifest.json must include both planted actions.
	actData, err := os.ReadFile(bundle.ActionManifest) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	var actMan ActionManifest

	err = json.Unmarshal(actData, &actMan)
	if err != nil {
		t.Fatalf("action manifest invalid: %v\n%s", err, actData)
	}

	if len(actMan.Actions) != 2 {
		t.Errorf("expected 2 actions, got %d: %+v", len(actMan.Actions), actMan.Actions)
	}

	if actMan.Actions["7f3a1b"].Export != "createPost" {
		t.Errorf("action 7f3a1b wrong: %+v", actMan.Actions["7f3a1b"])
	}

	if bundle.Stats.ActionCount != 2 {
		t.Errorf("stats action count: got %d, want 2", bundle.Stats.ActionCount)
	}

	if !manifest.Features.ServerActions {
		// ServerActions detection depends on scanner seeing "use server" markers,
		// not the manifest alone. Our fixture doesn't plant those, so this
		// assertion would need the page sources to contain "use server".
		// Leaving as a probe — fine if false for this fixture.
		t.Log("features.serverActions is false (page fixtures don't include \"use server\" markers)")
	}

	// dispatch.mjs must have our static + dynamic + middleware entries.
	dispatchSrc, err := os.ReadFile(bundle.DispatchPath) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	dSrc := string(dispatchSrc)
	if !strings.Contains(dSrc, `"/": { kind: "page", usesRSC:`) {
		t.Errorf("missing root entry in dispatch.mjs:\n%s", dSrc)
	}

	if !strings.Contains(dSrc, `"/api/users": { kind: "api", usesRSC:`) {
		t.Error("missing api entry")
	}

	if !strings.Contains(dSrc, `"/blog/[slug]"`) {
		t.Error("missing dynamic entry")
	}

	if !strings.Contains(dSrc, `export const middlewareRef = { compiled:`) {
		t.Error("missing middleware reference")
	}

	if !strings.Contains(dSrc, `export const proxyRef = { compiled:`) {
		t.Error("missing proxy reference")
	}
	// actionLoaders must list a literal import() per action module so esbuild
	// can track the bundle edge.
	if !strings.Contains(dSrc, `"app/actions/page": () => import(`) {
		t.Errorf("missing action loader for app/actions/page:\n%s", dSrc)
	}

	if !strings.Contains(dSrc, `"app/dashboard/page": () => import(`) {
		t.Errorf("missing action loader for app/dashboard/page:\n%s", dSrc)
	}
	// RSC-tagged dashboard page must have usesRSC: true in dispatch.mjs.
	if !strings.Contains(dSrc, `"/dashboard": { kind: "page", usesRSC: true,`) {
		t.Errorf("dashboard not marked usesRSC in dispatch:\n%s", dSrc)
	}

	// Every page entry must carry loadClientManifest + loadLayouts fields.
	if !strings.Contains(dSrc, `loadClientManifest:`) {
		t.Error("loadClientManifest not emitted on entries")
	}

	if !strings.Contains(dSrc, `loadLayouts:`) {
		t.Error("loadLayouts not emitted on entries")
	}

	// Manifest features must reflect what was scanned.
	if !manifest.Features.Middleware {
		t.Error("features.middleware should be true")
	}

	if !manifest.Features.Proxy {
		t.Error("features.proxy should be true")
	}

	if !manifest.Features.RSC {
		t.Error("features.rsc should be true (dashboard page uses it)")
	}

	if !manifest.Features.ISR {
		t.Error("features.isr should be true (ISRRoutes populated)")
	}

	// worker_entry.mjs imports all three artifacts.
	entry, err := os.ReadFile(bundle.EntryPath) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}

	eSrc := string(entry)
	for _, need := range []string{
		`from "./runtime/dispatcher.mjs"`,
		`from "./dispatch.mjs"`,
		`from "./manifest.json"`,
		`from "./action_manifest.json"`,
		`actionLoaders`,
		`actionManifest`,
		`export default {`,
	} {
		if !strings.Contains(eSrc, need) {
			t.Errorf("entry missing %q:\n%s", need, eSrc)
		}
	}

	// Runtime files were extracted alongside.
	runtimeDir := filepath.Join(outDir, "_nextdeploy", "runtime")
	for _, name := range []string{"dispatcher.mjs", "serve.mjs", "route_match.mjs", "errors.mjs"} {
		_, statErr := os.Stat(filepath.Join(runtimeDir, name))
		if statErr != nil {
			t.Errorf("runtime/%s missing: %v", name, statErr)
		}
	}

	// Binding hints include the env ref we planted in the API route.
	sawAPIKey := false

	for _, hint := range bundle.SuggestedBindings {
		if hint.Kind == "secret" && hint.Name == "API_KEY" {
			sawAPIKey = true
		}
	}

	if !sawAPIKey {
		t.Errorf("expected API_KEY binding hint; got %+v", bundle.SuggestedBindings)
	}

	// Vendored RSC runtime must be present after Compile.
	if bundle.VendoredRSC == nil {
		t.Fatal("expected VendoredRSC to be populated")
	}

	if bundle.VendoredRSC.Version != "18.3.1" {
		t.Errorf("vendored version: got %s", bundle.VendoredRSC.Version)
	}

	if bundle.VendoredRSC.BuildKind != "production" {
		t.Errorf("vendored buildKind: got %s", bundle.VendoredRSC.BuildKind)
	}

	vendorTarget := filepath.Join(outDir, "_nextdeploy", "runtime", "vendor",
		"react-server-dom-webpack", "server.edge.mjs")

	_, err = os.Stat(vendorTarget)
	if err != nil {
		t.Errorf("vendored file not on disk: %v", err)
	}
}

func TestCompile_FailsWhenRSCNeedsVendorButPackageMissing(t *testing.T) {
	dir := t.TempDir()

	writeFile(t, filepath.Join(dir, "package.json"), `{
		"name": "rsc-app",
		"dependencies": {"next":"15.5.29","react":"19.0.0"}
	}`)
	// A page that triggers UsesRSC — but no node_modules/react-server-dom-webpack.
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"),
		`"use client"; export default function(){ return null }`)

	routes := compilerTestRoutes([]string{"/"}, nil)
	payload := compilerTestPayload("rsc-app", true, &routes)

	_, err := Compile(context.Background(),
		compilerTestOpts(dir, filepath.Join(dir, "out"), &payload, TargetCloudflareWorker))
	if err == nil {
		t.Fatal("expected Compile to fail when RSC is used but vendor package is missing")
	}

	if !strings.Contains(err.Error(), "react-server-dom-webpack") {
		t.Errorf("error should mention the missing package:\n%v", err)
	}

	if !strings.Contains(err.Error(), "pnpm add") {
		t.Errorf("error should include the actionable fix:\n%v", err)
	}
}

func TestCompile_SkipsVendoringWhenRSCNotUsed(t *testing.T) {
	dir := t.TempDir()

	writeFile(t, filepath.Join(dir, "package.json"),
		`{"name":"plain","dependencies":{"next":"14.2.3","react":"18.3.1"}}`)
	// No "use client", no Server Components — plain API-route-only app.
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "api", "health", "route.js"),
		`export async function GET(){ return Response.json({ok:true}) }`)

	routes := compilerTestRoutes(nil, []string{"/api/health"})
	payload := compilerTestPayload("plain", true, &routes)

	bundle, err := Compile(context.Background(),
		compilerTestOpts(dir, filepath.Join(dir, "out"), &payload, TargetCloudflareWorker))
	if err != nil {
		t.Fatalf("Compile should succeed without vendor when RSC not used: %v", err)
	}

	if bundle.VendoredRSC != nil {
		t.Errorf("expected VendoredRSC nil, got %+v", bundle.VendoredRSC)
	}

	// Verify vendor stub files exist so esbuild doesn't fail on relative imports.
	for _, rel := range []string{
		filepath.Join("_nextdeploy", "runtime", "vendor", "react-server-dom-webpack", "client.edge.mjs"),
		filepath.Join("_nextdeploy", "runtime", "vendor", "react-server-dom-webpack", "server.edge.mjs"),
		filepath.Join("_nextdeploy", "runtime", "vendor", "react-dom", "server.edge.mjs"),
	} {
		_, statErr := os.Stat(filepath.Join(dir, "out", rel))
		if statErr != nil {
			t.Errorf("expected vendor stub %s to exist: %v", rel, statErr)
		}
	}
}

func TestCompile_DeterministicHash(t *testing.T) {
	// Two runs over identical input must produce identical ContentHash.
	// This is the reproducible-build guarantee.
	makeTree := func() (string, Payload) {
		dir := t.TempDir()
		writeRSCFixture(t, dir, "18.3.1")
		writeFile(t, filepath.Join(dir, "node_modules", "react-server-dom-webpack", "esm",
			"react-server-dom-webpack-server.edge.production.js"),
			`// vendored stub for test
export function renderToReadableStream(){ return new ReadableStream() }`)
		writeFile(t, filepath.Join(dir, "package.json"),
			`{"name":"x","dependencies":{"next":"14.2.3","react":"18.3.1"}}`)
		writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"),
			`export default () => "ok"`)

		routes := compilerTestRoutes([]string{"/"}, nil)

		return dir, compilerTestPayload("x", false, &routes)
	}

	dir1, payload1 := makeTree()

	first, err := Compile(context.Background(), compilerTestOpts(dir1, filepath.Join(dir1, "out"), &payload1, ""))
	if err != nil {
		t.Fatal(err)
	}

	dir2, payload2 := makeTree()

	second, err := Compile(context.Background(), compilerTestOpts(dir2, filepath.Join(dir2, "out"), &payload2, ""))
	if err != nil {
		t.Fatal(err)
	}

	if first.Stats.ContentHash != second.Stats.ContentHash {
		t.Errorf("content hash not deterministic: %s vs %s", first.Stats.ContentHash, second.Stats.ContentHash)
	}

	// Compare the generated dispatch + manifest bytes too — those are the
	// content-addressable pieces.
	dispatch1 := readFileForCompilerTest(t, first.DispatchPath)
	dispatch2 := readFileForCompilerTest(t, second.DispatchPath)

	if !bytes.Equal(dispatch1, dispatch2) {
		t.Errorf("dispatch.mjs not deterministic:\n%s\nvs\n%s", dispatch1, dispatch2)
	}

	// Manifest bytes differ only in GeneratedAt (wall clock). Compare all
	// fields except that one.
	norm1 := normalizedManifestJSONForTest(t, first.ManifestPath)
	norm2 := normalizedManifestJSONForTest(t, second.ManifestPath)

	if !bytes.Equal(norm1, norm2) {
		t.Errorf("manifest not deterministic (ignoring GeneratedAt):\n%s\nvs\n%s", norm1, norm2)
	}
}

// readFileForCompilerTest reads path or fails the test.
func readFileForCompilerTest(t *testing.T, path string) []byte {
	t.Helper()

	data, err := os.ReadFile(path) // #nosec G304 -- test reads its own TempDir output
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return data
}

// normalizedManifestJSONForTest re-encodes the manifest at path with the
// wall-clock GeneratedAt cleared.
func normalizedManifestJSONForTest(t *testing.T, path string) []byte {
	t.Helper()

	var manifest Manifest

	err := json.Unmarshal(readFileForCompilerTest(t, path), &manifest)
	if err != nil {
		t.Fatalf("decode manifest %s: %v", path, err)
	}

	manifest.GeneratedAt = ""

	out, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}

	return out
}
