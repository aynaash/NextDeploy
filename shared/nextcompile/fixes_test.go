package nextcompile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// C1 — action loaders must carry the dist-dir prefix so they resolve to the
// same <distDir>/server/... path pages use.
func TestRenderDispatchTable_ActionLoaderHasDistDirPrefix(t *testing.T) {
	actions := &ActionManifest{
		SchemaVersion: actionManifestSchemaVersion,
		Actions: map[string]Action{
			"abc123": {ID: "abc123", Module: "app/actions/page", Export: "createPost", NumericExport: false, Async: false, Runtime: ActionRuntimeNode},
		},
		EncryptionKey: "",
	}

	src := renderDispatchTable(nil, actions, "../", ".next")
	if !strings.Contains(src, `import("../.next/server/app/actions/page.js")`) {
		t.Errorf("action loader missing dist-dir prefix:\n%s", src)
	}

	if strings.Contains(src, `import("../server/app/actions/page.js")`) {
		t.Errorf("action loader still drops the dist-dir segment:\n%s", src)
	}

	// Custom dist dir must be honored end-to-end.
	src2 := renderDispatchTable(nil, actions, "../", "dist")
	if !strings.Contains(src2, `import("../dist/server/app/actions/page.js")`) {
		t.Errorf("custom distDir not honored:\n%s", src2)
	}
}

// C2 — the root layout must appear exactly once in a page's layout chain.
func TestAttachLayoutChains_NoDuplicateRootLayout(t *testing.T) {
	refs := []ModuleRef{
		fixesTestRef(RouteKindLayout, ".next/server/app/layout.js"),
		fixesTestRef(RouteKindLayout, ".next/server/app/dashboard/layout.js"),
		fixesTestRef(RouteKindPage, ".next/server/app/dashboard/page.js"),
	}

	out := attachLayoutChains(refs, "/app", "/app/.next")

	var page *ModuleRef

	for i := range out {
		if out[i].Kind == RouteKindPage {
			page = &out[i]
		}
	}

	if page == nil {
		t.Fatal("page ref missing from output")
	}

	want := []string{
		".next/server/app/layout.js",
		".next/server/app/dashboard/layout.js",
	}
	if !reflect.DeepEqual(page.LayoutChain, want) {
		t.Errorf("LayoutChain = %v, want %v (root layout must appear exactly once)", page.LayoutChain, want)
	}
}

// C3 — a user route directory named "chunks" must be scanned; only the internal
// <serverDir>/chunks is skipped.
func TestCollectCompiledFiles_KeepsUserChunksRoute(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, body string) {
		target := filepath.Join(dir, filepath.FromSlash(rel))

		err := os.MkdirAll(filepath.Dir(target), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(target, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("chunks/webpack-runtime.js", "// Next internal") // must be skipped.
	mustWrite("app/chunks/page.js", "export default null")     // user route: keep.
	mustWrite("app/media/page.js", "export default null")

	got, err := collectCompiledFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	has := func(suffix string) bool {
		for _, p := range got {
			if strings.HasSuffix(filepath.ToSlash(p), suffix) {
				return true
			}
		}

		return false
	}
	if !has("app/chunks/page.js") {
		t.Errorf("user route app/chunks/page.js was dropped; got %v", got)
	}

	if !has("app/media/page.js") {
		t.Errorf("app/media/page.js missing; got %v", got)
	}

	if has("chunks/webpack-runtime.js") {
		t.Errorf("internal <serverDir>/chunks was not skipped; got %v", got)
	}
}

// C6 — a read error on an existing manifest must surface, not degrade to "no actions".
func TestDetectServerActions_ReadErrorNotSwallowed(t *testing.T) {
	dir := t.TempDir()
	// Place a DIRECTORY where the manifest file is expected → os.ReadFile
	// returns a non-NotExist error on a path that "exists".
	blocker := filepath.Join(dir, ".next", "server", "server-reference-manifest.json")

	err := os.MkdirAll(blocker, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, err = DetectServerActions(dir, ".next")
	if err == nil || errors.Is(err, ErrNoActionManifest) {
		t.Fatalf("expected a real read error, got %v", err)
	}
}

// C7 — version detection must climb to the repo-root package.json.
func TestReadDepVersions_ClimbsToRepoRoot(t *testing.T) {
	root := t.TempDir()
	pkgJSON := []byte(`{"dependencies":{"next":"14.2.3","react":"18.3.1"}}`)

	err := os.WriteFile(filepath.Join(root, "package.json"), pkgJSON, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	standalone := filepath.Join(root, ".next", "standalone")

	err = os.MkdirAll(standalone, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	nextVersion, _, err := readDepVersions(standalone)
	if err != nil {
		t.Fatalf("expected resolution from repo root, got %v", err)
	}

	if nextVersion != "14.2.3" {
		t.Errorf("next version = %q, want 14.2.3", nextVersion)
	}
}

// C8 — Features.After reflects UsesAfter on any scanned module.
func TestBuildFeatures_DetectsAfter(t *testing.T) {
	payload := manifestTestPayload("")
	usesAfter := manifestTestRef(RouteKindPage)
	usesAfter.UsesAfter = true

	if !buildFeatures(&payload, []ModuleRef{usesAfter}).After {
		t.Error("Features.After should be true when a module uses after()")
	}

	if buildFeatures(&payload, []ModuleRef{manifestTestRef(RouteKindPage)}).After {
		t.Error("Features.After should be false with no after() usage")
	}
}

// C5 — hashBundle is deterministic across absolute roots and excludes the
// wall-clock GeneratedAt.
func TestHashBundle_DeterministicAcrossRoots(t *testing.T) {
	writeTree := func() string {
		treeDir := t.TempDir()

		err := os.WriteFile(filepath.Join(treeDir, "a.js"), []byte("console.log(1)"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(filepath.Join(treeDir, "b.js"), []byte("console.log(2)"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		return treeDir
	}
	rootA, rootB := writeTree(), writeTree()

	// Same content, different GeneratedAt → identical hash.
	manifestA := manifestTestEmpty()
	manifestA.AppName = "app"
	manifestA.GeneratedAt = "2020-01-01T00:00:00Z"

	manifestB := manifestTestEmpty()
	manifestB.AppName = "app"
	manifestB.GeneratedAt = "2099-12-31T23:59:59Z"

	hashA, _, err := hashBundle(rootA, &manifestA, []string{filepath.Join(rootA, "a.js"), filepath.Join(rootA, "b.js")})
	if err != nil {
		t.Fatal(err)
	}

	hashB, _, err := hashBundle(rootB, &manifestB, []string{filepath.Join(rootB, "a.js"), filepath.Join(rootB, "b.js")})
	if err != nil {
		t.Fatal(err)
	}

	if hashA != hashB {
		t.Errorf("hashBundle not deterministic across roots/timestamps:\n  A=%s\n  B=%s", hashA, hashB)
	}
}

// fixesTestRef builds a ModuleRef of the given kind and compiled path with
// every other field zero.
func fixesTestRef(kind RouteKind, compiledPath string) ModuleRef {
	ref := manifestTestRef(kind)
	ref.CompiledPath = compiledPath

	return ref
}
