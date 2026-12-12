package secrets

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// testRandomKeyBytes are 32 distinct bytes, standing in for random ones.
func testRandomKeyBytes() []byte {
	raw := make([]byte, MinRandomKeyBytes)
	for i := range raw {
		raw[i] = byte(i*7 + 3)
	}

	return raw
}

// TestDeriveRandomKeyAcceptsEncodings: hex and padded base64 (standard and
// URL) of the same bytes give the same key; the info string separates uses.
func TestDeriveRandomKeyAcceptsEncodings(t *testing.T) {
	t.Parallel()

	raw := testRandomKeyBytes()

	want, err := DeriveRandomKey(base64.StdEncoding.EncodeToString(raw), "ctx")
	if err != nil {
		t.Fatalf("base64: %v", err)
	}

	if len(want) != derivedKeyLen {
		t.Fatalf("key length = %d", len(want))
	}

	for _, encoded := range []string{hex.EncodeToString(raw), " " + base64.URLEncoding.EncodeToString(raw) + "\n"} {
		got, deriveErr := DeriveRandomKey(encoded, "ctx")
		if deriveErr != nil || !bytes.Equal(got, want) {
			t.Errorf("DeriveRandomKey(%q) = %x, %v; want %x", encoded, got, deriveErr, want)
		}
	}

	other, err := DeriveRandomKey(base64.StdEncoding.EncodeToString(raw), "other")
	if err != nil || bytes.Equal(other, want) {
		t.Errorf("a different info must give a different key: %x, %v", other, err)
	}

	legacy, err := DeriveKey(base64.StdEncoding.EncodeToString(raw))
	if err != nil || bytes.Equal(legacy, want) {
		t.Errorf("the new key must differ from the old SHA-256 one: %v", err)
	}
}

// TestDeriveRandomKeyRefusesWeakKeys: passphrases, short keys and repeated
// bytes are not random keys.
func TestDeriveRandomKeyRefusesWeakKeys(t *testing.T) {
	t.Parallel()

	for _, encoded := range []string{
		"",
		"correct horse battery staple, our team state",
		base64.StdEncoding.EncodeToString(testRandomKeyBytes()[:16]),
		hex.EncodeToString(bytes.Repeat([]byte{0xaa}, 32)),
		strings.Repeat("A", 43) + "=",
	} {
		_, err := DeriveRandomKey(encoded, "ctx")
		if !errors.Is(err, ErrKeyNotRandom) {
			t.Errorf("DeriveRandomKey(%q) = %v, want ErrKeyNotRandom", encoded, err)
		}

		if IsRandomKey(encoded) {
			t.Errorf("IsRandomKey(%q) = true", encoded)
		}
	}
}
