package nextcore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextbuild"
)

// writeMetadataTestFile writes content to dir/rel, creating parent dirs.
func writeMetadataTestFile(t *testing.T, dir, rel, content string) {
	t.Helper()

	path := filepath.Join(dir, rel)

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestReadBuildMetadataFullBuild(t *testing.T) {
	projectDir := t.TempDir()
	t.Chdir(projectDir)

	writeMetadataTestFile(t, projectDir, ".next/BUILD_ID", "build-123")
	writeMetadataTestFile(t, projectDir, ".next/build-manifest.json", `{"pages":{}}`)
	writeMetadataTestFile(t, projectDir, ".next/server/app-build-manifest.json", `{"pages":{"/":[]}}`)
	writeMetadataTestFile(t, projectDir, ".next/prerender-manifest.json", `{"version":4}`)
	writeMetadataTestFile(t, projectDir, ".next/routes-manifest.json", "not json")
	writeMetadataTestFile(t, projectDir, ".next/diagnostics/build.json", "{}")

	meta, err := ReadBuildMetadata(projectDir, "")
	if err != nil {
		t.Fatalf("ReadBuildMetadata: %v", err)
	}

	if meta.BuildID != "build-123" {
		t.Errorf("BuildID = %q", meta.BuildID)
	}

	if meta.BuildManifest == nil || meta.AppBuildManifest == nil || meta.PrerenderManifest == nil {
		t.Errorf("expected manifests to be read: %+v", meta)
	}

	if meta.RoutesManifest != nil || meta.ImagesManifest != nil || meta.ReactLoadableManifest != nil {
		t.Errorf("malformed or missing manifests must be nil: %+v", meta)
	}

	if !slices.Equal(meta.Diagnostics, []string{"build.json"}) {
		t.Errorf("Diagnostics = %v", meta.Diagnostics)
	}

	if meta.HasAppRouter {
		t.Error("no app dir and no app-path-routes manifest: HasAppRouter should be false")
	}

	if !pathExists(filepath.Join(projectDir, ".nextdeploy")) {
		t.Error(".nextdeploy should be created in the working directory")
	}
}

func TestReadBuildMetadataAppRouterFromManifest(t *testing.T) {
	projectDir := t.TempDir()
	t.Chdir(projectDir)

	writeMetadataTestFile(t, projectDir, "build/BUILD_ID", "b")
	writeMetadataTestFile(t, projectDir, "build/app-path-routes-manifest.json", `{"/page":"/"}`)
	writeMetadataTestFile(t, projectDir, "build/app-build-manifest.json", `{"top":true}`)
	writeMetadataTestFile(t, projectDir, "build/server/app-build-manifest.json", `{"server":true}`)

	meta, err := ReadBuildMetadata(projectDir, "build")
	if err != nil {
		t.Fatal(err)
	}

	if !meta.HasAppRouter {
		t.Error("app-path-routes manifest present: HasAppRouter should be true")
	}

	top, isMap := meta.AppBuildManifest.(map[string]any)
	if fromTop, isBool := top["top"].(bool); !isMap || !isBool || !fromTop {
		t.Errorf("top-level app-build-manifest should win: %v", meta.AppBuildManifest)
	}
}

func TestReadBuildMetadataMissingBuildID(t *testing.T) {
	projectDir := t.TempDir()
	t.Chdir(projectDir)

	_, err := ReadBuildMetadata(projectDir, ".next")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want ErrNotExist for missing BUILD_ID, got %v", err)
	}
}

func TestReadBuildMetadataWorkDirBlocked(t *testing.T) {
	projectDir := t.TempDir()
	t.Chdir(projectDir)
	writeMetadataTestFile(t, projectDir, ".nextdeploy", "a file, not a dir")

	_, err := ReadBuildMetadata(projectDir, ".next")
	if err == nil {
		t.Fatal("expected an error when .nextdeploy cannot be created")
	}
}

