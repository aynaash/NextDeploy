package secrets

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"
)

const (
	maxSecretNameLen  = 256
	minSecretValueLen = 12

	// secretFileMode keeps exported secret files readable by the owner only.
	secretFileMode os.FileMode = 0o600
)

var (
	errSecretTooShort = errors.New("secret must be at least 12 characters long")
	errConfigNotSet   = errors.New("configuration is not set")
)

// isReservedSecretName reports whether upper (an upper-cased name) is a system
// or runtime variable that a secret must never override.
func isReservedSecretName(upper string) bool {
	switch upper {
	case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "PWD", "OLDPWD", "TERM",
		"HOSTNAME", "HOST", "PORT", "IFS",
		"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT",
		"DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH", "DYLD_FRAMEWORK_PATH",
		"NODE_OPTIONS":
		return true
	default:
		return false
	}
}

// hasReservedSecretPrefix reports whether upper (an upper-cased name) uses a
// prefix reserved for NextDeploy or Doppler internals.
func hasReservedSecretPrefix(upper string) bool {
	for _, prefix := range [...]string{"ND_", "NEXTDEPLOY_", "DOPPLER_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}

	return false
}

// ValidateSecretName enforces POSIX environment identifier rules and blocks
// reserved system, runtime, and internal NextDeploy secret keys.
func ValidateSecretName(name string) error {
	if name == "" || len(name) > maxSecretNameLen {
		return fmt.Errorf("%w: name length must be between 1 and %d", ErrInvalidSecretName, maxSecretNameLen)
	}

	if !isValidSecretIdentifier(name) {
		return fmt.Errorf("%w: %q must match [A-Za-z_][A-Za-z0-9_]*", ErrInvalidSecretName, name)
	}

	upper := strings.ToUpper(name)
	if isReservedSecretName(upper) || hasReservedSecretPrefix(upper) {
		return fmt.Errorf("%w: %q", ErrReservedSecretName, name)
	}

	return nil
}

// isIdentStart reports whether c may start a POSIX identifier: [A-Za-z_].
func isIdentStart(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
}

// isIdentChar reports whether c may appear in a POSIX identifier: [A-Za-z0-9_].
func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func isValidSecretIdentifier(name string) bool {
	for i := range len(name) {
		if i == 0 && !isIdentStart(name[i]) {
			return false
		}

		if !isIdentChar(name[i]) {
			return false
		}
	}

	return true
}

// ValidateSecret validates a secret's name and minimum value length.
func (*SecretManager) ValidateSecret(name, value string) error {
	err := ValidateSecretName(name)
	if err != nil {
		return err
	}

	if len(value) < minSecretValueLen {
		return errSecretTooShort
	}

	return nil
}

// SecureCompare compares a and b in constant time.
func (*SecretManager) SecureCompare(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// RotateSecrets re-encrypts every encrypted secret with a fresh salt under the
// current platform key. Secrets that fail to rotate are logged and left as is.
func (sm *SecretManager) RotateSecrets() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	newKey, err := sm.GeneratePlatformKey()
	if err != nil {
		return err
	}

	for name, secret := range sm.secrets {
		if !secret.IsEncrypted {
			continue
		}

		rotateErr := sm.rotateSecret(name, secret, newKey)
		if rotateErr != nil {
			logger().Warn("%v", rotateErr)
		}
	}

	return nil
}

// rotateSecret decrypts secret with its cached key and re-encrypts it under
// newKey, bumping its version. The caller must hold sm.mu.
func (sm *SecretManager) rotateSecret(name string, secret *Secret, newKey string) error {
	oldKey, err := sm.getCachedKey(name)
	if err != nil {
		return fmt.Errorf("failed to get cached key for %s: %w", name, err)
	}

	decrypted, err := decryptSecretValue(secret, []byte(oldKey))
	if err != nil {
		return fmt.Errorf("failed to decrypt secret %s: %w", name, err)
	}

	sealed, err := encryptSecretValue(decrypted, []byte(newKey))
	if err != nil {
		return fmt.Errorf("failed to re-encrypt secret %s: %w", name, err)
	}

	sealed.applyTo(secret)
	secret.Version++
	secret.ModifiedAt = time.Now().Unix()
	sm.keyCache[name] = []byte(newKey)

	return nil
}

// PrepareSecretsContext checks that a config is set and that every registered
// provider accepts the secret format.
func (sm *SecretManager) PrepareSecretsContext() error {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if sm.cfg == nil {
		return errConfigNotSet
	}

	sm.ensureProviderManager()

	for _, provider := range sm.manager.providers {
		err := provider.ValidateSecretFormat("")
		if err != nil {
			return fmt.Errorf("invalid secret format: %w", err)
		}
	}

	return nil
}

// newSecret returns a version-1 secret holding value, created and modified at
// nowSec (Unix seconds).
func newSecret(value string, nowSec int64, encrypted bool) *Secret {
	return &Secret{
		Value:       value,
		Version:     1,
		CreatedAt:   nowSec,
		ModifiedAt:  nowSec,
		IsEncrypted: encrypted,
		Alg:         "",
		Salt:        "",
		IV:          "",
	}
}

// SetSecret validates the secret name and stores a new plaintext secret.
func (sm *SecretManager) SetSecret(name, value string) error {
	return sm.insertSecret(name, func(nowSec int64) (*Secret, error) {
		return newSecret(value, nowSec, false), nil
	})
}

// SetEncryptedSecret validates the secret name and stores a new secret
// encrypted at rest with per-secret encryption metadata.
func (sm *SecretManager) SetEncryptedSecret(name, value string) error {
	return sm.insertSecret(name, func(nowSec int64) (*Secret, error) {
		secret := newSecret(value, nowSec, true)

		key, keyErr := sm.GeneratePlatformKey()
		if keyErr != nil {
			return nil, keyErr
		}

		sealed, encErr := encryptSecretValue([]byte(value), []byte(key))
		if encErr != nil {
			return nil, encErr
		}

		sealed.applyTo(secret)

		return secret, nil
	})
}

// insertSecret validates name and, under the lock, stores the secret build
// returns unless name is already taken. build runs with the lock held and
// only once the name is known to be free.
func (sm *SecretManager) insertSecret(name string, build func(nowSec int64) (*Secret, error)) error {
	err := ValidateSecretName(name)
	if err != nil {
		return err
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	if _, exists := sm.secrets[name]; exists {
		return ErrSecretAlreadyExists
	}

	secret, err := build(time.Now().Unix())
	if err != nil {
		return err
	}

	sm.secrets[name] = secret

	return nil
}

// GetSecret retrieves and decrypts a secret by name, falling back to the
// registered providers when the secret is not stored locally.
func (sm *SecretManager) GetSecret(name string) (string, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	secret, exists := sm.secrets[name]
	if !exists {
		value, found := sm.lookupProviders(name)
		if found {
			return value, nil
		}

		return "", ErrSecretNotFound
	}

	if !secret.IsEncrypted {
		return secret.Value, nil
	}

	key, err := sm.GeneratePlatformKey()
	if err != nil {
		return "", err
	}

	decrypted, err := decryptSecretValue(secret, []byte(key))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrDecryptionFailed, err)
	}

	return string(decrypted), nil
}

