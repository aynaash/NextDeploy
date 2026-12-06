package secrets

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"
)

// roundTrip mirrors how the only production caller pairs Encrypt/Decrypt:
// Encrypt base64-encodes its output, so the bytes must be decoded before they
// are handed to Decrypt. See cli/internal/serverless/cfstate/cfstate.go.
func roundTrip(t *testing.T, plaintext, key []byte) []byte {
	t.Helper()

	got, err := Decrypt(mustEncryptRaw(t, plaintext, key), key)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}

	return got
}

func TestDeriveKey(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"empty rejected", "", true},
		{"short key", "a", false},
		{"typical key", "correct horse battery staple", false},
		{"unicode key", "🔑pässwörd", false},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := DeriveKey(testCase.in)
			if testCase.wantErr {
				if !errors.Is(err, errEmptyKey) {
					t.Fatalf("DeriveKey(%q): want errEmptyKey, got %v", testCase.in, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("DeriveKey(%q): unexpected error %v", testCase.in, err)
			}

			if len(got) != sha256.Size {
				t.Fatalf("DeriveKey(%q): len=%d, want %d", testCase.in, len(got), sha256.Size)
			}
		})
	}
}

func TestDeriveKey_DeterministicAndDistinct(t *testing.T) {
	first := mustDeriveKey(t, "x")
	if !bytes.Equal(first, mustDeriveKey(t, "x")) {
		t.Fatal("DeriveKey is not deterministic for the same input")
	}

	if bytes.Equal(first, mustDeriveKey(t, "y")) {
		t.Fatal("DeriveKey produced equal output for different inputs")
	}
}

func TestDeriveKey_KnownAnswer(t *testing.T) {
	want := sha256.Sum256([]byte("test"))
	if !bytes.Equal(mustDeriveKey(t, "test"), want[:]) {
		t.Fatal(`DeriveKey("test") != sha256("test")`)
	}
}

func TestEncryptDecrypt_RoundTrip(t *testing.T) {
	key := mustDeriveKey(t, "round-trip-key")

	tests := []struct {
		name string
		in   []byte
	}{
		{"empty", []byte{}},
		{"short", []byte("hi")},
		{"json blob", []byte(`{"a":1,"b":"x"}`)},
		{"binary", []byte{0x00, 0xFF, 0x10, 0x80}},
		{"large", bytes.Repeat([]byte("A"), 100_000)},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := roundTrip(t, testCase.in, key)
			if !bytes.Equal(got, testCase.in) {
				t.Fatalf("round-trip mismatch: got %d bytes, want %d", len(got), len(testCase.in))
			}
		})
	}
}

// TestEncryptDecrypt_Asymmetry pins the documented footgun: feeding Encrypt's
// base64 output straight into Decrypt (no decode) must fail. If someone makes
// the pair symmetric, this test should be updated deliberately.
func TestEncryptDecrypt_Asymmetry(t *testing.T) {
	key := mustDeriveKey(t, "asym")

	enc, err := Encrypt([]byte("payload"), key)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	_, err = Decrypt(enc, key)
	if !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("Decrypt(base64 bytes): want ErrDecryptFailed, got %v", err)
	}
}

func TestEncrypt_KeySizes(t *testing.T) {
	tests := []struct {
		name    string
		keyLen  int
		wantErr bool
	}{
		{"aes-128 ok", 16, false},
		{"aes-192 ok", 24, false},
		{"aes-256 ok", 32, false},
		{"bad 1 byte", 1, true},
		{"bad 31 bytes", 31, true},
		{"empty key", 0, true},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := Encrypt([]byte("data"), make([]byte, testCase.keyLen))
			if testCase.wantErr {
				if !errors.Is(err, ErrEncryptFailed) {
					t.Fatalf("Encrypt with %d-byte key: want ErrEncryptFailed, got %v", testCase.keyLen, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("Encrypt with %d-byte key: unexpected error %v", testCase.keyLen, err)
			}
		})
	}
}

func TestDecrypt_KeySizes(t *testing.T) {
	// A well-formed ciphertext made with a valid key; Decrypt should reject the
	// call on bad key sizes before it ever looks at the payload.
	raw := mustEncryptRaw(t, []byte("data"), mustDeriveKey(t, "k"))

	for _, keyLen := range []int{1, 31, 0} {
		_, err := Decrypt(raw, make([]byte, keyLen))
		if !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("Decrypt with %d-byte key: want ErrDecryptFailed, got %v", keyLen, err)
		}
	}
}

func TestEncrypt_NonceUniqueness(t *testing.T) {
	key := mustDeriveKey(t, "nonce")
	plaintext := []byte("same plaintext")
	first := mustEncryptRaw(t, plaintext, key)

	second := mustEncryptRaw(t, plaintext, key)
	if bytes.Equal(first, second) {
		t.Fatal("Encrypt produced identical output for the same input (nonce reuse?)")
	}
	// Both must still decrypt back to the same plaintext.
	for _, raw := range [][]byte{first, second} {
		got, err := Decrypt(raw, key)
		if err != nil || !bytes.Equal(got, plaintext) {
			t.Fatalf("decrypt of unique-nonce ciphertext failed: got %q err %v", got, err)
		}
	}
}

