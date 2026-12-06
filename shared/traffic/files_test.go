package traffic

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	errTestEmit  = errors.New("emit failed")
	errTestClose = errors.New("close failed")
	errTestRead  = errors.New("disk on fire")
)

func TestDiscoverLogsSkipsOldRotations(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "access.log")

	writeLog(t, base+".1", newReq("1.1.1.1", chromeUA, "/recent"))
	writeLog(t, base+".2", newReq("1.1.1.1", chromeUA, "/ancient"))
	writeLog(t, base, newReq("1.1.1.1", chromeUA, "/now"))

	old := time.Now().Add(-72 * time.Hour)

	err := os.Chtimes(base+".2", old, old)
	if err != nil {
		t.Fatal(err)
	}

	paths, err := DiscoverLogs(base, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Join(paths, ",") != base+".1,"+base {
		t.Errorf("paths = %v", paths)
	}
}

func TestDiscoverLogsBaseMissing(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "access.log")

	_, err := DiscoverLogs(base, time.Time{})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no logs at all: err = %v, want ErrNotExist", err)
	}

	writeLog(t, base+".1", newReq("1.1.1.1", chromeUA, "/rotated"))

	paths, err := DiscoverLogs(base, time.Time{})
	if err != nil {
		t.Fatalf("rotation only: %v", err)
	}

	if len(paths) != 1 || paths[0] != base+".1" {
		t.Errorf("paths = %v", paths)
	}
}

func TestDiscoverLogsBadPattern(t *testing.T) {
	_, err := DiscoverLogs("[", time.Time{})
	if err == nil {
		t.Fatal("malformed glob: want error")
	}
}

func TestWrittenBefore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	writeLog(t, path)

	if writtenBefore(path, time.Time{}) {
		t.Error("zero since must never count as too old")
	}

	if writtenBefore(filepath.Join(t.TempDir(), "missing"), time.Now()) {
		t.Error("unstatable file must not be skipped")
	}

	if !writtenBefore(path, time.Now().Add(time.Hour)) {
		t.Error("file older than since was not detected")
	}
}

func TestFileSourceErrors(t *testing.T) {
	dir := t.TempDir()

	missing := &FileSource{Paths: []string{filepath.Join(dir, "missing.log")}, ParseErrors: 0, counting: false}

	err := missing.Source()(func(Entry) error { return nil })
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: err = %v", err)
	}

	badGzip := filepath.Join(dir, "access.log.1.gz")
	writeLog(t, badGzip, newReq("1.1.1.1", chromeUA, "/"))

	notGzip := &FileSource{Paths: []string{badGzip}, ParseErrors: 0, counting: false}

	err = notGzip.Source()(func(Entry) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "decompress") {
		t.Errorf("bad gzip: err = %v", err)
	}

	good := filepath.Join(dir, "access.log")
	writeLog(t, good, newReq("1.1.1.1", chromeUA, "/"))

	failing := &FileSource{Paths: []string{good}, ParseErrors: 0, counting: false}

	err = failing.Source()(func(Entry) error { return errTestEmit })
	if !errors.Is(err, errTestEmit) {
		t.Errorf("emit error: err = %v", err)
	}
}

func TestFileSourceToleratesTruncatedGzip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log.1.gz")
	full := gzipBytes(t, logBytes(t, newReq("1.1.1.1", chromeUA, "/a"), newReq("1.1.1.1", chromeUA, "/b")))

	err := os.WriteFile(path, full[:len(full)-8], 0o600) // drop the gzip trailer.
	if err != nil {
		t.Fatal(err)
	}

	var uris []string

	source := &FileSource{Paths: []string{path}, ParseErrors: 0, counting: false}

	err = source.Source()(func(entry Entry) error {
		uris = append(uris, entry.URI)

		return nil
	})
	if err != nil {
		t.Fatalf("truncated gzip: %v", err)
	}

	if strings.Join(uris, ",") != "/a,/b" {
		t.Errorf("uris = %v", uris)
	}
}

