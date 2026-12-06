package shared

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/asn1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
)

// Sizes, in bytes, of the keys, nonces and identifiers used by the agent
// crypto layer.
const (
	KeyIDLength       = 32
	NonceSize         = 12
	SignatureSize     = ed25519.SignatureSize  // 64 bytes.
	PublicKeySize     = ed25519.PublicKeySize  // 32 bytes.
	PrivateKeySize    = ed25519.PrivateKeySize // 64 bytes.
	SharedKeySize     = 32
	FingerprintLength = 16
)

// ECCSignature is the ASN.1 shape of an ECDSA signature (the r and s values).
type ECCSignature struct {
	R *big.Int
	S *big.Int
}

var (
	errNoECDHPublicKey       = errors.New("failed to get ECDH public key")
	errNilECDHKey            = errors.New("private key or public key is nil")
	errSignatureInvalid      = errors.New("signature verification failed")
	errInvalidKeySize        = errors.New("invalid key size")
	errInvalidPrivateKeySize = errors.New("invalid private key size")
	errInvalidPublicKeySize  = errors.New("invalid public key size")
	errInvalidSignatureSize  = errors.New("invalid signature size")
	errHealthKeysMismatch    = errors.New("crypto health check failed: ECDH shared keys do not match")
	errHealthPayloadMismatch = errors.New("crypto health check failed: decrypted payload mismatch")
	errHealthSignatureFalse  = errors.New("crypto health check failed: signature verification returned false")
)

// SharedLogger is the package logger for the shared package.
//
//nolint:gochecknoglobals // package-wide logger used by every file here; tests swap its output via SetOutput.
var SharedLogger = PackageLogger("shared", "🔗 SHARED")

// KeyPair bundles an agent's X25519 key-exchange keys, Ed25519 signing keys
// and the random KeyID that identifies them.
type KeyPair struct {
	ECDHPrivate *ecdh.PrivateKey
	ECDHPublic  *ecdh.PublicKey
	SignPrivate ed25519.PrivateKey
	SignPublic  ed25519.PublicKey
	ECDSAKey    *ecdsa.PrivateKey
	KeyID       string
}

// messageDigest returns the SHA-256 of msg's JSON with Signature cleared:
// the bytes that SignMessage signs and VerifyMessageSignature checks.
func messageDigest(msg *AgentMessage) ([sha256.Size]byte, error) {
	unsigned := *msg
	unsigned.Signature = ""

	jsonData, err := json.Marshal(unsigned)
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("marshal message for signing: %w", err)
	}

	return sha256.Sum256(jsonData), nil
}

// SignMessage signs msg with privateKey (ECDSA over SHA-256 of the message's
// JSON with Signature cleared) and returns a copy carrying the ASN.1
// signature. msg itself is not modified.
func SignMessage(msg *AgentMessage, privateKey *ecdsa.PrivateKey) (AgentMessage, error) {
	hash, err := messageDigest(msg)
	if err != nil {
		return AgentMessage{}, err
	}

	sigR, sigS, err := ecdsa.Sign(rand.Reader, privateKey, hash[:])
	if err != nil {
		return AgentMessage{}, fmt.Errorf("ecdsa sign: %w", err)
	}

	signature, err := asn1.Marshal(ECCSignature{R: sigR, S: sigS})
	if err != nil {
		return AgentMessage{}, fmt.Errorf("marshal signature: %w", err)
	}

	signed := *msg
	signed.Signature = string(signature)

	return signed, nil
}

// VerifyMessageSignature reports whether msg carries a valid signature from
// its agent. Agent public key lookup is not implemented yet, so it currently
// always returns false.
func VerifyMessageSignature(msg *AgentMessage) bool {
	if msg.Signature == "" {
		return false
	}

	return verifyMessageWithKey(msg, getAgentPublicKey(msg.AgentID))
}

// verifyMessageWithKey checks msg's ASN.1 ECDSA signature against publicKey.
// A nil key, an empty or malformed signature all verify as false.
func verifyMessageWithKey(msg *AgentMessage, publicKey *ecdsa.PublicKey) bool {
	if publicKey == nil || msg.Signature == "" {
		return false
	}

	hash, err := messageDigest(msg)
	if err != nil {
		return false
	}

	var sig ECCSignature

	_, err = asn1.Unmarshal([]byte(msg.Signature), &sig)
	if err != nil {
		return false
	}

	return ecdsa.Verify(publicKey, hash[:], sig.R, sig.S)
}

