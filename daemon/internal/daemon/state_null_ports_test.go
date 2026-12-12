package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestStateManagerNullPortsDoesNotPanic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")

	err := os.WriteFile(path, []byte(`{"ports": null}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	manager := NewStateManager(path)
	manager.SetPort("app", 3001)

	if got := manager.GetPort("app"); got != 3001 {
		t.Errorf("port = %d, want 3001", got)
	}
}

// TestStateManagerSaveReplacesFile pins that Save never writes into the
// existing state.json in place: it renames a new file over it, so a crash
// mid-write leaves the old file whole.
func TestStateManagerSaveReplacesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	old := []byte(`{"ports":{"old":3000}}`)

	err := os.WriteFile(path, old, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// A hard link keeps the old inode reachable, the way a crash before the
	// rename would leave it.
	link := filepath.Join(dir, "old-link")

	err = os.Link(path, link)
	if err != nil {
		t.Fatal(err)
	}

	manager := NewStateManager(path)
	manager.SetPort("new", 3001)

	err = manager.Save()
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if os.SameFile(before, after) {
		t.Error("Save wrote state.json in place; want a rename over it")
	}

	kept, err := os.ReadFile(filepath.Clean(link))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(kept, old) {
		t.Errorf("old file changed to %q", kept)
	}
}
