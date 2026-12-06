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

const (
	KeyIDLength       = 32
	NonceSize         = 12
	SignatureSize     = ed25519.SignatureSize  // 64 bytes.
	PublicKeySize     = ed25519.PublicKeySize  // 32 bytes.
	PrivateKeySize    = ed25519.PrivateKeySize // 64 bytes.
	SharedKeySize     = 32
	FingerprintLength = 16
)

type ECCSignature struct {
	R *big.Int
	S *big.Int
}

var SharedLogger = PackageLogger("shared", "🔗 SHARED")

type KeyPair struct {
	ECDHPrivate *ecdh.PrivateKey
	ECDHPublic  *ecdh.PublicKey
	SignPrivate ed25519.PrivateKey
	SignPublic  ed25519.PublicKey
	ECDSAKey    *ecdsa.PrivateKey
	KeyID       string
}

func SignMessage(msg AgentMessage, privateKey *ecdsa.PrivateKey) (AgentMessage, error) {
	msgToSign := msg
	msgToSign.Signature = ""

	jsonData, err := json.Marshal(msgToSign)
	if err != nil {
		return AgentMessage{}, err
	}

	hash := sha256.Sum256(jsonData)

	r, s, err := ecdsa.Sign(rand.Reader, privateKey, hash[:])
	if err != nil {
		return AgentMessage{}, err
	}

	signature, err := asn1.Marshal(ECCSignature{R: r, S: s})
	if err != nil {
		return AgentMessage{}, err
	}

	msg.Signature = string(signature)

	return msg, nil
}

func VerifyMessageSignature(msg AgentMessage) bool {
	if msg.Signature == "" {
		return false
	}

	publicKey := getAgentPublicKey(msg.AgentID)
	if publicKey == nil {
		return false
	}

	msgToVerify := msg
	msgToVerify.Signature = ""

	jsonData, err := json.Marshal(msgToVerify)
	if err != nil {
		return false
	}

	hash := sha256.Sum256(jsonData)

	var sig ECCSignature
	if _, err := asn1.Unmarshal([]byte(msg.Signature), &sig); err != nil {
		return false
	}

	return ecdsa.Verify(publicKey, hash[:], sig.R, sig.S)
}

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

		return nil, errors.New("failed to get ECDH public key")
	}

	KeyID := make([]byte, KeyIDLength)
	if _, err := io.ReadFull(rand.Reader, KeyID); err != nil {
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
		KeyID:       hex.EncodeToString(KeyID),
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
		return errors.New("crypto health check failed: ECDH shared keys do not match")
	}

	return verifyCryptoProbe(kpA, sharedA, sharedB)
}

func verifyCryptoProbe(kp *KeyPair, encKey, decKey []byte) error {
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
		return errors.New("crypto health check failed: decrypted payload mismatch")
	}

	sig, err := Sign(probe, kp.SignPrivate)
	if err != nil {
		return fmt.Errorf("crypto health check sign: %w", err)
	}

	ok, err := Verify(probe, sig, kp.SignPublic)
	if err != nil {
		return fmt.Errorf("crypto health check verify: %w", err)
	}

	if !ok {
		return errors.New("crypto health check failed: signature verification returned false")
	}

	return nil
}

func getAgentPublicKey(agentID string) *ecdsa.PublicKey {
	SharedLogger.Warn("getAgentPublicKey is not implemented, returning nil")

	return nil
}

func DeriveSharedKey(privateKey *ecdh.PrivateKey, publicKey *ecdh.PublicKey) ([]byte, error) {
	if privateKey == nil || publicKey == nil {
		SharedLogger.Error("Private key or public key is nil")

		return nil, errors.New("private key or public key is nil")
	}

	sharedKey, err := privateKey.ECDH(publicKey)
	if err != nil {
		SharedLogger.Error("Failed to derive shared key: %v", err)

		return nil, fmt.Errorf("failed to derive shared key: %w", err)
	}

	hashedKey := sha256.Sum256(sharedKey)

	return hashedKey[:SharedKeySize], nil
}

func Encrypt(data, key []byte) ([]byte, []byte, error) {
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

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		SharedLogger.Error("Failed to generate nonce: %v", err)

		return nil, nil, fmt.Errorf("failed to generate nonce: %w", err)
	}

	ciphertext := gcm.Seal(nil, nonce, data, nil)

	return ciphertext, nonce, nil
}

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

	plaintext, err := gcm.Open(nil, nonce, cipherText, nil)
	if err != nil {
		SharedLogger.Error("failed to decrypt data: %v", err)

		return nil, fmt.Errorf("failed to decrypt data: %w", err)
	}

	return plaintext, nil
}

func Sign(data []byte, privateKey ed25519.PrivateKey) ([]byte, error) {
	if len(privateKey) != PrivateKeySize {
		SharedLogger.Error("Invalid private key size: expected %d, got %d", PrivateKeySize, len(privateKey))

		return nil, fmt.Errorf("invalid private key size: expected %d, got %d", PrivateKeySize, len(privateKey))
	}

	signature := ed25519.Sign(privateKey, data)
	if len(signature) != SignatureSize {
		SharedLogger.Error("Invalid signature size: expected %d, got %d", SignatureSize, len(signature))

		return nil, fmt.Errorf("invalid signature size: expected %d, got %d", SignatureSize, len(signature))
	}

	SharedLogger.Info("Data signed successfully")

	return signature, nil
}

func Verify(data, signature []byte, publicKey ed25519.PublicKey) (bool, error) {
	if len(publicKey) != ed25519.PublicKeySize {
		SharedLogger.Error("Invalid public key size: expected %d, got %d", ed25519.PublicKeySize, len(publicKey))

		return false, fmt.Errorf("invalid public key size: expected %d, got %d", ed25519.PublicKeySize, len(publicKey))
	}

	if len(signature) != SignatureSize {
		SharedLogger.Error("Invalid signature size: expected %d, got %d", SignatureSize, len(signature))

		return false, fmt.Errorf("invalid signature size: expected %d, got %d", SignatureSize, len(signature))
	}

	valid := ed25519.Verify(publicKey, data, signature)
	if !valid {
		SharedLogger.Error("Signature verification failed")

		return false, errors.New("signature verification failed")
	}

	SharedLogger.Info("Signature verified successfully")

	return true, nil
}

func GenerateFingerprint(publicKey ed25519.PublicKey) (string, error) {
	if len(publicKey) != PublicKeySize {
		SharedLogger.Error("Invalid public key size: expected %d, got %d", PublicKeySize, len(publicKey))

		return "", fmt.Errorf("invalid public key size: expected %d, got %d", PublicKeySize, len(publicKey))
	}

	hash := sha256.Sum256(publicKey)
	fingerprint := hex.EncodeToString(hash[:FingerprintLength])

	return fingerprint, nil
}

func LoadKeyFromFile(filename string) ([]byte, error) {
	// #nosec G304
	file, err := os.Open(filename)
	if err != nil {
		SharedLogger.Error("Failed to open key file: %v", err)

		return nil, fmt.Errorf("failed to open key file: %w", err)
	}
	defer file.Close()

	key := make([]byte, PrivateKeySize)

	_, err = file.Read(key)
	if err != nil {
		SharedLogger.Error("Failed to read key from file: %v", err)

		return nil, fmt.Errorf("failed to read key from file: %w", err)
	}

	if len(key) != PrivateKeySize {
		SharedLogger.Error("Invalid key size: expected %d, got %d", PrivateKeySize, len(key))

		return nil, fmt.Errorf("invalid key size: expected %d, got %d", PrivateKeySize, len(key))
	}

	return key, nil
}
