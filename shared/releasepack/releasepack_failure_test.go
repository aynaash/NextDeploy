package releasepack

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// unreadable makes path inaccessible to its owner and restores it at cleanup
// so t.TempDir can remove it. Root ignores the mode, so the test is skipped.
func unreadable(t *testing.T, path string) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}

	err := os.Chmod(path, 0o000)
	if err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: restoring owner access so t.TempDir cleanup can remove it.
		chmodErr := os.Chmod(path, 0o700)
		if chmodErr != nil {
			t.Errorf("restore %s: %v", path, chmodErr)
		}
	})
}

func TestCopyFileFailures(t *testing.T) {
	t.Run("stat error other than not-exist", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		writeTestFile(t, file, "x")

		src := filepath.Join(file, "child")
		dst := filepath.Join(t.TempDir(), "dst")

		err := CopyFile(src, dst)
		if !errors.Is(err, syscall.ENOTDIR) || !strings.HasPrefix(err.Error(), "stat "+src+":") {
			t.Fatalf("got %v, want stat ENOTDIR error", err)
		}

		_, statErr := os.Stat(dst)
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("dst should not exist, stat err = %v", statErr)
		}
	})

	t.Run("unreadable source", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "src")
		writeTestFile(t, src, "x")
		unreadable(t, src)

		err := CopyFile(src, filepath.Join(t.TempDir(), "dst"))
		if !errors.Is(err, os.ErrPermission) || !strings.HasPrefix(err.Error(), "open "+src+":") {
			t.Fatalf("got %v, want open permission error", err)
		}
	})
}

func TestCopyDirUnreadableSubdir(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "locked", "secret.txt"), "s")
	unreadable(t, filepath.Join(src, "locked"))

	dst := filepath.Join(t.TempDir(), "dst")

	err := CopyDir(src, dst)
	if !errors.Is(err, os.ErrPermission) || !strings.HasPrefix(err.Error(), "copy dir "+src+" → "+dst+":") {
		t.Fatalf("got %v, want copy dir permission error", err)
	}
}

func TestReadFileUnreadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locked.txt")
	writeTestFile(t, path, "hello")
	unreadable(t, path)

	res := readFile(newJob(0, path, 5), 1, newRecordingLogger())
	if !errors.Is(res.err, os.ErrPermission) {
		t.Fatalf("err = %v, want permission error", res.err)
	}

	if res.info != nil || res.data != nil {
		t.Errorf("failed read must carry no info or data: %+v", res)
	}
}

func TestStreamFileWriteError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.bin")
	writeTestFile(t, path, "payload")

	log := newRecordingLogger()

	err := streamFile(failingWriter{}, path, "big.bin", log)
	if !errors.Is(err, errFakeWrite) || !strings.HasPrefix(err.Error(), "stream "+path+":") {
		t.Fatalf("got %v, want stream write error", err)
	}

	if log.has("streamed") {
		t.Error("a failed stream must not log success")
	}
}

func TestFinishArchiveTarCloseError(t *testing.T) {
	bufWriter := bufio.NewWriter(io.Discard)
	gzw := gzip.NewWriter(bufWriter)
	tarWriter := tar.NewWriter(gzw)

	// Promise 10 bytes of content, write none: closing the tar must fail.
	err := tarWriter.WriteHeader(&tar.Header{Name: "f", Typeflag: tar.TypeReg, Mode: 0o600, Size: 10})
	if err != nil {
		t.Fatalf("write header: %v", err)
	}

	err = finishArchive(tarWriter, gzw, bufWriter)
	if err == nil || !strings.HasPrefix(err.Error(), "close tar:") {
		t.Fatalf("got %v, want close tar error", err)
	}
}

