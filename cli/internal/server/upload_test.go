package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// testSFTPLatency is the injected round trip per SFTP response.
	testSFTPLatency = 20 * time.Millisecond
	// testSFTPPacket is pkg/sftp's default max packet: the most one write
	// request carries, so a serial upload pays one round trip per packet.
	testSFTPPacket = 32 << 10
	// testUploadSize is big enough that a serial upload is clearly slower
	// than a pipelined one: 128 packets, so 128 round trips if serial.
	testUploadSize = 4 << 20
)

// writeRandomFile writes testUploadSize random bytes to a new temp file.
func writeRandomFile(t *testing.T) (localPath string, payload []byte) {
	t.Helper()

	payload = make([]byte, testUploadSize)

	_, err := rand.Read(payload)
	if err != nil {
		t.Fatalf("random payload: %v", err)
	}

	localPath = filepath.Join(t.TempDir(), "artifact.tar.gz")

	err = os.WriteFile(localPath, payload, knownHostsPerm)
	if err != nil {
		t.Fatalf("write local file: %v", err)
	}

	return localPath, payload
}

// Regression: UploadFile used io.Copy through wrappers that hid the SFTP
// file's ReaderFrom, so every 32 KiB write waited for its reply and an
// upload ran at one packet per round trip (0.4 MB/s at 80 ms). The upload
// must keep many write requests in flight.
func TestUploadFilePipelinesWrites(t *testing.T) {
	fake := startFakeSSHServer(t)
	fake.setSFTPLatency(testSFTPLatency)
	srv := connectTestServer(t, fake)

	localPath, payload := writeRandomFile(t)
	remotePath := filepath.ToSlash(filepath.Join(t.TempDir(), "uploads", "artifact.tar.gz"))

	serial := time.Duration(testUploadSize/testSFTPPacket) * testSFTPLatency

	start := time.Now()

	err := srv.UploadFile(t.Context(), testServerName, localPath, remotePath)
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}

	elapsed := time.Since(start)
	t.Logf("uploaded %d bytes in %v (serial would take at least %v)", testUploadSize, elapsed, serial)

	if elapsed > serial/4 {
		t.Errorf("upload took %v, want under %v: writes are not pipelined", elapsed, serial/4)
	}

	if got := readTestFile(t, remotePath); !bytes.Equal(got, payload) {
		t.Errorf("uploaded %d bytes, want %d identical bytes", len(got), len(payload))
	}
}

// The progress counter sits on the read side of the pipelined SFTP write,
// the way upload wires it, and must end at the file's full size.
func TestUploadProgressReaderCountsPipelinedUpload(t *testing.T) {
	fake := startFakeSSHServer(t)
	fake.setSFTPLatency(testSFTPLatency)
	srv := connectTestServer(t, fake)

	localPath, payload := writeRandomFile(t)
	remotePath := filepath.ToSlash(filepath.Join(t.TempDir(), "artifact.tar.gz"))

	client, err := srv.getSSHClient(testServerName)
	if err != nil {
		t.Fatalf("getSSHClient: %v", err)
	}

	localFile, err := os.Open(filepath.Clean(localPath))
	if err != nil {
		t.Fatalf("open local file: %v", err)
	}
	defer closeQuietly("local file", localFile)

	remoteFile, err := client.SFTPClient.Create(remotePath)
	if err != nil {
		t.Fatalf("create remote file: %v", err)
	}

	progress := &uploadProgressReader{
		source: contextReader{ctxErr: t.Context().Err, reader: localFile},
		read:   atomic.Int64{},
	}

	sent, err := remoteFile.ReadFromWithConcurrency(progress, 0)
	if err != nil {
		t.Fatalf("ReadFromWithConcurrency: %v", err)
	}

	err = remoteFile.Close()
	if err != nil {
		t.Fatalf("close remote file: %v", err)
	}

	if got := progress.read.Load(); got != testUploadSize || sent != testUploadSize {
		t.Errorf("progress = %d, sent = %d; want both %d", got, sent, testUploadSize)
	}

	if got := readTestFile(t, remotePath); !bytes.Equal(got, payload) {
		t.Errorf("uploaded %d bytes, want %d identical bytes", len(got), len(payload))
	}
}

