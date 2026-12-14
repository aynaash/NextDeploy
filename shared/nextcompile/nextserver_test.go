package nextcompile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveEngine_AutoDetectsTurbopack(t *testing.T) {
	dir := t.TempDir()
	// Webpack layout → EngineLegacy under EngineAuto.
	writeFile(t, filepath.Join(dir, ".next", "server", "chunks", "471.js"), `module.exports = {}`)

	if got := ResolveEngine(EngineAuto, dir, ".next"); got != EngineLegacy {
		t.Fatalf("webpack tree under auto: got %q, want %q", got, EngineLegacy)
	}

	if got := ResolveEngine(EngineNextServer, dir, ".next"); got != EngineNextServer {
		t.Fatalf("explicit nextserver: got %q, want %q", got, EngineNextServer)
	}

	// Add Turbopack marker → EngineNextServer under EngineAuto.
	writeFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "[turbopack]_runtime.js"), `module.exports = {}`)

	if got := ResolveEngine(EngineAuto, dir, ".next"); got != EngineNextServer {
		t.Fatalf("turbopack tree under auto: got %q, want %q", got, EngineNextServer)
	}

	if got := ResolveEngine(EngineLegacy, dir, ".next"); got != EngineLegacy {
		t.Fatalf("explicit legacy override: got %q, want %q", got, EngineLegacy)
	}
}

func TestCompile_NextServerEngineEmitsVFSAndChunksForTurbopack(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{"name":"turbo-app","dependencies":{"next":"16.4.6","react":"19.2.0"}}`)
	writeFile(t, filepath.Join(dir, ".next", "BUILD_ID"), `turbo-build-123`)
	writeFile(t, filepath.Join(dir, ".next", "routes-manifest.json"), `{"version":3,"basePath":""}`)
	writeFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{"trailingSlash":false,"images":{"unoptimized":true}}}`)
	// .nft.json trace files must be skipped from VFS.
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js.nft.json"), `{"files":["huge"]}`)
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"), `module.exports = { default: () => "hi" }`)
	writeFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "[turbopack]_runtime.js"), `module.exports = { loadChunk: (p) => require(p) }`)
	writeFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "chunk_abc.js"), `module.exports = { ok: true }`)

	outDir := filepath.Join(dir, ".nextdeploy-cf")

	payload := newScannerTestPayload(".next", nil)
	payload.AppName = "turbo-app"
	payload.HasAppRouter = true
	payload.BuildID = "turbo-build-123"

	bundle, err := Compile(context.Background(), &CompileOpts{
		StandaloneDir: dir,
		OutDir:        outDir,
		Target:        TargetCloudflareWorker,
		Engine:        EngineAuto,
		Payload:       *payload,
		Protection:    nil,
		Extensions:    nil,
		VFSInclude:    nil,
		Verbose:       false,
		Log:           nil,
	})
	if err != nil {
		t.Fatalf("Compile(nextserver): %v", err)
	}

	if bundle.ResolvedEngine != EngineNextServer {
		t.Fatalf("ResolvedEngine = %q, want %q", bundle.ResolvedEngine, EngineNextServer)
	}

	if bundle.VFSPath == "" || bundle.ChunksPath == "" {
		t.Fatalf("expected VFSPath and ChunksPath to be populated: %+v", bundle)
	}

	vfsBytes, err := os.ReadFile(bundle.VFSPath) // #nosec G304
	if err != nil {
		t.Fatalf("read vfs.mjs: %v", err)
	}

	vfsSrc := string(vfsBytes)
	if !strings.Contains(vfsSrc, "turbo-build-123") || !strings.Contains(vfsSrc, `"trailingSlash":false`) {
		t.Errorf("vfs.mjs missing expected manifests/config:\n%s", vfsSrc)
	}

	if strings.Contains(vfsSrc, ".nft.json") {
		t.Error("vfs.mjs should skip .nft.json trace files")
	}

	chunksBytes, err := os.ReadFile(bundle.ChunksPath) // #nosec G304
	if err != nil {
		t.Fatalf("read chunks.mjs: %v", err)
	}

	chunksSrc := string(chunksBytes)
	for _, want := range []string{
		`".next/server/chunks/ssr/[turbopack]_runtime.js": () => require("../../.next/server/chunks/ssr/[turbopack]_runtime.js")`,
		`".next/server/chunks/ssr/chunk_abc.js": () => require("../../.next/server/chunks/ssr/chunk_abc.js")`,
		`".next/server/app/page.js": () => require("../../.next/server/app/page.js")`,
	} {
		if !strings.Contains(chunksSrc, want) {
			t.Errorf("chunks.mjs missing %q\ngot:\n%s", want, chunksSrc)
		}
	}

	entryBytes, err := os.ReadFile(bundle.EntryPath) // #nosec G304
	if err != nil {
		t.Fatalf("read worker_entry.mjs: %v", err)
	}

	// The router layer (router-server) applies routes-manifest headers,
	// redirects and rewrites (intercepting routes) and runs middleware; a bare
	// NextNodeServer skips all of them outside minimal mode.
	for _, want := range []string{
		`import("next/dist/server/lib/router-server.js")`,
		"__NEXT_PRIVATE_STANDALONE_CONFIG",
		"minimalMode: false",
		"compress: false",
		// A Server Action's redirect fetches Next at localhost, as next start
		// does, not the request's public origin (issue #164).
		`proc.env.__NEXT_PRIVATE_ORIGIN = "https://localhost"`,
		// initURL keeps localhost:443 only when middleware would see it.
		"localRequestURL: Boolean(",
		"nextConfig?.skipProxyUrlNormalize",
	} {
		if !strings.Contains(string(entryBytes), want) {
			t.Errorf("worker_entry.mjs missing %q", want)
		}
	}

	if strings.Contains(string(entryBytes), "new NextNodeServer(") {
		t.Error("worker_entry.mjs must boot through router-server, not a bare NextNodeServer")
	}

	if !strings.Contains(chunksSrc, `decodeURIComponent`) || !strings.Contains(chunksSrc, `file://`) {
		t.Error("chunks.mjs normalizeModuleKey must decode file:// URLs for dynamic routes")
	}
}

