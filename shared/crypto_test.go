package shared

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEd25519SignVerify(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey failed: %v", err)
	}

	if len(pub) != PublicKeySize {
		t.Fatalf("expected public key size %d, got %d", PublicKeySize, len(pub))
	}

	data := []byte("hello nextdeploy ed25519 verification")

	sig, err := Sign(data, priv)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}

	valid, err := Verify(data, sig, pub)
	if err != nil || !valid {
		t.Fatalf("Verify failed: valid=%v err=%v", valid, err)
	}
}

func TestSignAndVerify_Errors(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	data := []byte("payload")

	sig, err := Sign(data, priv)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Sign(data, priv[:10]); err == nil {
		t.Fatal("Sign should reject a short private key")
	}

	tests := []struct {
		name    string
		data    []byte
		sig     []byte
		pub     ed25519.PublicKey
		wantIs  error
		wantSub string
	}{
		{name: "short public key", data: data, sig: sig, pub: pub[:5], wantSub: "invalid public key size"},
		{name: "short signature", data: data, sig: sig[:5], pub: pub, wantSub: "invalid signature size"},
		{name: "tampered data", data: []byte("other"), sig: sig, pub: pub, wantIs: errSignatureInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, err := Verify(tc.data, tc.sig, tc.pub)
			if ok {
				t.Fatal("Verify returned true")
			}

			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("got %v, want %v", err, tc.wantIs)
			}

			if tc.wantSub != "" && (err == nil || !strings.Contains(err.Error(), tc.wantSub)) {
				t.Fatalf("got %v, want error containing %q", err, tc.wantSub)
			}
		})
	}
}

func TestSharedAESRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand.Read failed: %v", err)
	}

	data := []byte("secret payload to test encryption")

	ciphertext, nonce, err := Encrypt(data, key)
	if err != nil {
		t.Fatalf("Encrypt failed: %v", err)
	}

	plaintext, err := Decrypt(ciphertext, key, nonce)
	if err != nil {
		t.Fatalf("Decrypt failed: %v", err)
	}

	if !bytes.Equal(plaintext, data) {
		t.Fatalf("roundtrip mismatch: got %q, want %q", plaintext, data)
	}
}

func TestEncryptDecrypt_Errors(t *testing.T) {
	key := bytes.Repeat([]byte{7}, SharedKeySize)

	ciphertext, nonce, err := Encrypt([]byte("data"), key)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := Encrypt([]byte("x"), []byte("short")); err == nil {
		t.Fatal("Encrypt should reject a bad key size")
	}

	if _, err := Decrypt(ciphertext, []byte("short"), nonce); err == nil {
		t.Fatal("Decrypt should reject a bad key size")
	}

	wrongKey := bytes.Repeat([]byte{8}, SharedKeySize)
	if _, err := Decrypt(ciphertext, wrongKey, nonce); err == nil {
		t.Fatal("Decrypt should fail with the wrong key")
	}
}

// Regression: cipher.AEAD.Open panics on a nonce of the wrong length, so a
// malformed nonce used to crash the caller instead of returning an error.
func TestDecrypt_BadNonceLengthDoesNotPanic(t *testing.T) {
	key := bytes.Repeat([]byte{7}, SharedKeySize)

	ciphertext, _, err := Encrypt([]byte("data"), key)
	if err != nil {
		t.Fatal(err)
	}

	for _, nonce := range [][]byte{nil, []byte("short"), bytes.Repeat([]byte{1}, 32)} {
		_, err := Decrypt(ciphertext, key, nonce)
		if !errors.Is(err, errBadNonceLength) {
			t.Fatalf("nonce len %d: got %v, want errBadNonceLength", len(nonce), err)
		}
	}
}

