package releasepack

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// recordingLogger satisfies the package-private logger interface and keeps
// every formatted line so tests can assert on what was logged. Workers log
// concurrently, so access is guarded by a mutex.
type recordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func newRecordingLogger() *recordingLogger {
	return &recordingLogger{mu: sync.Mutex{}, lines: nil}
}

func (l *recordingLogger) Info(msg string, args ...any)  { l.record("INFO", msg, args...) }
func (l *recordingLogger) Warn(msg string, args ...any)  { l.record("WARN", msg, args...) }
func (l *recordingLogger) Error(msg string, args ...any) { l.record("ERROR", msg, args...) }

func (l *recordingLogger) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.lines = append(l.lines, level+" "+fmt.Sprintf(msg, args...))
}

// has reports whether any logged line contains substr.
func (l *recordingLogger) has(substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.ContainsFunc(l.lines, func(line string) bool { return strings.Contains(line, substr) })
}

func newPayload(mode nextcore.OutputMode) *nextcore.NextCorePayload {
	payload := new(nextcore.NextCorePayload)
	payload.OutputMode = mode

	return payload
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// tarEntry is what readTarGz records for each archive member.
type tarEntry struct {
	typeflag byte
	linkname string
	content  string
}

// readTarGz returns name→entry for every member of a gzipped tar.
func readTarGz(tb testing.TB, path string) map[string]tarEntry {
	tb.Helper()

	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		tb.Fatalf("open tarball: %v", err)
	}

	tb.Cleanup(func() {
		closeErr := file.Close()
		if closeErr != nil {
			tb.Errorf("close tarball: %v", closeErr)
		}
	})

	gzReader, err := gzip.NewReader(file)
	if err != nil {
		tb.Fatalf("gzip reader: %v", err)
	}

	tb.Cleanup(func() {
		closeErr := gzReader.Close()
		if closeErr != nil {
			tb.Errorf("close gzip reader: %v", closeErr)
		}
	})

	out := map[string]tarEntry{}

	tarReader := tar.NewReader(gzReader)

	for {
		hdr, nextErr := tarReader.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}

		if nextErr != nil {
			tb.Fatalf("next tar entry: %v", nextErr)
		}

		buf, readErr := io.ReadAll(tarReader)
		if readErr != nil {
			tb.Fatalf("read entry %s: %v", hdr.Name, readErr)
		}

		out[hdr.Name] = tarEntry{typeflag: hdr.Typeflag, linkname: hdr.Linkname, content: string(buf)}
	}

	return out
}

// regularFiles keeps only the regular-file entries, as name→content.
func regularFiles(entries map[string]tarEntry) map[string]string {
	out := map[string]string{}

	for name, entry := range entries {
		if entry.typeflag == tar.TypeReg {
			out[name] = entry.content
		}
	}

	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}

	slices.Sort(keys)

	return keys
}

// TestCreateTarballRoundTrip exercises the bounded read pipeline with far more
// files than maxPending (so the look-ahead semaphore must cycle) plus a file
// larger than largeFileThreshold (so the streamed, non-buffered path runs).
// It asserts every file round-trips with its exact bytes — which only holds if
// the out-of-order reassembly stays correct under the new backpressure.
func TestCreateTarballRoundTrip(t *testing.T) {
	src := t.TempDir()

	want := map[string]string{}
	// 3× maxPending small files forces the dispatcher to block on `pending`
	// and the writer to drain it repeatedly.
	for i := range maxPending * 3 {
		name := fmt.Sprintf("file_%04d.txt", i)
		content := fmt.Sprintf("content of file %d\n", i)

		writeTestFile(t, filepath.Join(src, name), content)

		want[name] = content
	}

	// One file above the threshold: exercises the deferred/streamed branch
	// (readFile returns data=nil, writeTarEntry copies from disk).
	big := make([]byte, largeFileThreshold+1024)
	for i := range big {
		big[i] = byte('a' + i%26)
	}

	writeTestFile(t, filepath.Join(src, "big.bin"), string(big))

	want["big.bin"] = string(big)

	// A nested directory entry, to cover the dir-header phase.
	writeTestFile(t, filepath.Join(src, "nested", "deep.txt"), "deep\n")

	want["nested/deep.txt"] = "deep\n"

	target := filepath.Join(t.TempDir(), "app.tar.gz")
	log := newRecordingLogger()

	err := CreateTarball(src, target, targetVPS, newPayload(nextcore.OutputModeStandalone), log)
	if err != nil {
		t.Fatalf("CreateTarball: %v", err)
	}

	entries := readTarGz(t, target)
	got := regularFiles(entries)

	if len(got) != len(want) {
		t.Fatalf("file count: got %d, want %d (got: %v)", len(got), len(want), sortedKeys(got))
	}

	for name, content := range want {
		if got[name] != content {
			t.Errorf("file %s: content mismatch (got %d bytes, want %d)", name, len(got[name]), len(content))
		}
	}

	if entries["nested/"].typeflag != tar.TypeDir {
		t.Errorf("nested/ dir entry missing or wrong type: %+v", entries["nested/"])
	}

	if !log.has("streamed") || !log.has("buffered") || !log.has("[tarball] Done") {
		t.Error("expected streamed, buffered and Done log lines")
	}
}

