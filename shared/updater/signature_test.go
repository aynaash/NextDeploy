package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"aead.dev/minisign"
)

const (
	// releaseKeyID is the key ID minisign prints for releasePublicKey.
	releaseKeyID = 0x052DF78C318C3430
	// testSeedBytes is more entropy than SLH-DSA-128s key generation reads.
	testSeedBytes = 1024
)

// testKeyPair is a throwaway minisign key pair, generated in the test
// process. No private key is ever committed.
type testKeyPair struct {
	public  minisign.PublicKey
	private minisign.PrivateKey
	// sigs caches signatures by message: SLH-DSA signing takes ~0.1 s.
	sigs sync.Map
}

// sign returns a minisign signature of message, as checksums.txt.minisig
// holds it.
func (k *testKeyPair) sign(message string) []byte {
	if sig, ok := k.sigs.Load(message); ok {
		cached, isBytes := sig.([]byte)
		if isBytes {
			return cached
		}
	}

	sig := minisign.Sign(k.private, []byte(message))
	k.sigs.Store(message, sig)

	return sig
}

// newTestKeyPair generates an SLH-DSA key pair, the algorithm the real
// release key uses.
func newTestKeyPair(t *testing.T) *testKeyPair {
	t.Helper()

	pub, priv, err := minisign.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	return &testKeyPair{public: pub, private: priv, sigs: sync.Map{}}
}

// testReleaseKey is the throwaway key testUpdater trusts and newFakeGitHub
// signs with. It is derived from a fixed seed, so every call returns the
// same key without shared state.
func testReleaseKey(t *testing.T) *testKeyPair {
	t.Helper()

	pub, priv, err := minisign.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{0x5a}, testSeedBytes)))
	if err != nil {
		t.Fatal(err)
	}

	return &testKeyPair{public: pub, private: priv, sigs: sync.Map{}}
}

func TestReleasePublicKeyParses(t *testing.T) {
	t.Parallel()

	key := mustParseKey(releasePublicKey)
	if key.ID() != releaseKeyID || key.Algorithm() != minisign.SLHDSA {
		t.Fatalf("release key ID %X algorithm %#x, want %X SLH-DSA", key.ID(), key.Algorithm(), uint64(releaseKeyID))
	}

	if !newUpdater().publicKey.Equal(trustedKey()) || !DefaultSource().upd.publicKey.Equal(trustedKey()) {
		t.Fatal("newUpdater or DefaultSource does not trust this build's key")
	}
}

func TestVerifyReleaseChecksums(t *testing.T) {
	t.Parallel()

	const sums = "aaaa  nextdeployd_2.2.0_linux_amd64.tar.gz\n"

	var warn bytes.Buffer

	got, err := VerifyReleaseChecksums("v2.1.1", []byte(sums), nil, &warn)
	if err != nil || got["nextdeployd_2.2.0_linux_amd64.tar.gz"] != "aaaa" ||
		!strings.Contains(warn.String(), "predates release signing") {
		t.Fatalf("unsigned old release: %v, %v, %q", got, err, warn.String())
	}

	_, err = VerifyReleaseChecksums(FirstSignedVersion, []byte(sums), nil, &warn)
	if !errors.Is(err, errUnsigned) {
		t.Fatalf("unsigned new release err = %v", err)
	}

	_, err = VerifyReleaseChecksums(FirstSignedVersion, []byte(sums), newTestKeyPair(t).sign(sums), &warn)
	if !errors.Is(err, errBadSignature) {
		t.Fatalf("throwaway-key signature err = %v, want errBadSignature", err)
	}
}

// TestReleasePublicKeyMatchesSecurityDoc keeps the key users verify by hand
// (SECURITY.md) identical to the key every binary embeds.
func TestReleasePublicKeyMatchesSecurityDoc(t *testing.T) {
	t.Parallel()

	doc, err := os.ReadFile(filepath.Join("..", "..", "SECURITY.md"))
	if err != nil {
		t.Fatal(err)
	}

	keyLine := strings.Split(strings.TrimSpace(releasePublicKey), "\n")[1]
	if !strings.Contains(string(doc), keyLine) {
		t.Fatalf("SECURITY.md does not publish the release key %s", keyLine)
	}
}

func TestParsePublicKeyRejectsGarbage(t *testing.T) {
	t.Parallel()

	_, err := parsePublicKey("untrusted comment: nope\nnot-base64!\n")
	if err == nil || !strings.Contains(err.Error(), "parse minisign public key") {
		t.Fatalf("err = %v", err)
	}
}

// signedRelease is what a fake release serves for checksums.txt and its
// signature; a nil sig means checksums.txt.minisig is missing (404).
type signedRelease struct {
	checksums string
	sig       []byte
	sigStatus int // non-zero: answer the signature with this status.
}

func serveSignedRelease(t *testing.T, tag string, rel signedRelease) string {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/download/"+tag+"/checksums.txt", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, rel.checksums)
	})

	if rel.sig != nil || rel.sigStatus != 0 {
		mux.HandleFunc("/download/"+tag+"/checksums.txt.minisig", func(writer http.ResponseWriter, _ *http.Request) {
			if rel.sigStatus != 0 {
				writer.WriteHeader(rel.sigStatus)

				return
			}

			writeBody(t, writer, string(rel.sig))
		})
	}

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return srv.URL + "/download"
}