// A canceled upload stops promptly and leaves no partial remote file:
// concurrent writes land out of order, so a partial file can have holes.
func TestUploadFileCancelRemovesPartialFile(t *testing.T) {
	const latency = 100 * time.Millisecond

	fake := startFakeSSHServer(t)
	fake.setSFTPLatency(latency)
	srv := connectTestServer(t, fake)

	localPath, _ := writeRandomFile(t)
	remotePath := filepath.ToSlash(filepath.Join(t.TempDir(), "uploads", "artifact.tar.gz"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	canceledAt := onceTrue(ctx, func() bool { return fileSize(remotePath) > 0 }, cancel)

	err := srv.UploadFile(ctx, testServerName, localPath, remotePath)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("UploadFile error = %v, want context.Canceled", err)
	}

	select {
	case at := <-canceledAt:
		took := time.Since(at)
		t.Logf("upload returned %v after cancel (error: %v)", took, err)

		if took > 20*latency {
			t.Errorf("upload returned %v after cancel, want it to stop promptly", took)
		}
	default:
		t.Fatal("upload finished before the test could cancel it")
	}

	_, statErr := os.Stat(remotePath)
	if !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("partial remote file survived the cancel: stat err = %v", statErr)
	}
}

// onceTrue polls cond until it holds or ctx is done, then sends the time on
// the returned channel and runs action. It lets a test act mid-transfer.
func onceTrue(ctx context.Context, cond func() bool, action func()) <-chan time.Time {
	happened := make(chan time.Time, 1)

	go func() {
		for ctx.Err() == nil {
			if cond() {
				happened <- time.Now()

				action()

				return
			}

			time.Sleep(time.Millisecond)
		}
	}()

	return happened
}

// fileSize returns path's size, or -1 if it cannot be read.
func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return -1
	}

	return info.Size()
}

// Regression: an upload whose local file shrank mid-transfer reached EOF
// early and was reported as a success, leaving a truncated tarball.
func TestUploadFileFailsWhenLocalFileShrinks(t *testing.T) {
	fake := startFakeSSHServer(t)
	fake.setSFTPLatency(100 * time.Millisecond)
	srv := connectTestServer(t, fake)

	localPath, _ := writeRandomFile(t)
	remotePath := filepath.ToSlash(filepath.Join(t.TempDir(), "uploads", "artifact.tar.gz"))

	truncated := onceTrue(t.Context(), func() bool { return fileSize(remotePath) > 0 }, func() {
		err := os.Truncate(localPath, testUploadSize/4)
		if err != nil {
			t.Errorf("truncate local file: %v", err)
		}
	})

	err := srv.UploadFile(t.Context(), testServerName, localPath, remotePath)
	if !errors.Is(err, errUploadSizeMismatch) {
		t.Fatalf("UploadFile error = %v, want errUploadSizeMismatch", err)
	}

	select {
	case <-truncated:
	default:
		t.Fatal("upload finished before the test could truncate the local file")
	}

	_, statErr := os.Stat(remotePath)
	if !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("short remote file survived: stat err = %v", statErr)
	}
}

func TestVerifyUploadSize(t *testing.T) {
	t.Parallel()

	statSize := func(size int64) func() (os.FileInfo, error) {
		return func() (os.FileInfo, error) {
			return sizedFileInfo{FileInfo: nil, size: size}, nil
		}
	}

	failingStat := func() (os.FileInfo, error) { return nil, errTestRead }

	tests := []struct {
		stat    func() (os.FileInfo, error)
		wantErr error
		name    string
		sent    int64
	}{
		{name: "complete", stat: statSize(10), sent: 10, wantErr: nil},
		{name: "local file shrank", stat: statSize(4), sent: 4, wantErr: errUploadSizeMismatch},
		{name: "local file grew", stat: statSize(12), sent: 12, wantErr: errUploadSizeMismatch},
		{name: "remote file short", stat: statSize(9), sent: 10, wantErr: errUploadSizeMismatch},
		{name: "remote stat fails", stat: failingStat, sent: 10, wantErr: errTestRead},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := verifyUploadSize(test.stat, test.sent, 10)
			if !errors.Is(err, test.wantErr) || (test.wantErr == nil) != (err == nil) {
				t.Errorf("verifyUploadSize = %v, want %v", err, test.wantErr)
			}
		})
	}
}

