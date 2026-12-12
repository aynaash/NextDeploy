package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		name   string
		v1, v2 string
		want   int
	}{
		{"equal", "1.2.3", "1.2.3", 0},
		{"equal with v prefix", "v1.2.3", "1.2.3", 0},
		{"patch newer", "1.2.4", "1.2.3", 1},
		{"patch older", "1.2.3", "1.2.4", -1},
		{"minor newer", "1.3.0", "1.2.9", 1},
		{"major newer", "2.0.0", "1.9.9", 1},
		{"prerelease stripped", "1.2.3-rc1", "1.2.3", 0},
		{"different lengths equal", "1.2", "1.2.0", 0},
		{"longer is newer", "1.2.1", "1.2", 1},
		{"shorter is older", "1.2", "1.2.1", -1},
		// stripV trims a single "v", so "vv1.0.0" still starts with a letter and
		// splitVer breaks on it immediately -> no parts -> reads as 0.0.0, i.e.
		// OLDER than 1.0.0. Pinned deliberately: a double-v tag would silently
		// look like a downgrade rather than an error.
		{"double v parses as empty and sorts older", "vv1.0.0", "1.0.0", -1},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := compareVersions(testCase.v1, testCase.v2)
			if got != testCase.want {
				t.Fatalf("compareVersions(%q,%q) = %d, want %d", testCase.v1, testCase.v2, got, testCase.want)
			}
		})
	}
}

func TestIsNewer(t *testing.T) {
	if !isNewer("1.2.4", "1.2.3") {
		t.Fatal("1.2.4 should be newer than 1.2.3")
	}

	if isNewer("1.2.3", "1.2.3") {
		t.Fatal("equal versions are not newer")
	}

	if isNewer("1.2.2", "1.2.3") {
		t.Fatal("older version is not newer")
	}
}