// TestCreateTarballFilters checks which files and directories each target and
// output mode leaves out of the archive.
func TestCreateTarballFilters(t *testing.T) {
	src := t.TempDir()

	for _, rel := range []string{
		"app.js",
		"page.go",
		".env.local",
		"nested/old.tar.gz",
		"node_modules/dep/index.js",
		".git/HEAD",
		".nextdeploy/state.json",
		"coverage/lcov.info",
		"public/logo.svg",
	} {
		writeTestFile(t, filepath.Join(src, rel), rel)
	}

	tests := []struct {
		name       string
		targetType string
		mode       nextcore.OutputMode
		want       []string
	}{
		{
			name:       "default mode on serverless filters by extension and skips node_modules",
			targetType: targetServerless,
			mode:       nextcore.OutputModeDefault,
			want:       []string{"app.js", "public/logo.svg"},
		},
		{
			name:       "default mode on vps keeps node_modules",
			targetType: targetVPS,
			mode:       nextcore.OutputModeDefault,
			want:       []string{"app.js", "node_modules/dep/index.js", "public/logo.svg"},
		},
		{
			name:       "standalone on serverless keeps every file and node_modules",
			targetType: targetServerless,
			mode:       nextcore.OutputModeStandalone,
			want:       []string{".env.local", "app.js", "node_modules/dep/index.js", "page.go", "public/logo.svg"},
		},
		{
			name:       "export mode skips node_modules on vps",
			targetType: targetVPS,
			mode:       nextcore.OutputModeExport,
			want:       []string{".env.local", "app.js", "page.go", "public/logo.svg"},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "out.tar.gz")

			err := CreateTarball(src, target, testCase.targetType, newPayload(testCase.mode), newRecordingLogger())
			if err != nil {
				t.Fatalf("CreateTarball: %v", err)
			}

			got := sortedKeys(regularFiles(readTarGz(t, target)))
			if !slices.Equal(got, testCase.want) {
				t.Errorf("files: got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestCreateTarballSymlink(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "real.txt"), "real")

	err := os.Symlink("real.txt", filepath.Join(src, "link.txt"))
	if err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	target := filepath.Join(t.TempDir(), "out.tar.gz")

	err = CreateTarball(src, target, targetVPS, newPayload(nextcore.OutputModeStandalone), newRecordingLogger())
	if err != nil {
		t.Fatalf("CreateTarball: %v", err)
	}

	link := readTarGz(t, target)["link.txt"]
	if link.typeflag != tar.TypeSymlink || link.linkname != "real.txt" {
		t.Errorf("link.txt: got type %q linkname %q, want symlink to real.txt", link.typeflag, link.linkname)
	}
}

func TestCreateTarballErrors(t *testing.T) {
	t.Run("missing target directory", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "missing", "out.tar.gz")

		err := CreateTarball(t.TempDir(), target, targetVPS, newPayload(nextcore.OutputModeDefault), newRecordingLogger())
		if err == nil || !strings.Contains(err.Error(), "create temp file") {
			t.Fatalf("got %v, want create temp file error", err)
		}
	})

	t.Run("missing source removes temp file", func(t *testing.T) {
		targetDir := t.TempDir()
		target := filepath.Join(targetDir, "out.tar.gz")
		log := newRecordingLogger()
		missingSrc := filepath.Join(t.TempDir(), "nope")

		err := CreateTarball(missingSrc, target, targetVPS, newPayload(nextcore.OutputModeDefault), log)
		if err == nil || !strings.Contains(err.Error(), "walk failed") {
			t.Fatalf("got %v, want walk failed error", err)
		}

		left, readErr := os.ReadDir(targetDir)
		if readErr != nil {
			t.Fatalf("read target dir: %v", readErr)
		}

		if len(left) != 0 {
			t.Errorf("temp files left behind: %v", left)
		}

		if !log.has("Removing temp file after error") {
			t.Error("expected temp-removal log line")
		}
	})
}

var (
	errFakeClose = errors.New("fake close failure")
	errFakeRead  = errors.New("fake read failure")
	errPrior     = errors.New("prior failure")
)

// fakeCloser records Close calls and returns a preset error.
type fakeCloser struct {
	err    error
	closed bool
}

func (c *fakeCloser) Close() error {
	c.closed = true

	return c.err
}

// failingReader fails every Read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errFakeRead }

func readTestFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(data)
}

