package shared

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// readTestFile returns the contents of path, failing the test on error.
func readTestFile(t *testing.T, path string) string {
	t.Helper()

	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(got)
}

// writeTarGz builds a .tar.gz at path from the given headers. For regular files
// the body is taken from bodies[name] and the header Size is set accordingly.
func writeTarGz(t *testing.T, path string, headers []tar.Header, bodies map[string]string) {
	t.Helper()

	file, err := os.Create(filepath.Clean(path))
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			t.Errorf("close %s: %v", path, closeErr)
		}
	}()

	gzWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzWriter)

	for i := range headers {
		hdr := headers[i]

		body, hasBody := bodies[hdr.Name]
		if hasBody {
			hdr.Size = int64(len(body))
		}

		err = tarWriter.WriteHeader(&hdr)
		if err != nil {
			t.Fatalf("write header %s: %v", hdr.Name, err)
		}

		if hasBody {
			_, err = tarWriter.Write([]byte(body))
			if err != nil {
				t.Fatalf("write body %s: %v", hdr.Name, err)
			}
		}
	}

	err = tarWriter.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = gzWriter.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestExtractTarGz_Valid(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "ok.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{
			{Name: "sub", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "sub/app.js", Typeflag: tar.TypeReg, Mode: 0o644},
		},
		map[string]string{"sub/app.js": "console.log('hi')"},
	)

	dest := filepath.Join(dir, "out")

	err := ExtractTarGz(src, dest)
	if err != nil {
		t.Fatalf("expected clean extraction, got: %v", err)
	}

	got := readTestFile(t, filepath.Join(dest, "sub", "app.js"))
	if got != "console.log('hi')" {
		t.Fatalf("unexpected content: %q", got)
	}
}

func TestExtractTarGz_RejectsTraversal(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "evil.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{{Name: "../escaped.txt", Typeflag: tar.TypeReg, Mode: 0o644}},
		map[string]string{"../escaped.txt": "pwned"},
	)

	dest := filepath.Join(dir, "out")

	err := ExtractTarGz(src, dest)
	if !errors.Is(err, errEntryEscapes) {
		t.Fatalf("expected errEntryEscapes, got %v", err)
	}

	_, err = os.Stat(filepath.Join(dir, "escaped.txt"))
	if err == nil {
		t.Fatal("traversal entry escaped the destination directory")
	}
}

func TestExtractTarGz_RejectsAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "abs.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{{Name: "/etc/passwd", Typeflag: tar.TypeReg, Mode: 0o644}},
		map[string]string{"/etc/passwd": "x"},
	)

	err := ExtractTarGz(src, filepath.Join(dir, "out"))
	if !errors.Is(err, errUnsafeEntryPath) {
		t.Fatalf("expected errUnsafeEntryPath, got %v", err)
	}

	if want := `unsafe archive entry path: "/etc/passwd"`; err.Error() != want {
		t.Fatalf("error text changed: got %q, want %q", err.Error(), want)
	}
}

func TestExtractTarGz_RejectsSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "symlink.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../../etc/cron.d", Mode: 0o777}},
		nil,
	)

	dest := filepath.Join(dir, "out")

	err := ExtractTarGz(src, dest)
	if !errors.Is(err, errLinkEscapes) {
		t.Fatalf("expected escaping symlink to be rejected, got %v", err)
	}

	if want := `symlink "link" -> "../../etc/cron.d" escapes destination`; err.Error() != want {
		t.Fatalf("error text changed: got %q, want %q", err.Error(), want)
	}
}

func TestExtractTarGz_RejectsAbsoluteSymlink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "abslink.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777}},
		nil,
	)

	err := ExtractTarGz(src, filepath.Join(dir, "out"))
	if !errors.Is(err, errLinkEscapes) {
		t.Fatalf("expected absolute symlink to be rejected, got %v", err)
	}
}

func TestExtractTarGz_RejectsHardlinkEscape(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "hardlink.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{{Name: "link", Typeflag: tar.TypeLink, Linkname: "../outside", Mode: 0o644}},
		nil,
	)

	err := ExtractTarGz(src, filepath.Join(dir, "out"))
	if !errors.Is(err, errLinkEscapes) {
		t.Fatalf("expected escaping hardlink to be rejected, got %v", err)
	}

	if want := `hardlink "link" -> "../outside" escapes destination`; err.Error() != want {
		t.Fatalf("error text changed: got %q, want %q", err.Error(), want)
	}
}