// GenerateKeyPair creates a fresh X25519 key-exchange pair, an Ed25519
// signing pair and a random hex KeyID.
func GenerateKeyPair() (*KeyPair, error) {
	curve := ecdh.X25519()

	ecdhPrivate, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		SharedLogger.Error("Failed to generate ECDH key pair: %v", err)

		return nil, fmt.Errorf("failed to generate ECDH key pair: %w", err)
	}

	ecdhPublic := ecdhPrivate.PublicKey()
	if ecdhPublic == nil {
		SharedLogger.Error("Failed to get ECDH public key:%v", err)

		return nil, errNoECDHPublicKey
	}

	keyID := make([]byte, KeyIDLength)

	_, err = io.ReadFull(rand.Reader, keyID)
	if err != nil {
		SharedLogger.Error("Failed to generate random KeyID: %v", err)

		return nil, fmt.Errorf("failed to generate random KeyID: %w", err)
	}

	signPublic, signPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		SharedLogger.Error("Failed to generate Ed25519 key pair: %v", err)

		return nil, fmt.Errorf("failed to generate Ed25519 keyManager pair: %w", err)
	}

	return &KeyPair{
		ECDHPrivate: ecdhPrivate,
		ECDHPublic:  ecdhPublic,
		SignPrivate: signPrivate,
		SignPublic:  signPublic,
		ECDSAKey:    nil,
		KeyID:       hex.EncodeToString(keyID),
	}, nil
}

// RunCryptoHealthChecks verifies ECDH key exchange, AES-GCM round-trip, and
// Ed25519 signing/verification using ephemeral keys.
func RunCryptoHealthChecks() error {
	kpA, err := GenerateKeyPair()
	if err != nil {
		return fmt.Errorf("crypto health check key pair A: %w", err)
	}

	kpB, err := GenerateKeyPair()
	if err != nil {
		return fmt.Errorf("crypto health check key pair B: %w", err)
	}

	sharedA, err := DeriveSharedKey(kpA.ECDHPrivate, kpB.ECDHPublic)
	if err != nil {
		return fmt.Errorf("crypto health check derive A->B: %w", err)
	}

	sharedB, err := DeriveSharedKey(kpB.ECDHPrivate, kpA.ECDHPublic)
	if err != nil {
		return fmt.Errorf("crypto health check derive B->A: %w", err)
	}

	if len(sharedA) != SharedKeySize || !bytes.Equal(sharedA, sharedB) {
		return errHealthKeysMismatch
	}

	return verifyCryptoProbe(kpA, sharedA, sharedB)
}

// verifyCryptoProbe encrypts a fixed probe with encKey, decrypts it with
// decKey, and signs/verifies it with keyPair's Ed25519 keys.
func verifyCryptoProbe(keyPair *KeyPair, encKey, decKey []byte) error {
	probe := []byte("nextdeploy-ecdh-healthcheck")

	ct, nonce, err := Encrypt(probe, encKey)
	if err != nil {
		return fmt.Errorf("crypto health check encrypt: %w", err)
	}

	pt, err := Decrypt(ct, decKey, nonce)
	if err != nil {
		return fmt.Errorf("crypto health check decrypt: %w", err)
	}

	if !bytes.Equal(pt, probe) {
		return errHealthPayloadMismatch
	}

	sig, err := Sign(probe, keyPair.SignPrivate)
	if err != nil {
		return fmt.Errorf("crypto health check sign: %w", err)
	}

	ok, err := Verify(probe, sig, keyPair.SignPublic)
	if err != nil {
		return fmt.Errorf("crypto health check verify: %w", err)
	}

	if !ok {
		return errHealthSignatureFalse
	}

	return nil
}

// getAgentPublicKey looks up the ECDSA public key for agentID. Not yet
// implemented: it always returns nil, so VerifyMessageSignature fails closed.
func getAgentPublicKey(_ string) *ecdsa.PublicKey {
	SharedLogger.Warn("getAgentPublicKey is not implemented, returning nil")

	return nil
}

// DeriveSharedKey runs X25519 between privateKey and publicKey and returns
// the SHA-256 of the shared secret, truncated to SharedKeySize bytes.
func DeriveSharedKey(privateKey *ecdh.PrivateKey, publicKey *ecdh.PublicKey) ([]byte, error) {
	if privateKey == nil || publicKey == nil {
		SharedLogger.Error("Private key or public key is nil")

		return nil, errNilECDHKey
	}

	sharedKey, err := privateKey.ECDH(publicKey)
	if err != nil {
		SharedLogger.Error("Failed to derive shared key: %v", err)

		return nil, fmt.Errorf("failed to derive shared key: %w", err)
	}

	hashedKey := sha256.Sum256(sharedKey)

	return hashedKey[:SharedKeySize], nil
}

// Encrypt seals data with AES-GCM under key and returns the ciphertext and
// the random nonce it used.
func Encrypt(data, key []byte) (ciphertext, nonce []byte, err error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		SharedLogger.Error("Failed to create AES cipher: %v", err)

		return nil, nil, fmt.Errorf("failed to create AES cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		SharedLogger.Error("Failed to create GCM: %v", err)

		return nil, nil, fmt.Errorf("failed to create GCM: %w", err)
	}

	nonce = make([]byte, gcm.NonceSize())

	_, err = io.ReadFull(rand.Reader, nonce)
	if err != nil {
		SharedLogger.Error("Failed to generate nonce: %v", err)

		return nil, nil, fmt.Errorf("failed to generate nonce: %w", err)
	}

	ciphertext = gcm.Seal(nil, nonce, data, nil)

	return ciphertext, nonce, nil
}

