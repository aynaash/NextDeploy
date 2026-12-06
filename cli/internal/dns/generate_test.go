package dns

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateServerlessGuideWritesFile(t *testing.T) {
	t.Chdir(t.TempDir())

	err := GenerateServerlessGuide(testDomain, testCFDomain, testRecords())
	if err != nil {
		t.Fatalf("GenerateServerlessGuide: %v", err)
	}

	got, err := os.ReadFile(GuidePath)
	if err != nil {
		t.Fatalf("read guide: %v", err)
	}

	for _, want := range []string{testDomain, testCFDomain, "_a1b2"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("serverless guide missing %q", want)
		}
	}
}

// A template error must fail before anything touches the disk.
func TestGenerateUnknownTemplateWritesNothing(t *testing.T) {
	t.Chdir(t.TempDir())

	err := generate("missing.md.tmpl", vpsData(testDomain, testServerIP, testTime()))
	if err == nil || !strings.Contains(err.Error(), "render DNS guide missing.md.tmpl") {
		t.Fatalf("err = %v, want render error", err)
	}

	_, statErr := os.Stat(filepath.Dir(GuidePath))
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("guide dir created despite render failure: %v", statErr)
	}
}

func TestGenerateReportsFileWriteError(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// A directory where dns.md should be makes WriteFile fail after MkdirAll succeeds.
	err := os.MkdirAll(filepath.Join(dir, GuidePath), guideDirMode)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	err = GenerateVPSGuide(testDomain, testServerIP)
	if err == nil || !strings.HasPrefix(err.Error(), "write DNS guide:") {
		t.Fatalf("err = %v, want write DNS guide error", err)
	}
}
