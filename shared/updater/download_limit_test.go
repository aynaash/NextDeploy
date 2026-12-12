package updater

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// streamServer serves size bytes of 'x' without a Content-Length, the way a
// misbehaving mirror would stream an endless body.
func streamServer(t *testing.T, size int) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		flusher, ok := writer.(http.Flusher)
		if ok {
			flusher.Flush() // chunked: no Content-Length.
		}

		_, err := writer.Write([]byte(strings.Repeat("x", size)))
		if err != nil {
			t.Logf("write: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return srv
}

// Regression (B16): checksums.txt was read with an unbounded io.ReadAll.
func TestDownloadChecksums_RefusesOversizedBody(t *testing.T) {
	srv := streamServer(t, 2048)

	_, err := downloadChecksums(context.Background(), srv.URL, 1024)
	if !errors.Is(err, errDownloadTooLarge) {
		t.Fatalf("want errDownloadTooLarge, got %v", err)
	}

	_, err = downloadChecksums(context.Background(), srv.URL, 2048)
	if err != nil {
		t.Fatalf("a body exactly at the limit must pass: %v", err)
	}
}

// Regression (B16): the archive was copied to disk with an unbounded io.Copy.
func TestDownloadBinary_RefusesOversizedStream(t *testing.T) {
	srv := streamServer(t, 4096)
	upd, out := testUpdater(t, newFakeRunner(nil))
	upd.downloadBase = srv.URL
	upd.maxArchiveBytes = 1024

	err := upd.downloadBinary(context.Background(), "v1.0.0", "a.tar.gz", filepath.Join(t.TempDir(), "a"), nil)
	if !errors.Is(err, errDownloadTooLarge) {
		t.Fatalf("want errDownloadTooLarge, got %v", err)
	}

	if strings.Contains(out.String(), "attempt 2/") {
		t.Fatalf("an oversized body must not be retried:\n%s", out)
	}
}

// A Content-Length over the cap is refused before any byte is written.
func TestAttemptDownload_RefusesOversizedContentLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", "4096")
		writeBody(t, writer, strings.Repeat("x", 4096))
	}))
	t.Cleanup(srv.Close)

	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.maxArchiveBytes = 1024
	dest := filepath.Join(t.TempDir(), "a")

	err := upd.attemptDownload(context.Background(), srv.URL, dest, DefaultUpdateOptions())
	if !errors.Is(err, errDownloadTooLarge) || !strings.Contains(err.Error(), "server reports 4096 bytes") {
		t.Fatalf("want a Content-Length refusal, got %v", err)
	}
}

func TestWriteDownload_Limit(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "f")

	_, err := writeDownload(dest, strings.NewReader("hello!"), 5)
	if !errors.Is(err, errDownloadTooLarge) {
		t.Fatalf("want errDownloadTooLarge, got %v", err)
	}

	written, err := writeDownload(dest, strings.NewReader("hello"), 5)
	if err != nil || written != 5 {
		t.Fatalf("a body at the limit must pass: %d, %v", written, err)
	}
}

func TestReadLimited(t *testing.T) {
	body, err := readLimited(strings.NewReader("abc"), 3)
	if err != nil || string(body) != "abc" {
		t.Fatalf("readLimited = %q, %v", body, err)
	}

	_, err = readLimited(strings.NewReader("abcd"), 3)
	if !errors.Is(err, errDownloadTooLarge) {
		t.Fatalf("want errDownloadTooLarge, got %v", err)
	}

	_, err = readLimited(errReader{}, 3)
	if err == nil || errors.Is(err, errDownloadTooLarge) {
		t.Fatalf("want the read error, got %v", err)
	}
}
