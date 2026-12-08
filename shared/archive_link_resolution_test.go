package shared

import (
	"archive/tar"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A link name whose ".." steps come after a component that is (or later
// becomes) an in-archive symlink is resolved by the OS from the symlink's
// target, not lexically. "deep/up -> ../../.." is dest itself, so
// "deep/up/../../../etc/passwd" climbs out of dest even though it cleans to
// a path inside it.
func TestExtractTarGz_RefusesLinkNameClimbingThroughSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dest := filepath.Join(root, "dest")
	src := filepath.Join(root, "release.tar.gz")

	const depth = 12

	deep := strings.TrimSuffix(strings.Repeat("d/", depth), "/")
	ups := strings.TrimSuffix(strings.Repeat("../", depth), "/")

	writeTarGz(t, src, []tar.Header{
		{Name: deep, Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: deep + "/up", Typeflag: tar.TypeSymlink, Linkname: ups},
		{Name: "public/esc", Typeflag: tar.TypeSymlink, Linkname: "../" + deep + "/up/" + ups + "/etc/passwd"},
	}, nil)

	err := ExtractTarGz(src, dest)
	if !errors.Is(err, errLinkEscapes) {
		t.Fatalf("ExtractTarGz = %v, want errLinkEscapes", err)
	}

	_, statErr := os.Lstat(filepath.Join(dest, "public", "esc"))
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("public/esc was created (%v)", statErr)
	}
}

// The same climb where the symlink is created after the link that uses it:
// the link name is checked before "x" exists, so the rule cannot depend on
// what is on disk yet.
func TestExtractTarGz_RefusesLinkNameClimbingThroughLaterSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dest := filepath.Join(root, "dest")
	src := filepath.Join(root, "release.tar.gz")

	writeTarGz(t, src, []tar.Header{
		{Name: "esc", Typeflag: tar.TypeSymlink, Linkname: "x/../etc/passwd"},
		{Name: "x", Typeflag: tar.TypeSymlink, Linkname: "."},
	}, nil)

	err := ExtractTarGz(src, dest)
	if !errors.Is(err, errLinkEscapes) {
		t.Fatalf("ExtractTarGz = %v, want errLinkEscapes", err)
	}
}

func TestLinkClimbsAfterName(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"../../.pnpm/react@19/node_modules/react": false,
		"./a/b":                false,
		"a/./b":                false,
		"..":                   false,
		"a/..":                 true,
		"a/b/../c":             true,
		"../a/../b":            true,
		"[...slug]/page.js":    false,
		"../[...slug]/page.js": false,
	}
	for name, want := range tests {
		if got := linkClimbsAfterName(name); got != want {
			t.Errorf("linkClimbsAfterName(%q) = %v, want %v", name, got, want)
		}
	}
}

// The root entry "./" (GNU tar writes it first) targets dest itself. It must
// not inspect dest's parent: on macOS /tmp and /var are symlinks, which made
// every tarball with a "./" entry fail with "goes through a symlink".
func TestExtractTarGz_RootEntryUnderSymlinkedParent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	realDir := filepath.Join(root, "realDir")

	err := os.MkdirAll(realDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	linked := filepath.Join(root, "linked")

	err = os.Symlink(realDir, linked)
	if err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(root, "release.tar.gz")
	writeTarGz(t, src, []tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "./server.js", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "./node_modules/react", Typeflag: tar.TypeSymlink, Linkname: "../server.js"},
	}, map[string]string{"./server.js": "ok"})

	err = ExtractTarGz(src, filepath.Join(linked, "dest"))
	if err != nil {
		t.Fatalf("ExtractTarGz under a symlinked parent: %v", err)
	}

	if got := readTestFile(t, filepath.Join(realDir, "dest", "node_modules", "react")); got != "ok" {
		t.Fatalf("link content = %q", got)
	}
}

// dest itself may be a symlink (e.g. "current"); entries land in the realDir
// directory and in-tree links still extract.
func TestExtractTarGz_DestIsSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	realDir := filepath.Join(root, "realDir")

	err := os.MkdirAll(realDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(root, "current")

	err = os.Symlink(realDir, dest)
	if err != nil {
		t.Fatal(err)
	}

	src := filepath.Join(root, "release.tar.gz")
	writeTarGz(t, src, []tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "a.txt", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "b", Typeflag: tar.TypeSymlink, Linkname: "a.txt"},
	}, map[string]string{"a.txt": "x"})

	err = ExtractTarGz(src, dest)
	if err != nil {
		t.Fatalf("ExtractTarGz into a symlinked dest: %v", err)
	}

	if got := readTestFile(t, filepath.Join(realDir, "b")); got != "x" {
		t.Fatalf("b = %q", got)
	}
}
