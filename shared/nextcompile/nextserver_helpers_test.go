package nextcompile

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestResolveEngine_UnknownAndEmptyAutoDetect(t *testing.T) {
	webpack := t.TempDir()
	turbo := t.TempDir()
	writeScannerTestFile(t, turbo, ".next/server/chunks/[root-of-the-server]__abc.js", "")

	for _, requested := range []Engine{"", "bogus", EngineAuto} {
		if got := ResolveEngine(requested, webpack, ""); got != EngineLegacy {
			t.Errorf("ResolveEngine(%q, webpack) = %q, want legacy", requested, got)
		}

		if got := ResolveEngine(requested, turbo, ""); got != EngineNextServer {
			t.Errorf("ResolveEngine(%q, turbopack) = %q, want nextserver", requested, got)
		}
	}
}

func TestIsVFSExcludedDir(t *testing.T) {
	for _, name := range []string{"static", "cache", "standalone", "trace"} {
		if !isVFSExcludedDir(name) {
			t.Errorf("%s should be excluded", name)
		}
	}

	if isVFSExcludedDir("server") {
		t.Error("server must be walked")
	}
}

func TestShouldInlineInVFS(t *testing.T) {
	cases := map[string]bool{
		"BUILD_ID":             true,
		"package.json":         true,
		"routes-manifest.json": true,
		"page.meta":            true,
		"page.js.nft.json":     false,
		"manifest.json.map":    false,
		"page.js":              false,
	}
	for name, want := range cases {
		if got := shouldInlineInVFS(name); got != want {
			t.Errorf("shouldInlineInVFS(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestAddVFSFile(t *testing.T) {
	dir := t.TempDir()
	small := writeScannerTestFile(t, dir, "a.json", "{}")
	big := writeScannerTestFile(t, dir, "big.json", strings.Repeat("x", maxVFSFileBytes+1))

	files := map[string]string{}
	addVFSFile(files, filepath.Join("sub", "a.json"), small)
	addVFSFile(files, "big.json", big)
	addVFSFile(files, "dir", dir)
	addVFSFile(files, "missing.json", filepath.Join(dir, "missing.json"))

	if want := map[string]string{"sub/a.json": "{}"}; !maps.Equal(files, want) {
		t.Errorf("files = %v, want %v", files, want)
	}
}

func TestCollectVFSFiles(t *testing.T) {
	dir := t.TempDir()
	writeScannerTestFile(t, dir, "package.json", `{"name":"x"}`)

	if got := collectVFSFiles(dir, ".next"); len(got) != 1 || got["package.json"] == "" {
		t.Fatalf("without dist dir: %v", got)
	}

	writeScannerTestFile(t, dir, ".next/BUILD_ID", "b1")
	writeScannerTestFile(t, dir, ".next/server/pages-manifest.json", "{}")
	writeScannerTestFile(t, dir, ".next/static/chunks/manifest.json", "{}")
	writeScannerTestFile(t, dir, ".next/cache/x.json", "{}")
	writeScannerTestFile(t, dir, ".next/server/app/page.js", "")

	got := slices.Sorted(maps.Keys(collectVFSFiles(dir, ".next")))

	want := []string{".next/BUILD_ID", ".next/server/pages-manifest.json", "package.json"}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestBuildVFSDirectoryIndex(t *testing.T) {
	got := buildVFSDirectoryIndex(map[string]string{
		"package.json":        "",
		".next/BUILD_ID":      "",
		".next/server/b.json": "",
		".next/server/a.json": "",
	})

	want := map[string][]string{
		"":             {".next", "package.json"},
		".next":        {"BUILD_ID", "server"},
		".next/server": {"a.json", "b.json"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for dir, children := range want {
		if !slices.Equal(got[dir], children) {
			t.Errorf("dirs[%q] = %v, want %v", dir, got[dir], children)
		}
	}

	if empty := buildVFSDirectoryIndex(nil); len(empty) != 1 || len(empty[""]) != 0 {
		t.Errorf("empty index = %v, want only an empty root", empty)
	}
}

func TestEnsureVFSDirSet(t *testing.T) {
	dirSets := map[string]map[string]struct{}{}

	first := ensureVFSDirSet(dirSets, "a")
	first["x"] = struct{}{}

	if _, ok := ensureVFSDirSet(dirSets, "a")["x"]; !ok {
		t.Error("second call must return the same set")
	}
}

func TestExtractNextConfigFromVFS(t *testing.T) {
	key := ".next/required-server-files.json"

	cases := []struct {
		name  string
		files map[string]string
		want  int
	}{
		{name: "absent", files: map[string]string{}, want: 0},
		{name: "malformed", files: map[string]string{key: "{"}, want: 0},
		{name: "no config", files: map[string]string{key: `{"version":1}`}, want: 0},
		{name: "config", files: map[string]string{key: `{"config":{"a":1,"b":2}}`}, want: 2},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := extractNextConfigFromVFS(testCase.files, ".next")
			if got == nil || len(got) != testCase.want {
				t.Errorf("got %v, want %d keys (never nil)", got, testCase.want)
			}
		})
	}
}

func TestIsServerChunkFile(t *testing.T) {
	for name, want := range map[string]bool{
		"a.js": true, "a.CJS": true, "a.mjs": true, "a.json": false, "a.js.map": false,
	} {
		if got := isServerChunkFile(name); got != want {
			t.Errorf("isServerChunkFile(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestCollectServerChunkPaths(t *testing.T) {
	dir := t.TempDir()

	got, err := collectServerChunkPaths(dir, ".next")
	if err != nil || got != nil {
		t.Fatalf("missing server dir: got (%v, %v), want (nil, nil)", got, err)
	}

	writeScannerTestFile(t, dir, ".next/server/b.mjs", "")
	writeScannerTestFile(t, dir, ".next/server/a/A.JS", "")
	writeScannerTestFile(t, dir, ".next/server/a/x.json", "")

	got, err = collectServerChunkPaths(dir, ".next")
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{".next/server/a/A.JS", ".next/server/b.mjs"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// blockedOutDir returns an outDir whose _nextdeploy child cannot be created
// because outDir itself is a regular file.
func blockedOutDir(t *testing.T) string {
	t.Helper()

	return writeScannerTestFile(t, t.TempDir(), "not-a-dir", "")
}

func TestNextServerEmitters_MkdirFailure(t *testing.T) {
	outDir := blockedOutDir(t)
	std := t.TempDir()

	_, err := EmitVirtualFS(std, "", outDir)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("EmitVirtualFS: want mkdir error, got %v", err)
	}

	_, err = EmitChunkRegistry(std, "", outDir)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("EmitChunkRegistry: want mkdir error, got %v", err)
	}

	_, err = EmitNextServerEntry(outDir)
	if err == nil || !strings.Contains(err.Error(), "mkdir _nextdeploy") {
		t.Errorf("EmitNextServerEntry: want mkdir error, got %v", err)
	}
}

func TestEmitVirtualFS_DefaultsDistDir(t *testing.T) {
	std := t.TempDir()
	writeScannerTestFile(t, std, ".next/BUILD_ID", "abc")

	path, err := EmitVirtualFS(std, "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`export const distDir = ".next";`, `export const nextConfig = {};`, `"abc"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("vfs.mjs missing %q", want)
		}
	}
}

func TestEmitChunkRegistry_Header(t *testing.T) {
	path, err := EmitChunkRegistry(t.TempDir(), "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"// Static server chunk registry enabling synchronous dynamic require() for Turbopack & Webpack.\n\n",
		`const DIST_PREFIX = ".next/";`,
		`const SERVER_PREFIX = ".next/server/";`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("chunks.mjs missing %q", want)
		}
	}
}

func TestEmitNextServerEntry_Extensions(t *testing.T) {
	path, err := EmitNextServerEntry(t.TempDir(), " ./ext/do.ts ", "", "./ext/wf.ts")
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	src := string(body)
	if strings.Count(src, "export * from ") != 2 {
		t.Errorf("want 2 extension re-exports, got:\n%s", src)
	}

	if !strings.Contains(src, `export * from "./ext/do.ts";`) {
		t.Errorf("extension path must be trimmed and quoted:\n%s", src)
	}
}

// The queue error line is split across two Go source lines purely for lll;
// the emitted JS must still be the original single line.
func TestNextServerEntryTemplate_QueueErrorLineIntact(t *testing.T) {
	want := `      throw new Error("Queue handler /api/queue/" + (batch.queue || "") + " failed (" + res.status + "): ` +
		`" + body.slice(0, 200));` + "\n"
	if !strings.Contains(nextServerEntryTemplate, want) {
		t.Error("queue error line changed in nextServerEntryTemplate")
	}
}
