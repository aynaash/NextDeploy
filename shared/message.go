package shared

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// maxMessageAge is how old a SecureMessage may be before DecryptMessage
// rejects it as a possible replay.
const maxMessageAge = 30 * time.Second

var (
	errMessageTooOld = errors.New("message too old")
	// errBadNonceLength guards gcm.Open, which panics on a wrong-size nonce.
	errBadNonceLength = errors.New("incorrect nonce length")
)

// SecureMessage is the JSON envelope for an AES-GCM encrypted payload. The
// GCM tag is stored separately from the ciphertext.
type SecureMessage struct {
	IV         []byte `json:"iv"`
	Ciphertext []byte `json:"ciphertext"`
	Tag        []byte `json:"tag"`
	Sequence   uint64 `json:"sequence"`
	Timestamp  int64  `json:"timestamp"`
}

// MessageHeader identifies the type and session of a message.
type MessageHeader struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
}

// newGCM returns an AES-GCM AEAD for key.
func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("failed to create cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCM: %w", err)
	}

	return gcm, nil
}

// EncryptMessage JSON-encodes payload, encrypts it with AES-GCM under key and
// returns the JSON of a SecureMessage stamped with sequence and the current
// time.
func EncryptMessage(key []byte, sequence uint64, payload any) ([]byte, error) {
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal payload: %w", err)
	}

	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, gcm.NonceSize())

	_, err = io.ReadFull(rand.Reader, nonce)
	if err != nil {
		return nil, fmt.Errorf("failed to generate nonce: %w", err)
	}

	ciphertext := gcm.Seal(nil, nonce, payloadBytes, nil)

	tagStart := len(ciphertext) - gcm.Overhead()
	msg := SecureMessage{
		IV:         nonce,
		Ciphertext: ciphertext[:tagStart],
		Tag:        ciphertext[tagStart:],
		Sequence:   sequence,
		Timestamp:  time.Now().Unix(),
	}

	out, err := json.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal message: %w", err)
	}

	return out, nil
}

// DecryptMessage reverses EncryptMessage, returning the plaintext payload and
// its sequence number. Messages older than maxMessageAge are rejected.
func DecryptMessage(key, data []byte) (plaintext []byte, sequence uint64, err error) {
	return decryptMessageAt(key, data, time.Now())
}

// decryptMessageAt is DecryptMessage with the clock passed in, so the age
// check can be tested.
func decryptMessageAt(key, data []byte, now time.Time) (plaintext []byte, sequence uint64, err error) {
	var msg SecureMessage

	err = json.Unmarshal(data, &msg)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to unmarshal message: %w", err)
	}

	if now.Sub(time.Unix(msg.Timestamp, 0)) > maxMessageAge {
		return nil, 0, errMessageTooOld
	}

	// Build a fresh slice: appending onto msg.Ciphertext could write into
	// spare capacity of a slice we do not own.
	fullCiphertext := make([]byte, 0, len(msg.Ciphertext)+len(msg.Tag))
	fullCiphertext = append(fullCiphertext, msg.Ciphertext...)
	fullCiphertext = append(fullCiphertext, msg.Tag...)

	gcm, err := newGCM(key)
	if err != nil {
		return nil, 0, err
	}

	if len(msg.IV) != gcm.NonceSize() {
		return nil, 0, fmt.Errorf("decryption failed: %w", errBadNonceLength)
	}

	plaintext, err = gcm.Open(nil, msg.IV, fullCiphertext, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("decryption failed: %w", err)
	}

	return plaintext, msg.Sequence, nil
}
