package shared

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

// withFailingRand swaps the package-global crypto/rand.Reader for one that
// always fails with errFakeRead. Callers must not use t.Parallel.
func withFailingRand(t *testing.T) {
	t.Helper()

	orig := rand.Reader
	rand.Reader = failingReader{}

	t.Cleanup(func() { rand.Reader = orig })
}

func TestCrypto_RandFailure(t *testing.T) {
	key := bytes.Repeat([]byte{7}, SharedKeySize)

	withFailingRand(t)

	tests := []struct {
		name    string
		run     func() error
		wantMsg string
	}{
		{
			name: "GenerateKeyPair",
			run: func() error {
				keyPair, err := GenerateKeyPair()
				if keyPair != nil {
					t.Error("GenerateKeyPair returned a key pair on failure")
				}

				return err
			},
			wantMsg: "failed to generate random KeyID: fake read failure",
		},
		{
			name:    "RunCryptoHealthChecks",
			run:     RunCryptoHealthChecks,
			wantMsg: "crypto health check key pair A: failed to generate random KeyID: fake read failure",
		},
		{
			name: "Encrypt",
			run: func() error {
				ciphertext, nonce, err := Encrypt([]byte("data"), key)
				if ciphertext != nil || nonce != nil {
					t.Error("Encrypt returned output on failure")
				}

				return err
			},
			wantMsg: "failed to generate nonce: fake read failure",
		},
		{
			name: "EncryptMessage",
			run: func() error {
				out, err := EncryptMessage(key, 1, map[string]string{"k": "v"})
				if out != nil {
					t.Error("EncryptMessage returned output on failure")
				}

				return err
			},
			wantMsg: "failed to generate nonce: fake read failure",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.run()
			if !errors.Is(err, errFakeRead) || err.Error() != test.wantMsg {
				t.Fatalf("err = %v, want %q", err, test.wantMsg)
			}
		})
	}
}

func TestDeriveSharedKey_LowOrderPoint(t *testing.T) {
	keyPair, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}

	// The all-zero X25519 point is a low-order point: ECDH must refuse it
	// rather than return a predictable shared secret.
	zeroPoint, err := ecdh.X25519().NewPublicKey(make([]byte, SharedKeySize))
	if err != nil {
		t.Fatal(err)
	}

	shared, err := DeriveSharedKey(keyPair.ECDHPrivate, zeroPoint)
	if shared != nil || err == nil || !strings.HasPrefix(err.Error(), "failed to derive shared key:") {
		t.Fatalf("DeriveSharedKey = %x, %v; want derive error", shared, err)
	}
}

func TestSignMessage_InvalidKey(t *testing.T) {
	msg, err := NewCommandMessage("agent-1", CommandPayload{Name: "deploy", Args: nil, ID: "c1", Meta: nil})
	if err != nil {
		t.Fatal(err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	// A P-256 key relabelled as P-384: its point is not on the claimed curve.
	offCurve := *key
	offCurve.Curve = elliptic.P384()

	signed, err := SignMessage(&msg, &offCurve)
	if err == nil || !strings.HasPrefix(err.Error(), "ecdsa sign:") {
		t.Fatalf("SignMessage err = %v, want ecdsa sign error", err)
	}

	if signed.Signature != "" || signed.AgentID != "" {
		t.Fatalf("SignMessage returned a message on failure: %+v", signed)
	}
}

// Not parallel: JSON prints to the process-wide os.Stdout, swapped here.
func TestLogger_JSONPrintsIndentedToStdout(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	orig := os.Stdout
	os.Stdout = writer

	t.Cleanup(func() { os.Stdout = orig })

	var logBuf bytes.Buffer

	logger := plainLogger(&logBuf, "", LevelInfo)
	logger.JSON(LevelInfo, map[string]int{"a": 1})

	os.Stdout = orig

	err = writer.Close()
	if err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "{\n  \"a\": 1\n}\n" {
		t.Fatalf("stdout = %q", got)
	}

	if logBuf.Len() != 0 {
		t.Fatalf("logger output = %q, want none", logBuf.String())
	}
}
