package shared

import (
	"archive/tar"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Each archive here passes the lexical checks (every name joins and cleans to
// a path inside dest) but reaches outside dest through a symlink that an
// earlier entry created. The daemon extracts uploaded releases as root, so
// each one must be refused and nothing may land outside dest.
func TestExtractTarGz_RefusesPathsThroughSymlinks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		headers []tar.Header
		bodies  map[string]string
	}{
		{
			name: "symlink chain lifts a link above dest",
			headers: []tar.Header{
				{Name: "a", Typeflag: tar.TypeSymlink, Linkname: "."},
				{Name: "a/q", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "a/q/evil", Typeflag: tar.TypeSymlink, Linkname: "../.."},
				{Name: "a/q/evil/pwned", Typeflag: tar.TypeReg, Mode: 0o644},
			},
			bodies: map[string]string{"a/q/evil/pwned": "pwned"},
		},
		{
			name: "file written below an in-dest symlink",
			headers: []tar.Header{
				{Name: "real", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "real"},
				{Name: "link/pwned", Typeflag: tar.TypeReg, Mode: 0o644},
			},
			bodies: map[string]string{"link/pwned": "pwned"},
		},
		{
			name: "hardlink target reached through a symlink",
			headers: []tar.Header{
				{Name: "real", Typeflag: tar.TypeDir, Mode: 0o755},
				{Name: "real/file", Typeflag: tar.TypeReg, Mode: 0o644},
				{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "real"},
				{Name: "hard", Typeflag: tar.TypeLink, Linkname: "link/file"},
			},
			bodies: map[string]string{"real/file": "data"},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			dest := filepath.Join(root, "dest")
			src := filepath.Join(root, "release.tar.gz")

			writeTarGz(t, src, testCase.headers, testCase.bodies)

			err := ExtractTarGz(src, dest)
			if !errors.Is(err, errThroughSymlink) {
				t.Fatalf("ExtractTarGz = %v, want errThroughSymlink", err)
			}

			_, statErr := os.Lstat(filepath.Join(root, "pwned"))
			if !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("a file was written outside dest: %v", statErr)
			}
		})
	}
}

// A regular file entry at a path that already holds a symlink replaces the
// link; it must never write through it.
func TestExtractTarGz_FileReplacesExistingSymlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dest := filepath.Join(root, "dest")
	src := filepath.Join(root, "release.tar.gz")

	writeTarGz(t, src,
		[]tar.Header{
			{Name: "keep.txt", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "x", Typeflag: tar.TypeSymlink, Linkname: "keep.txt"},
			// "./x" is the same path as "x"; the helper keys bodies by name.
			{Name: "./x", Typeflag: tar.TypeReg, Mode: 0o644},
		},
		map[string]string{"keep.txt": "original", "./x": "replacement"},
	)

	err := ExtractTarGz(src, dest)
	if err != nil {
		t.Fatalf("ExtractTarGz: %v", err)
	}

	if got := readTestFile(t, filepath.Join(dest, "keep.txt")); got != "original" {
		t.Errorf("keep.txt = %q, want it untouched", got)
	}

	info, err := os.Lstat(filepath.Join(dest, "x"))
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("x = %v, %v; want a regular file", info, err)
	}
}

// Releases do contain in-dest symlinks (pnpm's node_modules). They still
// extract; only entries placed beneath a symlink are refused.
func TestExtractTarGz_KeepsInDestSymlinks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	dest := filepath.Join(root, "dest")
	src := filepath.Join(root, "release.tar.gz")

	writeTarGz(t, src,
		[]tar.Header{
			{Name: "node_modules/.pnpm/react@19/node_modules/react", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "node_modules/.pnpm/react@19/node_modules/react/index.js", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "node_modules/react", Typeflag: tar.TypeSymlink, Linkname: ".pnpm/react@19/node_modules/react"},
		},
		map[string]string{"node_modules/.pnpm/react@19/node_modules/react/index.js": "module.exports = {}"},
	)

	err := ExtractTarGz(src, dest)
	if err != nil {
		t.Fatalf("ExtractTarGz: %v", err)
	}

	if got := readTestFile(t, filepath.Join(dest, "node_modules", "react", "index.js")); got != "module.exports = {}" {
		t.Errorf("index.js through the symlink = %q", got)
	}
}

func TestEnsureNoSymlinkBelow(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink("a", filepath.Join(root, "link"))
	if err != nil {
		t.Fatal(err)
	}

	for _, testCase := range []struct {
		name string
		path string
		want error
	}{
		{name: "root itself", path: root, want: nil},
		{name: "real directories", path: filepath.Join(root, "a", "b"), want: nil},
		{name: "missing tail", path: filepath.Join(root, "a", "new", "deeper"), want: nil},
		{name: "through a symlink", path: filepath.Join(root, "link", "b"), want: errThroughSymlink},
		{name: "the symlink itself", path: filepath.Join(root, "link"), want: errThroughSymlink},
		{name: "above root is never inspected", path: filepath.Dir(root), want: errEntryEscapes},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := ensureNoSymlinkBelow(root, testCase.path)
			if !errors.Is(got, testCase.want) || (testCase.want == nil && got != nil) {
				t.Errorf("ensureNoSymlinkBelow(%s) = %v, want %v", testCase.path, got, testCase.want)
			}
		})
	}
}

// Smoke repro (macOS, where /tmp is a symlink to /private/tmp): `ship`
// extracts the standalone tarball, made by `tar -C dir .`, into
// $TMPDIR/nextdeploy-cf-standalone-*. Its first entry is "./", which targets
// the destination itself; checking that entry's parent Lstat'ed the
// directory above the destination and failed with "archive entry path goes
// through a symlink: /tmp", after the R2 bucket was created and the assets
// uploaded.
func TestExtractTarGz_DestinationUnderASymlinkedParent(t *testing.T) {
	t.Parallel()

	realParent := t.TempDir()
	linkParent := filepath.Join(t.TempDir(), "tmp")

	err := os.Symlink(realParent, linkParent)
	if err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "app.tar.gz")
	writeTarGz(t, archive, []tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "./server.js", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2},
		{Name: "./.next/", Typeflag: tar.TypeDir, Mode: 0o755},
	}, map[string]string{"./server.js": "ok"})

	dest := filepath.Join(linkParent, "nextdeploy-cf-standalone-1")

	err = ExtractTarGz(archive, dest)
	if err != nil {
		t.Fatalf("extract under a symlinked parent: %v", err)
	}

	if got := readTestFile(t, filepath.Join(realParent, "nextdeploy-cf-standalone-1", "server.js")); got != "ok" {
		t.Errorf("server.js = %q", got)
	}

	// A symlink below the destination is still refused.
	evil := filepath.Join(t.TempDir(), "evil.tar.gz")
	writeTarGz(t, evil, []tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "./a", Typeflag: tar.TypeSymlink, Linkname: "."},
		{Name: "./a/x.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1},
	}, map[string]string{"./a/x.txt": "x"})

	err = ExtractTarGz(evil, filepath.Join(linkParent, "evil"))
	if !errors.Is(err, errThroughSymlink) {
		t.Errorf("an entry through an in-archive symlink must still be refused, got %v", err)
	}
}
