package nextcore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// lockedSubdir creates parent/locked/f.png and removes every permission from
// parent/locked, so walking parent fails with a permission error. Access is
// restored at cleanup so t.TempDir can remove it.
func lockedSubdir(t *testing.T, parent string) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	locked := filepath.Join(parent, "locked")
	writeAssetTestFile(t, filepath.Join(locked, "f.png"), "png")

	err := os.Chmod(locked, 0o000)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: restoring traversal so t.TempDir cleanup can remove it.
		chmodErr := os.Chmod(locked, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})
}

func TestParseStaticAssets_UnreadableSubdir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		dir     []string
		wantMsg string
	}{
		{name: "public", dir: []string{"public"}, wantMsg: "failed to scan public directory:"},
		{name: "legacy static", dir: []string{"static"}, wantMsg: "failed to scan static directory:"},
		{name: "dist static", dir: []string{".next", "static"}, wantMsg: "failed to scan .next/static directory:"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			projectDir := t.TempDir()
			lockedSubdir(t, filepath.Join(append([]string{projectDir}, test.dir...)...))

			assets, err := ParseStaticAssets(projectDir, "")
			if assets != nil || !errors.Is(err, os.ErrPermission) || !strings.HasPrefix(err.Error(), test.wantMsg) {
				t.Fatalf("ParseStaticAssets = %+v, %v; want %q permission error", assets, err, test.wantMsg)
			}
		})
	}
}

func TestDetectImageAssets_UnreadablePublicSubdir(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()
	publicDir := filepath.Join(projectDir, "public")
	writeAssetTestFile(t, filepath.Join(publicDir, "a.png"), "png")
	lockedSubdir(t, publicDir)

	var buildMeta NextBuildMetadata

	assets, err := detectImageAssets(&buildMeta, projectDir, "")
	if assets != nil || !errors.Is(err, os.ErrPermission) || !strings.HasPrefix(err.Error(), "walk "+publicDir+":") {
		t.Fatalf("detectImageAssets = %+v, %v; want walk permission error", assets, err)
	}
}

func TestCollectMetadataInputs_AssetScanErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		dir     string
		wantMsg string
	}{
		// public/ is walked for images first, so its error surfaces there.
		{name: "public", dir: "public", wantMsg: "walk "},
		// static/ is only scanned by ParseStaticAssets.
		{name: "legacy static", dir: "static", wantMsg: "failed to scan static directory:"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			lockedSubdir(t, filepath.Join(dir, test.dir))

			project := metadataProject{
				cfg:            nil,
				cwd:            dir,
				nextConfig:     nil,
				features:       DetectFeatures(nil),
				packageManager: "npm",
			}

			_, err := collectMetadataInputs(project, func(metadataProject) (*NextBuildMetadata, error) {
				var buildMeta NextBuildMetadata

				return &buildMeta, nil
			})
			if !errors.Is(err, os.ErrPermission) || !strings.HasPrefix(err.Error(), test.wantMsg) {
				t.Fatalf("err = %v, want %q permission error", err, test.wantMsg)
			}
		})
	}
}

func TestCopyStaticAssets_UnreadableSubdir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	lockedSubdir(t, filepath.Join(dir, "public"))

	err := copyStaticAssets()
	if !errors.Is(err, os.ErrPermission) || !strings.HasPrefix(err.Error(), "copy public to .nextdeploy/assets:") {
		t.Fatalf("err = %v, want walk permission error", err)
	}
}

func TestCreateBuildLock_UnmarshalableMetadata(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	payload := pipelineTestPayload()
	payload.NextBuildMetadata.ImagesManifest = make(chan int)

	err := createBuildLock(&payload, "hash", "")
	if err == nil || !strings.HasPrefix(err.Error(), "marshal metadata:") {
		t.Fatalf("err = %v, want marshal metadata error", err)
	}

	for _, name := range []string{MetadataFileName, BuildLockFileName} {
		_, statErr := os.Stat(filepath.Join(dir, name))
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s written despite marshal failure: %v", name, statErr)
		}
	}
}

func TestRunMetadataPipeline_LateFailures(t *testing.T) {
	isolatePipelineGit(t)

	t.Run("collecting inputs fails", func(t *testing.T) {
		dir := t.TempDir()
		writePipelineProject(t, dir)
		// A directory where middleware.ts is expected cannot be read.
		err := os.Mkdir(filepath.Join(dir, "middleware.ts"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		initPipelineGitRepo(t, dir)
		t.Chdir(dir)

		_, err = RefreshMetadata()
		if err == nil || !strings.Contains(err.Error(), "failed to read middleware.ts") {
			t.Fatalf("err = %v, want middleware read error", err)
		}

		_, statErr := os.Stat(filepath.Join(dir, BuildLockFileName))
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("build lock written despite failure: %v", statErr)
		}
	})

	t.Run("ISR tag map write failure is not fatal", func(t *testing.T) {
		dir := t.TempDir()
		writePipelineProject(t, dir)
		// public/ is mirrored into .nextdeploy/assets, so this turns the tag
		// map path into a directory before the tag map is written.
		writeAssetTestFile(t, filepath.Join(dir, "public", "isr-tag-map.json", "x"), "x")
		initPipelineGitRepo(t, dir)
		t.Chdir(dir)

		metadata, err := RefreshMetadata()
		if err != nil {
			t.Fatalf("RefreshMetadata: %v", err)
		}

		if metadata.RouteInfo.ISRRoutes["/blog"] != "blog.html" {
			t.Errorf("ISRRoutes = %v", metadata.RouteInfo.ISRRoutes)
		}

		info, statErr := os.Stat(filepath.Join(dir, AssetsOutputDir, "isr-tag-map.json"))
		if statErr != nil || !info.IsDir() {
			t.Errorf("tag map path should still be the blocking directory: %v, %v", info, statErr)
		}

		_, statErr = os.Stat(filepath.Join(dir, BuildLockFileName))
		if statErr != nil {
			t.Errorf("build lock should be written: %v", statErr)
		}
	})
}