// TestJoinClose is the regression test for Close errors being dropped: a
// failed Close on a written file must reach the caller, without hiding an
// earlier error.
func TestJoinClose(t *testing.T) {
	tests := []struct {
		name     string
		prior    error
		closeErr error
		wantNil  bool
		wantIs   []error
	}{
		{name: "both nil", prior: nil, closeErr: nil, wantNil: true, wantIs: nil},
		{name: "close fails", prior: nil, closeErr: errFakeClose, wantNil: false, wantIs: []error{errFakeClose}},
		{name: "prior kept", prior: errPrior, closeErr: nil, wantNil: false, wantIs: []error{errPrior}},
		{
			name: "both joined", prior: errPrior, closeErr: errFakeClose,
			wantNil: false, wantIs: []error{errPrior, errFakeClose},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			closer := &fakeCloser{err: testCase.closeErr, closed: false}

			got := joinClose(testCase.prior, closer, "thing")
			if !closer.closed {
				t.Error("Close was not called")
			}

			if (got == nil) != testCase.wantNil {
				t.Fatalf("got %v, wantNil %v", got, testCase.wantNil)
			}

			for _, want := range testCase.wantIs {
				if !errors.Is(got, want) {
					t.Errorf("got %v, want it to wrap %v", got, want)
				}
			}
		})
	}
}

func TestWriteFileFrom(t *testing.T) {
	t.Run("copies content", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "out.txt")

		err := writeFileFrom(dst, strings.NewReader("hello"), "src")
		if err != nil {
			t.Fatalf("writeFileFrom: %v", err)
		}

		if got := readTestFile(t, dst); got != "hello" {
			t.Errorf("content: got %q", got)
		}
	})

	t.Run("read error is wrapped", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "out.txt")

		err := writeFileFrom(dst, failingReader{}, "src")
		if !errors.Is(err, errFakeRead) || !strings.Contains(err.Error(), "copy src → ") {
			t.Fatalf("got %v, want wrapped read error", err)
		}
	})

	t.Run("create error", func(t *testing.T) {
		dst := filepath.Join(t.TempDir(), "missing", "out.txt")

		err := writeFileFrom(dst, strings.NewReader("x"), "src")
		if err == nil || !strings.Contains(err.Error(), "create ") {
			t.Fatalf("got %v, want create error", err)
		}
	})
}

func TestCopyFile(t *testing.T) {
	t.Run("missing source is a no-op", func(t *testing.T) {
		dir := t.TempDir()
		dst := filepath.Join(dir, "dst.txt")

		err := CopyFile(filepath.Join(dir, "nope"), dst)
		if err != nil {
			t.Fatalf("CopyFile: %v", err)
		}

		_, statErr := os.Stat(dst)
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("dst should not exist, stat err = %v", statErr)
		}
	})

	t.Run("directory source is rejected", func(t *testing.T) {
		src := t.TempDir()

		err := CopyFile(src, filepath.Join(t.TempDir(), "dst"))
		if !errors.Is(err, errNotRegularFile) {
			t.Fatalf("got %v, want errNotRegularFile", err)
		}

		if want := src + " is not a regular file"; err.Error() != want {
			t.Errorf("message: got %q, want %q", err.Error(), want)
		}
	})

	t.Run("copies into new nested directory", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "src.txt")
		writeTestFile(t, src, "payload")

		dst := filepath.Join(t.TempDir(), "a", "b", "dst.txt")

		err := CopyFile(src, dst)
		if err != nil {
			t.Fatalf("CopyFile: %v", err)
		}

		if got := readTestFile(t, dst); got != "payload" {
			t.Errorf("content: got %q", got)
		}
	})

	t.Run("parent of destination is a file", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "src.txt")
		writeTestFile(t, src, "payload")

		blocker := filepath.Join(t.TempDir(), "blocker")
		writeTestFile(t, blocker, "")

		err := CopyFile(src, filepath.Join(blocker, "dst.txt"))
		if err == nil || !strings.Contains(err.Error(), "mkdir ") {
			t.Fatalf("got %v, want mkdir error", err)
		}
	})
}

