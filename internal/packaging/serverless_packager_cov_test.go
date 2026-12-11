package packaging

import (
	"archive/zip"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errPkgTestSink = errors.New("sink refuses writes")

// failingSink rejects every write. zip.Writer buffers through a 4 KiB
// bufio.Writer, so small writes succeed and the failure only surfaces once
// that buffer has to flush.
type failingSink struct{}

func (failingSink) Write([]byte) (int, error) { return 0, errPkgTestSink }

// lockedEmptyDir creates an empty directory nobody can list. It needs no
// cleanup: an empty directory is removed without reading it.
func lockedEmptyDir(t *testing.T, path string) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	err := os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Chmod(path, 0o000)
	if err != nil {
		t.Fatal(err)
	}
}

func randomBytes(t *testing.T, size int) []byte {
	t.Helper()

	data := make([]byte, size)

	_, err := rand.Read(data)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

func TestNewPackager_TempDirFailure(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "does-not-exist"))

	projectRoot := t.TempDir()
	writePkgFile(t, filepath.Join(projectRoot, ".next", "standalone", "server.js"), "x")

	packager, err := NewPackager(projectRoot, testPayload(nil, nil, nil))
	if err == nil || !strings.Contains(err.Error(), "failed to create temp dir") {
		t.Fatalf("err = %v, want temp dir failure", err)
	}

	if packager != nil {
		t.Errorf("packager = %+v, want nil on failure", packager)
	}
}

func TestCleanup_ReportsRemoveFailure(t *testing.T) {
	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))
	realTmp := packager.tmpDir
	// A NUL byte makes every path syscall fail with EINVAL.
	packager.tmpDir = "bad\x00dir"

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	stderr := os.Stderr
	os.Stderr = writer

	packager.Cleanup()

	os.Stderr = stderr

	closeErr := writer.Close()
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(out), "could not remove packaging temp dir") {
		t.Errorf("stderr = %q, want the cleanup warning", out)
	}

	packager.tmpDir = realTmp
}

// Only AWS builds the zip, so only AWS fails when it can't be created.
// Cloudflare never runs it: a zip failure there (or Lambda's size limit)
// must not stop a Workers deploy.
func TestPackage_ZipErrorIsAWSOnly(t *testing.T) {
	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))
	packager.tmpDir = filepath.Join(t.TempDir(), "gone")

	result, err := packager.Package(targetCloudflare)
	if err != nil {
		t.Fatalf("cloudflare Package: %v", err)
	}

	if result.LambdaZipPath != "" {
		t.Errorf("cloudflare recorded a lambda zip: %+v", result)
	}

	// The standalone tarball step creates its directory, so point AWS at a
	// fresh missing one.
	packager.tmpDir = filepath.Join(t.TempDir(), "gone")

	result, err = packager.Package(targetAWS)
	if err == nil || !strings.Contains(err.Error(), "create lambda zip") || result != nil {
		t.Fatalf("aws Package = %+v, %v; want the zip creation error", result, err)
	}
}

func TestPackage_StaticWalkErrorIsReturned(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	lockedEmptyDir(t, filepath.Join(projectRoot, ".next", "static", "locked"))

	_, err := packager.Package("aws")
	if err == nil || !strings.Contains(err.Error(), "collect static assets") {
		t.Fatalf("err = %v, want collect static assets error", err)
	}

	if !errors.Is(err, os.ErrPermission) {
		t.Errorf("err = %v, want it to wrap os.ErrPermission", err)
	}
}

func TestQueueSegments_KeepsFilesFoundBeforeWalkError(t *testing.T) {
	t.Parallel()

	segments := filepath.Join(t.TempDir(), "docs.segments")
	writePkgFile(t, filepath.Join(segments, "a.rsc"), "a")
	writePkgFile(t, filepath.Join(segments, "skip.txt"), "x")
	lockedEmptyDir(t, filepath.Join(segments, "z-locked"))

	queue := newAssetQueue()
	queueSegments(queue, segments, "docs")

	if len(queue.assets) != 1 || queue.assets[0].S3Key != "docs.segments/a.rsc" {
		t.Fatalf("queued = %+v, want only docs.segments/a.rsc", queue.assets)
	}
}

func TestWriteLambdaZipEntries_UnreadableDirStopsWalk(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	locked := filepath.Join(projectRoot, ".next", "standalone", "locked")
	lockedEmptyDir(t, locked)

	err := writeZipEntriesErr(t, packager)

	var stop *lambdaWalkStopError
	if !errors.As(err, &stop) {
		t.Fatalf("err = %v, want *lambdaWalkStopError", err)
	}

	if stop.path != locked || stop.reason != "it could not be read" {
		t.Errorf("stop = %+v, want path %s and the read reason", stop, locked)
	}
}

func TestAddToZip_Failures(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	writePkgFile(t, small, "hello")

	big := filepath.Join(dir, "big.bin")

	err := os.WriteFile(big, randomBytes(t, 64*1024), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	unreadable := filepath.Join(dir, "secret.txt")
	writePkgFile(t, unreadable, "s")

	err = os.Chmod(unreadable, 0o000)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		path    string
		rel     string
		wantErr string
	}{
		{"header cannot be written", small, strings.Repeat("n", 8192), "zip entry "},
		{"file cannot be opened", unreadable, "secret.txt", "open "},
		{"content cannot be copied", big, "big.bin", "copy "},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if testCase.path == unreadable && os.Geteuid() == 0 {
				t.Skip("root ignores file permissions")
			}

			addErr := addToZip(zip.NewWriter(failingSink{}), testCase.path, testCase.rel)
			if addErr == nil || !strings.HasPrefix(addErr.Error(), testCase.wantErr) {
				t.Fatalf("err = %v, want prefix %q", addErr, testCase.wantErr)
			}
		})
	}
}

func TestAddBytesToZip_Failures(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		entry   string
		data    []byte
		wantErr string
	}{
		{"header cannot be written", strings.Repeat("n", 8192), []byte("x"), "zip entry "},
		{"data cannot be written", "bridge.js", randomBytes(t, 1<<20), "write zip entry "}, // Larger than any deflate buffer, so the sink sees a write.
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := addBytesToZip(zip.NewWriter(failingSink{}), testCase.entry, testCase.data)
			if !errors.Is(err, errPkgTestSink) || !strings.HasPrefix(err.Error(), testCase.wantErr) {
				t.Fatalf("err = %v, want %q wrapping the sink error", err, testCase.wantErr)
			}
		})
	}
}
