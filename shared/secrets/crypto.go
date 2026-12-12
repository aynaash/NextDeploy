package secrets

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// Encrypt seals plaintext with AES-GCM under key and returns the
// base64-encoded nonce||ciphertext. Callers must base64-decode the result
// before handing it to Decrypt.
func Encrypt(plaintext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrEncryptFailed
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrEncryptFailed
	}

	nonce := make([]byte, gcm.NonceSize())

	_, err = io.ReadFull(rand.Reader, nonce)
	if err != nil {
		return nil, ErrEncryptFailed
	}

	ciphertext := gcm.Seal(nonce, nonce, plaintext, nil)

	return []byte(base64.StdEncoding.EncodeToString(ciphertext)), nil
}

// Decrypt opens a raw (already base64-decoded) nonce||ciphertext produced by
// Encrypt.
func Decrypt(ciphertext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrDecryptFailed
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrDecryptFailed
	}

	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, ErrDecryptFailed
	}

	nonce, ciphertext := ciphertext[:nonceSize], ciphertext[nonceSize:]

	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, ErrDecryptFailed
	}

	return plaintext, nil
}

// DeriveKey creates a SHA-256 hash of the provided key. It is unsalted and
// fast, so it is only safe for a key that is already random; a passphrase
// hashed this way can be guessed offline. New code that takes a key from a
// person uses DeriveRandomKey, which refuses passphrases. DeriveKey stays to
// read data written under it before.
func DeriveKey(key string) ([]byte, error) {
	if key == "" {
		return nil, errEmptyKey
	}

	hash := sha256.Sum256([]byte(key))

	return hash[:], nil
}

const (
	secretSaltLen = 16
	secretIVLen   = 12
)

var errEmptyKey = errors.New("key cannot be empty")

// encryptedValue is a secret value sealed by encryptSecretValue together with
// the metadata needed to decrypt it again.
type encryptedValue struct {
	cipherB64 string
	alg       string
	saltB64   string
	ivB64     string
}

// applyTo copies the ciphertext and its encryption metadata onto secret.
func (ev encryptedValue) applyTo(secret *Secret) {
	secret.Value = ev.cipherB64
	secret.Alg = ev.alg
	secret.Salt = ev.saltB64
	secret.IV = ev.ivB64
}

func deriveSaltedKey(baseKey, salt []byte) []byte {
	h := sha256.New()
	h.Write(baseKey)
	h.Write(salt)

	return h.Sum(nil)
}

// decodeSecretCiphertext base64-decodes encoded, falling back to the raw bytes
// for values stored before ciphertexts were base64 encoded.
func decodeSecretCiphertext(encoded string) []byte {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return []byte(encoded)
	}

	return decoded
}

// encryptSecretValue encrypts plaintext under a key derived from baseKey and a
// fresh random salt, and returns the ciphertext with its salt and IV.
func encryptSecretValue(plaintext, baseKey []byte) (encryptedValue, error) {
	salt := make([]byte, secretSaltLen)

	_, err := io.ReadFull(rand.Reader, salt)
	if err != nil {
		return encryptedValue{}, ErrEncryptFailed
	}

	derivedKey := deriveSaltedKey(baseKey, salt)

	encrypted, err := Encrypt(plaintext, derivedKey)
	if err != nil {
		return encryptedValue{}, err
	}

	raw, err := base64.StdEncoding.DecodeString(string(encrypted))
	if err != nil || len(raw) < secretIVLen {
		return encryptedValue{}, ErrEncryptFailed
	}

	return encryptedValue{
		cipherB64: string(encrypted),
		alg:       CurrentEncryptionAlg,
		saltB64:   base64.StdEncoding.EncodeToString(salt),
		ivB64:     base64.StdEncoding.EncodeToString(raw[:secretIVLen]),
	}, nil
}

func decryptSecretValue(secret *Secret, baseKey []byte) ([]byte, error) {
	if secret.Alg != "" && secret.Alg != CurrentEncryptionAlg {
		return nil, fmt.Errorf("%w: unsupported algorithm %q", ErrDecryptFailed, secret.Alg)
	}

	cipherBytes := decodeSecretCiphertext(secret.Value)
	key := baseKey

	if secret.Salt != "" {
		salt, err := base64.StdEncoding.DecodeString(secret.Salt)
		if err != nil {
			return nil, ErrDecryptFailed
		}

		key = deriveSaltedKey(baseKey, salt)
	}

	if secret.IV != "" {
		iv, err := base64.StdEncoding.DecodeString(secret.IV)
		if err != nil || len(iv) == 0 || len(cipherBytes) < len(iv) || !bytes.Equal(cipherBytes[:len(iv)], iv) {
			return nil, ErrDecryptFailed
		}
	}

	return Decrypt(cipherBytes, key)
}