func TestExtractTarGz_LinksInsideDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "links.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{
			{Name: "data.txt", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "nested/soft", Typeflag: tar.TypeSymlink, Linkname: "../data.txt", Mode: 0o777},
			{Name: "nested/hard", Typeflag: tar.TypeLink, Linkname: "data.txt", Mode: 0o644},
		},
		map[string]string{"data.txt": "payload"},
	)

	dest := filepath.Join(dir, "out")

	err := ExtractTarGz(src, dest)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}

	for _, name := range []string{"nested/soft", "nested/hard"} {
		got := readTestFile(t, filepath.Join(dest, filepath.FromSlash(name)))
		if got != "payload" {
			t.Fatalf("%s: got %q", name, got)
		}
	}

	linkTarget, err := os.Readlink(filepath.Join(dest, "nested", "soft"))
	if err != nil || linkTarget != "../data.txt" {
		t.Fatalf("symlink target = %q, %v", linkTarget, err)
	}
}

func TestExtractTarGz_SkipsMetadataAndSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "meta.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{
			{Name: "._app.js", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "sub/.DS_Store", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "fifo", Typeflag: tar.TypeFifo, Mode: 0o644},
			{Name: "nomode.txt", Typeflag: tar.TypeReg, Mode: 0},
		},
		map[string]string{"._app.js": "junk", "sub/.DS_Store": "junk", "nomode.txt": "x"},
	)

	dest := filepath.Join(dir, "out")

	err := ExtractTarGz(src, dest)
	if err != nil {
		t.Fatalf("extract: %v", err)
	}

	for _, skipped := range []string{"._app.js", "sub/.DS_Store", "fifo"} {
		_, statErr := os.Lstat(filepath.Join(dest, skipped))
		if !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("%s should have been skipped, stat err = %v", skipped, statErr)
		}
	}

	info, err := os.Stat(filepath.Join(dest, "nomode.txt"))
	if err != nil {
		t.Fatalf("stat nomode.txt: %v", err)
	}

	if info.Mode().Perm() != archiveDefaultFilePerm {
		t.Fatalf("mode = %v, want %v", info.Mode().Perm(), archiveDefaultFilePerm)
	}
}

// Next.js catch-all route directories like "[...slug]" contain "..", which a
// naive strings.Contains(name, "..") check wrongly rejected ("unsafe archive
// entry path"). They must extract fine; genuine traversal is still blocked by
// withinDir (see TestExtractTarGz_RejectsTraversal).
func TestExtractTarGz_AllowsNextCatchAllRoute(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "next.tar.gz")

	const file = "app/(docs)/docs/[...slug]/page.js"
	writeTarGz(t, src,
		[]tar.Header{
			{Name: "app/(docs)/docs/[...slug]", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: file, Typeflag: tar.TypeReg, Mode: 0o644},
		},
		map[string]string{file: "export default Page"},
	)

	dest := filepath.Join(dir, "out")

	err := ExtractTarGz(src, dest)
	if err != nil {
		t.Fatalf("catch-all route path must extract, got: %v", err)
	}

	_, err = os.Stat(filepath.Join(dest, "app", "(docs)", "docs", "[...slug]", "page.js"))
	if err != nil {
		t.Fatalf("expected extracted catch-all file: %v", err)
	}
}

