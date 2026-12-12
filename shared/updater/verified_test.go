package updater

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReleaseArchiveNameMatchesChecksums pins the daemon archive name to
// GoReleaser's lowercase {{ .Os }}. A title-cased "Linux" still downloads but
// misses its checksums.txt entry, which refuses the update.
func TestReleaseArchiveNameMatchesChecksums(t *testing.T) {
	got := ReleaseArchiveName("v1.3.0", daemonBinary, "linux", "amd64")
	if got != "nextdeployd_1.3.0_linux_amd64.tar.gz" {
		t.Fatalf("ReleaseArchiveName = %q", got)
	}
}

func TestDownloadVerified(t *testing.T) {
	tests := []struct {
		name     string
		checksum string // "" = the archive's real sum.
		wantErr  bool
		wantOut  string
	}{
		{name: "matching checksum", checksum: "", wantErr: false, wantOut: "Archive integrity verified"},
		{name: "mismatched checksum", checksum: strings.Repeat("0", 64), wantErr: true, wantOut: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			rel := fakeRelease{tag: "v1.3.0", binaryBase: daemonBinary, binary: []byte("daemon"), checksum: testCase.checksum}
			srv := newFakeGitHub(t, rel)
			upd, out := testUpdater(t, newFakeRunner(nil))
			upd.downloadBase = srv.URL + "/download"

			asset := ReleaseArchiveName(rel.tag, daemonBinary, "linux", "amd64")
			dest := filepath.Join(t.TempDir(), asset)

			err := upd.downloadVerified(context.Background(), rel.tag, asset, dest, nil)

			if !testCase.wantErr {
				if err != nil || !strings.Contains(out.String(), testCase.wantOut) {
					t.Fatalf("err = %v, output:\n%s", err, out)
				}

				return
			}

			updErr, isUpdErr := errors.AsType[*UpdateError](err)
			if !isUpdErr || updErr.Stage != stageVerification || !errors.Is(err, errChecksumMismatch) {
				t.Fatalf("want a verification UpdateError wrapping errChecksumMismatch, got %v", err)
			}
		})
	}
}

// Regression: without checksums.txt, or without the archive's line in it,
// the update used to install the archive unchecked. It must refuse, before
// downloading the archive when checksums.txt itself is missing.
func TestDownloadVerifiedRefusesWithoutChecksum(t *testing.T) {
	const tag = "v1.3.0"

	asset := ReleaseArchiveName(tag, daemonBinary, "linux", "amd64")

	tests := []struct {
		name         string
		checksums    string // "" = checksums.txt is missing (404).
		wantErr      error
		wantText     string
		wantDownload bool
	}{
		{
			name: "checksums.txt missing", checksums: "", wantErr: errChecksumsUnavailable,
			wantText: "checksums.txt could not be downloaded for v1.3.0: HTTP 404", wantDownload: false,
		},
		{
			name: "asset not in checksums.txt", checksums: strings.Repeat("0", 64) + "  other.tar.gz\n",
			wantErr: errNoChecksumEntry, wantText: "checksums.txt has no entry for " + asset, wantDownload: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			downloaded := false
			mux := http.NewServeMux()
			mux.HandleFunc("/download/"+tag+"/"+asset, func(writer http.ResponseWriter, _ *http.Request) {
				downloaded = true

				writeBody(t, writer, string(tarGzBytes(t, daemonBinary, []byte("daemon"))))
			})

			if testCase.checksums != "" {
				mux.HandleFunc("/download/"+tag+"/checksums.txt", func(writer http.ResponseWriter, _ *http.Request) {
					writeBody(t, writer, testCase.checksums)
				})
			}

			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			upd, out := testUpdater(t, newFakeRunner(nil))
			upd.downloadBase = srv.URL + "/download"

			err := upd.downloadVerified(context.Background(), tag, asset, filepath.Join(t.TempDir(), asset), nil)

			updErr, isUpdErr := errors.AsType[*UpdateError](err)
			if !isUpdErr || updErr.Stage != stageVerification || !errors.Is(err, testCase.wantErr) ||
				!strings.Contains(err.Error(), unverifiedReleaseMessage+": "+testCase.wantText) {
				t.Fatalf("want a verification UpdateError wrapping %v, got %v", testCase.wantErr, err)
			}

			if downloaded != testCase.wantDownload {
				t.Errorf("archive downloaded = %v, want %v", downloaded, testCase.wantDownload)
			}

			if strings.Contains(out.String(), "Archive integrity verified") {
				t.Fatalf("output claims a verification that did not happen:\n%s", out)
			}
		})
	}
}

// TestDownloadVerifiedForCLIStopsAtAnUnbuildableURL runs the exported
// download with a tag no URL can be built from (a control character, as a
// corrupted release tag would carry). It must fail at once, with no request
// sent, no retry and no file left at destPath. Before, each of the three
// attempts failed the same way and the retries slept 6s in between. The
// checksums.txt fetch comes first now, so that is where it stops.
func TestDownloadVerifiedForCLIStopsAtAnUnbuildableURL(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "nextdeployd.tar.gz")

	err := DownloadVerifiedForCLI("v1.0.0\n", "nextdeployd_1.0.0_linux_amd64.tar.gz", dest, nil)

	updErr, isUpdErr := errors.AsType[*UpdateError](err)
	if !isUpdErr || updErr.Stage != stageVerification || !errors.Is(err, errChecksumsUnavailable) ||
		!strings.Contains(err.Error(), "build checksums request") {
		t.Fatalf("want a verification UpdateError wrapping errChecksumsUnavailable, got %v", err)
	}

	_, statErr := os.Stat(dest)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destPath exists after a failed download: %v", statErr)
	}
}

func TestDownloadBinaryDoesNotRetryAnUnbuildableURL(t *testing.T) {
	upd, out := testUpdater(t, newFakeRunner(nil))
	upd.downloadBase = "http://bad host"
	upd.sleep = func(context.Context, time.Duration) error {
		t.Error("downloadBinary waited to retry a URL that can never work")

		return nil
	}

	err := upd.downloadBinary(context.Background(), "v1.0.0", "a", filepath.Join(t.TempDir(), "a"), nil)
	if !errors.Is(err, errBadDownloadURL) {
		t.Fatalf("err = %v, want errBadDownloadURL", err)
	}

	if strings.Contains(out.String(), "Download failed (attempt") {
		t.Fatalf("an unbuildable URL was reported as a failed attempt:\n%s", out)
	}
}

// TestInstallDaemonUpdateRefusesADevBinary runs the exported entry point the
// daemon calls on itself. The test binary lives in a go-build temp dir, so
// the update must stop at validation, before any network call, and report
// that nothing was installed.
func TestInstallDaemonUpdateRefusesADevBinary(t *testing.T) {
	self, err := os.Executable()
	if err != nil || !isDevBinaryPathIn(self, tempRoots()) {
		// Never let this test reach GitHub or replace a binary.
		t.Skipf("test binary %q is not in a go-build or temp dir", self)
	}

	installed, err := InstallDaemonUpdate("v1.0.0")
	if installed {
		t.Fatal("InstallDaemonUpdate reported an install from a development binary")
	}

	updErr, isUpdErr := errors.AsType[*UpdateError](err)
	if !isUpdErr || updErr.Stage != stageValidation || !errors.Is(err, errUnsafeBinaryPath) {
		t.Fatalf("want a validation UpdateError wrapping errUnsafeBinaryPath, got %v", err)
	}
}
