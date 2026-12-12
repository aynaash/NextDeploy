package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A previous attempt that timed out mid-download leaves a partial file in the
// temp dir. The retry must overwrite it, not fail with "file exists" (the bug
// that wedged `nextdeploy update` after one network hiccup).
func TestAttemptDownload_OverwritesLeftoverPartialFile(t *testing.T) {
	const body = "the-real-binary-bytes"

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", strconv.Itoa(len(body)))
		writeBody(t, writer, body)
	}))
	defer srv.Close()

	dest := writeTestFile(t, filepath.Join(t.TempDir(), "nextdeploy.tar.gz"), []byte("partial-junk-from-a-failed-attempt"))
	upd, out := testUpdater(t, newFakeRunner(nil))

	err := upd.attemptDownload(context.Background(), srv.URL, dest, DefaultUpdateOptions())
	if err != nil {
		t.Fatalf("retry over a leftover partial file must succeed, got: %v", err)
	}

	got := readTestFile(t, dest)
	if string(got) != body {
		t.Errorf("file content = %q, want fully overwritten %q", got, body)
	}

	if !strings.Contains(out.String(), "Size: 21 B") {
		t.Errorf("output must show the size:\n%s", out)
	}
}

// detectArchiveName must match GoReleaser's lowercase {{ .Os }} naming exactly.
// If it title-cases the OS, the checksums.txt lookup (a literal string match)
// misses and integrity verification is silently skipped — the bug behind the
// "No checksum found for binary, skipping integrity check" log line.
func TestDetectArchiveName_MatchesGoReleaserLowercase(t *testing.T) {
	name := detectArchiveName("v0.12.1", "nextdeploy", runtime.GOOS, runtime.GOARCH)

	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}

	want := fmt.Sprintf("nextdeploy_0.12.1_%s_%s%s", runtime.GOOS, runtime.GOARCH, ext)
	if name != want {
		t.Fatalf("detectArchiveName = %q, want %q", name, want)
	}

	// Regression guard: the OS segment must be lowercase, not "Linux"/"Darwin".
	titled := strings.ToUpper(runtime.GOOS[:1]) + runtime.GOOS[1:]
	if strings.Contains(name, "_"+titled+"_") {
		t.Errorf("name %q contains title-cased OS %q — checksums.txt lookup will miss", name, titled)
	}

	// The leading v must be stripped, matching the asset/checksum entry.
	if strings.Contains(name, "_v0.12.1_") {
		t.Errorf("version not stripped of leading v: %q", name)
	}
}

func TestDetectArchiveName_Windows(t *testing.T) {
	got := detectArchiveName("v1.0.0", "nextdeploy", "windows", "amd64")
	if got != "nextdeploy_1.0.0_windows_amd64.zip" {
		t.Fatalf("got %q", got)
	}
}