// lookupProviders returns the first value any registered provider has for
// name. The caller must hold sm.mu.
func (sm *SecretManager) lookupProviders(name string) (string, bool) {
	if sm.manager == nil {
		return "", false
	}

	for _, provider := range sm.manager.providers {
		value, err := provider.GetSecret(name)
		if err == nil {
			return value, true
		}
	}

	return "", false
}

// errNullSecret is an import entry whose value is JSON null.
var errNullSecret = errors.New("secret entry is null")

// ImportSecrets merges the secrets in a JSON file written by ExportSecrets,
// overwriting entries with the same name. The file is checked as a whole
// first: a null entry or a name SetSecret would refuse (PATH, NODE_OPTIONS,
// …) rejects the import and nothing is merged.
func (sm *SecretManager) ImportSecrets(filePath string) error {
	// #nosec G304
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("failed to read import file: %w", err)
	}

	var secrets map[string]*Secret

	err = json.Unmarshal(data, &secrets)
	if err != nil {
		return fmt.Errorf("failed to parse secrets: %w", err)
	}

	for name, secret := range secrets {
		if secret == nil {
			return fmt.Errorf("import %s: %q: %w", filePath, name, errNullSecret)
		}

		err = ValidateSecretName(name)
		if err != nil {
			return fmt.Errorf("import %s: %w", filePath, err)
		}
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	maps.Copy(sm.secrets, secrets)

	return nil
}

// ExportSecrets writes all secrets, still encrypted, as indented JSON to
// filePath with owner-only permissions.
func (sm *SecretManager) ExportSecrets(filePath string) error {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	data, err := json.MarshalIndent(sm.secrets, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal secrets: %w", err)
	}

	err = os.WriteFile(filePath, data, secretFileMode)
	if err != nil {
		return fmt.Errorf("failed to write secrets file: %w", err)
	}

	return nil
}

// FlattenSecrets returns all secrets as a plain map[string]string,
// decrypting encrypted values in-place. Suitable for cloud injection.
func (sm *SecretManager) FlattenSecrets() map[string]string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	result := make(map[string]string, len(sm.secrets))
	for name, secret := range sm.secrets {
		if !secret.IsEncrypted {
			result[name] = secret.Value

			continue
		}

		key, err := sm.GeneratePlatformKey()
		if err != nil {
			logger().Warn("Skipping secret %s — failed to derive key: %v", name, err)

			continue
		}

		decrypted, err := decryptSecretValue(secret, []byte(key))
		if err != nil {
			logger().Warn("Skipping secret %s — decryption failed: %v", name, err)

			continue
		}

		result[name] = string(decrypted)
	}

	return result
}
