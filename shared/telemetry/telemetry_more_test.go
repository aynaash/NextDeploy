package telemetry

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sampleEvent() *Event {
	return &Event{
		ID:      "id",
		Event:   "ship.success",
		Target:  "vps",
		Version: "v1",
		OS:      "linux",
		Arch:    "amd64",
		TS:      1,
		Nonce:   "n",
	}
}

func TestSign_KeyForms(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		key     string
		wantSig bool
	}{
		{name: "seed", key: base64.StdEncoding.EncodeToString(priv.Seed()), wantSig: true},
		{name: "full private key", key: base64.StdEncoding.EncodeToString(priv), wantSig: true},
		{name: "not base64", key: "%%%not-base64%%%", wantSig: false},
		{name: "wrong length", key: base64.StdEncoding.EncodeToString([]byte("short")), wantSig: false},
	}

	orig := signingKeyB64

	t.Cleanup(func() { signingKeyB64 = orig })

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			signingKeyB64 = testCase.key

			sig := sign(sampleEvent())
			if (sig != "") != testCase.wantSig {
				t.Errorf("sign() = %q, wantSig %v", sig, testCase.wantSig)
			}
		})
	}
}

func TestTelemetryEndpoint(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		want    string
		wantErr bool
	}{
		{name: "default", env: "", want: defaultEndpoint, wantErr: false},
		{name: "https override", env: "https://example.test/api", want: "https://example.test/api", wantErr: false},
		{name: "http override", env: "http://127.0.0.1:9/x", want: "http://127.0.0.1:9/x", wantErr: false},
		{name: "other scheme", env: "ftp://example.test/x", want: "", wantErr: true},
		{name: "relative", env: "/api/telemetry", want: "", wantErr: true},
		{name: "unparseable", env: "http://[::1", want: "", wantErr: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("NEXTDEPLOY_TELEMETRY_URL", testCase.env)

			got, err := telemetryEndpoint()
			if (err != nil) != testCase.wantErr {
				t.Fatalf("telemetryEndpoint() err = %v, wantErr %v", err, testCase.wantErr)
			}

			if got != testCase.want {
				t.Errorf("telemetryEndpoint() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestSend_Errors(t *testing.T) {
	t.Run("bad endpoint", func(t *testing.T) {
		t.Setenv("NEXTDEPLOY_TELEMETRY_URL", "ftp://example.test")

		err := send(sampleEvent())
		if !errors.Is(err, errBadEndpoint) {
			t.Errorf("send() err = %v, want errBadEndpoint", err)
		}
	})

	t.Run("unreachable server", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close() // closed: connections are refused.

		t.Setenv("NEXTDEPLOY_TELEMETRY_URL", srv.URL)

		err := send(sampleEvent())
		if err == nil {
			t.Error("send() to a closed server should fail")
		}
	})
}

func TestSend_SetsHeaders(t *testing.T) {
	var gotUA, gotType string

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		gotUA = req.Header.Get("User-Agent")
		gotType = req.Header.Get("Content-Type")

		writer.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	t.Setenv("NEXTDEPLOY_TELEMETRY_URL", srv.URL)

	err := send(sampleEvent())
	if err != nil {
		t.Fatalf("send: %v", err)
	}

	if gotUA != "nextdeploy-telemetry/v1" || gotType != "application/json" {
		t.Errorf("headers = UA %q, Content-Type %q", gotUA, gotType)
	}
}

func TestNoConfigDir(t *testing.T) {
	breakConfig(t)

	_, err := configDir()
	if err == nil {
		t.Skip("os.UserConfigDir did not fail with HOME and XDG_CONFIG_HOME unset on this platform")
	}

	if !Enabled() {
		t.Error("Enabled() should default to true when the config dir is unknown")
	}

	if Disable() == nil {
		t.Error("Disable() should fail without a config dir")
	}

	if Enable() == nil {
		t.Error("Enable() should fail without a config dir")
	}

	if id := installID(); len(id) != 32 {
		t.Errorf("installID() without config dir = %q, want a fresh 32-char ID", id)
	}

	maybePrintNotice() // must not panic or write anywhere.
}

func TestConfigDirIsAFile(t *testing.T) {
	cfg := isolateConfig(t)

	err := os.MkdirAll(filepath.Dir(cfg), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(cfg, []byte("not a dir"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if Disable() == nil {
		t.Error("Disable() should fail when the config dir is a file")
	}

	if Enable() == nil {
		t.Error("Enable() should fail when the marker path is under a file")
	}

	if id := installID(); len(id) != 32 {
		t.Errorf("installID() with unwritable dir = %q, want a fresh 32-char ID", id)
	}

	err = writePrivateFile(filepath.Join(cfg, "sub"), "x", []byte("x"))
	if err == nil {
		t.Error("writePrivateFile under a file should fail")
	}
}

func TestWritePrivateFile_Perms(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested")

	err := writePrivateFile(dir, "f", []byte("data"))
	if err != nil {
		t.Fatalf("writePrivateFile: %v", err)
	}

	info, err := os.Stat(filepath.Join(dir, "f"))
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != configFilePerm {
		t.Errorf("file perm = %v, want %v", info.Mode().Perm(), os.FileMode(configFilePerm))
	}

	// A directory where the file name is taken by a directory makes the
	// write itself fail (MkdirAll succeeds, WriteFile does not).
	err = os.Mkdir(filepath.Join(dir, "taken"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = writePrivateFile(dir, "taken", []byte("data"))
	if err == nil {
		t.Error("writePrivateFile over a directory should fail")
	}
}

func TestMaybePrintNotice_OnlyOnce(t *testing.T) {
	cfg := isolateConfig(t)

	maybePrintNotice()

	marker := filepath.Clean(filepath.Join(cfg, noticeMarker))

	first, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("notice marker not written: %v", err)
	}

	maybePrintNotice()

	second, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(first, second) {
		t.Error("notice marker rewritten on second call; notice shown twice")
	}
}

func TestStatusLine(t *testing.T) {
	isolateConfig(t)

	if got := StatusLine(); !strings.Contains(got, "ON") {
		t.Errorf("StatusLine() enabled = %q", got)
	}

	t.Setenv("DO_NOT_TRACK", "true")

	if got := StatusLine(); got != "telemetry is OFF." {
		t.Errorf("StatusLine() disabled = %q", got)
	}
}

func TestRecordShipSuccess_SendFailureIsSwallowed(t *testing.T) {
	isolateConfig(t)
	t.Setenv("NEXTDEPLOY_TELEMETRY_URL", "ftp://example.test")

	RecordShipSuccess("vps", "v1") // must return without panicking.
}