// The produced name must be a key in a GoReleaser-style (lowercase) checksums
// map — i.e. verifyBinaryIntegrity would actually find it and verify.
func TestDetectArchiveName_FoundInLowercaseChecksums(t *testing.T) {
	name := detectArchiveName("0.12.1", "nextdeploy", runtime.GOOS, runtime.GOARCH)

	checksums := map[string]string{
		fmt.Sprintf("nextdeploy_0.12.1_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH): "aaa",
		fmt.Sprintf("nextdeploy_0.12.1_%s_%s.zip", runtime.GOOS, runtime.GOARCH):    "bbb",
	}
	if _, ok := checksums[name]; !ok {
		t.Errorf("detectArchiveName %q not in lowercase checksums map — integrity check would be skipped", name)
	}
}

func TestParseChecksums(t *testing.T) {
	body := "abc123  nextdeploy_0.14.2_linux_amd64.tar.gz\n" +
		"  def456\tnextdeploy_0.14.2_darwin_arm64.tar.gz  \n\n" +
		"shortline\n"

	got := parseChecksums(body)

	want := map[string]string{
		"nextdeploy_0.14.2_linux_amd64.tar.gz":  "abc123",
		"nextdeploy_0.14.2_darwin_arm64.tar.gz": "def456",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for name, sum := range want {
		if got[name] != sum {
			t.Errorf("checksum for %s = %q, want %q", name, got[name], sum)
		}
	}
}

func TestDownloadSmall(t *testing.T) {
	t.Run("parses", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writeBody(t, writer, "abc123  nextdeploy_0.14.2_linux_amd64.tar.gz\n")
		}))
		defer srv.Close()

		body, err := downloadSmall(context.Background(), srv.URL, maxChecksumsSize)
		if err != nil {
			t.Fatalf("downloadSmall: %v", err)
		}

		got := parseChecksums(string(body))
		if got["nextdeploy_0.14.2_linux_amd64.tar.gz"] != "abc123" {
			t.Fatalf("missing/incorrect linux checksum: %v", got)
		}
	})

	t.Run("non-200", func(t *testing.T) {
		srv := httptest.NewServer(status(http.StatusInternalServerError))
		defer srv.Close()

		_, err := downloadSmall(context.Background(), srv.URL, maxChecksumsSize)

		statusErr, ok := errors.AsType[*statusError](err)
		if !ok || statusErr.code != http.StatusInternalServerError {
			t.Fatalf("want HTTP 500 status error, got %v", err)
		}
	})

	t.Run("bad url", func(t *testing.T) {
		_, err := downloadSmall(context.Background(), "http://bad host/", maxChecksumsSize)
		if err == nil {
			t.Fatal("want error for an invalid url")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()

		_, err := downloadSmall(context.Background(), url, maxChecksumsSize)
		if err == nil {
			t.Fatal("want error for a closed server")
		}
	})

	// A checksums.txt cut off mid-body is an error, not a short (and so
	// incomplete) list that would then refuse an archive it lost the line for.
	t.Run("truncated body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Length", "100")
			writeBody(t, writer, "short")
		}))
		defer srv.Close()

		_, err := downloadSmall(context.Background(), srv.URL, maxChecksumsSize)
		if err == nil || !strings.HasPrefix(err.Error(), "read ") {
			t.Fatalf("want a read error for a truncated body, got %v", err)
		}
	})
}

func TestFetchVerifiedChecksums_FailureIsAnError(t *testing.T) {
	srv := httptest.NewServer(status(http.StatusNotFound))
	defer srv.Close()

	upd, _ := testUpdater(t, newFakeRunner(nil))
	upd.downloadBase = srv.URL

	got, err := upd.fetchVerifiedChecksums(context.Background(), "v1.0.0")
	if got != nil || !errors.Is(err, errChecksumsUnavailable) ||
		err.Error() != "checksums.txt could not be downloaded for v1.0.0: HTTP 404" {
		t.Fatalf("got %v, err %v", got, err)
	}
}

func TestVerifyBinaryIntegrity(t *testing.T) {
	dir := t.TempDir()
	content := []byte("the binary bytes")
	binPath := writeTestFile(t, filepath.Join(dir, "bin"), content)

	sum := sha256.Sum256(content)
	realHex := hex.EncodeToString(sum[:])

	tests := []struct {
		name      string
		checksums map[string]string
		binName   string
		wantErr   error
	}{
		{"nil checksums refuses", nil, "nextdeploy", errNoChecksumEntry},
		{"name absent refuses", map[string]string{"other": realHex}, "nextdeploy", errNoChecksumEntry},
		{"match", map[string]string{"nextdeploy": realHex}, "nextdeploy", nil},
		{"mismatch", map[string]string{"nextdeploy": "deadbeef"}, "nextdeploy", errChecksumMismatch},
		{"exe fallback", map[string]string{"nextdeploy.exe": realHex}, "nextdeploy", nil},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			err := verifyBinaryIntegrity(binPath, testCase.binName, testCase.checksums)
			if !errors.Is(err, testCase.wantErr) || (testCase.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}

	t.Run("file missing", func(t *testing.T) {
		err := verifyBinaryIntegrity(filepath.Join(dir, "nope"), "nextdeploy",
			map[string]string{"nextdeploy": realHex})
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("want os.ErrNotExist, got %v", err)
		}
	})
}