func TestExtractTarGz_BadInputs(t *testing.T) {
	dir := t.TempDir()

	notGzip := filepath.Join(dir, "plain.txt")

	err := os.WriteFile(notGzip, []byte("not a gzip stream"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var corrupt bytes.Buffer

	gzWriter := gzip.NewWriter(&corrupt)

	_, err = gzWriter.Write([]byte("this is not a tar header at all, but long enough"))
	if err != nil {
		t.Fatal(err)
	}

	err = gzWriter.Close()
	if err != nil {
		t.Fatal(err)
	}

	corruptTar := filepath.Join(dir, "corrupt.tar.gz")

	err = os.WriteFile(corruptTar, corrupt.Bytes(), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	blocker := filepath.Join(dir, "blocker")

	err = os.WriteFile(blocker, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		src     string
		dest    string
		wantSub string
	}{
		{name: "missing archive", src: filepath.Join(dir, "nope.tar.gz"), dest: filepath.Join(dir, "o1"), wantSub: "open archive"},
		{name: "not gzip", src: notGzip, dest: filepath.Join(dir, "o2"), wantSub: "gzip reader"},
		{name: "corrupt tar", src: corruptTar, dest: filepath.Join(dir, "o3"), wantSub: "read tar entry"},
		{name: "dest under a file", src: corruptTar, dest: filepath.Join(blocker, "out"), wantSub: "mkdir"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractErr := ExtractTarGz(test.src, test.dest)
			if extractErr == nil || !strings.Contains(extractErr.Error(), test.wantSub) {
				t.Fatalf("got %v, want error containing %q", extractErr, test.wantSub)
			}
		})
	}
}

func TestExtractTarEntry_WriteFailures(t *testing.T) {
	dir := t.TempDir()

	blocker := filepath.Join(dir, "blocker")

	writeErr := os.WriteFile(blocker, nil, 0o600)
	if writeErr != nil {
		t.Fatal(writeErr)
	}

	tests := []struct {
		name    string
		hdr     tar.Header
		wantSub string
	}{
		{name: "dir under file", hdr: tar.Header{Name: "blocker/sub", Typeflag: tar.TypeDir}, wantSub: "mkdir"},
		{name: "file under file", hdr: tar.Header{Name: "blocker/f", Typeflag: tar.TypeReg}, wantSub: "mkdir parent of"},
		{name: "file over dir", hdr: tar.Header{Name: ".", Typeflag: tar.TypeReg}, wantSub: "create"},
		{
			name:    "symlink under file",
			hdr:     tar.Header{Name: "blocker/l", Typeflag: tar.TypeSymlink, Linkname: "x"},
			wantSub: "mkdir parent of symlink",
		},
		{
			name:    "hardlink under file",
			hdr:     tar.Header{Name: "blocker/h", Typeflag: tar.TypeLink, Linkname: "blocker"},
			wantSub: "mkdir parent of hardlink",
		},
		{
			name:    "hardlink to missing",
			hdr:     tar.Header{Name: "h", Typeflag: tar.TypeLink, Linkname: "missing"},
			wantSub: "hardlink",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			hdr := test.hdr

			err := extractTarEntry(strings.NewReader(""), &hdr, dir)
			if err == nil || !strings.Contains(err.Error(), test.wantSub) {
				t.Fatalf("got %v, want error containing %q", err, test.wantSub)
			}
		})
	}
}

type failingReader struct{}

var errFakeRead = errors.New("fake read failure")

func (failingReader) Read([]byte) (int, error) { return 0, errFakeRead }

func TestWriteTarFile_CopyFailure(t *testing.T) {
	target := filepath.Join(t.TempDir(), "f.txt")
	hdr := tar.Header{Name: "f.txt", Typeflag: tar.TypeReg, Mode: 0o644}

	err := writeTarFile(failingReader{}, &hdr, target)
	if !errors.Is(err, errFakeRead) {
		t.Fatalf("expected read failure, got %v", err)
	}
}

func TestWithinDirAndJoinWithin(t *testing.T) {
	root := filepath.FromSlash("/srv/app")

	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "root itself", path: "", want: true},
		{name: "child", path: "a/b.js", want: true},
		{name: "catch-all", path: "[...slug]/page.js", want: true},
		{name: "dotdot inside", path: "a/../b", want: true},
		{name: "escape", path: "../etc", want: false},
		{name: "sibling prefix", path: "../app2/x", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			joined, ok := joinWithin(root, test.path)
			if ok != test.want {
				t.Fatalf("joinWithin(%q) ok = %v, want %v", test.path, ok, test.want)
			}

			if withinDir(root, joined) != test.want {
				t.Fatalf("withinDir(%q) disagrees with joinWithin", joined)
			}
		})
	}
}

func TestIsMacMetadata(t *testing.T) {
	tests := map[string]bool{
		"._foo":            true,
		"a/b/._foo":        true,
		".DS_Store":        true,
		"x/.DS_Store":      true,
		"foo.js":           false,
		"_foo":             false,
		"x/.DS_Store.json": false,
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			if got := isMacMetadata(name); got != want {
				t.Fatalf("isMacMetadata(%q) = %v, want %v", name, got, want)
			}
		})
	}
}

