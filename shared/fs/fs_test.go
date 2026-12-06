package fs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// readTestFile returns the contents of path, failing the test on error.
func readTestFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	return string(data)
}

func seedFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestFileWriter_WriteCreatesNewFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "config.txt")
	writer := NewFileWriter(false, false)

	err := writer.Write(target, []byte("hello"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	if got := readTestFile(t, target); got != "hello" {
		t.Fatalf("content = %q, want %q", got, "hello")
	}

	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %o, want 0600", perm)
	}
}

func TestFileWriter_WriteSkipsExisting(t *testing.T) {
	target := filepath.Join(t.TempDir(), "keep.txt")
	seedFile(t, target, "original")

	err := NewFileWriter(false, false).Write(target, []byte("updated"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	if got := readTestFile(t, target); got != "original" {
		t.Fatalf("content = %q, want original", got)
	}
}

func TestFileWriter_WriteOverwritesWhenForced(t *testing.T) {
	target := filepath.Join(t.TempDir(), "overwrite.txt")
	seedFile(t, target, "old")

	err := NewFileWriter(true, false).Write(target, []byte("new"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	if got := readTestFile(t, target); got != "new" {
		t.Fatalf("content = %q, want new", got)
	}
}

func TestFileWriter_WriteDryRun(t *testing.T) {
	target := filepath.Join(t.TempDir(), "dry.txt")

	err := NewFileWriter(true, true).Write(target, []byte("content"))
	if err != nil {
		t.Fatalf("Write: %v", err)
	}

	_, statErr := os.Stat(target)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected file %s not to exist in dryRun mode, err=%v", target, statErr)
	}
}

func TestFileWriter_WriteErrorIsWrapped(t *testing.T) {
	// The parent directory does not exist, so the write fails.
	target := filepath.Join(t.TempDir(), "missing", "file.txt")

	err := NewFileWriter(false, false).Write(target, []byte("x"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Write error = %v, want wrapped ErrNotExist", err)
	}
}
