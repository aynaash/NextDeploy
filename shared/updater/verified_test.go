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

// TestReleaseArchiveNameMatchesChecksums pins the daemon archive name to
// GoReleaser's lowercase {{ .Os }}. A title-cased "Linux" still downloads but
// misses its checksums.txt entry, which silently skips verification.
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

// Regression: "Archive integrity verified" was printed even when there was no
// checksum and the check was skipped. Without one the output must say the
// archive was not verified, and the download still succeeds.
func TestDownloadVerifiedWithoutChecksum(t *testing.T) {
	const tag = "v1.3.0"

	asset := ReleaseArchiveName(tag, daemonBinary, "linux", "amd64")

	tests := []struct {
		name      string
		checksums string // "" = checksums.txt is missing (404).
	}{
		{name: "checksums.txt missing", checksums: ""},
		{name: "asset not in checksums.txt", checksums: strings.Repeat("0", 64) + "  other.tar.gz\n"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/download/"+tag+"/"+asset, func(writer http.ResponseWriter, _ *http.Request) {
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
			if err != nil {
				t.Fatalf("downloadVerified: %v", err)
			}

			if strings.Contains(out.String(), "Archive integrity verified") ||
				!strings.Contains(out.String(), "Archive integrity NOT verified") {
				t.Fatalf("output must say the archive was not verified:\n%s", out)
			}
		})
	}
}