func TestSymlinkDestination(t *testing.T) {
	target := filepath.FromSlash("/dest/a/link")

	tests := []struct {
		linkname string
		want     string
	}{
		{linkname: "../b", want: filepath.FromSlash("/dest/b")},
		{linkname: "c", want: filepath.FromSlash("/dest/a/c")},
		{linkname: filepath.FromSlash("/etc//passwd"), want: filepath.FromSlash("/etc/passwd")},
	}
	for _, tc := range tests {
		t.Run(tc.linkname, func(t *testing.T) {
			if got := symlinkDestination(target, tc.linkname); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTarFileMode(t *testing.T) {
	tests := []struct {
		name string
		mode int64
		want fs.FileMode
	}{
		{name: "zero falls back", mode: 0, want: archiveDefaultFilePerm},
		{name: "keeps perm bits", mode: 0o755, want: 0o755},
		{name: "drops non-perm bits", mode: 0o4644, want: 0o644},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hdr := tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: tc.mode}
			if got := tarFileMode(&hdr); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// makeSourceTree creates a small directory tree used by the tar/zip tests.
func makeSourceTree(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src")

	files := map[string]string{
		"index.js":        "console.log(1)",
		"nested/deep.txt": "deep",
	}
	for name, body := range files {
		path := filepath.Join(src, filepath.FromSlash(name))

		err := os.MkdirAll(filepath.Dir(path), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(path, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return src
}

func TestCreateTarGz_RoundTrip(t *testing.T) {
	_, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("tar not installed")
	}

	src := makeSourceTree(t)
	target := filepath.Join(t.TempDir(), "nested", "out.tar.gz")

	err = CreateTarGz(src, target)
	if err != nil {
		t.Fatalf("CreateTarGz: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "extracted")

	err = ExtractTarGz(target, dest)
	if err != nil {
		t.Fatalf("ExtractTarGz: %v", err)
	}

	got := readTestFile(t, filepath.Join(dest, "nested", "deep.txt"))
	if got != "deep" {
		t.Fatalf("round trip content = %q", got)
	}
}

func TestCreateTarGzContext_Errors(t *testing.T) {
	dir := t.TempDir()

	plainFile := filepath.Join(dir, "file.txt")

	writeErr := os.WriteFile(plainFile, []byte("x"), 0o600)
	if writeErr != nil {
		t.Fatal(writeErr)
	}

	t.Run("missing source", func(t *testing.T) {
		err := CreateTarGz(filepath.Join(dir, "missing"), filepath.Join(dir, "a.tgz"))
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("got %v, want ErrNotExist", err)
		}
	})
	t.Run("source is a file", func(t *testing.T) {
		err := CreateTarGz(plainFile, filepath.Join(dir, "b.tgz"))
		if !errors.Is(err, errNotDirectory) {
			t.Fatalf("got %v, want errNotDirectory", err)
		}

		if !strings.HasSuffix(err.Error(), "file.txt is not a directory") {
			t.Fatalf("error text changed: %q", err.Error())
		}
	})
	t.Run("target dir blocked", func(t *testing.T) {
		err := CreateTarGz(dir, filepath.Join(plainFile, "c.tgz"))
		if err == nil || !strings.Contains(err.Error(), "mkdir for tar target") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("canceled context", func(t *testing.T) {
		_, lookErr := exec.LookPath("tar")
		if lookErr != nil {
			t.Skip("tar not installed")
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := CreateTarGzContext(ctx, makeSourceTree(t), filepath.Join(dir, "d.tgz"))
		if err == nil || !strings.Contains(err.Error(), "tar creation failed") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestCreateTarGz_NoTarInPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	err := CreateTarGz(makeSourceTree(t), filepath.Join(t.TempDir(), "x.tgz"))
	if !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("got %v, want exec.ErrNotFound", err)
	}
}

// zipNames returns the sorted entry names of the zip at path.
func zipNames(t *testing.T, path string) []string {
	t.Helper()

	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	defer func() {
		closeErr := reader.Close()
		if closeErr != nil {
			t.Errorf("close zip: %v", closeErr)
		}
	}()

	names := make([]string, 0, len(reader.File))
	for _, f := range reader.File {
		names = append(names, f.Name)
	}

	slices.Sort(names)

	return names
}

func TestCreateZip_PureGoFallback(t *testing.T) {
	src := makeSourceTree(t)
	// The output lives inside src: the walk must skip the archive itself.
	target := filepath.Join(src, "out.zip")

	t.Setenv("PATH", t.TempDir()) // no zip binary: forces the pure-Go writer.

	err := CreateZip(src, target)
	if err != nil {
		t.Fatalf("CreateZip: %v", err)
	}

	got := strings.Join(zipNames(t, target), ",")
	if want := "index.js,nested/,nested/deep.txt"; got != want {
		t.Fatalf("entries = %q, want %q", got, want)
	}
}

func TestCreateZip_SystemZip(t *testing.T) {
	_, err := exec.LookPath("zip")
	if err != nil {
		t.Skip("zip not installed")
	}

	src := makeSourceTree(t)
	target := filepath.Join(t.TempDir(), "sys.zip")

	err = CreateZip(src, target)
	if err != nil {
		t.Fatalf("CreateZip: %v", err)
	}

	names := zipNames(t, target)
	if !strings.Contains(strings.Join(names, ","), "nested/deep.txt") {
		t.Fatalf("entries = %v", names)
	}
}

func TestCreateZipContext_SystemZipFailsFallsBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake zip is a shell script")
	}

	binDir := t.TempDir()
	// A fake `zip` that always fails, so CreateZipContext takes the fallback.
	fakeZip := filepath.Join(binDir, "zip")
	script := []byte("#!/bin/sh\necho boom\nexit 3\n")

	err := os.WriteFile(fakeZip, script, 0o700) //nolint:gosec // fake binary must be executable to be found by LookPath
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)

	src := makeSourceTree(t)

	target := filepath.Join(t.TempDir(), "fallback.zip")

	err = CreateZipContext(context.Background(), src, target)
	if err != nil {
		t.Fatalf("CreateZipContext: %v", err)
	}

	if len(zipNames(t, target)) != 3 {
		t.Fatalf("fallback zip has wrong entries: %v", zipNames(t, target))
	}
}

func TestRunSystemZip_Failure(t *testing.T) {
	_, err := runSystemZip(context.Background(), filepath.Join(t.TempDir(), "nope"), t.TempDir(), "x.zip")
	if err == nil {
		t.Fatal("expected error for missing binary")
	}
}

func TestWriteZipFile_Errors(t *testing.T) {
	dir := t.TempDir()
	t.Run("cannot create target", func(t *testing.T) {
		err := writeZipFile(dir, filepath.Join(dir, "missing", "x.zip"), "")
		if err == nil || !strings.Contains(err.Error(), "create zip") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("missing source", func(t *testing.T) {
		err := writeZipFile(filepath.Join(dir, "nope"), filepath.Join(dir, "y.zip"), "")
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("got %v, want ErrNotExist", err)
		}
	})
}

type failingWriter struct{}

var errFakeWrite = errors.New("fake write failure")

func (failingWriter) Write([]byte) (int, error) { return 0, errFakeWrite }

// Regression: the zip writer buffers output and flushes the central directory
// in Close. CreateZip used to `defer archive.Close()` and drop its error, so
// a failed flush produced a corrupt zip with a nil error.
func TestWriteZipArchive_ReturnsCloseError(t *testing.T) {
	err := writeZipArchive(failingWriter{}, makeSourceTree(t), "")
	if !errors.Is(err, errFakeWrite) {
		t.Fatalf("got %v, want the flush error from zip.Writer.Close", err)
	}
}

func TestCopyFileTo_Missing(t *testing.T) {
	err := copyFileTo(io.Discard, filepath.Join(t.TempDir(), "missing"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want ErrNotExist", err)
	}
}

func TestCopyFileTo_WriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")

	err := os.WriteFile(path, []byte("data"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = copyFileTo(failingWriter{}, path)
	if !errors.Is(err, errFakeWrite) {
		t.Fatalf("got %v, want errFakeWrite", err)
	}
}

var (
	errTestPrior = errors.New("prior")
	errTestClose = errors.New("close failed")
	errTestBoom  = errors.New("boom")
)

type fakeCloser struct{ err error }

func (c fakeCloser) Close() error { return c.err }

func TestJoinClose(t *testing.T) {
	tests := []struct {
		name     string
		prior    error
		closeErr error
		wantNil  bool
		wantIs   []error
	}{
		{name: "both nil", prior: nil, closeErr: nil, wantNil: true, wantIs: nil},
		{name: "prior only", prior: errTestPrior, closeErr: nil, wantNil: false, wantIs: []error{errTestPrior}},
		{name: "close only", prior: nil, closeErr: errTestClose, wantNil: false, wantIs: []error{errTestClose}},
		{
			name: "both", prior: errTestPrior, closeErr: errTestClose,
			wantNil: false, wantIs: []error{errTestPrior, errTestClose},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := joinClose(test.prior, fakeCloser{err: test.closeErr}, "thing")
			if test.wantNil {
				if got != nil {
					t.Fatalf("got %v, want nil", got)
				}

				return
			}

			for _, want := range test.wantIs {
				if !errors.Is(got, want) {
					t.Fatalf("got %v, want it to wrap %v", got, want)
				}
			}
		})
	}

	got := joinClose(errTestPrior, fakeCloser{err: nil}, "x")
	if got.Error() != "prior" {
		t.Fatalf("clean close should leave the prior error untouched, got %q", got)
	}
}

func TestLogClose(t *testing.T) {
	var buf bytes.Buffer
	SharedLogger.SetOutput(&buf)
	t.Cleanup(func() { SharedLogger.SetOutput(os.Stderr) })

	logClose(fakeCloser{err: nil}, "quiet")

	if buf.Len() != 0 {
		t.Fatalf("clean close should not log, got %q", buf.String())
	}

	logClose(fakeCloser{err: errTestBoom}, "noisy")

	if !strings.Contains(buf.String(), "close noisy: boom") {
		t.Fatalf("expected warning, got %q", buf.String())
	}
}

func TestRemoveIfExists(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing path is fine", func(t *testing.T) {
		err := removeIfExists(filepath.Join(dir, "absent"))
		if err != nil {
			t.Fatalf("got %v, want nil", err)
		}
	})
	t.Run("existing file is removed", func(t *testing.T) {
		path := filepath.Join(dir, "present")

		err := os.WriteFile(path, []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		err = removeIfExists(path)
		if err != nil {
			t.Fatalf("got %v, want nil", err)
		}

		_, err = os.Lstat(path)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("file still there: %v", err)
		}
	})
	t.Run("non-empty directory is an error", func(t *testing.T) {
		nested := filepath.Join(dir, "full", "child")

		err := os.MkdirAll(nested, 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = removeIfExists(filepath.Dir(nested))
		if err == nil || !strings.Contains(err.Error(), "remove existing") {
			t.Fatalf("got %v, want a remove existing error", err)
		}
	})
}

// Re-extracting over an earlier release must replace links that already exist.
func TestExtractTarGz_ReplacesExistingLinks(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "links.tar.gz")
	writeTarGz(t, src,
		[]tar.Header{
			{Name: "data.txt", Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: "soft", Typeflag: tar.TypeSymlink, Linkname: "data.txt", Mode: 0o777},
			{Name: "hard", Typeflag: tar.TypeLink, Linkname: "data.txt", Mode: 0o644},
		},
		map[string]string{"data.txt": "v2"},
	)

	dest := filepath.Join(dir, "out")
	for range 2 {
		err := ExtractTarGz(src, dest)
		if err != nil {
			t.Fatalf("extract: %v", err)
		}
	}

	for _, name := range []string{"soft", "hard"} {
		got := readTestFile(t, filepath.Join(dest, name))
		if got != "v2" {
			t.Fatalf("%s = %q, want v2", name, got)
		}
	}
}

func TestExtractTarEntry_LinkOverNonEmptyDir(t *testing.T) {
	dir := t.TempDir()

	err := os.MkdirAll(filepath.Join(dir, "taken", "child"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for _, hdr := range []tar.Header{
		{Name: "taken", Typeflag: tar.TypeSymlink, Linkname: "x"},
		{Name: "taken", Typeflag: tar.TypeLink, Linkname: "taken/child"},
	} {
		entryErr := extractTarEntry(strings.NewReader(""), &hdr, dir)
		if entryErr == nil || !strings.Contains(entryErr.Error(), "remove existing") {
			t.Fatalf("%v: got %v, want a remove existing error", hdr.Typeflag, entryErr)
		}
	}
}
