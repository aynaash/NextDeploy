package prepare

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aead.dev/minisign"

	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// testCaddyBuild is a release build for the step tests; the fake host serves
// its archive.
func testCaddyBuild() caddyBuild {
	return caddyBuild{version: "v2.2.0", goarch: "amd64"}
}

// caddyRelease serves one fake NextDeploy release holding the Caddy build:
// checksums.txt (as served), its signature (over signedSums) and the archive.
type caddyRelease struct {
	servedSums string
	signedSums string
	archive    []byte
}

// releaseKey is a throwaway minisign key pair; no private key is committed.
type releaseKey struct {
	publicText string
	private    minisign.PrivateKey
}

func newReleaseKey(t *testing.T) *releaseKey {
	t.Helper()

	pub, priv, err := minisign.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	text, err := pub.MarshalText()
	if err != nil {
		t.Fatal(err)
	}

	return &releaseKey{publicText: string(text), private: priv}
}

// serveCaddyRelease starts the fake release and returns a fake host whose
// FetchReleaseAsset verifies against it with key.
func serveCaddyRelease(t *testing.T, key *releaseKey, rel caddyRelease) *fakeHost {
	t.Helper()

	tag := testCaddyBuild().version
	asset := updater.CaddyArchiveName(tag, testCaddyBuild().goarch)
	sig := minisign.Sign(key.private, []byte(rel.signedSums))

	mux := http.NewServeMux()
	serve := func(path string, body []byte) {
		mux.HandleFunc("/download/"+tag+"/"+path, func(writer http.ResponseWriter, _ *http.Request) {
			_, err := writer.Write(body)
			if err != nil {
				t.Errorf("write %s: %v", path, err)
			}
		})
	}

	serve("checksums.txt", []byte(rel.servedSums))
	serve("checksums.txt.minisig", sig)
	serve(asset, rel.archive)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	source, err := updater.NewSource(srv.URL+"/download", key.publicText)
	if err != nil {
		t.Fatal(err)
	}

	host := newFakeHost()
	host.bins[caddyAccount] = "/usr/bin/caddy"
	host.releases = source

	return host
}

func sumLine(data []byte, name string) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:]) + "  " + name + "\n"
}

func TestCorazaStepInstallsOnlyASignedCaddyBuild(t *testing.T) {
	t.Parallel()

	key := newReleaseKey(t)
	asset := updater.CaddyArchiveName(testCaddyBuild().version, testCaddyBuild().goarch)
	genuine := tarGzOf(caddyAccount, []byte("\x7fELF genuine caddy"))
	evil := tarGzOf(caddyAccount, []byte("\x7fELF evil caddy"))
	other := sumLine([]byte("nextdeployd"), "nextdeployd_2.2.0_linux_amd64.tar.gz")

	tests := []struct {
		name    string
		rel     caddyRelease
		wantErr error
	}{
		{
			name:    "signed and matching",
			rel:     caddyRelease{servedSums: sumLine(genuine, asset), signedSums: sumLine(genuine, asset), archive: genuine},
			wantErr: nil,
		},
		{
			name:    "archive hash not in the signed checksums",
			rel:     caddyRelease{servedSums: sumLine(genuine, asset), signedSums: sumLine(genuine, asset), archive: evil},
			wantErr: errNoCaddyBuild,
		},
		{
			name:    "checksums rewritten to match a swapped archive",
			rel:     caddyRelease{servedSums: sumLine(evil, asset), signedSums: sumLine(genuine, asset), archive: evil},
			wantErr: errNoCaddyBuild,
		},
		{
			name:    "release without a Caddy build",
			rel:     caddyRelease{servedSums: other, signedSums: other, archive: genuine},
			wantErr: errNoCaddyBuild,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			host := serveCaddyRelease(t, key, testCase.rel)

			err := applyErr(t, host, corazaStep(testCaddyBuild()))
			installs := host.commandsMatching("install -m 0755 ")

			if testCase.wantErr == nil {
				if err != nil || len(installs) != 1 || !strings.HasSuffix(installs[0], " /usr/bin/caddy") {
					t.Fatalf("err = %v, installs = %v", err, installs)
				}

				return
			}

			if !errors.Is(err, testCase.wantErr) || !strings.Contains(err.Error(), "upgrade-daemon") {
				t.Fatalf("err = %v, want %v with the fix", err, testCase.wantErr)
			}

			if len(installs) != 0 {
				t.Errorf("installed an unverified Caddy: %v", installs)
			}
		})
	}
}

func TestInstallVerifiedCaddyRejectsAnArchiveWithoutCaddy(t *testing.T) {
	t.Parallel()

	key := newReleaseKey(t)
	asset := updater.CaddyArchiveName(testCaddyBuild().version, testCaddyBuild().goarch)
	noCaddy := tarGzOf("README.md", []byte("no binary here"))
	host := serveCaddyRelease(t, key,
		caddyRelease{servedSums: sumLine(noCaddy, asset), signedSums: sumLine(noCaddy, asset), archive: noCaddy})

	err := installVerifiedCaddy(host, testCaddyBuild(), "/usr/bin/caddy")
	if err == nil || !strings.Contains(err.Error(), "extract caddy from "+asset) {
		t.Fatalf("err = %v", err)
	}
}

func TestLocalHostFetchReleaseAsset(t *testing.T) {
	t.Parallel()

	dest := filepath.Join(t.TempDir(), "asset.tar.gz")

	err := NewHost().FetchReleaseAsset("dev", "caddy-coraza_dev_linux_amd64.tar.gz", dest)
	if !errors.Is(err, errNotARelease) || !strings.Contains(err.Error(), "development build") {
		t.Fatalf("dev build err = %v, want errNotARelease", err)
	}

	key := newReleaseKey(t)
	asset := updater.CaddyArchiveName(testCaddyBuild().version, testCaddyBuild().goarch)
	archive := tarGzOf(caddyAccount, []byte("\x7fELF caddy"))
	fake := serveCaddyRelease(t, key,
		caddyRelease{servedSums: sumLine(archive, asset), signedSums: sumLine(archive, asset), archive: archive})

	host := testLocalHost(defaultCommandTimeout)
	host.releases = fake.releases

	err = host.FetchReleaseAsset(testCaddyBuild().version, asset, dest)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(dest) // #nosec G304 -- a path in this test's temp dir.
	if err != nil || !bytes.Equal(data, archive) {
		t.Fatalf("downloaded %d bytes, err %v", len(data), err)
	}

	err = host.FetchReleaseAsset(testCaddyBuild().version, "missing.tar.gz", dest)
	if err == nil || !strings.Contains(err.Error(), "fetch missing.tar.gz from release v2.2.0") {
		t.Fatalf("missing asset err = %v", err)
	}
}

func TestIsReleaseVersion(t *testing.T) {
	t.Parallel()

	for version, want := range map[string]bool{
		"v2.2.0": true, "v2.99.0-sim": true, "dev": false, "": false, "v": false, "vx": false, "2.2.0": false,
	} {
		if got := isReleaseVersion(version); got != want {
			t.Errorf("isReleaseVersion(%q) = %v, want %v", version, got, want)
		}
	}
}
