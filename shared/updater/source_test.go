package updater

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCaddyArchiveName(t *testing.T) {
	t.Parallel()

	if got := CaddyArchiveName("v2.2.0", "arm64"); got != "caddy-coraza_2.2.0_linux_arm64.tar.gz" {
		t.Fatalf("CaddyArchiveName = %q", got)
	}
}

func TestDefaultSourceTrustsTheReleaseKey(t *testing.T) {
	t.Parallel()

	src := DefaultSource()
	if src.upd.downloadBase != downloadBaseURL || !src.upd.publicKey.Equal(mustReleaseKey()) ||
		src.upd.firstSigned != FirstSignedVersion {
		t.Fatalf("DefaultSource = %+v", src.upd)
	}
}

func TestNewSourceRejectsABadKey(t *testing.T) {
	t.Parallel()

	_, err := NewSource("http://127.0.0.1:0", "garbage")
	if err == nil {
		t.Fatal("NewSource accepted a malformed key")
	}
}

func TestSourceDownload(t *testing.T) {
	const tag = "v2.2.0"

	key := testReleaseKey(t)

	pubText, err := key.public.MarshalText()
	if err != nil {
		t.Fatal(err)
	}

	asset := CaddyArchiveName(tag, "amd64")
	archive := tarGzBytes(t, "caddy", []byte("caddy"))
	sums := sha256Hex(archive) + "  " + asset + "\n"

	mux := http.NewServeMux()
	mux.HandleFunc("/download/"+tag+"/checksums.txt", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, sums)
	})
	mux.HandleFunc("/download/"+tag+"/checksums.txt.minisig", func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, string(key.sign(sums)))
	})
	mux.HandleFunc("/download/"+tag+"/"+asset, func(writer http.ResponseWriter, _ *http.Request) {
		writeBody(t, writer, string(archive))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	src, err := NewSource(srv.URL+"/download", string(pubText))
	if err != nil {
		t.Fatal(err)
	}

	src.upd.retryDelay = 0

	dest := filepath.Join(t.TempDir(), asset)

	err = src.Download(context.Background(), tag, asset, dest)
	if err != nil {
		t.Fatal(err)
	}

	// Trusting another key, the same release is refused and nothing is left.
	other := newTestKeyPair(t)

	otherText, err := other.public.MarshalText()
	if err != nil {
		t.Fatal(err)
	}

	src, err = NewSource(srv.URL+"/download", string(otherText))
	if err != nil {
		t.Fatal(err)
	}

	dest = filepath.Join(t.TempDir(), asset)

	err = src.Download(context.Background(), tag, asset, dest)
	if !errors.Is(err, errBadSignature) {
		t.Fatalf("err = %v, want errBadSignature", err)
	}

	_, statErr := os.Stat(dest)
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a refused download left %s: %v", dest, statErr)
	}
}
