package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStateManagerSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")

	manager := NewStateManager(path)
	if manager.GetPort("app") != 0 || manager.GetFingerprint() != nil {
		t.Fatal("a fresh state must be empty")
	}

	fingerprint := &EnvFingerprint{Node: "24.16.0", Bun: "", Glibc: "2.43", Arch: "arm64", OS: "linux"}

	manager.SetPort("app", 3001)
	manager.SetFingerprint(fingerprint)

	err := manager.Save()
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != stateManagerFilePerm {
		t.Errorf("state mode = %o, want %o", info.Mode().Perm(), stateManagerFilePerm)
	}

	reloaded := NewStateManager(path)
	if got := reloaded.GetPort("app"); got != 3001 {
		t.Errorf("reloaded port = %d, want 3001", got)
	}

	if got := reloaded.GetFingerprint(); got == nil || *got != *fingerprint {
		t.Errorf("reloaded fingerprint = %+v, want %+v", got, fingerprint)
	}
}

func TestStateManagerLoadErrors(t *testing.T) {
	dir := t.TempDir()

	corrupt := filepath.Join(dir, "corrupt.json")

	err := os.WriteFile(corrupt, []byte("{not json"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	manager := NewStateManager(corrupt)

	err = manager.load()
	if err == nil || !strings.Contains(err.Error(), "parse state") {
		t.Errorf("corrupt load err = %v, want parse failure", err)
	}

	// The constructor still returns a usable manager.
	manager.SetPort("app", 1)

	unreadable := filepath.Join(dir, "dir.json")

	err = os.Mkdir(unreadable, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = NewStateManager(unreadable).load()
	if err == nil || !strings.Contains(err.Error(), "read state") {
		t.Errorf("directory load err = %v, want read failure", err)
	}
}

func TestStateManagerSaveErrors(t *testing.T) {
	dir := t.TempDir()

	blocker := filepath.Join(dir, "file")

	err := os.WriteFile(blocker, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = NewStateManager(filepath.Join(blocker, "state.json")).Save()
	if err == nil || !strings.Contains(err.Error(), "create state dir") {
		t.Errorf("err = %v, want create failure", err)
	}

	target := filepath.Join(dir, "state.json")

	err = os.Mkdir(target, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	manager := NewStateManager(filepath.Join(dir, "other.json"))
	manager.path = target

	err = manager.Save()
	if err == nil || !strings.Contains(err.Error(), "write state") {
		t.Errorf("err = %v, want write failure", err)
	}
}
