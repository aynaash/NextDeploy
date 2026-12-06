package nextcompile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractRuntimeFile(t *testing.T) {
	runtimeDir := t.TempDir()

	target, err := extractRuntimeFile(runtimeDir, "runtime_src/next_shims/cache.mjs")
	if err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join(runtimeDir, "next_shims", "cache.mjs"); target != want {
		t.Errorf("target = %s, want %s", target, want)
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != compiledArtifactFilePerm {
		t.Errorf("perm = %o, want %o", perm, compiledArtifactFilePerm)
	}
}

func TestExtractRuntimeFile_ErrorPaths(t *testing.T) {
	_, err := extractRuntimeFile(t.TempDir(), "runtime_src/does-not-exist.mjs")
	if err == nil || !strings.Contains(err.Error(), "read embedded") {
		t.Errorf("missing embed: want read error, got %v", err)
	}

	blocked := writeScannerTestFile(t, t.TempDir(), "file", "")

	_, err = extractRuntimeFile(blocked, "runtime_src/next_shims/cache.mjs")
	if err == nil || !strings.Contains(err.Error(), "mkdir") {
		t.Errorf("runtime dir under a file: want mkdir error, got %v", err)
	}
}

func TestExtractRuntime_MkdirFailure(t *testing.T) {
	blocked := writeScannerTestFile(t, t.TempDir(), "file", "")

	_, err := ExtractRuntime(blocked)
	if err == nil || !strings.Contains(err.Error(), "mkdir runtime") {
		t.Errorf("want mkdir runtime error, got %v", err)
	}
}

func TestRuntimeSourceFiles_OnlyShippableMJS(t *testing.T) {
	files, err := RuntimeSourceFiles()
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range files {
		if filepath.Ext(file) != ".mjs" || isDevOnlyRuntimeFile(file) || !strings.HasPrefix(file, "runtime_src/") {
			t.Errorf("unexpected runtime source entry %s", file)
		}
	}
}
