package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/pbkdf2"
)

// Encrypted file layout: salt(16) || nonce(12) || AES-256-GCM ciphertext.
// The key is derived from the password with PBKDF2-HMAC-SHA256. GCM is an
// authenticated cipher, so tampering is detected on decryption, and because
// encryption happens in-process the password never appears in any process's
// argument list (unlike the previous `openssl enc -pass pass:...` shell-out).
const (
	encSaltLen  = 16
	encNonceLen = 12
	encIter     = 600_000
	encKeyLen   = 32

	// encSuffix is appended to a file's name to name its encrypted copy.
	encSuffix = ".enc"
)

var (
	errNotEncryptedFile      = errors.New("not an encrypted file")
	errEncryptedFileTooShort = errors.New("too short to be a valid encrypted file")
)

// EncryptEnvFile encrypts every *.env file in the working directory to
// <file>.enc and returns a map from each source file to its encrypted copy.
// The map is empty when there are no .env files.
func (sm *SecretManager) EncryptEnvFile(masterKey string) (map[string]string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("failed to get current working directory: %w", err)
	}

	files, err := envFilesIn(cwd)
	if err != nil {
		return nil, fmt.Errorf("failed to find .env files: %w", err)
	}

	results := make(map[string]string, len(files))

	if len(files) == 0 {
		logger().Warn("No .env files found in the current directory")

		return results, nil
	}

	for _, file := range files {
		logger().Info("Encrypting .env file: %s", file)

		encryptedFile := file + encSuffix

		encErr := sm.encryptToFile(file, encryptedFile, masterKey)
		if encErr != nil {
			logger().Error("Failed to encrypt file %s: %v", file, encErr)

			return nil, fmt.Errorf("%w: %w", ErrEncryptionFailed, encErr)
		}

		results[file] = encryptedFile
	}

	return results, nil
}

// envFilesIn lists the *.env files directly in dir, sorted by name. It reads
// the directory instead of globbing dir/*.env, so a dir path holding glob
// characters ("app[1]") is taken literally. Directories are skipped.
func envFilesIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}

	var files []string

	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".env") {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}

	return files, nil
}

// EncryptFile encrypts filename to filename.enc using key as the password.
func (sm *SecretManager) EncryptFile(filename string, key []byte) error {
	return sm.encryptToFile(filename, filename+encSuffix, string(key))
}

// encryptToFile reads inputPath, encrypts it with AES-256-GCM (key derived from
// password via PBKDF2), and writes salt||nonce||ciphertext to outputPath (0600).
func (*SecretManager) encryptToFile(inputPath, outputPath, password string) error {
	// #nosec G304 — inputPath is an operator-selected local .env/config file.
	plaintext, err := os.ReadFile(inputPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", inputPath, err)
	}

	out, err := sealFileContents(plaintext, password)
	if err != nil {
		return err
	}

	// #nosec G703 -- outputPath is the operator-selected input path plus ".enc".
	err = os.WriteFile(outputPath, out, secretFileMode)
	if err != nil {
		return fmt.Errorf("failed to write encrypted file: %w", err)
	}

	logger().Info("Successfully encrypted file %s to %s", inputPath, outputPath)

	return nil
}

// sealFileContents encrypts plaintext under password and returns
// salt||nonce||ciphertext.
func sealFileContents(plaintext []byte, password string) ([]byte, error) {
	salt := make([]byte, encSaltLen)

	_, err := rand.Read(salt)
	if err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}

	gcm, err := newGCM(password, salt)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, encNonceLen)

	_, err = rand.Read(nonce)
	if err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	ciphertext := gcm.Seal(nil, nonce, plaintext, nil)

	out := make([]byte, 0, len(salt)+len(nonce)+len(ciphertext))
	out = append(out, salt...)
	out = append(out, nonce...)
	out = append(out, ciphertext...)

	return out, nil
}

// DecryptFile decrypts a .enc file produced by encryptToFile and returns the
// plaintext. A wrong key or any tampering surfaces as a decryption error
// (GCM authentication failure).
func (*SecretManager) DecryptFile(filename string, key []byte) (string, error) {
	if !strings.HasSuffix(filename, encSuffix) {
		return "", fmt.Errorf("file %s is %w", filename, errNotEncryptedFile)
	}

	// #nosec G304 — filename is an operator-selected local encrypted file.
	data, err := os.ReadFile(filename)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", filename, err)
	}

	if len(data) < encSaltLen+encNonceLen {
		return "", fmt.Errorf("file %s is %w", filename, errEncryptedFileTooShort)
	}

	salt := data[:encSaltLen]
	nonce := data[encSaltLen : encSaltLen+encNonceLen]
	ciphertext := data[encSaltLen+encNonceLen:]

	gcm, err := newGCM(string(key), salt)
	if err != nil {
		return "", err
	}

	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", fmt.Errorf("decrypt %s (wrong key or corrupted/tampered file): %w", filename, err)
	}

	logger().Info("Successfully decrypted file %s", filename)

	return string(plaintext), nil
}

// newGCM derives a 32-byte key from password+salt via PBKDF2-SHA256 and returns
// an AES-256-GCM AEAD.
func newGCM(password string, salt []byte) (cipher.AEAD, error) {
	key := pbkdf2.Key([]byte(password), salt, encIter, encKeyLen, sha256.New)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("gcm: %w", err)
	}

	return gcm, nil
}
