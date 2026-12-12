// Package credstore stores cloud-provider credentials at rest, encrypted with
// a per-machine master key.
//
// Design follows the same headless-friendly pattern as shared/secrets:
// Linux/macOS uses a 0600 file in $HOME (works over SSH, in CI, in containers
// with no graphical session); Windows uses the Credential Manager via go-keyring.
//
// Storage layout (Linux/macOS):
//
//	~/.nextdeploy/credstore/master.key      # 32-byte random AES-256 key, mode 0600
//	~/.nextdeploy/credstore/<provider>.enc  # AES-GCM(payload), mode 0600
//
// Each provider entry is a JSON map of credential field → value, encrypted as a
// single blob. Adding/removing fields is a re-encrypt of the whole entry.
//
// All values returned by Load are auto-registered with the sensitive package
// so log redaction kicks in without callers having to remember.
package credstore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/zalando/go-keyring"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	keyringService = "nextdeploy-credstore"
	keyringMaster  = "master.key"
	dirName        = "credstore"
	masterFileName = "master.key"
	entryExt       = ".enc"
	goosWindows    = "windows"

	// masterKeyLen is the AES-256 key size in bytes.
	masterKeyLen = 32
	// storeDirPerm and storeFilePerm keep credentials owner-only.
	storeDirPerm  = 0o700
	storeFilePerm = 0o600
)

var validProviderName = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ErrNotFound signals that no entry exists for the requested provider.
var ErrNotFound = errors.New("credstore: entry not found")

var (
	errProviderRequired = errors.New("provider is required")
	errInvalidProvider  = errors.New("invalid provider name")
	errMasterKeyLength  = errors.New("master key has wrong length")
	errCiphertextShort  = errors.New("ciphertext too short")
)

// Load returns the decrypted credentials for provider, or ErrNotFound.
// Every field value is registered with the sensitive scrubber before return.
func Load(provider string) (map[string]string, error) {
	key, err := loadMasterKey()
	if err != nil {
		return nil, err
	}

	path, err := entryPath(provider)
	if err != nil {
		return nil, err
	}

	cipherBytes, err := os.ReadFile(path) // #nosec G304 -- path is derived from $HOME
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("read entry: %w", err)
	}

	plain, err := decrypt(cipherBytes, key)
	if err != nil {
		return nil, fmt.Errorf("decrypt entry: %w", err)
	}

	out := map[string]string{}

	err = json.Unmarshal(plain, &out)
	if err != nil {
		return nil, fmt.Errorf("parse entry: %w", err)
	}

	for _, value := range out {
		sensitive.RegisterCredential(value)
	}

	return out, nil
}

// Save encrypts and writes the credentials for provider, replacing any existing
// entry. Field values are auto-registered with the sensitive scrubber.
func Save(provider string, fields map[string]string) error {
	key, err := loadOrCreateMasterKey()
	if err != nil {
		return err
	}

	plain, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	cipherBytes, err := encrypt(plain, key)
	if err != nil {
		return fmt.Errorf("encrypt: %w", err)
	}

	path, err := entryPath(provider)
	if err != nil {
		return err
	}

	err = os.MkdirAll(filepath.Dir(path), storeDirPerm)
	if err != nil {
		return fmt.Errorf("create dir: %w", err)
	}

	err = writeFile0600(path, cipherBytes)
	if err != nil {
		return err
	}

	for _, value := range fields {
		sensitive.RegisterCredential(value)
	}

	return nil
}

// Delete removes the entry for provider. Returns nil if the entry did not exist.
func Delete(provider string) error {
	path, err := entryPath(provider)
	if err != nil {
		return err
	}

	err = os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove entry: %w", err)
	}

	return nil
}

// List returns the provider names that have stored entries.
func List() ([]string, error) {
	dir, err := credstoreDir()
	if err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("read dir: %w", err)
	}

	var out []string

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || filepath.Ext(name) != entryExt {
			continue
		}

		out = append(out, strings.TrimSuffix(name, entryExt))
	}

	return out, nil
}

// ── internals ────────────────────────────────────────────────────────────────.

func credstoreDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home: %w", err)
	}

	return filepath.Join(home, ".nextdeploy", dirName), nil
}

func entryPath(provider string) (string, error) {
	if provider == "" {
		return "", errProviderRequired
	}

	if !validProviderName.MatchString(provider) || strings.Contains(provider, "..") || provider == "." {
		return "", fmt.Errorf("%w %q: must match ^[a-zA-Z0-9._-]+$ without path traversal", errInvalidProvider, provider)
	}

	dir, err := credstoreDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, provider+entryExt), nil
}