func TestFileSourceLastLineWithoutNewline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	data := strings.TrimSuffix(string(newReq("1.1.1.1", chromeUA, "/tail").line(t)), "\n")

	err := os.WriteFile(path, []byte("\n"+data), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	var uris []string

	source := &FileSource{Paths: []string{path}, ParseErrors: 0, counting: false}

	err = source.Source()(func(entry Entry) error {
		uris = append(uris, entry.URI)

		return nil
	})
	if err != nil || len(uris) != 1 || uris[0] != "/tail" {
		t.Errorf("uris = %v, err = %v", uris, err)
	}
}

func TestEndOfInput(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{"eof", io.EOF, false},
		{"truncated", io.ErrUnexpectedEOF, false},
		{"real error", errTestRead, true},
	}
	for _, testCase := range cases {
		got := endOfInput(testCase.err)
		if (got != nil) != testCase.wantErr {
			t.Errorf("%s: endOfInput = %v", testCase.name, got)
		}

		if testCase.wantErr && !errors.Is(got, testCase.err) {
			t.Errorf("%s: cause not wrapped: %v", testCase.name, got)
		}
	}
}

type stubCloser struct{ err error }

func (s stubCloser) Close() error { return s.err }

func TestJoinClose(t *testing.T) {
	got := joinClose(nil, stubCloser{err: nil}, "x")
	if got != nil {
		t.Errorf("clean close = %v", got)
	}

	got = joinClose(nil, stubCloser{err: errTestClose}, "close thing")
	if !errors.Is(got, errTestClose) || !strings.Contains(got.Error(), "close thing") {
		t.Errorf("close error = %v", got)
	}

	got = joinClose(errTestEmit, stubCloser{err: errTestClose}, "close thing")
	if !errors.Is(got, errTestEmit) || !errors.Is(got, errTestClose) {
		t.Errorf("joined = %v", got)
	}

	got = joinClose(errTestEmit, stubCloser{err: nil}, "x")
	if !errors.Is(got, errTestEmit) {
		t.Errorf("original error lost: %v", got)
	}
}

func TestCaughtUp(t *testing.T) {
	if !caughtUp(10, 64, nil) || !caughtUp(64, 64, io.EOF) || caughtUp(64, 64, nil) {
		t.Error("caughtUp mismatch")
	}
}

// followInBackground runs Follow and returns a channel of emitted URIs plus
// a stop function that cancels it and returns its error.
func followInBackground(t *testing.T, path string, emit func(Entry) error) (uris <-chan string, stop func() error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	got := make(chan string, 16)
	done := make(chan error, 1)

	go func() {
		done <- Follow(ctx, path, 10*time.Millisecond, func(entry Entry) error {
			got <- entry.URI

			if emit != nil {
				return emit(entry)
			}

			return nil
		})
	}()

	return got, func() error {
		cancel()

		return <-done
	}
}

func waitURI(t *testing.T, uris <-chan string) string {
	t.Helper()

	select {
	case uri := <-uris:
		return uri
	case <-time.After(3 * time.Second):
		return "(timeout)"
	}
}

func TestFollowReopensAfterRenameRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	writeLog(t, path)

	uris, stop := followInBackground(t, path, nil)

	time.Sleep(40 * time.Millisecond)
	appendToFile(t, path, newReq("1.1.1.1", "", "/before-rotate").line(t))

	if uri := waitURI(t, uris); uri != "/before-rotate" {
		t.Fatalf("first = %s", uri)
	}

	err := os.Rename(path, path+".1")
	if err != nil {
		t.Fatal(err)
	}

	// While the log is missing Follow keeps polling without failing.
	time.Sleep(40 * time.Millisecond)

	// A partial line (no newline yet) must wait for its newline.
	line := newReq("1.1.1.1", "", "/after-rotate").line(t)

	err = os.WriteFile(path, line[:10], 0o600)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(40 * time.Millisecond)
	appendToFile(t, path, line[10:])

	if uri := waitURI(t, uris); uri != "/after-rotate" {
		t.Fatalf("after rotation = %s", uri)
	}

	err = stop()
	if err != nil {
		t.Errorf("Follow returned %v", err)
	}
}

