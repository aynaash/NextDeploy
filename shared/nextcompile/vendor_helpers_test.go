package nextcompile

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var errVendorTestSentinel = errors.New("vendor test sentinel")

func TestPickVendorPackage(t *testing.T) {
	cases := []struct {
		name    string
		search  vendorPackageSearch
		want    string
		wantErr error
	}{
		{name: "matched wins", search: vendorPackageSearch{matched: "m", fallback: "f"}, want: "m", wantErr: nil},
		{name: "fallback", search: vendorPackageSearch{matched: "", fallback: "f"}, want: "f", wantErr: nil},
		{
			name: "none", search: vendorPackageSearch{matched: "", fallback: ""},
			want: "", wantErr: errVendorTestSentinel,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := pickVendorPackage(testCase.search, errVendorTestSentinel)
			if got != testCase.want || !errors.Is(err, testCase.wantErr) {
				t.Errorf("got (%q, %v), want (%q, %v)", got, err, testCase.want, testCase.wantErr)
			}
		})
	}
}

func TestVendorPackageCandidates(t *testing.T) {
	got := vendorPackageCandidates("root", "react")

	want := []string{
		filepath.Join("root", "node_modules", "react"),
		filepath.Join("root", "node_modules", "next", "dist", "compiled", "react"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A stripped copy next to the standalone tree must lose to a full copy higher
// up, but still be returned as the fallback when nothing better exists.
func TestFindPackageInAncestors_PrefersCopyWithBuild(t *testing.T) {
	root := t.TempDir()
	standalone := filepath.Join(root, ".next", "standalone")
	stripped := filepath.Join(standalone, "node_modules", "pkg")
	full := filepath.Join(root, "node_modules", "next", "dist", "compiled", "pkg")

	writeScannerTestFile(t, stripped, "package.json", "{}")
	writeScannerTestFile(t, full, "package.json", "{}")
	writeScannerTestFile(t, full, "build.js", "")

	hasBuild := func(dir string) bool {
		_, err := os.Stat(filepath.Join(dir, "build.js"))

		return err == nil
	}

	got := findPackageInAncestors(standalone, "pkg", hasBuild)
	if got.matched != full || got.fallback != stripped {
		t.Errorf("got %+v, want matched=%s fallback=%s", got, full, stripped)
	}

	none := findPackageInAncestors(standalone, "pkg", func(string) bool { return false })
	if none.matched != "" || none.fallback != stripped {
		t.Errorf("no build anywhere: got %+v, want fallback only", none)
	}
}

func TestFindPackageInAncestors_StopsAtFilesystemRoot(t *testing.T) {
	calls := 0
	got := findPackageInAncestors(string(filepath.Separator), "nextdeploy-no-such-pkg", func(string) bool {
		calls++

		return true
	})

	if got.matched != "" || got.fallback != "" || calls != 0 {
		t.Errorf("got %+v after %d probes, want nothing", got, calls)
	}
}

func TestFindEdgeBuild_NotFoundIsSentinel(t *testing.T) {
	_, _, err := findEdgeBuild(t.TempDir(), "react-dom", "server.edge")
	if !errors.Is(err, errEdgeBuildNotFound) {
		t.Fatalf("want errEdgeBuildNotFound, got %v", err)
	}

	if !strings.Contains(err.Error(), "server.edge") {
		t.Errorf("error should name the entry: %v", err)
	}
}

func TestFirstExistingVendorBuild(t *testing.T) {
	dir := t.TempDir()
	writeScannerTestFile(t, dir, "b.js", "")
	writeScannerTestFile(t, dir, "c.js", "")

	candidates := []vendorBuildCandidate{
		{rel: "a.js", buildKind: vendorBuildKindProduction},
		{rel: "b.js", buildKind: vendorBuildKindDevelopment},
		{rel: "c.js", buildKind: vendorBuildKindLegacy},
	}

	path, kind, found := firstExistingVendorBuild(dir, candidates)
	if !found || path != filepath.Join(dir, "b.js") || kind != vendorBuildKindDevelopment {
		t.Errorf("got (%s, %s, %v)", path, kind, found)
	}

	_, _, found = firstExistingVendorBuild(dir, candidates[:1])
	if found {
		t.Error("want not found when no candidate exists")
	}
}

func TestFindStandardReactBuild(t *testing.T) {
	dir := t.TempDir()

	_, _, err := findStandardReactBuild(dir)
	if !errors.Is(err, ErrReactStandardNotFound) {
		t.Fatalf("want ErrReactStandardNotFound, got %v", err)
	}

	writeScannerTestFile(t, dir, "index.js", "")
	writeScannerTestFile(t, dir, "cjs/react.development.js", "")

	path, kind, err := findStandardReactBuild(dir)
	if err != nil || kind != vendorBuildKindDevelopment || filepath.Base(path) != "react.development.js" {
		t.Errorf("got (%s, %s, %v)", path, kind, err)
	}
}

func TestLocateReactPackage(t *testing.T) {
	dir := t.TempDir()

	_, err := locateReactPackage(dir)
	if !errors.Is(err, ErrReactPackageNotFound) {
		t.Fatalf("want ErrReactPackageNotFound, got %v", err)
	}

	// Installed without a recognized build: still returned as the fallback.
	reactDir := filepath.Join(dir, "node_modules", "react")
	writeScannerTestFile(t, reactDir, "package.json", `{"name":"react"}`)

	got, err := locateReactPackage(dir)
	if err != nil || got != reactDir {
		t.Errorf("got (%s, %v), want %s", got, err, reactDir)
	}
}

func TestVendorStandardReact_ErrorPaths(t *testing.T) {
	t.Run("not installed", func(t *testing.T) {
		dir := t.TempDir()

		_, err := vendorStandardReact(dir, filepath.Join(dir, "out"))
		if !errors.Is(err, ErrReactPackageNotFound) {
			t.Fatalf("want ErrReactPackageNotFound, got %v", err)
		}
	})

	t.Run("broken package.json", func(t *testing.T) {
		dir := t.TempDir()
		writeScannerTestFile(t, dir, "node_modules/react/package.json", "{")
		writeScannerTestFile(t, dir, "node_modules/react/index.js", "")

		_, err := vendorStandardReact(dir, filepath.Join(dir, "out"))
		if err == nil || !strings.Contains(err.Error(), "read react metadata") {
			t.Fatalf("want a metadata error, got %v", err)
		}
	})

	t.Run("no build", func(t *testing.T) {
		dir := t.TempDir()
		writeScannerTestFile(t, dir, "node_modules/react/package.json", `{"name":"react"}`)

		_, err := vendorStandardReact(dir, filepath.Join(dir, "out"))
		if !errors.Is(err, ErrReactStandardNotFound) {
			t.Fatalf("want ErrReactStandardNotFound, got %v", err)
		}
	})
}

func TestVendorStandardReact_ESMHasNoShim(t *testing.T) {
	dir := t.TempDir()
	writeScannerTestFile(t, dir, "node_modules/react/package.json", `{"name":"react","version":"18.3.1"}`)
	writeScannerTestFile(t, dir, "node_modules/react/esm/react.production.js", "export const x = 1")

	got, err := vendorStandardReact(dir, filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}

	if got.Version != "18.3.1" || got.Format != vendorModuleFormatESM || got.ShimPath != "" {
		t.Errorf("got %+v", got)
	}

	if filepath.Base(got.TargetPath) != "index.mjs" {
		t.Errorf("ESM payload should land at index.mjs, got %s", got.TargetPath)
	}
}

func TestReadRSCPackageMeta(t *testing.T) {
	dir := t.TempDir()

	_, err := readRSCPackageMeta(dir)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want wrapped ErrNotExist, got %v", err)
	}

	writeScannerTestFile(t, dir, "package.json", "not json")

	_, err = readRSCPackageMeta(dir)
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Fatalf("want a decode error, got %v", err)
	}

	writeScannerTestFile(t, dir, "package.json", `{"name":"react-dom","version":"19.1.0"}`)

	meta, err := readRSCPackageMeta(dir)
	if err != nil || meta.Name != "react-dom" || meta.Version != "19.1.0" {
		t.Errorf("got (%+v, %v)", meta, err)
	}
}

func TestDetectModuleFormat_MissingFile(t *testing.T) {
	_, err := detectModuleFormat(filepath.Join(t.TempDir(), "flat.js"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want wrapped ErrNotExist, got %v", err)
	}
}

func TestWriteInteropShim(t *testing.T) {
	dir := t.TempDir()
	shim := filepath.Join(dir, "server.edge.mjs")

	err := writeInteropShim(shim, "server.edge.cjs")
	if err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Clean(shim))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`export * from "./server.edge.cjs";`, `export { default } from "./server.edge.cjs";`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("shim missing %q:\n%s", want, body)
		}
	}

	err = writeInteropShim(filepath.Join(dir, "missing", "x.mjs"), "x.cjs")
	if err == nil || !strings.Contains(err.Error(), "write interop shim") {
		t.Errorf("want a write error, got %v", err)
	}
}

