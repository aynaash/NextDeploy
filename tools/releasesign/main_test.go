package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aead.dev/minisign"
)

const testPassword = "throwaway-test-password"

// throwawayKey generates an SLH-DSA key, like the release key, encrypted
// like a real minisign secret key file. No private key is ever committed.
func throwawayKey(t *testing.T) (pub minisign.PublicKey, encrypted []byte) {
	t.Helper()

	pub, priv, err := minisign.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	encrypted, err = minisign.EncryptKey(testPassword, priv)
	if err != nil {
		t.Fatal(err)
	}

	return pub, encrypted
}

func envWith(key, password string) func(string) string {
	return func(name string) string {
		switch name {
		case envKey:
			return key
		case envPassword:
			return password
		default:
			return ""
		}
	}
}

func writeChecksums(t *testing.T) (inPath, outPath string) {
	t.Helper()

	dir := t.TempDir()
	inPath = filepath.Join(dir, "checksums.txt")

	err := os.WriteFile(inPath, []byte("aaaa  nextdeploy_2.2.0_linux_amd64.tar.gz\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return inPath, inPath + ".minisig"
}

func TestRunSignsInSnapshotMode(t *testing.T) {
	pub, encrypted := throwawayKey(t)
	inPath, outPath := writeChecksums(t)

	var stderr bytes.Buffer

	code := run([]string{"-in", inPath, "-out", outPath, "-snapshot"}, envWith(string(encrypted), testPassword), &stderr)
	if code != exitOK {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	message, err := os.ReadFile(inPath) // #nosec G304 -- this test's temp file.
	if err != nil {
		t.Fatal(err)
	}

	sig, err := os.ReadFile(outPath) // #nosec G304 -- this test's temp file.
	if err != nil {
		t.Fatal(err)
	}

	if !minisign.Verify(pub, message, sig) {
		t.Fatal("signature does not verify with the signing key")
	}

	if !strings.Contains(string(sig), "file:checksums.txt") {
		t.Errorf("trusted comment does not name the file:\n%s", sig)
	}
}

func TestRunRefusesAForeignKeyForARealRelease(t *testing.T) {
	_, encrypted := throwawayKey(t)
	inPath, outPath := writeChecksums(t)

	var stderr bytes.Buffer

	code := run([]string{"-in", inPath, "-out", outPath}, envWith(string(encrypted), testPassword), &stderr)
	if code != exitFail || !strings.Contains(stderr.String(), errForeignKey.Error()) {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}

	_, err := os.Stat(outPath)
	if !os.IsNotExist(err) {
		t.Fatalf("wrote a signature with a foreign key: %v", err)
	}
}

func TestRunFailures(t *testing.T) {
	_, encrypted := throwawayKey(t)
	inPath, outPath := writeChecksums(t)

	tests := []struct {
		name string
		args []string
		env  func(string) string
		code int
		want string
	}{
		{"no flags", nil, envWith("", ""), exitUsage, "usage:"},
		{"missing key", []string{"-in", inPath, "-out", outPath}, envWith("", testPassword), exitFail, "set both MINISIGN_KEY"},
		{"missing password", []string{"-in", inPath, "-out", outPath}, envWith(string(encrypted), ""), exitFail, "set both"},
		{"wrong password", []string{"-in", inPath, "-out", outPath}, envWith(string(encrypted), "nope"), exitFail, "decrypt MINISIGN_KEY"},
		{
			"unreadable input",
			[]string{"-in", inPath + ".missing", "-out", outPath, "-snapshot"},
			envWith(string(encrypted), testPassword), exitFail, "read ",
		},
		{
			"unwritable output",
			[]string{"-in", inPath, "-out", filepath.Join(inPath, "sub", "x.minisig"), "-snapshot"},
			envWith(string(encrypted), testPassword), exitFail, "write ",
		},
	}

	for _, testCase := range tests {
		var stderr bytes.Buffer

		code := run(testCase.args, testCase.env, &stderr)
		if code != testCase.code || !strings.Contains(stderr.String(), testCase.want) {
			t.Errorf("%s: exit %d, stderr %q; want %d containing %q",
				testCase.name, code, stderr.String(), testCase.code, testCase.want)
		}
	}
}

func TestSignUsesTheTimestampItIsGiven(t *testing.T) {
	_, encrypted := throwawayKey(t)
	inPath, outPath := writeChecksums(t)

	job := signJob{inPath: inPath, outPath: outPath, trusted: anyKey, now: time.Unix(1797000000, 0)}

	err := sign(&job, envWith(string(encrypted), testPassword))
	if err != nil {
		t.Fatal(err)
	}

	sig, err := os.ReadFile(outPath) // #nosec G304 -- this test's temp file.
	if err != nil || !strings.Contains(string(sig), "timestamp:1797000000") {
		t.Fatalf("err %v, signature:\n%s", err, sig)
	}
}