func TestCopyDir(t *testing.T) {
	t.Run("missing source is a no-op", func(t *testing.T) {
		err := CopyDir(filepath.Join(t.TempDir(), "nope"), filepath.Join(t.TempDir(), "dst"))
		if err != nil {
			t.Fatalf("CopyDir: %v", err)
		}
	})

	t.Run("copies a tree", func(t *testing.T) {
		src := t.TempDir()
		writeTestFile(t, filepath.Join(src, "top.txt"), "top")
		writeTestFile(t, filepath.Join(src, "sub", "deep.txt"), "deep")

		err := os.MkdirAll(filepath.Join(src, "empty"), 0o750)
		if err != nil {
			t.Fatalf("mkdir: %v", err)
		}

		dst := filepath.Join(t.TempDir(), "dst")

		err = CopyDir(src, dst)
		if err != nil {
			t.Fatalf("CopyDir: %v", err)
		}

		if got := readTestFile(t, filepath.Join(dst, "top.txt")); got != "top" {
			t.Errorf("top.txt: got %q", got)
		}

		if got := readTestFile(t, filepath.Join(dst, "sub", "deep.txt")); got != "deep" {
			t.Errorf("sub/deep.txt: got %q", got)
		}

		info, statErr := os.Stat(filepath.Join(dst, "empty"))
		if statErr != nil || !info.IsDir() {
			t.Errorf("empty dir not copied: %v", statErr)
		}
	})

	t.Run("destination is a file", func(t *testing.T) {
		src := t.TempDir()
		writeTestFile(t, filepath.Join(src, "a.txt"), "a")

		dst := filepath.Join(t.TempDir(), "dst")
		writeTestFile(t, dst, "")

		err := CopyDir(src, dst)
		if err == nil || !strings.Contains(err.Error(), "copy dir ") {
			t.Fatalf("got %v, want copy dir error", err)
		}
	})
}

func TestFileCopyAndRemove(t *testing.T) {
	t.Run("moves the file", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "src")
		writeTestFile(t, src, "data")

		dst := filepath.Join(t.TempDir(), "dst")

		err := fileCopyAndRemove(src, dst, newRecordingLogger())
		if err != nil {
			t.Fatalf("fileCopyAndRemove: %v", err)
		}

		if got := readTestFile(t, dst); got != "data" {
			t.Errorf("dst content: got %q", got)
		}

		_, statErr := os.Stat(src)
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("src should be removed, stat err = %v", statErr)
		}
	})

	t.Run("missing source", func(t *testing.T) {
		err := fileCopyAndRemove(filepath.Join(t.TempDir(), "nope"), filepath.Join(t.TempDir(), "dst"),
			newRecordingLogger())
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("got %v, want not-exist", err)
		}
	})

	t.Run("destination not creatable keeps source", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "src")
		writeTestFile(t, src, "data")

		err := fileCopyAndRemove(src, filepath.Join(t.TempDir(), "missing", "dst"), newRecordingLogger())
		if err == nil {
			t.Fatal("want error")
		}

		if got := readTestFile(t, src); got != "data" {
			t.Errorf("src should be untouched, got %q", got)
		}
	})
}

func TestReadWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	writeTestFile(t, path, "abc")

	data, err := readWhole(path, 3)
	if err != nil || string(data) != "abc" {
		t.Fatalf("got %q, %v", data, err)
	}

	_, err = readWhole(path, 10)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("short file: got %v, want ErrUnexpectedEOF", err)
	}

	_, err = readWhole(filepath.Join(t.TempDir(), "nope"), 1)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: got %v, want not-exist", err)
	}
}

var (
	errFakeWrite = errors.New("fake write failure")
	errStopWrite = errors.New("stop writing")
	// errLinuxCrossDevice mimics an EXDEV error that lost its errno.
	errLinuxCrossDevice = errors.New("rename a b: " + crossDeviceMsg)
)

// failingWriter fails every Write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errFakeWrite }

func newJob(index int, path string, size int64) fileJob {
	return fileJob{index: index, path: path, relPath: filepath.Base(path), size: size}
}

func TestNumWorkers(t *testing.T) {
	got := numWorkers()
	if got < 1 || got > maxWorkers {
		t.Errorf("numWorkers() = %d, want 1..%d", got, maxWorkers)
	}
}