func TestCopyVendorFile(t *testing.T) {
	dir := t.TempDir()
	src := writeScannerTestFile(t, dir, "src.js", "hello")
	dst := filepath.Join(dir, "dst.js")

	written, err := copyVendorFile(src, dst)
	if err != nil || written != 5 {
		t.Fatalf("got (%d, %v), want (5, nil)", written, err)
	}

	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != compiledArtifactFilePerm {
		t.Errorf("perm = %o, want %o", perm, compiledArtifactFilePerm)
	}

	_, err = copyVendorFile(filepath.Join(dir, "absent.js"), dst)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: want ErrNotExist, got %v", err)
	}

	_, err = copyVendorFile(src, filepath.Join(dir, "no-dir", "dst.js"))
	if err == nil || !strings.Contains(err.Error(), "create target") {
		t.Errorf("missing target dir: want create error, got %v", err)
	}
}

func TestVendorBuildFile_ErrorPaths(t *testing.T) {
	dir := t.TempDir()

	_, err := vendorBuildFile(filepath.Join(dir, "absent.js"), vendorBuildKindLegacy, dir, "x", "x")
	if err == nil || !strings.Contains(err.Error(), "classify") {
		t.Errorf("unreadable source: want classify error, got %v", err)
	}

	src := writeScannerTestFile(t, dir, "esm/x.js", "export {}")
	blocker := writeScannerTestFile(t, dir, "blocker", "")

	_, err = vendorBuildFile(src, vendorBuildKindLegacy, filepath.Join(blocker, "sub"), "x", "x")
	if err == nil || !strings.Contains(err.Error(), "mkdir vendor x") {
		t.Errorf("target under a file: want mkdir error, got %v", err)
	}
}