func TestFollowStopsOnEmitError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeLog(t, path)

	uris, stop := followInBackground(t, path, func(Entry) error { return errTestEmit })

	time.Sleep(40 * time.Millisecond)
	appendToFile(t, path, []byte("{garbage\n"))
	appendToFile(t, path, newReq("1.1.1.1", "", "/boom").line(t))

	if uri := waitURI(t, uris); uri != "/boom" {
		t.Fatalf("uri = %s", uri)
	}

	err := stop()
	if !errors.Is(err, errTestEmit) {
		t.Errorf("Follow err = %v, want emit error", err)
	}
}

func TestFollowMissingFile(t *testing.T) {
	err := Follow(context.Background(), filepath.Join(t.TempDir(), "missing.log"), 0, func(Entry) error { return nil })
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want ErrNotExist", err)
	}
}

func TestTailerReadsLargeAppendsInChunks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")

	reqs := make([]*req, 0, 400)
	for i := range 400 {
		reqs = append(reqs, newReq("1.1.1.1", chromeUA, "/p"+strings.Repeat("x", i%50)))
	}

	data := logBytes(t, reqs...)
	if len(data) <= followChunkSize {
		t.Fatalf("test data %d bytes must exceed one chunk", len(data))
	}

	writeLog(t, path, reqs...)

	count := 0
	tail := newTailer(path, func(Entry) error {
		count++

		return nil
	})

	err := tail.open()
	if err != nil {
		t.Fatal(err)
	}

	err = tail.poll()
	if err != nil {
		t.Fatal(err)
	}

	if count != len(reqs) {
		t.Errorf("emitted %d entries, want %d", count, len(reqs))
	}

	err = tail.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = tail.Close()
	if err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
}

// A log that vanishes between logrotate's rename and create is expected:
// the tailer keeps its open handle and reports nothing.
func TestCheckRotationIgnoresMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "access.log")
	writeLog(t, path, newReq("1.1.1.1", chromeUA, "/"))

	tail := newTailer(path, func(Entry) error { return nil })

	err := tail.open()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { closeTailer(t, tail) })

	err = os.Remove(path)
	if err != nil {
		t.Fatal(err)
	}

	err = tail.checkRotation()
	if err != nil {
		t.Fatalf("checkRotation on a missing log = %v, want nil", err)
	}
}

// Any other stat failure must surface, or Follow would read a stale handle
// forever without saying so.
func TestCheckRotationSurfacesPermissionError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	dir := filepath.Join(t.TempDir(), "caddy")

	err := os.Mkdir(dir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "access.log")
	writeLog(t, path, newReq("1.1.1.1", chromeUA, "/"))

	tail := newTailer(path, func(Entry) error { return nil })

	err = tail.open()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { closeTailer(t, tail) })

	err = os.Chmod(dir, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		// TempDir's cleanup can only delete the log once the dir is searchable again.
		chmodErr := os.Chmod(dir, 0o700) //nolint:gosec // G302: a directory needs its search bit; 0600 would not do.
		if chmodErr != nil {
			t.Errorf("restore %s: %v", dir, chmodErr)
		}
	})

	err = tail.checkRotation()
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("checkRotation with an unsearchable log dir = %v, want ErrPermission", err)
	}

	err = tail.poll()
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("poll = %v, want the stat error to stop tailing", err)
	}
}

// closeTailer closes tail at the end of a test, reporting a failed close.
func closeTailer(t *testing.T, tail *tailer) {
	t.Helper()

	err := tail.Close()
	if err != nil {
		t.Errorf("close tailer: %v", err)
	}
}