func TestTarWalkerSkipsTempTarballs(t *testing.T) {
	src := t.TempDir()
	writeTestFile(t, filepath.Join(src, "keep.txt"), "k")
	writeTestFile(t, filepath.Join(src, "old.tar.gz", "inner.txt"), "i")
	writeTestFile(t, filepath.Join(src, "stale.tar"), "t")

	walker := newTarWalker(src, targetVPS, newPayload(nextcore.OutputModeStandalone), newRecordingLogger())

	err := filepath.WalkDir(src, walker.visit)
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if len(walker.jobs) != 1 || walker.jobs[0].relPath != "keep.txt" {
		t.Errorf("jobs = %+v, want only keep.txt", walker.jobs)
	}

	if len(walker.dirHeaders) != 0 {
		t.Errorf("dir headers = %+v, want none", walker.dirHeaders)
	}
}

func TestCreateTarballLateFailuresLeaveNoTemp(t *testing.T) {
	t.Run("unreadable file fails the pipeline", func(t *testing.T) {
		src := t.TempDir()
		writeTestFile(t, filepath.Join(src, "ok.txt"), "ok")
		writeTestFile(t, filepath.Join(src, "locked.txt"), "locked")
		unreadable(t, filepath.Join(src, "locked.txt"))

		targetDir := t.TempDir()
		target := filepath.Join(targetDir, "out.tar.gz")

		err := CreateTarball(src, target, targetVPS, newPayload(nextcore.OutputModeStandalone), newRecordingLogger())
		if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "worker error for locked.txt") {
			t.Fatalf("got %v, want worker permission error", err)
		}

		assertEmptyDir(t, targetDir)
	})

	t.Run("target is a non-empty directory", func(t *testing.T) {
		src := t.TempDir()
		writeTestFile(t, filepath.Join(src, "a.txt"), "a")

		targetDir := t.TempDir()
		target := filepath.Join(targetDir, "out.tar.gz")
		writeTestFile(t, filepath.Join(target, "occupant"), "x")

		log := newRecordingLogger()

		err := CreateTarball(src, target, targetVPS, newPayload(nextcore.OutputModeStandalone), log)
		if err == nil || !strings.HasPrefix(err.Error(), "rename:") {
			t.Fatalf("got %v, want rename error", err)
		}

		entries, readErr := os.ReadDir(targetDir)
		if readErr != nil {
			t.Fatal(readErr)
		}

		if len(entries) != 1 || entries[0].Name() != "out.tar.gz" {
			t.Errorf("temp file left behind: %v", entries)
		}

		if log.has("[tarball] Done") {
			t.Error("a failed rename must not log Done")
		}
	})
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 0 {
		t.Errorf("%s not empty: %v", dir, entries)
	}
}

// fakeInfo is an fs.FileInfo with a chosen name and mode.
type fakeInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeInfo) Name() string      { return f.name }
func (fakeInfo) Size() int64         { return 0 }
func (f fakeInfo) Mode() fs.FileMode { return f.mode }
func (fakeInfo) ModTime() time.Time  { return time.Time{} }
func (f fakeInfo) IsDir() bool       { return f.mode.IsDir() }
func (fakeInfo) Sys() any            { return nil }

// fakeEntry is an fs.DirEntry whose Info returns info or infoErr, standing in
// for a file that changed or vanished between ReadDir and Info.
type fakeEntry struct {
	info    fakeInfo
	infoErr error
}

func (e fakeEntry) Name() string      { return e.info.name }
func (e fakeEntry) IsDir() bool       { return e.info.IsDir() }
func (e fakeEntry) Type() fs.FileMode { return e.info.mode.Type() }
func (e fakeEntry) Info() (fs.FileInfo, error) {
	if e.infoErr != nil {
		return nil, e.infoErr
	}

	return e.info, nil
}

