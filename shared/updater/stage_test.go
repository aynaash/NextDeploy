package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// stagedLeftovers lists ".<base>.new-*" files in dir.
func stagedLeftovers(t *testing.T, dir, base string) []string {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(dir, "."+base+".new-*"))
	if err != nil {
		t.Fatal(err)
	}

	return matches
}

// Regression (D6): the new binary was renamed in from os.MkdirTemp, a
// different filesystem when /tmp is tmpfs, so the "atomic" replace fell back
// to `mv`, a copy that a crash could leave truncated.
func TestInstallRelease_StagesNextToTheTarget(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("new-binary"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")

	var (
		renameMu sync.Mutex
		renamed  []string
	)

	fix.upd.rename = func(oldPath, newPath string) error {
		renameMu.Lock()

		renamed = append(renamed, oldPath)

		renameMu.Unlock()

		return os.Rename(oldPath, newPath)
	}

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, DefaultUpdateOptions())
	if err != nil {
		t.Fatalf("selfUpdate: %v\n%s", err, fix.out)
	}

	dir := filepath.Dir(fix.currentBin)
	if len(renamed) != 1 || filepath.Dir(renamed[0]) != dir ||
		!strings.HasPrefix(filepath.Base(renamed[0]), "."+cliBinary+".new-") {
		t.Fatalf("the new binary must be renamed in from %s/.%s.new-*, renamed: %v", dir, cliBinary, renamed)
	}

	if fix.runner.called("mv") || fix.runner.called("sudo mv") {
		t.Fatalf("no mv fallback may run, calls: %v", fix.runner.calls)
	}

	if got := readTestFile(t, fix.currentBin); string(got) != "new-binary" {
		t.Fatalf("installed binary = %q", got)
	}

	if left := stagedLeftovers(t, dir, cliBinary); len(left) != 0 {
		t.Fatalf("staged files left behind: %v", left)
	}
}

// A failed replace removes the staged copy.
func TestInstallRelease_RemovesStagedFileWhenReplaceFails(t *testing.T) {
	rel := fakeRelease{tag: "v1.4.0", binaryBase: cliBinary, binary: []byte("new-binary"), checksum: ""}
	fix := newSelfUpdateFixture(t, rel, "v1.4.0")
	fix.upd.rename = func(string, string) error { return errFake }

	err := fix.upd.selfUpdate(context.Background(), "v1.3.0", cliBinary, DefaultUpdateOptions())
	if !errors.Is(err, errFake) {
		t.Fatalf("want the rename failure, got %v", err)
	}

	if left := stagedLeftovers(t, filepath.Dir(fix.currentBin), cliBinary); len(left) != 0 {
		t.Fatalf("staged files left behind: %v", left)
	}
}

func TestStageBinary(t *testing.T) {
	t.Run("writable dir", func(t *testing.T) {
		src := writeTestFile(t, filepath.Join(t.TempDir(), "new"), []byte("bin"))
		dst := filepath.Join(t.TempDir(), "nextdeploy")
		runner := newFakeRunner(nil)
		upd, _ := testUpdater(t, runner)

		staged, err := upd.stageBinary(context.Background(), src, dst)
		if err != nil {
			t.Fatal(err)
		}

		if filepath.Dir(staged) != filepath.Dir(dst) || string(readTestFile(t, staged)) != "bin" {
			t.Fatalf("staged = %s", staged)
		}

		info, err := os.Stat(staged)
		if err != nil || info.Mode().Perm() != execPerm {
			t.Fatalf("staged mode = %v, %v", info, err)
		}

		if len(runner.calls) != 0 {
			t.Fatalf("no sudo needed, calls: %v", runner.calls)
		}
	})

	t.Run("missing source is not retried with sudo", func(t *testing.T) {
		runner := newFakeRunner(nil)
		upd, _ := testUpdater(t, runner)

		_, err := upd.stageBinary(context.Background(), filepath.Join(t.TempDir(), "missing"),
			filepath.Join(t.TempDir(), "nextdeploy"))
		if !errors.Is(err, os.ErrNotExist) || len(runner.calls) != 0 {
			t.Fatalf("err = %v, calls = %v", err, runner.calls)
		}
	})

	t.Run("read-only dir stages with sudo", func(t *testing.T) {
		dir := readOnlyDir(t)
		src := writeTestFile(t, filepath.Join(t.TempDir(), "new"), []byte("bin"))
		dst := filepath.Join(dir, "nextdeploy")
		runner := newFakeRunner(func(string, []string) ([]byte, error) { return nil, nil })
		upd, _ := testUpdater(t, runner)

		staged, err := upd.stageBinary(context.Background(), src, dst)
		if err != nil {
			t.Fatal(err)
		}

		if filepath.Dir(staged) != dir || !runner.called("sudo install -m 755 "+src+" "+staged) ||
			!runner.called("sudo sync") {
			t.Fatalf("staged = %s, calls = %v", staged, runner.calls)
		}
	})

	t.Run("sudo failure is reported", func(t *testing.T) {
		dir := readOnlyDir(t)
		src := writeTestFile(t, filepath.Join(t.TempDir(), "new"), []byte("bin"))
		upd, _ := testUpdater(t, newFakeRunner(nil))

		_, err := upd.stageBinary(context.Background(), src, filepath.Join(dir, "nextdeploy"))
		if !errors.Is(err, errFake) {
			t.Fatalf("want the sudo failure, got %v", err)
		}
	})
}

// readOnlyDir returns a dir the test cannot create files in.
func readOnlyDir(t *testing.T) string {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := t.TempDir()

	err := os.Chmod(dir, 0o500) //nolint:gosec // G302: read-only, but searchable.
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		restoreErr := os.Chmod(dir, 0o700) //nolint:gosec // G302: restore so t.TempDir can clean up.
		if restoreErr != nil {
			t.Error(restoreErr)
		}
	})

	return dir
}

func TestWriteStaged_RemovesPartialFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	// A directory as the source opens but fails to read.
	_, err := writeStaged(dir, dir, ".nextdeploy.new-*")
	if err == nil {
		t.Fatal("copying a directory must fail")
	}

	if left := stagedLeftovers(t, dir, cliBinary); len(left) != 0 {
		t.Fatalf("partial staged file left behind: %v", left)
	}
}

func TestSyncDir_IgnoresMissingDir(t *testing.T) {
	syncDir(filepath.Join(t.TempDir(), "missing"))
	syncDir(t.TempDir())
}

func TestRemoveWithSudo_NamesTheFile(t *testing.T) {
	upd, out := testUpdater(t, newFakeRunner(nil))
	path := filepath.Join(t.TempDir(), "staged")
	writeTestFile(t, filepath.Join(mkdir(t, path), "child"), []byte("x"))

	upd.removeWithSudo(context.Background(), path, "staged binary")

	if !strings.Contains(out.String(), "could not remove staged binary "+path) {
		t.Fatalf("output:\n%s", out)
	}
}