// loadMasterKey returns an existing master key, or ErrNotFound if none exists.
// On Linux/macOS the key is a file in $HOME; on Windows it's a keyring entry.
func loadMasterKey() ([]byte, error) {
	if runtime.GOOS == goosWindows {
		secret, err := keyring.Get(keyringService, keyringMaster)
		if err != nil {
			if errors.Is(err, keyring.ErrNotFound) {
				return nil, ErrNotFound
			}

			return nil, fmt.Errorf("keyring get: %w", err)
		}

		return []byte(secret), nil
	}

	dir, err := credstoreDir()
	if err != nil {
		return nil, err
	}

	keyPath := filepath.Join(dir, masterFileName)

	keyBytes, err := os.ReadFile(keyPath) // #nosec G304
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}

		return nil, fmt.Errorf("read master key: %w", err)
	}

	if len(keyBytes) != masterKeyLen {
		return nil, fmt.Errorf("%w: %d (want %d)", errMasterKeyLength, len(keyBytes), masterKeyLen)
	}

	return keyBytes, nil
}

// loadOrCreateMasterKey loads an existing key or generates a new one.
func loadOrCreateMasterKey() ([]byte, error) {
	key, err := loadMasterKey()
	if err == nil {
		return key, nil
	}

	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	newKey := make([]byte, masterKeyLen)

	_, err = io.ReadFull(rand.Reader, newKey)
	if err != nil {
		return nil, fmt.Errorf("generate master key: %w", err)
	}

	if runtime.GOOS == goosWindows {
		err = keyring.Set(keyringService, keyringMaster, string(newKey))
		if err != nil {
			return nil, fmt.Errorf("keyring set: %w", err)
		}

		return newKey, nil
	}

	err = storeMasterKey(newKey)
	if err != nil {
		return nil, err
	}

	return newKey, nil
}

// storeMasterKey writes a new master key file under the credstore dir.
func storeMasterKey(key []byte) error {
	dir, err := credstoreDir()
	if err != nil {
		return err
	}

	err = os.MkdirAll(dir, storeDirPerm)
	if err != nil {
		return fmt.Errorf("create credstore dir: %w", err)
	}

	return writeFile0600(filepath.Join(dir, masterFileName), key)
}

// newGCM builds the AES-GCM AEAD for key.
func newGCM(key []byte) (cipher.AEAD, error) {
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

func encrypt(plain, key []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, gcm.NonceSize())

	_, err = io.ReadFull(rand.Reader, nonce)
	if err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	return gcm.Seal(nonce, nonce, plain, nil), nil
}

func decrypt(blob, key []byte) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}

	if len(blob) < gcm.NonceSize() {
		return nil, errCiphertextShort
	}

	nonce, ct := blob[:gcm.NonceSize()], blob[gcm.NonceSize():]

	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}

	return plain, nil
}

// writeFile0600 writes data atomically via a temp file in the same dir, then
// renames into place — guarantees the target either exists fully or not at all.
func writeFile0600(path string, data []byte) error {
	dir := filepath.Dir(path)

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}

	_, err = tmp.Write(data)
	if err != nil {
		return abandonTemp(tmp, fmt.Errorf("write temp: %w", err))
	}

	err = tmp.Chmod(storeFilePerm)
	if err != nil {
		return abandonTemp(tmp, fmt.Errorf("chmod temp: %w", err))
	}

	err = tmp.Close()
	if err != nil {
		return abandonTemp(tmp, fmt.Errorf("close temp: %w", err))
	}

	err = os.Rename(tmp.Name(), path)
	if err != nil {
		return abandonTemp(tmp, fmt.Errorf("rename: %w", err))
	}

	return nil
}

// abandonTemp closes (if still open) and removes a temp file after a failed
// atomic write. Cleanup failures are joined to cause rather than dropped.
func abandonTemp(tmp *os.File, cause error) error {
	closeErr := tmp.Close()
	if errors.Is(closeErr, os.ErrClosed) {
		closeErr = nil
	}

	if closeErr != nil {
		closeErr = fmt.Errorf("close abandoned temp: %w", closeErr)
	}

	removeErr := os.Remove(tmp.Name())
	if removeErr != nil {
		removeErr = fmt.Errorf("remove abandoned temp: %w", removeErr)
	}

	return errors.Join(cause, closeErr, removeErr)
}