func TestECDHKeyExchange(t *testing.T) {
	kpA, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair A failed: %v", err)
	}

	kpB, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair B failed: %v", err)
	}

	if len(kpA.KeyID) != 2*KeyIDLength || kpA.KeyID == kpB.KeyID {
		t.Fatalf("bad key IDs: %q / %q", kpA.KeyID, kpB.KeyID)
	}

	sharedA, err := DeriveSharedKey(kpA.ECDHPrivate, kpB.ECDHPublic)
	if err != nil {
		t.Fatalf("DeriveSharedKey A->B failed: %v", err)
	}

	sharedB, err := DeriveSharedKey(kpB.ECDHPrivate, kpA.ECDHPublic)
	if err != nil {
		t.Fatalf("DeriveSharedKey B->A failed: %v", err)
	}

	if len(sharedA) != SharedKeySize || !bytes.Equal(sharedA, sharedB) {
		t.Fatalf("shared keys do not match or invalid length: len=%d", len(sharedA))
	}

	if _, err := DeriveSharedKey(nil, kpB.ECDHPublic); !errors.Is(err, errNilECDHKey) {
		t.Fatalf("expected errNilECDHKey for nil private key, got %v", err)
	}

	if _, err := DeriveSharedKey(kpA.ECDHPrivate, nil); !errors.Is(err, errNilECDHKey) {
		t.Fatalf("expected errNilECDHKey for nil public key, got %v", err)
	}

	if err := RunCryptoHealthChecks(); err != nil {
		t.Fatalf("RunCryptoHealthChecks failed: %v", err)
	}
}

func TestVerifyCryptoProbe_Failures(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}

	key := bytes.Repeat([]byte{1}, SharedKeySize)
	other := bytes.Repeat([]byte{2}, SharedKeySize)

	if err := verifyCryptoProbe(kp, key, key); err != nil {
		t.Fatalf("matching keys should pass: %v", err)
	}

	if err := verifyCryptoProbe(kp, []byte("bad"), key); err == nil {
		t.Fatal("bad encrypt key should fail")
	}

	if err := verifyCryptoProbe(kp, key, other); err == nil {
		t.Fatal("mismatched decrypt key should fail")
	}

	badSigner := &KeyPair{
		ECDHPrivate: kp.ECDHPrivate,
		ECDHPublic:  kp.ECDHPublic,
		SignPrivate: kp.SignPrivate[:3],
		SignPublic:  kp.SignPublic,
		ECDSAKey:    nil,
		KeyID:       kp.KeyID,
	}
	if err := verifyCryptoProbe(badSigner, key, key); err == nil {
		t.Fatal("bad signing key should fail")
	}

	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	mismatched := &KeyPair{
		ECDHPrivate: kp.ECDHPrivate,
		ECDHPublic:  kp.ECDHPublic,
		SignPrivate: otherPriv,
		SignPublic:  kp.SignPublic,
		ECDSAKey:    nil,
		KeyID:       kp.KeyID,
	}
	if err := verifyCryptoProbe(mismatched, key, key); err == nil {
		t.Fatal("mismatched signing pair should fail verification")
	}
}

func TestSignMessageAndVerify(t *testing.T) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	msg, err := NewCommandMessage("agent-1", CommandPayload{Name: "deploy", Args: nil, ID: "c1", Meta: nil})
	if err != nil {
		t.Fatal(err)
	}

	signed, err := SignMessage(&msg, privateKey)
	if err != nil {
		t.Fatalf("SignMessage: %v", err)
	}

	if msg.Signature != "" {
		t.Fatal("SignMessage must not modify its input")
	}

	if signed.Signature == "" {
		t.Fatal("signed message has no signature")
	}

	if !verifyMessageWithKey(&signed, &privateKey.PublicKey) {
		t.Fatal("signature should verify with the matching key")
	}

	tampered := signed

	tampered.AgentID = "agent-2"
	if verifyMessageWithKey(&tampered, &privateKey.PublicKey) {
		t.Fatal("tampered message must not verify")
	}

	garbage := signed

	garbage.Signature = "not asn1"
	if verifyMessageWithKey(&garbage, &privateKey.PublicKey) {
		t.Fatal("garbage signature must not verify")
	}

	if verifyMessageWithKey(&signed, nil) {
		t.Fatal("nil key must not verify")
	}

	if verifyMessageWithKey(&msg, &privateKey.PublicKey) {
		t.Fatal("unsigned message must not verify")
	}

	// Public key lookup is not implemented, so the exported entry point
	// fails closed for signed and unsigned messages alike.
	if VerifyMessageSignature(&signed) || VerifyMessageSignature(&msg) {
		t.Fatal("VerifyMessageSignature must fail closed without a key lookup")
	}
}

