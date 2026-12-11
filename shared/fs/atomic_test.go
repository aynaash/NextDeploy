package fs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errAtomicTestHook = errors.New("hook refused")

// atomicTestLeftovers lists the files in dir other than keep.
func atomicTestLeftovers(t *testing.T, dir, keep string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var left []string

	for _, entry := range entries {
		if entry.Name() != keep {
			left = append(left, entry.Name())
		}
	}

	return left
}

func TestWriteFileAtomicReplacesTheFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "bans")
	seedFile(t, path, "old")

	var prepared, checked string

	err := WriteFileAtomic(path, []byte("new"), 0o640, AtomicOptions{
		TempPattern: ".bans.custom-*",
		Prepare: func(file *os.File) error {
			prepared = file.Name()

			return nil
		},
		Check: func(tmpPath string) error {
			checked = readTestFile(t, tmpPath)

			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := readTestFile(t, path); got != "new" {
		t.Errorf("content = %q", got)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, %v", info, err)
	}

	if !strings.HasPrefix(filepath.Base(prepared), ".bans.custom-") || checked != "new" {
		t.Errorf("prepare saw %q, check read %q", prepared, checked)
	}

	if left := atomicTestLeftovers(t, dir, "bans"); len(left) != 0 {
		t.Errorf("temp files left: %q", left)
	}
}

// TestWriteFileAtomicFailures leaves the old file and no temp file behind,
// whichever step fails.
func TestWriteFileAtomicFailures(t *testing.T) {
	t.Parallel()

	refuse := func(*os.File) error { return errAtomicTestHook }
	refuseCheck := func(string) error { return errAtomicTestHook }

	tests := []struct {
		name string
		opts AtomicOptions
	}{
		{name: "prepare", opts: AtomicOptions{TempPattern: "", Prepare: refuse, Check: nil}},
		{name: "check", opts: AtomicOptions{TempPattern: "", Prepare: nil, Check: refuseCheck}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, "token")
			seedFile(t, path, "old")

			err := WriteFileAtomic(path, []byte("new"), 0o600, test.opts)
			if !errors.Is(err, errAtomicTestHook) || !strings.HasPrefix(err.Error(), "write "+path+": ") {
				t.Errorf("err = %v", err)
			}

			if got := readTestFile(t, path); got != "old" {
				t.Errorf("file changed to %q", got)
			}

			if left := atomicTestLeftovers(t, dir, "token"); len(left) != 0 {
				t.Errorf("temp files left: %q", left)
			}
		})
	}
}

func TestWriteFileAtomicCannotCreateOrRename(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := WriteFileAtomic(filepath.Join(dir, "missing", "f"), []byte("x"), 0o600, AtomicOptions{TempPattern: "", Prepare: nil, Check: nil})
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing dir: %v", err)
	}

	// A non-empty directory can't be renamed over.
	target := filepath.Join(dir, "target")

	err = os.MkdirAll(filepath.Join(target, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = WriteFileAtomic(target, []byte("x"), 0o600, AtomicOptions{TempPattern: "", Prepare: nil, Check: nil})
	if err == nil || !strings.HasPrefix(err.Error(), "write "+target) {
		t.Errorf("rename over a directory: %v", err)
	}

	if left := atomicTestLeftovers(t, dir, "target"); len(left) != 0 {
		t.Errorf("temp files left: %q", left)
	}
}

func TestFillSyncedFailsOnAClosedFile(t *testing.T) {
	t.Parallel()

	file, err := os.CreateTemp(t.TempDir(), "f")
	if err != nil {
		t.Fatal(err)
	}

	err = file.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = fillSynced(file, []byte("x"), 0o600, nil)
	if !errors.Is(err, os.ErrClosed) || !strings.HasPrefix(err.Error(), "temp file") {
		t.Errorf("err = %v", err)
	}
}

func TestRemoveIfPresent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "tmp")
	seedFile(t, file, "")

	err := removeIfPresent(file)
	if err != nil {
		t.Errorf("present: %v", err)
	}

	err = removeIfPresent(file)
	if err != nil {
		t.Errorf("absent: %v", err)
	}

	full := filepath.Join(dir, "full")

	err = os.MkdirAll(filepath.Join(full, "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = removeIfPresent(full)
	if err == nil || !strings.HasPrefix(err.Error(), "remove ") {
		t.Errorf("non-empty dir: %v", err)
	}
}

// TestWriteFileAtomicReportsADirSyncFailure: the rename has happened, but a
// directory that cannot be opened for the fsync is still an error.
func TestWriteFileAtomicReportsADirSyncFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "f")

	err := os.Chmod(dir, 0o300) //nolint:gosec // G302: write+search but no read, so only the directory open fails.
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		chmodErr := os.Chmod(dir, 0o700) //nolint:gosec // G302: restore the temp dir so t.TempDir can remove it.
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	err = WriteFileAtomic(path, []byte("x"), 0o600, AtomicOptions{TempPattern: "", Prepare: nil, Check: nil})
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "sync dir "+dir) {
		t.Errorf("err = %v", err)
	}
}

func TestSyncDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := SyncDir(dir)
	if err != nil {
		t.Errorf("existing dir: %v", err)
	}

	err = SyncDir(filepath.Join(dir, "missing"))
	if !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "sync dir ") {
		t.Errorf("missing dir: %v", err)
	}
}