// sizedFileInfo is an os.FileInfo that only knows its size.
type sizedFileInfo struct {
	os.FileInfo

	size int64
}

func (s sizedFileInfo) Size() int64 { return s.size }

// partialDownloads lists the temp files a download left beside localPath.
func partialDownloads(t *testing.T, localPath string) []string {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(filepath.Dir(localPath), "."+filepath.Base(localPath)+".partial-*"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}

	return matches
}

// A canceled download leaves neither a partial file at the destination nor
// its temp file, and does not clobber a file that was already there.
func TestDownloadFileCancelLeavesNoPartialFile(t *testing.T) {
	fake := startFakeSSHServer(t)
	fake.setSFTPLatency(100 * time.Millisecond)
	srv := connectTestServer(t, fake)

	remotePath, _ := writeRandomFile(t)
	localPath := filepath.Join(t.TempDir(), "downloaded.tar.gz")

	err := os.WriteFile(localPath, []byte("previous"), knownHostsPerm)
	if err != nil {
		t.Fatalf("write existing local file: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	canceled := onceTrue(ctx, func() bool {
		partial := partialDownloads(t, localPath)

		return len(partial) == 1 && fileSize(partial[0]) > 0
	}, cancel)

	err = srv.DownloadFile(ctx, testServerName, filepath.ToSlash(remotePath), localPath)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DownloadFile error = %v, want context.Canceled", err)
	}

	select {
	case <-canceled:
	default:
		t.Fatal("download finished before the test could cancel it")
	}

	if got := string(readTestFile(t, localPath)); got != "previous" {
		t.Errorf("existing local file = %q after a canceled download, want it untouched", got)
	}

	if partial := partialDownloads(t, localPath); len(partial) != 0 {
		t.Errorf("partial download files left behind: %v", partial)
	}
}

func TestDownloadToFile(t *testing.T) {
	t.Parallel()

	t.Run("complete copy is renamed into place", func(t *testing.T) {
		t.Parallel()

		localPath := filepath.Join(t.TempDir(), "out")

		err := downloadToFile(t.Context(), bytes.NewReader([]byte("payload")), localPath)
		if err != nil {
			t.Fatalf("downloadToFile: %v", err)
		}

		if got := string(readTestFile(t, localPath)); got != "payload" {
			t.Errorf("downloaded %q, want %q", got, "payload")
		}

		if partial := partialDownloads(t, localPath); len(partial) != 0 {
			t.Errorf("temp files left behind: %v", partial)
		}
	})

	t.Run("failed copy leaves nothing", func(t *testing.T) {
		t.Parallel()

		localPath := filepath.Join(t.TempDir(), "out")

		err := downloadToFile(t.Context(), failingReader{}, localPath)
		if !errors.Is(err, errTestRead) {
			t.Fatalf("downloadToFile error = %v, want errTestRead", err)
		}

		_, statErr := os.Stat(localPath)
		if !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("destination exists after a failed copy: %v", statErr)
		}

		if partial := partialDownloads(t, localPath); len(partial) != 0 {
			t.Errorf("temp files left behind: %v", partial)
		}
	})

	t.Run("destination that is a directory fails the rename", func(t *testing.T) {
		t.Parallel()

		localPath := t.TempDir()

		err := os.WriteFile(filepath.Join(localPath, "keep"), nil, knownHostsPerm)
		if err != nil {
			t.Fatal(err)
		}

		err = downloadToFile(t.Context(), bytes.NewReader([]byte("payload")), localPath)
		if err == nil || !strings.Contains(err.Error(), "failed to move download into place") {
			t.Fatalf("downloadToFile error = %v, want a rename failure", err)
		}

		if partial := partialDownloads(t, localPath); len(partial) != 0 {
			t.Errorf("temp files left behind: %v", partial)
		}
	})
}

