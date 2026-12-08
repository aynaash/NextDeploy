package nextcompile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var errCompilerTestUnrelated = errors.New("unrelated failure")

func TestEmitVendorStubs_WritesExactStubBytes(t *testing.T) {
	t.Parallel()

	outDir := t.TempDir()

	err := emitVendorStubs(outDir)
	if err != nil {
		t.Fatalf("emitVendorStubs: %v", err)
	}

	vendorDir := filepath.Join(outDir, "_nextdeploy", "runtime", "vendor")
	// The stub constants are split across lines in Go; the bytes on disk
	// must be exactly the original one-line JS.
	cases := []struct {
		rel  string
		want string
	}{
		{
			rel:  filepath.Join("react-server-dom-webpack", "client.edge.mjs"),
			want: "export function createFromReadableStream() { throw new Error(\"react-server-dom-webpack/client.edge not installed\"); }\n",
		},
		{
			rel:  filepath.Join("react-server-dom-webpack", "server.edge.mjs"),
			want: "export function renderToReadableStream() { throw new Error(\"react-server-dom-webpack/server.edge not installed\"); }\n",
		},
		{
			rel:  filepath.Join("react-dom", "server.edge.mjs"),
			want: "export function renderToReadableStream() { throw new Error(\"react-dom/server.edge not installed\"); }\n",
		},
	}

	for _, stubCase := range cases {
		t.Run(stubCase.rel, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(vendorDir, stubCase.rel)

			got := readFileForCompilerTest(t, path)
			if string(got) != stubCase.want {
				t.Errorf("stub bytes:\n got %q\nwant %q", got, stubCase.want)
			}

			info, statErr := os.Stat(path)
			if statErr != nil {
				t.Fatal(statErr)
			}

			if perm := info.Mode().Perm(); perm != compilerOutputFilePerm {
				t.Errorf("perm = %o, want %o", perm, compilerOutputFilePerm)
			}
		})
	}
}

func TestEmitVendorStubs_FailsWhenOutDirIsAFile(t *testing.T) {
	t.Parallel()

	blocker := filepath.Join(t.TempDir(), "file")
	writeFile(t, blocker, "x")

	err := emitVendorStubs(blocker)
	if err == nil || !strings.Contains(err.Error(), "create vendor stub dir") {
		t.Fatalf("want create-dir error, got %v", err)
	}
}