// compileNextServerOn compiles a minimal Turbopack app pinned to next@version
// with the nextserver engine. compiledFrom names the testdata/compiled-react
// install whose compiled React the app's node_modules/next carries; "" means
// next is not installed (only package.json declares it).
func compileNextServerOn(t *testing.T, version, compiledFrom string) (*CompiledBundle, error) {
	t.Helper()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "package.json"), `{"name":"gate-app","dependencies":{"next":"`+version+`","react":"19.2.0"}}`)

	if compiledFrom != "" {
		nextDir := filepath.Join(dir, "node_modules", "next")
		installCompiledReactFixture(t, compiledFrom, nextDir, nil)
		writeFile(t, filepath.Join(nextDir, "package.json"), `{"name":"next","version":"`+version+`"}`)
	}

	writeFile(t, filepath.Join(dir, ".next", "BUILD_ID"), `gate-build`)
	writeFile(t, filepath.Join(dir, ".next", "routes-manifest.json"), `{"version":3,"basePath":""}`)
	writeFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{}}`)
	writeFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"), `module.exports = { default: () => "hi" }`)
	writeFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "[turbopack]_runtime.js"), `module.exports = {}`)

	payload := newScannerTestPayload(".next", nil)
	payload.AppName = "gate-app"
	payload.HasAppRouter = true
	payload.BuildID = "gate-build"

	return Compile(context.Background(), &CompileOpts{
		StandaloneDir: dir,
		OutDir:        filepath.Join(dir, ".nextdeploy-cf"),
		Target:        TargetCloudflareWorker,
		Engine:        EngineNextServer,
		Payload:       *payload,
		Protection:    nil,
		Extensions:    nil,
		VFSInclude:    nil,
		Verbose:       false,
		Log:           nil,
	})
}

// The nextserver engine runs Next's own server, so the installed Next
// release, and the React build it compiled in, go through the tiered gate.
func TestCompile_NextServerAdvisoryGate(t *testing.T) {
	_, rce := compileNextServerOn(t, "16.3.0", "16.5.0")
	if !errors.Is(rce, ErrVulnerableRSCPackage) {
		t.Fatalf("next 16.3.0 (RCE GHSA-673q-mjm6-r5xr): got %v, want ErrVulnerableRSCPackage", rce)
	}

	dos, err := compileNextServerOn(t, "15.5.27", "16.5.0")
	if err != nil {
		t.Fatalf("next 15.5.27 (no RCE) must build: %v", err)
	}

	if len(dos.SecurityWarnings) != 1 || !strings.Contains(dos.SecurityWarnings[0], "VULNERABLE:") {
		t.Fatalf("next 15.5.27: SecurityWarnings = %q, want one VULNERABLE banner", dos.SecurityWarnings)
	}

	// 16.4.6 compiles React 19.3.0-canary-278794d7-20261002, dated before the
	// React RCE GHSA-xqc2 (2026-11-10), but Next patched that copy in 16.4.1
	// (GHSA-673q) without a new version string: its compiled Flight servers
	// carry the fix, so it builds clean.
	fixed, err := compileNextServerOn(t, "16.4.6", "16.4.6")
	if err != nil || len(fixed.SecurityWarnings) != 0 {
		t.Fatalf("next 16.4.6: %v, warnings %v; want a clean build", err, fixed)
	}

	// A 16.5 canary cut before the fix is newer than 16.4.1 but its compiled
	// servers lack the fix: refused by content.
	_, compiled := compileNextServerOn(t, "16.5.0-canary.11", "16.5.0-canary.11")
	if !errors.Is(compiled, ErrVulnerableRSCPackage) || !strings.Contains(compiled.Error(), "GHSA-xqc2-xf4c-x3h3") {
		t.Fatalf("next 16.5.0-canary.11: got %v, want its compiled React refused", compiled)
	}

	patched, err := compileNextServerOn(t, "16.5.0", "16.5.0")
	if err != nil || len(patched.SecurityWarnings) != 0 {
		t.Fatalf("next 16.5.0: %v, warnings %v", err, patched)
	}

	// Only package.json declares next: the range's lowest release is judged.
	_, ranged := compileNextServerOn(t, "^16.0.0", "")
	if !errors.Is(ranged, ErrVulnerableRSCPackage) {
		t.Fatalf("declared next ^16.0.0 with no install: got %v, want ErrVulnerableRSCPackage", ranged)
	}
}
