package updater

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Regression (B10): isDevBinaryPath matched any path containing "temp" and
// missed the real temp dirs (macOS /var/folders/.../T, /tmp).
func TestIsDevBinaryPathIn(t *testing.T) {
	if runtime.GOOS == goosWindows {
		t.Skip("POSIX paths")
	}

	roots := []string{"/var/folders/x/T/", "/tmp"}
	tests := map[string]bool{
		"/home/u/templates/bin/nextdeploy":                  false,
		"/opt/contemporary/nextdeploy":                      false,
		"/usr/local/bin/nextdeploy":                         false,
		"/var/folders/x/T/go-build123/b001/exe/nextdeploy":  true,
		"/var/folders/x/T/nextdeploy":                       true,
		"/var/folders/x/Tmore/nextdeploy":                   false,
		"/home/u/.cache/go-build/ab/exe/nextdeploy":         true,
		"/home/u/Library/Caches/go-build/ab/exe/nextdeploy": true,
		"/tmp/nd":                              true,
		"/tmp":                                 true,
		"/home/u/go-builder/nextdeploy":        false,
		"/home/u/my-go-build-tools/nextdeploy": false,
	}

	for path, want := range tests {
		if got := isDevBinaryPathIn(path, roots); got != want {
			t.Errorf("isDevBinaryPathIn(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestIsDevBinaryPathIn_IgnoresFilesystemRootAsTempDir(t *testing.T) {
	if isDevBinaryPathIn(filepath.FromSlash("/usr/local/bin/nextdeploy"), []string{string(filepath.Separator)}) {
		t.Fatal("a temp dir of / must not make every path a temp path")
	}
}

// The real os.TempDir is a temp root, through symlinks too: on macOS
// $TMPDIR is under /var, a link to /private/var.
func TestIsDevBinaryPathIn_RealTempDir(t *testing.T) {
	dir := t.TempDir()
	bin := writeTestFile(t, filepath.Join(dir, "nextdeploy"), []byte("x"))

	if !isDevBinaryPathIn(bin, tempRoots()) {
		t.Fatalf("%s is under os.TempDir() (%s) and must count as temp", bin, os.TempDir())
	}

	resolved, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}

	if !isDevBinaryPathIn(resolved, tempRoots()) {
		t.Fatalf("resolved path %s must count as temp", resolved)
	}
}

func TestIsGoBuildElem(t *testing.T) {
	tests := map[string]bool{
		"go-build":       true,
		"go-build123456": true,
		"go-builder":     false,
		"go-build12a":    false,
		"my-go-build":    false,
	}

	for elem, want := range tests {
		if got := isGoBuildElem(elem); got != want {
			t.Errorf("isGoBuildElem(%q) = %v, want %v", elem, got, want)
		}
	}
}

func TestTempRoots(t *testing.T) {
	roots := tempRoots()
	if len(roots) == 0 || roots[0] != os.TempDir() {
		t.Fatalf("tempRoots = %v, want os.TempDir() first", roots)
	}
}

func TestPathForms(t *testing.T) {
	dir := t.TempDir()
	target := mkdir(t, filepath.Join(dir, "real"))
	link := filepath.Join(dir, "link")

	err := os.Symlink(target, link)
	if err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	forms := pathForms(link)

	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}

	if len(forms) != 2 || forms[0] != link || forms[1] != resolvedTarget {
		t.Fatalf("pathForms(%s) = %v, want [%s %s]", link, forms, link, resolvedTarget)
	}

	if got := pathForms("/no/such/path"); len(got) != 1 {
		t.Fatalf("a missing path has one form, got %v", got)
	}
}

func TestIsWithin(t *testing.T) {
	tests := []struct {
		path, root string
		want       bool
	}{
		{"/tmp/a", "/tmp", true},
		{"/tmp", "/tmp", true},
		{"/tmpfoo/a", "/tmp", false},
		{"/var/tmp", "/tmp", false},
		{"/..a/b", "/", true},
	}

	for _, test := range tests {
		if got := isWithin(filepath.FromSlash(test.path), filepath.FromSlash(test.root)); got != test.want {
			t.Errorf("isWithin(%q, %q) = %v, want %v", test.path, test.root, got, test.want)
		}
	}
}

// resolveCurrentBinary refuses a binary in a temp dir and accepts an install
// path that merely contains "temp".
func TestResolveCurrentBinary_TempDirs(t *testing.T) {
	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.tempRoots = []string{"/tmp"}

	upd.executable = func() (string, error) { return "/tmp/nd/nextdeploy", nil }

	_, err := upd.resolveCurrentBinary(cliBinary)
	if !errors.Is(err, errUnsafeBinaryPath) {
		t.Fatalf("a /tmp binary must be refused, got %v", err)
	}

	upd.executable = func() (string, error) { return "/home/u/templates/bin/nextdeploy", nil }

	got, err := upd.resolveCurrentBinary(cliBinary)
	if err != nil || got != "/home/u/templates/bin/nextdeploy" {
		t.Fatalf("an install under templates/ must be accepted, got %q, %v", got, err)
	}
}

func TestHasGoBuildElemAndUnderTempRoot(t *testing.T) {
	if !hasGoBuildElem([]string{"/a/b", "/x/go-build9/y"}) || hasGoBuildElem([]string{"/a/go-builder"}) {
		t.Fatal("hasGoBuildElem")
	}

	if !underTempRoot([]string{"/tmp/x"}, []string{"/", "/tmp"}) || underTempRoot([]string{"/opt/x"}, []string{"/tmp"}) {
		t.Fatal("underTempRoot")
	}
}