func TestSha256File(t *testing.T) {
	path := writeTestFile(t, filepath.Join(t.TempDir(), "f"), []byte("abc"))

	got, err := sha256File(path)
	if err != nil {
		t.Fatal(err)
	}

	// sha256("abc"), a published test vector.
	if got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("got %s", got)
	}

	_, err = sha256File(t.TempDir())
	if err == nil {
		t.Fatal("hashing a directory must fail")
	}
}

func TestCheckDownloadStatus(t *testing.T) {
	err := checkDownloadStatus(http.StatusOK)
	if err != nil {
		t.Fatalf("200: %v", err)
	}

	err = checkDownloadStatus(http.StatusNotFound)
	if !errors.Is(err, errBinaryNotPublished) {
		t.Fatalf("404: %v", err)
	}

	statusErr, ok := errors.AsType[*statusError](checkDownloadStatus(http.StatusForbidden))
	if !ok || statusErr.code != http.StatusForbidden {
		t.Fatalf("403: %v", statusErr)
	}
}

func TestAttemptDownload(t *testing.T) {
	t.Run("incomplete body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Length", "100")
			writeBody(t, writer, "short")
		}))
		defer srv.Close()

		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.attemptDownload(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), DefaultUpdateOptions())
		if err == nil {
			t.Fatal("want error for a truncated body")
		}
	})

	t.Run("not published", func(t *testing.T) {
		srv := httptest.NewServer(status(http.StatusNotFound))
		defer srv.Close()

		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.attemptDownload(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), DefaultUpdateOptions())
		if !errors.Is(err, errBinaryNotPublished) {
			t.Fatalf("want errBinaryNotPublished, got %v", err)
		}
	})

	t.Run("unwritable destination", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writeBody(t, writer, "bytes")
		}))
		defer srv.Close()

		upd, _ := testUpdater(t, newFakeRunner(nil))
		dest := filepath.Join(t.TempDir(), "missing", "f")

		err := upd.attemptDownload(context.Background(), srv.URL, dest, DefaultUpdateOptions())
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("want os.ErrNotExist, got %v", err)
		}
	})

	t.Run("bad url", func(t *testing.T) {
		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.attemptDownload(context.Background(), "http://bad host/", filepath.Join(t.TempDir(), "f"), DefaultUpdateOptions())
		if err == nil {
			t.Fatal("want error for an invalid url")
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()

		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.attemptDownload(context.Background(), url, filepath.Join(t.TempDir(), "f"), DefaultUpdateOptions())
		if err == nil {
			t.Fatal("want error for a closed server")
		}
	})
}

func TestAttemptDownload_TLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, "bytes")
	}))
	defer srv.Close()

	t.Run("self-signed cert is rejected by default", func(t *testing.T) {
		upd, _ := testUpdater(t, newFakeRunner(nil))

		err := upd.attemptDownload(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), DefaultUpdateOptions())
		if err == nil {
			t.Fatal("TLS verification must be on by default")
		}
	})

	t.Run("VerifySSL=false opts out loudly", func(t *testing.T) {
		upd, out := testUpdater(t, newFakeRunner(nil))
		opts := DefaultUpdateOptions()
		opts.VerifySSL = false

		err := upd.attemptDownload(context.Background(), srv.URL, filepath.Join(t.TempDir(), "f"), opts)
		if err != nil {
			t.Fatalf("insecure download: %v", err)
		}

		if !strings.Contains(out.String(), "TLS certificate verification is DISABLED") {
			t.Fatalf("output:\n%s", out)
		}
	})
}

