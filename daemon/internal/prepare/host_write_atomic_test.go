package prepare

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestLocalHostWriteFileReplacesFile pins that LocalHost.WriteFile renames a
// new file over path instead of truncating it in place, so a crash mid-write
// leaves the old sshd drop-in or unit whole.
func TestLocalHostWriteFileReplacesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "unit.service")
	old := []byte("old\n")

	err := os.WriteFile(path, old, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "old-link")

	err = os.Link(path, link)
	if err != nil {
		t.Fatal(err)
	}

	host := testLocalHost(0)

	err = host.WriteFile(path, []byte("new\n"), 0o644)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if os.SameFile(before, after) {
		t.Error("WriteFile wrote in place; want a rename over the file")
	}

	if mode := after.Mode().Perm(); mode != 0o644 {
		t.Errorf("mode = %o, want 644", mode)
	}

	kept, err := os.ReadFile(filepath.Clean(link))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(kept, old) {
		t.Errorf("old file changed to %q", kept)
	}

	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "new\n" {
		t.Errorf("content = %q", got)
	}
}
