package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestPersistConfigReplacesFile pins that persistConfig never rewrites the
// file holding the daemon secret in place: it renames a new file over it,
// so a crash mid-write leaves the old secret whole.
func TestPersistConfigReplacesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.json")
	old := []byte(`{"old":true}`)

	err := os.WriteFile(path, old, configFileMode)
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

	err = persistConfig(path, defaultDaemonConfig("", ""))
	if err != nil {
		t.Fatalf("persistConfig: %v", err)
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if os.SameFile(before, after) {
		t.Error("persistConfig wrote in place; want a rename over the file")
	}

	if mode := after.Mode().Perm(); mode != configFileMode {
		t.Errorf("mode = %o, want %o", mode, configFileMode)
	}

	kept, err := os.ReadFile(filepath.Clean(link))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(kept, old) {
		t.Errorf("old file changed to %q", kept)
	}
}