func TestHasAppRouterDir(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		dir  string
		want bool
	}{
		{name: "none", dir: "", want: false},
		{name: "app", dir: "app", want: true},
		{name: "src/app", dir: filepath.Join("src", "app"), want: true},
		{name: "pages only", dir: "pages", want: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			projectDir := t.TempDir()
			if testCase.dir != "" {
				err := os.MkdirAll(filepath.Join(projectDir, testCase.dir), 0o750)
				if err != nil {
					t.Fatal(err)
				}
			}

			if got := hasAppRouterDir(projectDir); got != testCase.want {
				t.Fatalf("hasAppRouterDir = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestReadManifestJSONErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeMetadataTestFile(t, dir, "bad.json", "{")

	_, err := readManifestJSON(dir, "missing.json")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing: got %v", err)
	}

	_, err = readManifestJSON(dir, "bad.json")
	if err == nil {
		t.Error("malformed JSON should error")
	}

	if readOptionalManifest(dir, "bad.json") != nil {
		t.Error("readOptionalManifest should swallow decode errors")
	}

	if readAppBuildManifest(dir) != nil {
		t.Error("no app-build-manifest anywhere should be nil")
	}
}

func TestListNextDiagnostics(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if got := listNextDiagnostics(dir); got != nil {
		t.Fatalf("missing dir: got %v", got)
	}

	writeMetadataTestFile(t, dir, "diagnostics/a.json", "{}")
	writeMetadataTestFile(t, dir, "diagnostics/b.json", "{}")

	if got := listNextDiagnostics(dir); !slices.Equal(got, []string{"a.json", "b.json"}) {
		t.Fatalf("got %v", got)
	}
}

func TestDetectOutputMode(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		output string
		useCfg bool
		files  map[string]string
		dist   string
		want   OutputMode
	}{
		{name: "config export", output: "export", useCfg: true, files: nil, dist: "", want: OutputModeExport},
		{name: "config standalone", output: "standalone", useCfg: true, files: nil, dist: "", want: OutputModeStandalone},
		{name: "config unknown falls back", output: "server", useCfg: true, files: nil, dist: "", want: OutputModeDefault},
		{name: "nil config, nothing on disk", output: "", useCfg: false, files: nil, dist: "", want: OutputModeDefault},
		{
			name: "standalone dir in default dist", output: "", useCfg: false,
			files: map[string]string{".next/standalone/server.js": ""}, dist: "",
			want: OutputModeStandalone,
		},
		{
			name: "standalone dir in custom dist", output: "", useCfg: false,
			files: map[string]string{"build/standalone/server.js": ""}, dist: "build",
			want: OutputModeStandalone,
		},
		{
			name: "raw config single quotes", output: "", useCfg: false,
			files: map[string]string{"next.config.mjs": "export default { output: 'export' }"}, dist: "",
			want: OutputModeExport,
		},
		{
			name: "raw config double quotes", output: "", useCfg: false,
			files: map[string]string{"next.config.ts": `const c = { output: "export" }`}, dist: "",
			want: OutputModeExport,
		},
		{
			name: "raw config without export", output: "", useCfg: false,
			files: map[string]string{"next.config.js": "module.exports = {}"}, dist: "",
			want: OutputModeDefault,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			projectDir := t.TempDir()
			for rel, content := range testCase.files {
				writeMetadataTestFile(t, projectDir, rel, content)
			}

			var cfg *NextConfig
			if testCase.useCfg {
				cfg = new(NextConfig)
				cfg.Output = testCase.output
			}

			if got := detectOutputMode(projectDir, cfg, testCase.dist); got != testCase.want {
				t.Fatalf("detectOutputMode = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestRunNextBuildCommand(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()

	err := runNextBuildCommand(context.Background(), projectDir, "printf ok > marker")
	if err != nil {
		t.Fatalf("successful command: %v", err)
	}

	if !pathExists(filepath.Join(projectDir, "marker")) {
		t.Fatal("command should run in projectDir")
	}

	err = runNextBuildCommand(context.Background(), projectDir, "echo boom >&2; exit 3")

	if _, isBuildErr := errors.AsType[*nextbuild.BuildError](err); !isBuildErr {
		t.Fatalf("want *nextbuild.BuildError, got %T %v", err, err)
	}
}

func TestCollectBuildMetadata(t *testing.T) {
	projectDir := t.TempDir()
	t.Chdir(projectDir)

	meta, err := CollectBuildMetadata("mkdir -p .next && printf b1 > .next/BUILD_ID", "")
	if err != nil {
		t.Fatalf("CollectBuildMetadata: %v", err)
	}

	if meta.BuildID != "b1" {
		t.Fatalf("BuildID = %q", meta.BuildID)
	}

	_, err = CollectBuildMetadata("exit 1", "")

	if _, isBuildErr := errors.AsType[*nextbuild.BuildError](err); !isBuildErr {
		t.Fatalf("failing build: want *nextbuild.BuildError, got %v", err)
	}
}

// A next.config distDir moves the build output; reading .next after such a
// build failed with "failed to read BUILD_ID".
func TestCollectBuildMetadataCustomDistDir(t *testing.T) {
	projectDir := t.TempDir()
	t.Chdir(projectDir)

	meta, err := CollectBuildMetadata("mkdir -p build && printf b2 > build/BUILD_ID", "build")
	if err != nil {
		t.Fatalf("CollectBuildMetadata with distDir build: %v", err)
	}

	if meta.BuildID != "b2" {
		t.Fatalf("BuildID = %q, want b2", meta.BuildID)
	}
}

func TestCollectBuildMetadataWorkDirBlocked(t *testing.T) {
	projectDir := t.TempDir()
	t.Chdir(projectDir)
	writeMetadataTestFile(t, projectDir, ".nextdeploy", "file")

	_, err := CollectBuildMetadata("true", "")
	if err == nil {
		t.Fatal("expected error when .nextdeploy cannot be created")
	}
}
