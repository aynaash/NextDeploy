package secrets

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// MinRandomKeyBytes is how many random bytes an encoded key must hold.
	MinRandomKeyBytes = 32
	// randomKeyMinDistinctBytes rejects encodings of repeated or patterned
	// bytes (32 zero bytes, "aaaa…" in hex). 32 random bytes almost always
	// hold about 30 distinct values; fewer than 16 means it was not random.
	randomKeyMinDistinctBytes = 16
	// derivedKeyLen is an AES-256 key.
	derivedKeyLen = 32
	// KeyGenerateHint is how to make a key that DeriveRandomKey accepts.
	KeyGenerateHint = "generate one with: openssl rand -base64 32"
)

// ErrKeyNotRandom marks a key that is not base64 or hex of at least
// MinRandomKeyBytes random bytes: a passphrase, or too short.
var ErrKeyNotRandom = errors.New("key is not base64 or hex of at least 32 random bytes")

// DeriveRandomKey decodes encoded, a random key given as hex or padded base64
// (standard or URL alphabet, as `openssl rand -base64 32` prints) of at least MinRandomKeyBytes
// bytes, and derives an AES-256 key from it with HKDF-SHA256 bound to info,
// so one random secret can key several purposes. A random key needs no
// password hashing; anything else (a passphrase, a short value, repeated
// bytes) is refused with ErrKeyNotRandom.
func DeriveRandomKey(encoded, info string) ([]byte, error) {
	raw, err := decodeRandomKey(encoded)
	if err != nil {
		return nil, err
	}

	key, err := hkdf.Key(sha256.New, raw, nil, info, derivedKeyLen)
	if err != nil {
		return nil, fmt.Errorf("derive key: %w", err)
	}

	return key, nil
}

// IsRandomKey reports whether DeriveRandomKey accepts encoded.
func IsRandomKey(encoded string) bool {
	_, err := decodeRandomKey(encoded)

	return err == nil
}

// decodeRandomKey returns the bytes encoded holds, or ErrKeyNotRandom.
func decodeRandomKey(encoded string) ([]byte, error) {
	text := strings.TrimSpace(encoded)

	for _, decode := range []func(string) ([]byte, error){
		hex.DecodeString,
		base64.StdEncoding.DecodeString,
		base64.URLEncoding.DecodeString,
	} {
		raw, err := decode(text)
		if err == nil && len(raw) >= MinRandomKeyBytes && distinctBytes(raw) >= randomKeyMinDistinctBytes {
			return raw, nil
		}
	}

	return nil, fmt.Errorf("%w (%s)", ErrKeyNotRandom, KeyGenerateHint)
}

// distinctBytes counts the different byte values in raw.
func distinctBytes(raw []byte) int {
	var seen [256]bool

	count := 0

	for _, b := range raw {
		if !seen[b] {
			seen[b] = true
			count++
		}
	}

	return count
}