func TestFetchVerifiedChecksums(t *testing.T) {
	key := testReleaseKey(t)
	other := newTestKeyPair(t)

	const (
		good     = "aaaa  nextdeploy_2.2.0_linux_amd64.tar.gz\n"
		tampered = "bbbb  nextdeploy_2.2.0_linux_amd64.tar.gz\n"
	)

	tests := []struct {
		name    string
		tag     string
		rel     signedRelease
		wantErr error
		wantOut string
	}{
		{
			name: "valid signature", tag: "v2.2.0",
			rel:     signedRelease{checksums: good, sig: key.sign(good), sigStatus: 0},
			wantErr: nil, wantOut: "checksums.txt signature verified",
		},
		{
			name: "tampered checksums.txt", tag: "v2.2.0",
			rel:     signedRelease{checksums: tampered, sig: key.sign(good), sigStatus: 0},
			wantErr: errBadSignature, wantOut: "",
		},
		{
			name: "signed by another key", tag: "v2.2.0",
			rel:     signedRelease{checksums: good, sig: other.sign(good), sigStatus: 0},
			wantErr: errBadSignature, wantOut: "",
		},
		{
			name: "garbage signature on an old release", tag: "v2.1.1",
			rel:     signedRelease{checksums: good, sig: []byte("not a signature"), sigStatus: 0},
			wantErr: errBadSignature, wantOut: "",
		},
		{
			name: "missing at the first signed version", tag: FirstSignedVersion,
			rel:     signedRelease{checksums: good, sig: nil, sigStatus: 0},
			wantErr: errUnsigned, wantOut: "",
		},
		{
			name: "missing after the first signed version", tag: "v3.0.0",
			rel:     signedRelease{checksums: good, sig: nil, sigStatus: 0},
			wantErr: errUnsigned, wantOut: "",
		},
		{
			name: "missing on a prerelease of the first signed version", tag: FirstSignedVersion + "-rc.1",
			rel:     signedRelease{checksums: good, sig: nil, sigStatus: 0},
			wantErr: errUnsigned, wantOut: "",
		},
		{
			name: "missing before signing began", tag: "v2.1.1",
			rel:     signedRelease{checksums: good, sig: nil, sigStatus: 0},
			wantErr: nil, wantOut: "WARNING: v2.1.1 predates release signing",
		},
		{
			name: "signature download fails", tag: "v2.1.1",
			rel:     signedRelease{checksums: good, sig: nil, sigStatus: http.StatusBadGateway},
			wantErr: errSignatureUnavailable, wantOut: "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			upd, out := testUpdater(t, newFakeRunner(nil))
			upd.downloadBase = serveSignedRelease(t, testCase.tag, testCase.rel)

			got, err := upd.fetchVerifiedChecksums(context.Background(), testCase.tag)
			if testCase.wantErr != nil {
				if got != nil || !errors.Is(err, testCase.wantErr) {
					t.Fatalf("got %v, err %v; want %v", got, err, testCase.wantErr)
				}

				return
			}

			if err != nil || got["nextdeploy_2.2.0_linux_amd64.tar.gz"] != "aaaa" {
				t.Fatalf("got %v, err %v", got, err)
			}

			if !strings.Contains(out.String(), testCase.wantOut) {
				t.Errorf("output lacks %q:\n%s", testCase.wantOut, out)
			}
		})
	}
}

// TestDownloadVerifiedRefusesTamperedChecksums is the attack signing stops:
// someone with write access to the release swaps the archive and rewrites
// checksums.txt to match it, but cannot re-sign it.
func TestDownloadVerifiedRefusesTamperedChecksums(t *testing.T) {
	const tag = "v2.2.0"

	asset := ReleaseArchiveName(tag, daemonBinary, "linux", "amd64")
	genuine := tarGzBytes(t, daemonBinary, []byte("genuine daemon"))
	evil := tarGzBytes(t, daemonBinary, []byte("evil daemon"))

	signedSums := sha256Hex(genuine) + "  " + asset + "\n"
	servedSums := sha256Hex(evil) + "  " + asset + "\n"

	downloaded := false
	mux := http.NewServeMux()
	mux.HandleFunc("/download/"+tag+"/checksums.txt", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, servedSums)
	})
	mux.HandleFunc("/download/"+tag+"/checksums.txt.minisig", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, string(testReleaseKey(t).sign(signedSums)))
	})
	mux.HandleFunc("/download/"+tag+"/"+asset, func(writer http.ResponseWriter, _ *http.Request) {
		downloaded = true

		writeBody(t, writer, string(evil))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	upd, out := testUpdater(t, newFakeRunner(nil))
	upd.downloadBase = srv.URL + "/download"

	err := upd.downloadVerified(context.Background(), tag, asset, filepath.Join(t.TempDir(), asset), nil)

	updErr, isUpdErr := errors.AsType[*UpdateError](err)
	if !isUpdErr || updErr.Stage != stageVerification || !errors.Is(err, errBadSignature) {
		t.Fatalf("want a verification UpdateError wrapping errBadSignature, got %v", err)
	}

	if downloaded {
		t.Error("downloaded the archive after checksums.txt failed its signature")
	}

	if bytes.Contains(out.Bytes(), []byte("integrity verified")) {
		t.Errorf("output claims a verification that did not happen:\n%s", out)
	}
}

// sha256Hex is the hex SHA-256 of data, as checksums.txt lists it.
func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

func TestVerifyReleaseSignatureRejectsOtherKeys(t *testing.T) {
	t.Parallel()

	message := "aaaa  nextdeploy_2.2.0_linux_amd64.tar.gz\n"
	if VerifyReleaseSignature([]byte(message), newTestKeyPair(t).sign(message)) {
		t.Fatal("a throwaway key's signature verified as the release key's")
	}
}