func TestShouldExcludeFile(t *testing.T) {
	tests := []struct {
		name       string
		file       string
		relPath    string
		wantSkip   bool
		wantReason string
	}{
		{name: "js allowed", file: "app.js", relPath: "app.js", wantSkip: false, wantReason: ""},
		{name: "upper-case ext allowed", file: "LOGO.PNG", relPath: "LOGO.PNG", wantSkip: false, wantReason: ""},
		{name: "no ext allowed", file: "LICENSE", relPath: "LICENSE", wantSkip: false, wantReason: ""},
		{name: "tar.gz", file: "a.tar.gz", relPath: "a.tar.gz", wantSkip: true, wantReason: "tarball"},
		{name: "tar", file: "a.tar", relPath: "x/a.tar", wantSkip: true, wantReason: "tarball"},
		{name: "env file", file: ".env.local", relPath: ".env.local", wantSkip: true, wantReason: ".env file"},
		{
			name: "go file", file: "main.go", relPath: "main.go",
			wantSkip: true, wantReason: "ext '.go' not in whitelist",
		},
		// node_modules ships for VPS default mode, and a package needs every
		// file it was installed with: native addons, wasm and shared libraries.
		{
			name: "native addon in node_modules", file: "sharp-linux-x64.node",
			relPath: "node_modules/@img/sharp-linux-x64/lib/sharp-linux-x64.node", wantSkip: false, wantReason: "",
		},
		{
			name: "shared library in node_modules", file: "libvips-cpp.so.42",
			relPath: "node_modules/@img/sharp-libvips-linux-x64/lib/libvips-cpp.so.42", wantSkip: false, wantReason: "",
		},
		{
			name: "nested node_modules", file: "addon.node",
			relPath: "packages/web/node_modules/bcrypt/addon.node", wantSkip: false, wantReason: "",
		},
		{name: "wasm in build output", file: "resvg.wasm", relPath: ".next/server/edge-chunks/resvg.wasm", wantSkip: false, wantReason: ""},
		{
			name: "env file in node_modules", file: ".env.example", relPath: "node_modules/pkg/.env.example",
			wantSkip: true, wantReason: ".env file",
		},
		{
			name: "node_modules-like name is not node_modules", file: "x.go", relPath: "my_node_modules/x.go",
			wantSkip: true, wantReason: "ext '.go' not in whitelist",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			skip, reason := shouldExcludeFile(testCase.file, testCase.relPath)
			if skip != testCase.wantSkip || reason != testCase.wantReason {
				t.Errorf("got (%v, %q), want (%v, %q)", skip, reason, testCase.wantSkip, testCase.wantReason)
			}
		})
	}
}

func TestShouldExcludeDir(t *testing.T) {
	for _, name := range []string{
		nodeModulesDir, gitDir, nextdeployDir, "cypress", "__tests__", "coverage", ".turbo",
		".vercel",
	} {
		if !shouldExcludeDir(name) {
			t.Errorf("shouldExcludeDir(%q) = false, want true", name)
		}
	}

	for _, name := range []string{"src", "public", ".next", ""} {
		if shouldExcludeDir(name) {
			t.Errorf("shouldExcludeDir(%q) = true, want false", name)
		}
	}
}

func TestIsWebAllowedExt(t *testing.T) {
	for _, ext := range []string{".js", ".woff2", ".webmanifest", ".map", ".geojson", ""} {
		if !isWebAllowedExt(ext) {
			t.Errorf("isWebAllowedExt(%q) = false, want true", ext)
		}
	}

	for _, ext := range []string{".go", ".exe", ".JS", ".env"} {
		if isWebAllowedExt(ext) {
			t.Errorf("isWebAllowedExt(%q) = true, want false", ext)
		}
	}
}

func TestTarWalkerSkipDir(t *testing.T) {
	tests := []struct {
		name       string
		sourceDir  string
		targetType string
		mode       nextcore.OutputMode
		dir        string
		wantSkip   bool
	}{
		{name: "git always", sourceDir: "src", targetType: targetVPS, mode: "", dir: gitDir, wantSkip: true},
		{name: "nextdeploy always", sourceDir: "src", targetType: targetVPS, mode: "", dir: nextdeployDir, wantSkip: true},
		{name: "dist at root", sourceDir: ".", targetType: targetVPS, mode: "", dir: ".next", wantSkip: true},
		{name: "export at ./", sourceDir: "./", targetType: targetVPS, mode: "", dir: "out", wantSkip: true},
		{name: "dist elsewhere kept", sourceDir: "src", targetType: targetVPS, mode: "", dir: ".next", wantSkip: false},
		{
			name: "node_modules vps default", sourceDir: "src", targetType: targetVPS,
			mode: nextcore.OutputModeDefault, dir: nodeModulesDir, wantSkip: false,
		},
		{
			name: "node_modules vps standalone", sourceDir: "src", targetType: targetVPS,
			mode: nextcore.OutputModeStandalone, dir: nodeModulesDir, wantSkip: false,
		},
		{
			name: "node_modules vps export", sourceDir: "src", targetType: targetVPS,
			mode: nextcore.OutputModeExport, dir: nodeModulesDir, wantSkip: true,
		},
		{
			name: "node_modules serverless standalone", sourceDir: "src", targetType: targetServerless,
			mode: nextcore.OutputModeStandalone, dir: nodeModulesDir, wantSkip: false,
		},
		{
			name: "node_modules serverless default", sourceDir: "src", targetType: targetServerless,
			mode: nextcore.OutputModeDefault, dir: nodeModulesDir, wantSkip: true,
		},
		{name: "coverage", sourceDir: "src", targetType: targetVPS, mode: "", dir: "coverage", wantSkip: true},
		{name: "app kept", sourceDir: "src", targetType: targetVPS, mode: "", dir: "app", wantSkip: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			payload := newPayload(testCase.mode)
			payload.DistDir = ".next"
			payload.ExportDir = "out"

			walker := newTarWalker(testCase.sourceDir, testCase.targetType, payload, newRecordingLogger())

			if got := walker.skipDir(testCase.dir, testCase.dir); got != testCase.wantSkip {
				t.Errorf("skipDir(%q) = %v, want %v", testCase.dir, got, testCase.wantSkip)
			}
		})
	}
}