func TestSignMessage_UnmarshalablePayload(t *testing.T) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	msg := AgentMessage{Type: TypeCommand, Payload: []byte("{not json")}
	if _, err := SignMessage(&msg, privateKey); err == nil {
		t.Fatal("expected marshal error for invalid RawMessage payload")
	}

	if verifyMessageWithKey(&AgentMessage{Payload: []byte("{"), Signature: "x"}, &privateKey.PublicKey) {
		t.Fatal("unmarshalable message must not verify")
	}
}

func TestGenerateFingerprint(t *testing.T) {
	pub := ed25519.PublicKey(bytes.Repeat([]byte{0xab}, PublicKeySize))

	fingerprint, err := GenerateFingerprint(pub)
	if err != nil {
		t.Fatal(err)
	}

	if len(fingerprint) != 2*FingerprintLength {
		t.Fatalf("fingerprint length = %d", len(fingerprint))
	}

	again, err := GenerateFingerprint(pub)
	if err != nil || again != fingerprint {
		t.Fatal("fingerprint must be deterministic")
	}

	if _, err := GenerateFingerprint(pub[:4]); err == nil {
		t.Fatal("expected error for short public key")
	}
}

func TestLoadKeyFromFile(t *testing.T) {
	dir := t.TempDir()
	full := bytes.Repeat([]byte{0x42}, PrivateKeySize)
	longer := append(bytes.Repeat([]byte{0x43}, PrivateKeySize), []byte("trailing")...)

	write := func(name string, data []byte) string {
		t.Helper()

		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	t.Run("exact size", func(t *testing.T) {
		got, err := LoadKeyFromFile(write("exact", full))
		if err != nil || !bytes.Equal(got, full) {
			t.Fatalf("got %x, %v", got, err)
		}
	})
	t.Run("longer file reads the first key", func(t *testing.T) {
		got, err := LoadKeyFromFile(write("longer", longer))
		if err != nil || !bytes.Equal(got, longer[:PrivateKeySize]) {
			t.Fatalf("got %x, %v", got, err)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		_, err := LoadKeyFromFile(filepath.Join(dir, "missing"))
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("got %v, want ErrNotExist", err)
		}
	})
	// Regression: the key used to be read with a single file.Read into a
	// pre-sized buffer, so a short file returned a zero-padded "key" and the
	// size check after it could never fire.
	t.Run("short file is rejected", func(t *testing.T) {
		_, err := LoadKeyFromFile(write("short", full[:10]))
		if !errors.Is(err, errInvalidKeySize) {
			t.Fatalf("got %v, want errInvalidKeySize", err)
		}

		if !strings.Contains(err.Error(), "expected 64, got 10") {
			t.Fatalf("error should report sizes: %v", err)
		}
	})
	t.Run("empty file is rejected", func(t *testing.T) {
		_, err := LoadKeyFromFile(write("empty", nil))
		if !errors.Is(err, errInvalidKeySize) {
			t.Fatalf("got %v, want errInvalidKeySize", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		_, err := LoadKeyFromFile(dir)
		if err == nil || errors.Is(err, errInvalidKeySize) {
			t.Fatalf("got %v, want a read error", err)
		}
	})
}

func TestSecureAndZeroKey(t *testing.T) {
	key := bytes.Repeat([]byte{0x5a}, SharedKeySize)
	SecureKeyMemory(key)
	ZeroKey(key)

	if !bytes.Equal(key, make([]byte, SharedKeySize)) {
		t.Fatalf("key not zeroed: %x", key)
	}
	// Empty keys are a no-op and must not panic.
	SecureKeyMemory(nil)
	ZeroKey(nil)
}

func TestGenerateCommandID(t *testing.T) {
	first := GenerateCommandID()
	second := GenerateCommandID()

	if len(first) != 32 {
		t.Fatalf("expected 32 hex chars, got %q", first)
	}

	if first == second {
		t.Fatal("IDs should be unique")
	}
}