func TestDownloadBinary(t *testing.T) {
	t.Run("retries then succeeds", func(t *testing.T) {
		srv, hits := sequenceServer(t, status(http.StatusBadGateway), func(writer http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/v1.0.0/asset.tar.gz" {
				t.Errorf("path = %q", req.URL.Path)
			}

			if req.Header.Get("Accept") != "application/octet-stream" {
				t.Errorf("Accept = %q", req.Header.Get("Accept"))
			}

			writeBody(t, writer, "asset")
		})
		upd, out := testUpdater(t, newFakeRunner(nil))
		upd.downloadBase = srv.URL
		dest := filepath.Join(t.TempDir(), "asset.tar.gz")

		err := upd.downloadBinary(context.Background(), "v1.0.0", "asset.tar.gz", dest, nil)
		if err != nil {
			t.Fatalf("downloadBinary: %v", err)
		}

		if hits.Load() != 2 || string(readTestFile(t, dest)) != "asset" {
			t.Fatalf("hits = %d", hits.Load())
		}

		if !strings.Contains(out.String(), "Download failed (attempt 1/3): HTTP 502") {
			t.Fatalf("output:\n%s", out)
		}
	})

	t.Run("gives up after max retries", func(t *testing.T) {
		srv, hits := sequenceServer(t, status(http.StatusBadGateway))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.downloadBase = srv.URL

		err := upd.downloadBinary(context.Background(), "v1.0.0", "a", filepath.Join(t.TempDir(), "a"), nil)

		updErr, ok := errors.AsType[*UpdateError](err)
		if !ok || updErr.Stage != stageDownload || updErr.Message != "failed to download after 3 attempts" {
			t.Fatalf("want download UpdateError, got %v", err)
		}

		if hits.Load() != maxRetries {
			t.Fatalf("hits = %d", hits.Load())
		}
	})

	t.Run("canceled wait stops retrying", func(t *testing.T) {
		srv, hits := sequenceServer(t, status(http.StatusBadGateway))
		upd, _ := testUpdater(t, newFakeRunner(nil))
		upd.downloadBase = srv.URL
		upd.sleep = func(context.Context, time.Duration) error { return context.Canceled }

		err := upd.downloadBinary(context.Background(), "v1.0.0", "a", filepath.Join(t.TempDir(), "a"), nil)
		if !errors.Is(err, context.Canceled) || hits.Load() != 1 {
			t.Fatalf("err = %v, hits = %d", err, hits.Load())
		}
	})
}

func TestWriteDownload(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "f")

	written, err := writeDownload(dest, strings.NewReader("hello"), maxArchiveSize)
	if err != nil || written != 5 {
		t.Fatalf("writeDownload = %d, %v", written, err)
	}

	_, err = writeDownload(dest, errReader{}, maxArchiveSize)
	if err == nil {
		t.Fatal("a read error must fail the download")
	}
}

func TestOpenExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bin")

	file, err := openExecutable(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		t.Fatal(err)
	}

	err = file.Close()
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("mode %v must include the owner exec bit", info.Mode().Perm())
	}

	_, err = openExecutable(filepath.Join(path, "child"), os.O_WRONLY|os.O_CREATE)
	if err == nil {
		t.Fatal("opening below a regular file must fail")
	}
}

func TestProgressReader(t *testing.T) {
	var out bytes.Buffer

	payload := bytes.Repeat([]byte("x"), 1000)
	reader := newProgressReader(bytes.NewReader(payload), int64(len(payload)), &out)

	var sink bytes.Buffer

	copied, err := sink.ReadFrom(reader)
	if err != nil || copied != int64(len(payload)) {
		t.Fatalf("ReadFrom = %d, %v", copied, err)
	}

	if !strings.Contains(out.String(), "Downloading...") {
		t.Fatalf("progress output:\n%q", out.String())
	}
}

func TestProgressReader_Report(t *testing.T) {
	var out bytes.Buffer

	reader := newProgressReader(strings.NewReader(""), 10, &out)
	reader.current = 10
	reader.lastPrint = time.Now().Add(-time.Second)

	reader.report()

	if !strings.Contains(out.String(), "100.0%") || !strings.Contains(out.String(), "Download complete!") {
		t.Fatalf("output: %q", out.String())
	}
}

func TestProgressReader_UnknownSizeIsQuiet(t *testing.T) {
	var out bytes.Buffer

	reader := newProgressReader(strings.NewReader("abc"), 0, &out)

	var sink bytes.Buffer

	_, err := sink.ReadFrom(reader)
	if err != nil {
		t.Fatal(err)
	}

	if out.Len() != 0 {
		t.Fatalf("no progress without a Content-Length, got %q", out.String())
	}
}