func TestTarWalkerVisitPermissionError(t *testing.T) {
	log := newRecordingLogger()
	walker := newTarWalker("src", targetVPS, newPayload(nextcore.OutputModeDefault), log)

	err := walker.visit("src/locked", nil, &os.PathError{Op: "open", Path: "src/locked", Err: os.ErrPermission})
	if err != nil {
		t.Fatalf("permission errors should be skipped, got %v", err)
	}

	if !log.has("permission denied") {
		t.Error("expected permission-denied log line")
	}

	err = walker.visit("src/x", nil, errFakeRead)
	if !errors.Is(err, errFakeRead) {
		t.Errorf("other walk errors must propagate, got %v", err)
	}
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	writeTestFile(t, small, "hello")

	log := newRecordingLogger()

	t.Run("small file is buffered", func(t *testing.T) {
		res := readFile(newJob(0, small, 5), 1, log)
		if res.err != nil || string(res.data) != "hello" || res.info == nil {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("large file is deferred", func(t *testing.T) {
		res := readFile(newJob(0, small, largeFileThreshold+1), 1, log)
		if res.err != nil || res.data != nil || res.info == nil {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("directory has info but no data", func(t *testing.T) {
		res := readFile(newJob(0, dir, 0), 1, log)
		if res.err != nil || res.data != nil || res.info == nil || !res.info.IsDir() {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("vanished file is not an error", func(t *testing.T) {
		res := readFile(newJob(0, filepath.Join(dir, "gone"), 1), 1, log)
		if res.err != nil || res.info != nil {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("invalid path is an error", func(t *testing.T) {
		res := readFile(newJob(0, "bad\x00path", 1), 1, log)
		if res.err == nil || !strings.Contains(res.err.Error(), "lstat") {
			t.Fatalf("got %+v, want lstat error", res)
		}
	})
}

func TestWriteTarEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.txt")
	writeTestFile(t, path, "body")

	info, infoErr := os.Lstat(path)
	if infoErr != nil {
		t.Fatalf("lstat: %v", infoErr)
	}

	t.Run("vanished entry writes nothing", func(t *testing.T) {
		var buf bytes.Buffer

		log := newRecordingLogger()
		res := fileResult{job: newJob(0, path, 4), info: nil, data: nil, err: nil}

		err := writeTarEntry(tar.NewWriter(&buf), &res, log)
		if err != nil || buf.Len() != 0 || !log.has("skip (vanished)") {
			t.Fatalf("err=%v len=%d", err, buf.Len())
		}
	})

	t.Run("streamed entry", func(t *testing.T) {
		var buf bytes.Buffer

		tarWriter := tar.NewWriter(&buf)
		res := fileResult{job: newJob(0, path, 4), info: info, data: nil, err: nil}

		err := writeTarEntry(tarWriter, &res, newRecordingLogger())
		if err != nil {
			t.Fatalf("writeTarEntry: %v", err)
		}

		closeErr := tarWriter.Close()
		if closeErr != nil {
			t.Fatalf("close: %v", closeErr)
		}

		reader := tar.NewReader(&buf)

		hdr, nextErr := reader.Next()
		if nextErr != nil || hdr.Name != "f.txt" {
			t.Fatalf("hdr=%v err=%v", hdr, nextErr)
		}

		body, readErr := io.ReadAll(reader)
		if readErr != nil || string(body) != "body" {
			t.Errorf("body=%q err=%v", body, readErr)
		}
	})

	t.Run("streamed file removed after stat", func(t *testing.T) {
		gone := filepath.Join(dir, "gone.txt")
		writeTestFile(t, gone, "body")

		goneInfo, statErr := os.Lstat(gone)
		if statErr != nil {
			t.Fatalf("lstat: %v", statErr)
		}

		removeErr := os.Remove(gone)
		if removeErr != nil {
			t.Fatalf("remove: %v", removeErr)
		}

		res := fileResult{job: newJob(0, gone, 4), info: goneInfo, data: nil, err: nil}

		err := writeTarEntry(tar.NewWriter(io.Discard), &res, newRecordingLogger())
		if err == nil || !strings.Contains(err.Error(), "open large file") {
			t.Fatalf("got %v, want open large file error", err)
		}
	})

	t.Run("symlink removed after stat", func(t *testing.T) {
		link := filepath.Join(dir, "link")

		symErr := os.Symlink("f.txt", link)
		if symErr != nil {
			t.Skipf("symlinks unsupported: %v", symErr)
		}

		linkInfo, statErr := os.Lstat(link)
		if statErr != nil {
			t.Fatalf("lstat: %v", statErr)
		}

		removeErr := os.Remove(link)
		if removeErr != nil {
			t.Fatalf("remove: %v", removeErr)
		}

		res := fileResult{job: newJob(0, link, 0), info: linkInfo, data: nil, err: nil}

		err := writeTarEntry(tar.NewWriter(io.Discard), &res, newRecordingLogger())
		if err == nil || !strings.Contains(err.Error(), "readlink") {
			t.Fatalf("got %v, want readlink error", err)
		}
	})

	t.Run("header write fails after close", func(t *testing.T) {
		tarWriter := tar.NewWriter(io.Discard)

		closeErr := tarWriter.Close()
		if closeErr != nil {
			t.Fatalf("close: %v", closeErr)
		}

		res := fileResult{job: newJob(0, path, 4), info: info, data: []byte("body"), err: nil}

		err := writeTarEntry(tarWriter, &res, newRecordingLogger())
		if !errors.Is(err, tar.ErrWriteAfterClose) {
			t.Fatalf("got %v, want ErrWriteAfterClose", err)
		}
	})

	t.Run("buffered data longer than header", func(t *testing.T) {
		res := fileResult{job: newJob(0, path, 4), info: info, data: []byte("too long"), err: nil}

		err := writeTarEntry(tar.NewWriter(io.Discard), &res, newRecordingLogger())
		if !errors.Is(err, tar.ErrWriteTooLong) {
			t.Fatalf("got %v, want ErrWriteTooLong", err)
		}
	})
}

func TestWriteDirHeaders(t *testing.T) {
	info, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		t.Fatalf("header: %v", err)
	}

	hdr.Name = "dir/"
	headers := []tar.Header{*hdr}

	var buf bytes.Buffer

	log := newRecordingLogger()

	err = writeDirHeaders(tar.NewWriter(&buf), headers, log)
	if err != nil || !log.has("dir → dir/") {
		t.Fatalf("writeDirHeaders: %v", err)
	}

	closed := tar.NewWriter(io.Discard)

	closeErr := closed.Close()
	if closeErr != nil {
		t.Fatalf("close: %v", closeErr)
	}

	err = writeDirHeaders(closed, headers, log)
	if !errors.Is(err, tar.ErrWriteAfterClose) {
		t.Errorf("got %v, want ErrWriteAfterClose", err)
	}
}

func TestLogProgress(t *testing.T) {
	log := newRecordingLogger()
	recent := time.Now()

	if got := logProgress(1, 4, recent, log); !got.Equal(recent) || log.has("Progress") {
		t.Error("should not log within the interval")
	}

	stale := time.Now().Add(-2 * progressInterval)

	got := logProgress(1, 4, stale, log)
	if !got.After(stale) || !log.has("Progress: 1/4 files (25.0%)") {
		t.Error("expected a progress line and a fresh timestamp")
	}
}

func TestDrainResultsReordersOutOfOrderResults(t *testing.T) {
	order := []int{2, 0, 3, 1}
	results := make(chan fileResult, len(order))
	pending := make(chan struct{}, len(order))

	for _, idx := range order {
		pending <- struct{}{}

		results <- fileResult{job: newJob(idx, fmt.Sprintf("f%d", idx), 0), info: nil, data: nil, err: nil}
	}

	close(results)

	var written []int

	count, err := drainResults(len(order), results, pending, func(res *fileResult) error {
		written = append(written, res.job.index)

		return nil
	}, newRecordingLogger())
	if err != nil || count != len(order) {
		t.Fatalf("count=%d err=%v", count, err)
	}

	if !slices.Equal(written, []int{0, 1, 2, 3}) {
		t.Errorf("write order: got %v", written)
	}

	if len(pending) != 0 {
		t.Errorf("every pending slot should be released, %d left", len(pending))
	}
}

// vanishedJobs builds count jobs whose files do not exist, so workers return
// quickly without real I/O.
func vanishedJobs(t *testing.T, count int) []fileJob {
	t.Helper()

	dir := t.TempDir()
	jobs := make([]fileJob, 0, count)

	for i := range count {
		jobs = append(jobs, newJob(i, filepath.Join(dir, fmt.Sprintf("gone%d", i)), 0))
	}

	return jobs
}

func TestRunPipelineWritesInOrder(t *testing.T) {
	jobs := vanishedJobs(t, maxPending*3)

	var written []int

	count, err := runPipeline(jobs, func(res *fileResult) error {
		written = append(written, res.job.index)

		return nil
	}, newRecordingLogger())
	if err != nil || count != len(jobs) {
		t.Fatalf("count=%d err=%v", count, err)
	}

	for i, idx := range written {
		if idx != i {
			t.Fatalf("entry %d written out of order: %d", i, idx)
		}
	}
}

// TestRunPipelineStopsGoroutinesOnError is the regression test for the leak
// where an early writer error left the dispatcher and workers blocked forever.
// synctest.Test fails if any goroutine started in the bubble is still blocked
// when the test function returns.
func TestRunPipelineStopsGoroutinesOnError(t *testing.T) {
	jobs := vanishedJobs(t, maxPending*4)

	t.Run("writer error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			count, err := runPipeline(jobs, func(res *fileResult) error {
				if res.job.index == 2 {
					return errStopWrite
				}

				return nil
			}, newRecordingLogger())
			if !errors.Is(err, errStopWrite) || count != 2 {
				t.Errorf("count=%d err=%v", count, err)
			}
		})
	})

	t.Run("worker error", func(t *testing.T) {
		badJobs := slices.Clone(jobs)
		badJobs[1].path = "bad\x00path"

		synctest.Test(t, func(t *testing.T) {
			_, err := runPipeline(badJobs, func(*fileResult) error { return nil }, newRecordingLogger())
			if err == nil || !strings.Contains(err.Error(), "worker error for") {
				t.Errorf("got %v, want worker error", err)
			}
		})
	})
}

func TestFinishArchiveFlushError(t *testing.T) {
	bufWriter := bufio.NewWriter(failingWriter{})
	gzw := gzip.NewWriter(bufWriter)

	err := finishArchive(tar.NewWriter(gzw), gzw, bufWriter)
	if !errors.Is(err, errFakeWrite) || !strings.Contains(err.Error(), "flush buffer") {
		t.Fatalf("got %v, want flush error", err)
	}
}

func TestWriteArchiveOutputError(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "a.txt"), "a")

	_, err := writeArchive(failingWriter{}, src, targetVPS, newPayload(nextcore.OutputModeStandalone),
		newRecordingLogger())
	if !errors.Is(err, errFakeWrite) {
		t.Fatalf("got %v, want write failure", err)
	}
}

func TestIsCrossDevice(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "EXDEV errno", err: &os.LinkError{Op: "rename", Old: "a", New: "b", Err: syscall.EXDEV}, want: true},
		{name: "linux message", err: errLinuxCrossDevice, want: true},
		{name: "permission", err: &os.LinkError{Op: "rename", Old: "a", New: "b", Err: os.ErrPermission}, want: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := isCrossDevice(testCase.err); got != testCase.want {
				t.Errorf("isCrossDevice(%v) = %v, want %v", testCase.err, got, testCase.want)
			}
		})
	}
}

