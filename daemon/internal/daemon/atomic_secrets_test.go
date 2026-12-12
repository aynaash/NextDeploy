package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// errCrossDeviceText has EXDEV's Linux wording without being EXDEV.
var errCrossDeviceText = errors.New("invalid cross-device link")

func TestIsCrossDevice(t *testing.T) {
	t.Parallel()

	exdev := &os.LinkError{Op: "rename", Old: "/a", New: "/b", Err: syscall.EXDEV}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "EXDEV", err: exdev, want: true},
		{name: "wrapped EXDEV", err: fmt.Errorf("move release: %w", exdev), want: true},
		{name: "message only", err: errCrossDeviceText, want: false},
		{name: "other errno", err: &os.LinkError{Op: "rename", Old: "/a", New: "/b", Err: syscall.ENOENT}, want: false},
		{name: "nil", err: nil, want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := isCrossDevice(test.err); got != test.want {
				t.Errorf("isCrossDevice(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

// TestWriteRootOnlyFileSyncsDir: the rename must be fsynced through the
// directory, or a power loss can undo it. A directory that can be written
// but not opened shows the sync is attempted: the write used to succeed.
func TestWriteRootOnlyFileSyncsDir(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root opens a directory whatever its mode")
	}

	dir := filepath.Join(t.TempDir(), "store")

	err := os.Mkdir(dir, 0o300)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		chmodErr := os.Chmod(dir, secretsDirPerm)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	err = writeRootOnlyFile(filepath.Join(dir, "app.env"), []byte("K=v\n"))
	if err == nil || !strings.Contains(err.Error(), "sync dir") {
		t.Fatalf("writeRootOnlyFile = %v, want the directory sync attempted (and failing here)", err)
	}
}

// TestSaveSecretsDoesNotFollowSymlink: the secret store is written by
// temp file and rename, so a link at the store path is replaced, never
// written through. os.WriteFile used to follow it.
func TestSaveSecretsDoesNotFollowSymlink(t *testing.T) {
	t.Parallel()

	handler := newTestHandler(t, nil)

	outside := filepath.Join(t.TempDir(), "outside")

	err := os.WriteFile(outside, []byte("untouched"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	storePath := filepath.Join(handler.secretsStoreDir(), "linked.json")

	err = os.Symlink(outside, storePath)
	if err != nil {
		t.Fatal(err)
	}

	err = handler.saveSecrets("linked", map[string]string{"K": "v"})
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Clean(outside))
	if err != nil || string(data) != "untouched" {
		t.Errorf("link target = %q, %v: the write followed the link", data, err)
	}

	info, err := os.Lstat(storePath)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != secretsFilePerm {
		t.Errorf("store file = %v, %v, want a regular 0600 file", info, err)
	}
}