func TestEmitVendorStubs_FailsWhenStubPathIsADir(t *testing.T) {
	t.Parallel()

	outDir := t.TempDir()
	// A directory where the stub file should go makes WriteFile fail.
	err := os.MkdirAll(filepath.Join(outDir, "_nextdeploy", "runtime", "vendor",
		"react-server-dom-webpack", "client.edge.mjs"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = emitVendorStubs(outDir)
	if err == nil || !strings.Contains(err.Error(), "write vendor stub") {
		t.Fatalf("want write error, got %v", err)
	}
}

func TestIsMissingReactEdgeBuild(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "rsc package", err: ErrRSCPackageNotFound, want: true},
		{name: "rsc server edge", err: ErrRSCServerEdgeNotFound, want: true},
		{name: "rsc client edge", err: ErrRSCClientEdgeNotFound, want: true},
		{name: "react-dom package", err: ErrReactDOMPackageNotFound, want: true},
		{name: "react-dom server", err: ErrReactDOMServerNotFound, want: true},
		{name: "wrapped", err: fmt.Errorf("ctx: %w", ErrRSCPackageNotFound), want: true},
		{name: "react standard build is not an edge build", err: ErrReactStandardNotFound, want: false},
		{name: "unrelated", err: errCompilerTestUnrelated, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := isMissingReactEdgeBuild(tc.err); got != tc.want {
				t.Errorf("isMissingReactEdgeBuild(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestMaybeVendorRSC_NonWorkerTargetSkips(t *testing.T) {
	t.Parallel()

	routes := compilerTestRoutes(nil, nil)
	payload := compilerTestPayload("x", false, &routes)
	opts := compilerTestOpts(t.TempDir(), t.TempDir(), &payload, TargetVPS)

	var features ManifestFeatures

	features.RSC = true

	vendored, err := maybeVendorRSC(opts, features, ReactVersion{Major: 19, Minor: 0, Patch: 0, Raw: "19.0.0"},
		nopLogger{})
	if !errors.Is(err, errRSCVendoringSkipped) {
		t.Fatalf("want errRSCVendoringSkipped, got %v", err)
	}

	if vendored != nil {
		t.Errorf("want nil package, got %+v", vendored)
	}
}

func TestMaybeVendorRSC_WrapsUnexpectedVendorError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// A package directory with unparsable metadata is not a "missing build":
	// it must bubble up wrapped, not be treated as "RSC unused".
	writeFile(t, filepath.Join(dir, "node_modules", "react-server-dom-webpack", "package.json"), "{not json")
	writeFile(t, filepath.Join(dir, "node_modules", "react-server-dom-webpack", "esm",
		"react-server-dom-webpack-server.edge.production.js"), "// server")

	routes := compilerTestRoutes(nil, nil)
	payload := compilerTestPayload("x", false, &routes)
	opts := compilerTestOpts(dir, filepath.Join(dir, "out"), &payload, TargetCloudflareWorker)

	var features ManifestFeatures

	_, err := maybeVendorRSC(opts, features, ReactVersion{Major: 0, Minor: 0, Patch: 0, Raw: ""}, nopLogger{})
	if err == nil || !strings.Contains(err.Error(), "vendor RSC/SSR") {
		t.Fatalf("want wrapped vendor error, got %v", err)
	}

	if errors.Is(err, errRSCVendoringSkipped) {
		t.Error("an unexpected vendor error must not read as skipped")
	}
}

func TestMaybeVendorRSC_MissingPackageWithoutRSCWritesStubs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	routes := compilerTestRoutes(nil, nil)
	payload := compilerTestPayload("x", false, &routes)
	opts := compilerTestOpts(dir, filepath.Join(dir, "out"), &payload, TargetCloudflareWorker)
	log := newCompilerRecordingLogger()

	var features ManifestFeatures

	_, err := maybeVendorRSC(opts, features, ReactVersion{Major: 0, Minor: 0, Patch: 0, Raw: ""}, log)
	if !errors.Is(err, errRSCVendoringSkipped) {
		t.Fatalf("want errRSCVendoringSkipped, got %v", err)
	}

	if !log.containsLine("skipping vendoring") {
		t.Error("expected a debug line about skipping vendoring")
	}

	readFileForCompilerTest(t, filepath.Join(opts.OutDir, "_nextdeploy", "runtime", "vendor",
		"react-dom", "server.edge.mjs"))
}

func TestVendoredHashInputs(t *testing.T) {
	t.Parallel()

	companion := func(target, shim string) VendoredPackage {
		return VendoredPackage{
			Name: "c", Version: "1", SourcePath: "", TargetPath: target, Bytes: 0,
			BuildKind: "", Format: "", ShimPath: shim, Extra: nil, SecurityWarnings: nil,
		}
	}

	cases := []struct {
		name     string
		vendored *VendoredPackage
		want     []string
	}{
		{name: "nil", vendored: nil, want: nil},
		{name: "primary only", vendored: new(companion("/p.js", "")), want: []string{"/p.js"}},
		{
			name: "primary with shim and companions",
			vendored: func() *VendoredPackage {
				primary := companion("/p.js", "/p.mjs")
				primary.Extra = []VendoredPackage{companion("/a.js", ""), companion("/b.js", "/b.mjs")}

				return &primary
			}(),
			want: []string{"/p.js", "/p.mjs", "/a.js", "/b.js", "/b.mjs"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := vendoredHashInputs(tc.vendored); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCollectHashInputs_SortedAndSkipsEmptyOptionalPaths(t *testing.T) {
	t.Parallel()

	artifacts := new(compileArtifacts)
	artifacts.dispatchPath = "/o/d"
	artifacts.actionManifestPath = "/o/a"
	artifacts.protectionPath = "/o/p"
	artifacts.entryPath = "/o/e"
	artifacts.runtimeFiles = []string{"/o/r2", "/o/r1"}

	got := collectHashInputs(artifacts)
	want := []string{"/o/a", "/o/d", "/o/e", "/o/p", "/o/r1", "/o/r2"}

	if !slices.Equal(got, want) {
		t.Errorf("without optional paths: got %v, want %v", got, want)
	}

	artifacts.vfsPath = "/o/vfs"
	artifacts.chunksPath = "/o/chunks"
	artifacts.vendored = &VendoredPackage{
		Name: "", Version: "", SourcePath: "", TargetPath: "/o/vendor", Bytes: 0,
		BuildKind: "", Format: "", ShimPath: "", Extra: nil, SecurityWarnings: nil,
	}

	got = collectHashInputs(artifacts)
	want = []string{"/o/a", "/o/chunks", "/o/d", "/o/e", "/o/p", "/o/r1", "/o/r2", "/o/vendor", "/o/vfs"}

	if !slices.Equal(got, want) {
		t.Errorf("with optional paths: got %v, want %v", got, want)
	}
}

func TestShortContentHash(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"":                 "",
		"abc":              "abc",
		"0123456789ab":     "0123456789ab",
		"0123456789abcdef": "0123456789ab",
	}
	for in, want := range cases {
		if got := shortContentHash(in); got != want {
			t.Errorf("shortContentHash(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestActionManifestCount(t *testing.T) {
	t.Parallel()

	if got := actionManifestCount(nil); got != 0 {
		t.Errorf("nil manifest: got %d", got)
	}

	manifest := &ActionManifest{
		SchemaVersion: "1",
		Actions: map[string]Action{
			"a": {ID: "a", Module: "m", Export: "x", NumericExport: false, Async: false, Runtime: ActionRuntimeNode},
		},
		EncryptionKey: "",
	}
	if got := actionManifestCount(manifest); got != 1 {
		t.Errorf("one action: got %d", got)
	}
}

func TestNormalizeOpts(t *testing.T) {
	t.Parallel()

	routes := compilerTestRoutes(nil, nil)
	payload := compilerTestPayload("x", false, &routes)

	standalone := t.TempDir()
	opts := compilerTestOpts(standalone, "", &payload, "")
	normalizeOpts(opts)

	if opts.Target != TargetCloudflareWorker {
		t.Errorf("Target = %q", opts.Target)
	}

	if want := filepath.Join(standalone, ".nextdeploy-build"); opts.OutDir != want {
		t.Errorf("OutDir = %q, want %q", opts.OutDir, want)
	}

	if opts.Log == nil {
		t.Error("Log should default to a no-op logger")
	}

	kept := compilerTestOpts("/s", "/custom", &payload, TargetAWSLambda)
	kept.Log = newCompilerRecordingLogger()
	normalizeOpts(kept)

	if kept.Target != TargetAWSLambda || kept.OutDir != "/custom" {
		t.Errorf("explicit values overwritten: %+v", kept)
	}

	if _, ok := kept.Log.(*compilerRecordingLogger); !ok {
		t.Error("explicit logger overwritten")
	}
}

func TestEnsureOutDir(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "a", "b")

	err := ensureOutDir(dir)
	if err != nil {
		t.Fatalf("ensureOutDir: %v", err)
	}

	blocker := filepath.Join(t.TempDir(), "file")
	writeFile(t, blocker, "x")

	err = ensureOutDir(filepath.Join(blocker, "sub"))
	if err == nil {
		t.Fatal("want error when a parent is a file")
	}
}

func TestDeriveBindingsStub_DedupesEnvRefs(t *testing.T) {
	t.Parallel()

	refs := []ModuleRef{
		compilerTestModuleRef("a.js", []string{"API_KEY", "DB_URL"}),
		compilerTestModuleRef("b.js", []string{"API_KEY"}),
	}

	hints := deriveBindingsStub(refs)
	if len(hints) != 2 {
		t.Fatalf("want 2 unique hints, got %+v", hints)
	}

	if hints[0].Name != "API_KEY" || !slices.Equal(hints[0].Sources, []string{"a.js"}) {
		t.Errorf("first hint should come from first module: %+v", hints[0])
	}

	if hints[1].Kind != "secret" || hints[1].Name != "DB_URL" {
		t.Errorf("second hint: %+v", hints[1])
	}
}

func TestElideDeadRoutes_KeepsEverything(t *testing.T) {
	t.Parallel()

	refs := []ModuleRef{compilerTestModuleRef("a.js", nil)}
	routes := compilerTestRoutes([]string{"/"}, nil)

	kept, elided := elideDeadRoutes(refs, &routes)
	if len(kept) != 1 || elided != 0 {
		t.Errorf("got kept=%d elided=%d", len(kept), elided)
	}
}

func TestLogCompileComplete_TruncatesHash(t *testing.T) {
	t.Parallel()

	log := newCompilerRecordingLogger()
	stats := CompileStats{
		RouteCount: 3, ActionCount: 1, DeadRoutesElided: 0, BundleBytes: 42,
		Duration: 1500 * time.Microsecond, ContentHash: "0123456789abcdef",
	}
	logCompileComplete(log, &stats)

	if !log.containsLine("routes=3 actions=1 elided=0 bytes=42 hash=0123456789ab)") {
		t.Errorf("unexpected log: %v", log.lines)
	}
}

func TestLogVendoredPackage_ListsCompanions(t *testing.T) {
	t.Parallel()

	log := newCompilerRecordingLogger()
	vendored := &VendoredPackage{
		Name: "react-server-dom-webpack", Version: "19.0.0", SourcePath: "", TargetPath: "", Bytes: 10,
		BuildKind: "production", Format: "cjs", ShimPath: "",
		Extra: []VendoredPackage{{
			Name: "react-dom", Version: "19.0.0", SourcePath: "", TargetPath: "", Bytes: 5,
			BuildKind: "production", Format: "esm", ShimPath: "", Extra: nil, SecurityWarnings: nil,
		}},
		SecurityWarnings: nil,
	}
	logVendoredPackage(log, vendored)

	if !log.containsLine("vendored react-server-dom-webpack@19.0.0 (production cjs build, 10 bytes) + 1 SSR") {
		t.Errorf("missing summary line: %v", log.lines)
	}

	if !log.containsLine("companion react-dom (production esm, 5 bytes)") {
		t.Errorf("missing companion line: %v", log.lines)
	}
}

func TestDetectActionManifestOrWarn(t *testing.T) {
	t.Parallel()

	t.Run("missing manifest is silent", func(t *testing.T) {
		t.Parallel()

		routes := compilerTestRoutes(nil, nil)
		payload := compilerTestPayload("x", false, &routes)
		opts := compilerTestOpts(t.TempDir(), "", &payload, "")
		log := newCompilerRecordingLogger()
		opts.Log = log

		if got := detectActionManifestOrWarn(opts); got != nil {
			t.Errorf("want nil manifest, got %+v", got)
		}

		if log.containsLine("WARN") {
			t.Errorf("missing manifest should not warn: %v", log.lines)
		}
	})

	t.Run("parse failure degrades with a warning", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, ".next", "server", "server-reference-manifest.json"), "{broken")

		routes := compilerTestRoutes(nil, nil)
		payload := compilerTestPayload("x", false, &routes)
		opts := compilerTestOpts(dir, "", &payload, "")
		log := newCompilerRecordingLogger()
		opts.Log = log

		if got := detectActionManifestOrWarn(opts); got != nil {
			t.Errorf("want nil manifest on parse failure, got %+v", got)
		}

		if !log.containsLine("Server Actions will be unavailable") {
			t.Errorf("expected a warning: %v", log.lines)
		}
	})
}

// Compile takes its options by pointer but fills defaults on a local copy, so
// a caller that reuses its CompileOpts never sees them change.
func TestCompile_LeavesRequestUntouched(t *testing.T) {
	t.Parallel()

	routes := compilerTestRoutes(nil, nil)
	payload := compilerTestPayload("x", false, &routes)
	request := compilerTestOpts(t.TempDir(), "", &payload, "")
	request.Log = nil

	_, err := Compile(context.Background(), request)
	if err == nil {
		t.Fatal("want an error from a standalone dir without package.json")
	}

	if request.Target != "" || request.OutDir != "" || request.Log != nil {
		t.Fatalf("Compile modified the caller's options: target=%q outDir=%q log=%v",
			request.Target, request.OutDir, request.Log)
	}
}

func TestCompile_ErrorPaths(t *testing.T) {
	t.Parallel()

	t.Run("no package.json", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		routes := compilerTestRoutes(nil, nil)
		payload := compilerTestPayload("x", false, &routes)

		_, err := Compile(context.Background(), compilerTestOpts(dir, "", &payload, ""))
		if err == nil || !strings.Contains(err.Error(), "detect versions") {
			t.Fatalf("want detect versions error, got %v", err)
		}
	})

	t.Run("out dir under a file", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "package.json"),
			`{"name":"x","dependencies":{"next":"14.2.3","react":"18.3.1"}}`)
		writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"), `export default () => "ok"`)
		writeFile(t, filepath.Join(dir, "blocker"), "x")

		routes := compilerTestRoutes([]string{"/"}, nil)
		payload := compilerTestPayload("x", false, &routes)

		_, err := Compile(context.Background(),
			compilerTestOpts(dir, filepath.Join(dir, "blocker", "out"), &payload, TargetVPS))
		if err == nil || !strings.Contains(err.Error(), "prepare out dir") {
			t.Fatalf("want prepare out dir error, got %v", err)
		}
	})
}

func TestCompile_NonWorkerTargetSkipsVendoring(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"),
		`{"name":"x","dependencies":{"next":"14.2.3","react":"18.3.1"}}`)
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"),
		`"use client"; export default function(){ return null }`)

	routes := compilerTestRoutes([]string{"/"}, nil)
	payload := compilerTestPayload("x", true, &routes)
	opts := compilerTestOpts(dir, filepath.Join(dir, "out"), &payload, TargetVPS)
	opts.Engine = EngineLegacy
	log := newCompilerRecordingLogger()
	opts.Log = log

	bundle, err := Compile(context.Background(), opts)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	if bundle.VendoredRSC != nil {
		t.Errorf("non-worker target must not vendor: %+v", bundle.VendoredRSC)
	}

	if bundle.ResolvedEngine != EngineLegacy {
		t.Errorf("engine = %q", bundle.ResolvedEngine)
	}

	if !log.containsLine("nextcompile: complete in") {
		t.Errorf("missing completion log: %v", log.lines)
	}
}