func TestMoveIntoPlace(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "tmp")
	writeTestFile(t, src, "data")

	dst := filepath.Join(dir, "final")

	err := moveIntoPlace(src, dst, newRecordingLogger())
	if err != nil {
		t.Fatalf("moveIntoPlace: %v", err)
	}

	if got := readTestFile(t, dst); got != "data" {
		t.Errorf("dst content: got %q", got)
	}

	err = moveIntoPlace(src, dst, newRecordingLogger())
	if err == nil || !strings.Contains(err.Error(), "rename:") {
		t.Errorf("got %v, want rename error", err)
	}
}

func TestTempHelpers(t *testing.T) {
	dir := t.TempDir()

	file, err := os.CreateTemp(dir, "tmp-*")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}

	log := newRecordingLogger()

	closeTemp(file, log)
	closeTemp(file, log) // second close returns os.ErrClosed, which is ignored.

	if log.has("WARN") {
		t.Errorf("closing twice should not warn: %v", log.lines)
	}

	removeTemp(file.Name(), log)
	removeTemp(file.Name(), log) // already gone: not-exist is ignored.

	if log.has("WARN") {
		t.Errorf("removing a missing file should not warn: %v", log.lines)
	}

	nonEmpty := filepath.Join(dir, "full")
	writeTestFile(t, filepath.Join(nonEmpty, "x"), "x")

	removeTemp(nonEmpty, log)

	if !log.has("WARN [tarball] remove temp file") {
		t.Errorf("removing a non-empty dir should warn: %v", log.lines)
	}
}

func TestLogArchiveSize(t *testing.T) {
	log := newRecordingLogger()

	logArchiveSize(filepath.Join(t.TempDir(), "missing"), 1, log)

	if log.has("Done") {
		t.Error("missing archive should not log Done")
	}

	path := filepath.Join(t.TempDir(), "a.tar.gz")
	writeTestFile(t, path, "x")

	logArchiveSize(path, 3, log)

	if !log.has("Done — 3 files") {
		t.Errorf("expected Done line: %v", log.lines)
	}
}