func TestTarWalkerUnstattableEntries(t *testing.T) {
	socket := fakeInfo{name: "sock", mode: fs.ModeSocket}
	vanishedDir := fakeEntry{info: fakeInfo{name: "gone", mode: fs.ModeDir}, infoErr: fs.ErrNotExist}
	vanishedFile := fakeEntry{info: fakeInfo{name: "gone.txt", mode: 0}, infoErr: fs.ErrNotExist}

	tests := []struct {
		name    string
		visit   func(w *tarWalker) error
		wantLog string
	}{
		{
			name:    "dir stat fails",
			visit:   func(w *tarWalker) error { return w.visitDir(vanishedDir, "gone") },
			wantLog: "Skip dir (stat failed): gone",
		},
		{
			name: "dir header fails",
			visit: func(w *tarWalker) error {
				return w.visitDir(fakeEntry{info: socket, infoErr: nil}, "sock")
			},
			wantLog: "Skip dir (header failed): sock",
		},
		{
			name: "file stat fails",
			visit: func(w *tarWalker) error {
				w.visitFile("src/gone.txt", vanishedFile, "gone.txt")

				return nil
			},
			wantLog: "Skip file (stat failed): gone.txt",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			log := newRecordingLogger()
			walker := newTarWalker("src", targetVPS, newPayload(nextcore.OutputModeStandalone), log)

			err := test.visit(walker)
			if err != nil {
				t.Fatalf("visit: %v", err)
			}

			if len(walker.jobs) != 0 || len(walker.dirHeaders) != 0 {
				t.Errorf("entry should be skipped: jobs=%v dirs=%v", walker.jobs, walker.dirHeaders)
			}

			if !log.has(test.wantLog) {
				t.Errorf("missing log %q in %v", test.wantLog, log.lines)
			}
		})
	}
}

func TestWriteTarEntryUnsupportedType(t *testing.T) {
	res := fileResult{
		job:  newJob(0, "src/sock", 0),
		info: fakeInfo{name: "sock", mode: fs.ModeSocket},
		data: nil,
		err:  nil,
	}

	err := writeTarEntry(tar.NewWriter(io.Discard), &res, newRecordingLogger())
	if err == nil || !strings.HasPrefix(err.Error(), "file info header sock:") {
		t.Fatalf("got %v, want file info header error", err)
	}
}

func TestFileCopyAndRemoveKeepsCopyWhenSourceUndeletable(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "src")
	writeTestFile(t, src, "data")

	// Read+execute but no write on the parent: src can be read, not removed.
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	//nolint:gosec // G302: a read-only directory is the point of this test.
	err := os.Chmod(srcDir, 0o500)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: restoring owner write access so t.TempDir cleanup can remove it.
		chmodErr := os.Chmod(srcDir, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	dst := filepath.Join(t.TempDir(), "dst")
	log := newRecordingLogger()

	err = fileCopyAndRemove(src, dst, log)
	if err != nil {
		t.Fatalf("fileCopyAndRemove: %v", err)
	}

	if got := readTestFile(t, dst); got != "data" {
		t.Errorf("dst content: got %q", got)
	}

	if !log.has("WARN [tarball] remove " + src + " after copy:") {
		t.Errorf("expected remove warning, got %v", log.lines)
	}
}

// dispatchJobs stops when done closes, whether it is waiting for a pending
// slot or for a worker to take the job. Both waits are forced here so the
// test does not depend on how goroutines interleave.
func TestDispatchJobsStopsWhenDone(t *testing.T) {
	t.Parallel()

	jobs := []fileJob{{index: 0, path: "a", relPath: "a", size: 1}}

	t.Run("waiting for a pending slot", func(t *testing.T) {
		t.Parallel()

		out := make(chan fileJob)
		pending := make(chan struct{}) // Nobody frees a slot.
		done := make(chan struct{})
		close(done)

		dispatchJobs(jobs, out, pending, done)

		if _, open := <-out; open {
			t.Error("out must be closed after dispatchJobs returns")
		}
	})

	t.Run("waiting for a worker", func(t *testing.T) {
		t.Parallel()

		out := make(chan fileJob) // No worker reads it.
		pending := make(chan struct{}, 1)
		done := make(chan struct{})
		returned := make(chan struct{})

		go func() {
			dispatchJobs(jobs, out, pending, done)
			close(returned)
		}()

		// The slot is taken only once dispatchJobs is past the first wait
		// and blocked on out, so closing done now can only hit the second.
		for len(pending) == 0 {
			runtime.Gosched()
		}

		close(done)
		<-returned

		if _, open := <-out; open {
			t.Error("out must be closed after dispatchJobs returns")
		}
	})
}