// Decrypt opens AES-GCM cipherText produced by Encrypt.
func Decrypt(cipherText, key, nonce []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		SharedLogger.Error("failed to create AES cipher: %v", err)

		return nil, fmt.Errorf("failed to create AES cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		SharedLogger.Error("failed to create GCM: %v", err)

		return nil, fmt.Errorf("failed to create GCM: %w", err)
	}
	// gcm.Open panics on a wrong-size nonce; reject it as an error instead.
	if len(nonce) != gcm.NonceSize() {
		SharedLogger.Error("failed to decrypt data: %v", errBadNonceLength)

		return nil, fmt.Errorf("failed to decrypt data: %w", errBadNonceLength)
	}

	plaintext, err := gcm.Open(nil, nonce, cipherText, nil)
	if err != nil {
		SharedLogger.Error("failed to decrypt data: %v", err)

		return nil, fmt.Errorf("failed to decrypt data: %w", err)
	}

	return plaintext, nil
}

// sizeError wraps sentinel with the expected and actual lengths, e.g.
// "invalid public key size: expected 32, got 5".
func sizeError(sentinel error, want, got int) error {
	return fmt.Errorf("%w: expected %d, got %d", sentinel, want, got)
}

// Sign returns the Ed25519 signature of data.
func Sign(data []byte, privateKey ed25519.PrivateKey) ([]byte, error) {
	if len(privateKey) != PrivateKeySize {
		SharedLogger.Error("Invalid private key size: expected %d, got %d", PrivateKeySize, len(privateKey))

		return nil, sizeError(errInvalidPrivateKeySize, PrivateKeySize, len(privateKey))
	}

	signature := ed25519.Sign(privateKey, data)
	if len(signature) != SignatureSize {
		SharedLogger.Error("Invalid signature size: expected %d, got %d", SignatureSize, len(signature))

		return nil, sizeError(errInvalidSignatureSize, SignatureSize, len(signature))
	}

	SharedLogger.Info("Data signed successfully")

	return signature, nil
}

// Verify checks an Ed25519 signature. A bad signature returns false and an
// error; malformed key or signature sizes return an error.
func Verify(data, signature []byte, publicKey ed25519.PublicKey) (bool, error) {
	if len(publicKey) != ed25519.PublicKeySize {
		SharedLogger.Error("Invalid public key size: expected %d, got %d", ed25519.PublicKeySize, len(publicKey))

		return false, sizeError(errInvalidPublicKeySize, ed25519.PublicKeySize, len(publicKey))
	}

	if len(signature) != SignatureSize {
		SharedLogger.Error("Invalid signature size: expected %d, got %d", SignatureSize, len(signature))

		return false, sizeError(errInvalidSignatureSize, SignatureSize, len(signature))
	}

	valid := ed25519.Verify(publicKey, data, signature)
	if !valid {
		SharedLogger.Error("Signature verification failed")

		return false, errSignatureInvalid
	}

	SharedLogger.Info("Signature verified successfully")

	return true, nil
}

// GenerateFingerprint returns a short hex fingerprint (the first
// FingerprintLength bytes of SHA-256) of an Ed25519 public key.
func GenerateFingerprint(publicKey ed25519.PublicKey) (string, error) {
	if len(publicKey) != PublicKeySize {
		SharedLogger.Error("Invalid public key size: expected %d, got %d", PublicKeySize, len(publicKey))

		return "", sizeError(errInvalidPublicKeySize, PublicKeySize, len(publicKey))
	}

	hash := sha256.Sum256(publicKey)
	fingerprint := hex.EncodeToString(hash[:FingerprintLength])

	return fingerprint, nil
}

// LoadKeyFromFile reads a PrivateKeySize-byte key from the start of filename.
// Files shorter than that are rejected rather than zero-padded.
func LoadKeyFromFile(filename string) ([]byte, error) {
	// #nosec G304
	file, err := os.Open(filename)
	if err != nil {
		SharedLogger.Error("Failed to open key file: %v", err)

		return nil, fmt.Errorf("failed to open key file: %w", err)
	}
	defer logClose(file, filename)

	key := make([]byte, PrivateKeySize)

	n, err := io.ReadFull(file, key)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		SharedLogger.Error("Invalid key size: expected %d, got %d", PrivateKeySize, n)

		return nil, fmt.Errorf("%w: expected %d, got %d", errInvalidKeySize, PrivateKeySize, n)
	}

	if err != nil {
		SharedLogger.Error("Failed to read key from file: %v", err)

		return nil, fmt.Errorf("failed to read key from file: %w", err)
	}

	return key, nil
}