func TestStripV(t *testing.T) {
	tests := map[string]string{"v1.0": "1.0", "1.0": "1.0", "vvv": "vv", "": ""}
	for in, want := range tests {
		got := stripV(in)
		if got != want {
			t.Fatalf("stripV(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitVer(t *testing.T) {
	tests := []struct {
		in   string
		want []int
	}{
		{"1.2.3", []int{1, 2, 3}},
		{"1.2", []int{1, 2}},
		{"1.2.x", []int{1, 2}},
		{"1.2rc", []int{1, 2}},
		{"1.", []int{1}},
		{"abc", []int{}},
		{"", []int{}},
		{"10.20", []int{10, 20}},
	}
	for _, testCase := range tests {
		t.Run(testCase.in, func(t *testing.T) {
			got := splitVer(testCase.in)
			if len(got) != len(testCase.want) {
				t.Fatalf("splitVer(%q) = %v, want %v", testCase.in, got, testCase.want)
			}

			for idx := range got {
				if got[idx] != testCase.want[idx] {
					t.Fatalf("splitVer(%q) = %v, want %v", testCase.in, got, testCase.want)
				}
			}
		})
	}
}

func TestPartAt(t *testing.T) {
	parts := []int{4, 5}

	if got := partAt(parts, 1); got != 5 {
		t.Fatalf("partAt(1) = %d, want 5", got)
	}

	if got := partAt(parts, 2); got != 0 {
		t.Fatalf("partAt past the end = %d, want 0", got)
	}
}

func TestUpdateError(t *testing.T) {
	t.Run("with wrapped cause", func(t *testing.T) {
		cause := io.ErrUnexpectedEOF

		err := newUpdateError("download", "failed", false, cause)

		got, want := err.Error(), "[download] failed: unexpected EOF"
		if got != want {
			t.Errorf("Error() = %q, want %q", got, want)
		}

		if !errors.Is(err, cause) {
			t.Error("Unwrap must expose the wrapped cause to errors.Is")
		}
	})

	t.Run("without cause", func(t *testing.T) {
		err := newUpdateError("api", "no release tag", true, nil)

		got, want := err.Error(), "[api] no release tag"
		if got != want {
			t.Errorf("Error() = %q, want %q", got, want)
		}

		if err.Unwrap() != nil {
			t.Error("Unwrap of a causeless UpdateError must be nil")
		}

		if !err.Recoverable {
			t.Error("Recoverable must be carried through")
		}
	})
}

func TestStatusError(t *testing.T) {
	err := error(&statusError{code: 503})
	if err.Error() != "HTTP 503" {
		t.Fatalf("Error() = %q, want %q", err.Error(), "HTTP 503")
	}

	statusErr, ok := errors.AsType[*statusError](err)
	if !ok || statusErr.code != 503 {
		t.Fatalf("errors.AsType = %v, %v", statusErr, ok)
	}
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1048576, "1.0 MB"},
		{31457280, "30.0 MB"},
	}
	for _, testCase := range tests {
		got := formatBytes(testCase.in)
		if got != testCase.want {
			t.Fatalf("formatBytes(%d) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestParseUnixTime(t *testing.T) {
	got, err := parseUnixTime("1700000000")
	if err != nil || !got.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("parseUnixTime(valid) = %v, %v", got, err)
	}

	_, err = parseUnixTime("notanumber")
	if err == nil {
		t.Fatal("want error for non-numeric input")
	}

	_, err = parseUnixTime("")
	if err == nil {
		t.Fatal("want error for empty input")
	}
}

func TestParseVersionOutput(t *testing.T) {
	got, err := parseVersionOutput([]byte("nextdeploy v1.3.0 (abc123)\n"))
	if err != nil || got != "v1.3.0" {
		t.Fatalf("parseVersionOutput = %q, %v; want v1.3.0", got, err)
	}

	_, err = parseVersionOutput([]byte("garbage"))
	if !errors.Is(err, errVersionOutput) {
		t.Fatalf("want errVersionOutput, got %v", err)
	}
}

func TestIsDevBinaryPath(t *testing.T) {
	tests := map[string]bool{
		"/usr/local/bin/nextdeploy":              false,
		"/home/me/.cache/go-build/abc/exe/main":  true,
		"/home/u/templates/bin/nextdeploy":       false,
		"/tmp/nd":                                true,
		"/opt/nextdeploy/bin/nextdeployd-stable": false,
	}
	for path, want := range tests {
		got := isDevBinaryPathIn(path, []string{"/tmp"})
		if got != want {
			t.Errorf("isDevBinaryPathIn(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestIsDaemonBinary(t *testing.T) {
	tests := map[string]bool{
		"nextdeploy":        false,
		"nextdeployd":       true,
		"nextdeploy-daemon": true,
	}
	for name, want := range tests {
		got := isDaemonBinary(name)
		if got != want {
			t.Errorf("isDaemonBinary(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestMatchesBinary(t *testing.T) {
	tests := map[string]bool{
		"nextdeploy":          true,
		"dir/nextdeploy":      true,
		"nextdeploy.exe":      true,
		"nextdeploy.txt":      false,
		"README.md":           false,
		"dir/nextdeployd":     false,
		"dir/sub/nextdeploy/": true,
	}
	for name, want := range tests {
		got := matchesBinary(name, "nextdeploy")
		if got != want {
			t.Errorf("matchesBinary(%q) = %v, want %v", name, got, want)
		}
	}
}

// tarGzBytes returns a .tar.gz holding one regular file.
func tarGzBytes(t *testing.T, entryName string, content []byte) []byte {
	t.Helper()

	var buf bytes.Buffer

	gzWriter := gzip.NewWriter(&buf)
	tarWriter := tar.NewWriter(gzWriter)

	hdr := &tar.Header{Name: entryName, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}

	err := tarWriter.WriteHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}

	_, err = tarWriter.Write(content)
	if err != nil {
		t.Fatal(err)
	}

	err = tarWriter.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = gzWriter.Close()
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// zipBytes returns a .zip holding the given entries, in order. An entry name
// ending in "/" is a directory.
func zipBytes(t *testing.T, entries map[string][]byte, order []string) []byte {
	t.Helper()

	var buf bytes.Buffer

	zipWriter := zip.NewWriter(&buf)

	for _, name := range order {
		entryWriter, err := zipWriter.Create(name)
		if err != nil {
			t.Fatal(err)
		}

		_, err = entryWriter.Write(entries[name])
		if err != nil {
			t.Fatal(err)
		}
	}

	err := zipWriter.Close()
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func writeTestFile(t *testing.T, path string, content []byte) string {
	t.Helper()

	err := os.WriteFile(path, content, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()

	got, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	return got
}

func TestExtractBinary(t *testing.T) {
	content := []byte("#!/bin/sh\necho hi\n")

	t.Run("tar.gz happy", func(t *testing.T) {
		dir := t.TempDir()
		arc := writeTestFile(t, filepath.Join(dir, "a.tar.gz"), tarGzBytes(t, "nextdeploy", content))

		dst := filepath.Join(dir, "out")

		err := extractBinary(arc, "nextdeploy", dst)
		if err != nil {
			t.Fatalf("extractBinary: %v", err)
		}

		if !bytes.Equal(readTestFile(t, dst), content) {
			t.Fatal("extracted content mismatch")
		}

		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}

		if info.Mode().Perm()&0o100 == 0 {
			t.Fatalf("extracted binary must be executable, mode %v", info.Mode())
		}
	})

	t.Run("zip happy", func(t *testing.T) {
		dir := t.TempDir()
		data := zipBytes(t, map[string][]byte{"nextdeploy": content}, []string{"nextdeploy"})
		arc := writeTestFile(t, filepath.Join(dir, "a.zip"), data)

		dst := filepath.Join(dir, "out")

		err := extractBinary(arc, "nextdeploy", dst)
		if err != nil {
			t.Fatalf("extractBinary: %v", err)
		}

		if !bytes.Equal(readTestFile(t, dst), content) {
			t.Fatal("extracted content mismatch")
		}
	})

	// Regression: a directory entry whose base name equals the binary used to
	// be "extracted" as an empty file, shadowing the real binary after it.
	t.Run("zip skips directory with binary name", func(t *testing.T) {
		dir := t.TempDir()
		order := []string{"nextdeploy/", "nextdeploy/nextdeploy"}
		data := zipBytes(t, map[string][]byte{"nextdeploy/": nil, "nextdeploy/nextdeploy": content}, order)
		arc := writeTestFile(t, filepath.Join(dir, "a.zip"), data)

		dst := filepath.Join(dir, "out")

		err := extractBinary(arc, "nextdeploy", dst)
		if err != nil {
			t.Fatalf("extractBinary: %v", err)
		}

		if !bytes.Equal(readTestFile(t, dst), content) {
			t.Fatalf("got %q, want the real binary, not the directory entry", readTestFile(t, dst))
		}
	})

	t.Run("zip not found", func(t *testing.T) {
		dir := t.TempDir()
		data := zipBytes(t, map[string][]byte{"README": content}, []string{"README"})
		arc := writeTestFile(t, filepath.Join(dir, "a.zip"), data)

		err := extractBinary(arc, "nextdeploy", filepath.Join(dir, "out"))
		if !errors.Is(err, errBinaryNotInArchive) {
			t.Fatalf("want errBinaryNotInArchive, got %v", err)
		}
	})

	t.Run("zip unreadable", func(t *testing.T) {
		dir := t.TempDir()
		arc := writeTestFile(t, filepath.Join(dir, "a.zip"), []byte("not a zip"))

		err := extractBinary(arc, "nextdeploy", filepath.Join(dir, "out"))
		if err == nil {
			t.Fatal("want error for a corrupt zip")
		}
	})

	t.Run("nested basename match", func(t *testing.T) {
		dir := t.TempDir()
		arc := writeTestFile(t, filepath.Join(dir, "a.tar.gz"), tarGzBytes(t, "some/dir/nextdeploy", content))

		err := extractBinary(arc, "nextdeploy", filepath.Join(dir, "out"))
		if err != nil {
			t.Fatalf("extractBinary nested: %v", err)
		}
	})

	t.Run("tar.gz not found", func(t *testing.T) {
		dir := t.TempDir()
		arc := writeTestFile(t, filepath.Join(dir, "a.tar.gz"), tarGzBytes(t, "somethingelse", content))

		err := extractBinary(arc, "nextdeploy", filepath.Join(dir, "out"))
		if !errors.Is(err, errBinaryNotInArchive) {
			t.Fatalf("want errBinaryNotInArchive, got %v", err)
		}
	})

	t.Run("tar.gz missing archive", func(t *testing.T) {
		dir := t.TempDir()

		err := extractBinary(filepath.Join(dir, "nope.tar.gz"), "nextdeploy", filepath.Join(dir, "out"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("want os.ErrNotExist, got %v", err)
		}
	})

	t.Run("tar.gz not gzip", func(t *testing.T) {
		dir := t.TempDir()
		arc := writeTestFile(t, filepath.Join(dir, "a.tar.gz"), []byte("plain text"))

		err := extractBinary(arc, "nextdeploy", filepath.Join(dir, "out"))
		if err == nil {
			t.Fatal("want gzip error")
		}
	})

	t.Run("tar.gz truncated", func(t *testing.T) {
		dir := t.TempDir()
		data := tarGzBytes(t, "nextdeploy", content)
		arc := writeTestFile(t, filepath.Join(dir, "a.tar.gz"), data[:len(data)/2])

		err := extractBinary(arc, "nextdeploy", filepath.Join(dir, "out"))
		if err == nil {
			t.Fatal("want error for a truncated archive")
		}
	})

	t.Run("destination not writable", func(t *testing.T) {
		dir := t.TempDir()
		arc := writeTestFile(t, filepath.Join(dir, "a.tar.gz"), tarGzBytes(t, "nextdeploy", content))

		err := extractBinary(arc, "nextdeploy", filepath.Join(dir, "missing", "out"))
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("want os.ErrNotExist, got %v", err)
		}
	})
}

func TestExtractBinaryForCLI(t *testing.T) {
	dir := t.TempDir()
	content := []byte("daemon-bytes")
	arc := writeTestFile(t, filepath.Join(dir, "a.tar.gz"), tarGzBytes(t, "nextdeployd", content))
	dst := filepath.Join(dir, "nextdeployd")

	err := ExtractBinaryForCLI(arc, "nextdeployd", dst)
	if err != nil {
		t.Fatalf("ExtractBinaryForCLI: %v", err)
	}

	if !bytes.Equal(readTestFile(t, dst), content) {
		t.Fatal("extracted content mismatch")
	}
}

// zeroReader yields an endless stream of zero bytes.
type zeroReader struct{}

func (zeroReader) Read(buf []byte) (int, error) {
	clear(buf)

	return len(buf), nil
}

// errReader fails on first read, standing in for a truncated or corrupt archive.
type errReader struct{}

func (errReader) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestCopyBounded(t *testing.T) {
	// Exercises the real production ceiling.
	t.Run("under limit", func(t *testing.T) {
		var dst bytes.Buffer

		err := copyBounded(&dst, bytes.NewReader([]byte("small")))
		if err != nil {
			t.Fatalf("copyBounded: %v", err)
		}

		if dst.String() != "small" {
			t.Fatalf("got %q", dst.String())
		}
	})

	// The guard itself is limit-agnostic, so test the boundary against a small
	// injected ceiling rather than moving half a gigabyte on every test run.
	const limit = 1024

	t.Run("at limit edge is allowed", func(t *testing.T) {
		var dst bytes.Buffer

		src := bytes.NewReader(make([]byte, limit))

		err := copyBoundedLimit(&dst, src, limit)
		if err != nil {
			t.Fatalf("exactly %d bytes must be allowed, got %v", limit, err)
		}

		if dst.Len() != limit {
			t.Fatalf("copied %d bytes, want %d", dst.Len(), limit)
		}
	})

	t.Run("one byte over trips guard", func(t *testing.T) {
		src := bytes.NewReader(make([]byte, limit+1))

		err := copyBoundedLimit(io.Discard, src, limit)
		if !errors.Is(err, errBinaryTooLarge) {
			t.Fatalf("want errBinaryTooLarge at limit+1, got %v", err)
		}
	})

	t.Run("endless reader trips guard without exhausting memory", func(t *testing.T) {
		err := copyBoundedLimit(io.Discard, zeroReader{}, limit)
		if !errors.Is(err, errBinaryTooLarge) {
			t.Fatalf("want errBinaryTooLarge for an endless source, got %v", err)
		}
	})

	// A read failure must surface as-is, not be misreported as a bomb.
	t.Run("read error propagates", func(t *testing.T) {
		err := copyBoundedLimit(io.Discard, errReader{}, limit)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("want io.ErrUnexpectedEOF, got %v", err)
		}

		if errors.Is(err, errBinaryTooLarge) {
			t.Fatal("a read error must not be reported as a decompression bomb")
		}
	})

	// The delegation in copyBounded is a single line, so pin the constant it
	// passes instead of paying 512MiB to observe it.
	t.Run("production ceiling is 512MiB", func(t *testing.T) {
		if maxBinarySize != 512<<20 {
			t.Fatalf("maxBinarySize = %d, want %d", maxBinarySize, 512<<20)
		}
	})
}

// failingCloser reports an error from Close, like a file whose buffered
// writes could not be flushed.
type failingCloser struct{}

func (failingCloser) Close() error { return os.ErrClosed }

func TestJoinClose(t *testing.T) {
	t.Run("close error is joined", func(t *testing.T) {
		err := joinClose(nil, failingCloser{})
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("want os.ErrClosed joined into err, got %v", err)
		}
	})

	t.Run("earlier error is kept", func(t *testing.T) {
		err := joinClose(io.ErrShortWrite, failingCloser{})
		if !errors.Is(err, io.ErrShortWrite) || !errors.Is(err, os.ErrClosed) {
			t.Fatalf("want both errors, got %v", err)
		}
	})

	t.Run("clean close leaves nil", func(t *testing.T) {
		err := joinClose(nil, io.NopCloser(nil))
		if err != nil {
			t.Fatalf("want nil, got %v", err)
		}
	})
}

func TestBestEffortHelpers(t *testing.T) {
	dir := t.TempDir()
	file := writeTestFile(t, filepath.Join(dir, "f"), []byte("x"))
	sub := filepath.Join(dir, "sub")

	err := os.MkdirAll(filepath.Join(sub, "deep"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	closeBestEffort(nil)
	closeBestEffort(failingCloser{})
	removeBestEffort("")
	removeAllBestEffort("")

	removeBestEffort(file)
	removeAllBestEffort(sub)

	_, err = os.Stat(file)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file should be removed, stat err = %v", err)
	}

	_, err = os.Stat(sub)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dir should be removed, stat err = %v", err)
	}
}