// fileMode returns path's permission bits.
func fileMode(t *testing.T, path string) fs.FileMode {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return info.Mode().Perm()
}

// Regression: going through os.CreateTemp left downloads 0600; os.Create gave
// a new file 0644 (under umask 022) and kept an existing file's mode.
func TestDownloadToFileMode(t *testing.T) {
	t.Parallel()

	t.Run("new file is 0644", func(t *testing.T) {
		t.Parallel()

		localPath := filepath.Join(t.TempDir(), "out")

		err := downloadToFile(t.Context(), bytes.NewReader([]byte("payload")), localPath)
		if err != nil {
			t.Fatalf("downloadToFile: %v", err)
		}

		if got := fileMode(t, localPath); got != downloadFilePerm {
			t.Errorf("mode = %v, want %v", got, downloadFilePerm)
		}
	})

	t.Run("existing file keeps its mode", func(t *testing.T) {
		t.Parallel()

		const existingPerm fs.FileMode = 0o640

		localPath := filepath.Join(t.TempDir(), "out")

		err := os.WriteFile(localPath, []byte("old"), knownHostsPerm)
		if err != nil {
			t.Fatal(err)
		}

		err = os.Chmod(localPath, existingPerm)
		if err != nil {
			t.Fatal(err)
		}

		err = downloadToFile(t.Context(), bytes.NewReader([]byte("payload")), localPath)
		if err != nil {
			t.Fatalf("downloadToFile: %v", err)
		}

		if got := fileMode(t, localPath); got != existingPerm {
			t.Errorf("mode = %v, want %v", got, existingPerm)
		}

		if got := string(readTestFile(t, localPath)); got != "payload" {
			t.Errorf("downloaded %q, want %q", got, "payload")
		}
	})
}

// Regression: the rename replaced a symlink at the destination with a plain
// file. os.Create wrote through it, so the link must survive and its target
// get the download, including a relative or dangling link.
func TestDownloadToFileSymlink(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		linkTarget   func(dir string) string
		targetExists bool
	}{
		{name: "absolute link", linkTarget: func(dir string) string { return filepath.Join(dir, "real") }, targetExists: true},
		{name: "relative link", linkTarget: func(string) string { return "real" }, targetExists: true},
		{name: "dangling link", linkTarget: func(string) string { return "real" }, targetExists: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			realPath := filepath.Join(dir, "real")
			linkPath := filepath.Join(dir, "link")

			if test.targetExists {
				err := os.WriteFile(realPath, []byte("old"), knownHostsPerm)
				if err != nil {
					t.Fatal(err)
				}
			}

			err := os.Symlink(test.linkTarget(dir), linkPath)
			if err != nil {
				t.Fatal(err)
			}

			err = downloadToFile(t.Context(), bytes.NewReader([]byte("payload")), linkPath)
			if err != nil {
				t.Fatalf("downloadToFile: %v", err)
			}

			info, err := os.Lstat(linkPath)
			if err != nil || info.Mode()&fs.ModeSymlink == 0 {
				t.Fatalf("destination is no longer a symlink: %v, %v", info, err)
			}

			if got := string(readTestFile(t, realPath)); got != "payload" {
				t.Errorf("link target holds %q, want %q", got, "payload")
			}

			if partial := partialDownloads(t, realPath); len(partial) != 0 {
				t.Errorf("temp files left behind: %v", partial)
			}
		})
	}

	t.Run("symlink loop fails", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		linkPath := filepath.Join(dir, "loop")

		err := os.Symlink("loop", linkPath)
		if err != nil {
			t.Fatal(err)
		}

		err = downloadToFile(t.Context(), bytes.NewReader([]byte("payload")), linkPath)
		if !errors.Is(err, errTooManySymlinks) {
			t.Fatalf("downloadToFile error = %v, want errTooManySymlinks", err)
		}
	})
}