func TestDecrypt_Tampered(t *testing.T) {
	key := mustDeriveKey(t, "tamper")
	valid := mustEncryptRaw(t, []byte("secret message"), key)

	mutate := func(change func(b []byte) []byte) []byte {
		cp := append([]byte(nil), valid...)

		return change(cp)
	}

	tests := []struct {
		name string
		in   []byte
	}{
		{"flip payload byte", mutate(func(b []byte) []byte {
			b[len(b)-1] ^= 0xFF

			return b
		})},
		{"flip nonce byte", mutate(func(b []byte) []byte {
			b[0] ^= 0xFF

			return b
		})},
		{"truncated below nonce size", valid[:5]},
		{"empty", []byte{}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := Decrypt(testCase.in, key)
			if !errors.Is(err, ErrDecryptFailed) {
				t.Fatalf("Decrypt(%s): want ErrDecryptFailed, got %v", testCase.name, err)
			}
		})
	}

	// Wrong key on otherwise-valid ciphertext.
	t.Run("wrong key", func(t *testing.T) {
		_, err := Decrypt(valid, mustDeriveKey(t, "a different key"))
		if !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("Decrypt with wrong key: want ErrDecryptFailed, got %v", err)
		}
	})
}

func TestEncryptedValue_ApplyTo(t *testing.T) {
	secret := newSecret("plain", 1, true)
	encryptedValue{cipherB64: "c", alg: "a", saltB64: "s", ivB64: "i"}.applyTo(secret)

	if secret.Value != "c" || secret.Alg != "a" || secret.Salt != "s" || secret.IV != "i" {
		t.Fatalf("applyTo did not copy all fields: %+v", secret)
	}

	if secret.Version != 1 || !secret.IsEncrypted {
		t.Fatalf("applyTo changed unrelated fields: %+v", secret)
	}
}

func TestDecodeSecretCiphertext(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []byte
	}{
		{"valid base64 is decoded", base64.StdEncoding.EncodeToString([]byte("raw")), []byte("raw")},
		{"invalid base64 falls back to raw bytes", "not*base64", []byte("not*base64")},
		{"empty", "", []byte{}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got := decodeSecretCiphertext(testCase.in)
			if !bytes.Equal(got, testCase.want) {
				t.Fatalf("decodeSecretCiphertext(%q) = %q, want %q", testCase.in, got, testCase.want)
			}
		})
	}
}

func TestEncryptSecretValue_RoundTrip(t *testing.T) {
	baseKey := mustDeriveKey(t, "base")

	sealed, err := encryptSecretValue([]byte("hunter2-but-longer"), baseKey)
	if err != nil {
		t.Fatalf("encryptSecretValue: %v", err)
	}

	secret := newSecret("", 1, true)
	sealed.applyTo(secret)
	assertEncryptionMetadataFields(t, secret)

	got, err := decryptSecretValue(secret, baseKey)
	if err != nil || string(got) != "hunter2-but-longer" {
		t.Fatalf("decryptSecretValue = %q, %v", got, err)
	}
}

func TestDecryptSecretValue_Errors(t *testing.T) {
	baseKey := mustDeriveKey(t, "base")

	sealed, err := encryptSecretValue([]byte("value"), baseKey)
	if err != nil {
		t.Fatalf("encryptSecretValue: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(s *Secret)
	}{
		{"unsupported alg", func(s *Secret) { s.Alg = "rot13" }},
		{"bad salt base64", func(s *Secret) { s.Salt = "!!" }},
		{"bad iv base64", func(s *Secret) { s.IV = "!!" }},
		{"iv longer than ciphertext", func(s *Secret) {
			s.IV = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 4096))
		}},
		{"iv mismatch", func(s *Secret) { s.IV = base64.StdEncoding.EncodeToString(make([]byte, secretIVLen)) }},
		{"wrong salt", func(s *Secret) { s.Salt = base64.StdEncoding.EncodeToString(make([]byte, secretSaltLen)) }},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			secret := newSecret("", 1, true)
			sealed.applyTo(secret)
			testCase.mutate(secret)

			_, decErr := decryptSecretValue(secret, baseKey)
			if !errors.Is(decErr, ErrDecryptFailed) {
				t.Fatalf("want ErrDecryptFailed, got %v", decErr)
			}
		})
	}
}

func TestDecryptSecretValue_LegacyUnsalted(t *testing.T) {
	// Secrets written before per-secret metadata have no Alg/Salt/IV and are
	// encrypted directly under the base key.
	baseKey := mustDeriveKey(t, "legacy")

	enc, err := Encrypt([]byte("legacy-value"), baseKey)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	secret := newSecret(string(enc), 1, true)

	got, err := decryptSecretValue(secret, baseKey)
	if err != nil || string(got) != "legacy-value" {
		t.Fatalf("decryptSecretValue(legacy) = %q, %v", got, err)
	}
}

func TestDeriveSaltedKey(t *testing.T) {
	base := []byte("base")
	salt := []byte("salt")

	want := sha256.Sum256([]byte("basesalt"))
	if got := deriveSaltedKey(base, salt); !bytes.Equal(got, want[:]) {
		t.Fatalf("deriveSaltedKey = %x, want %x", got, want)
	}
}
