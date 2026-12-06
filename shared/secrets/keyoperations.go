package secrets

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"

	"github.com/zalando/go-keyring"
)

const (
	goosLinux   = "linux"
	goosDarwin  = "darwin"
	goosWindows = "windows"

	// masterKeyLen is the size of a generated master key (AES-256).
	masterKeyLen = 32
	// masterKeyFile is the master key's file name under ~/.nextdeploy/<app>.
	masterKeyFile = "master.key"
	// keyringUser is the keyring account the master key is stored under on
	// Windows; the service is the app name.
	keyringUser = "master_key"

	keyDirMode  os.FileMode = 0o700
	keyFileMode os.FileMode = 0o600

	unixKeySalt    = "linux-mac-salt"
	windowsKeySalt = "windows-salt"
)

var (
	errAppNameNotSet  = errors.New("invalid configuration: app name not set")
	errEmptyMasterKey = errors.New("empty master key")
)

func (sm *SecretManager) getCachedKey(name string) (string, error) {
	if key, exists := sm.keyCache[name]; exists {
		return string(key), nil
	}

	key, err := sm.GeneratePlatformKey()
	if err != nil {
		return "", err
	}

	sm.keyCache[name] = []byte(key)

	return key, nil
}

// GenerateMasterKey returns a new random 32-byte master key.
func (*SecretManager) GenerateMasterKey() ([]byte, error) {
	key := make([]byte, masterKeyLen)

	_, err := rand.Read(key)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyGenerationFailed, err)
	}

	return key, nil
}

// GenerateWindowsKey returns a new random master key as a string.
func (sm *SecretManager) GenerateWindowsKey() (string, error) {
	key, err := sm.GenerateMasterKey()
	if err != nil {
		return "", fmt.Errorf("failed to generate master key for Windows: %w", err)
	}

	return string(key), nil
}

// GeneratePlatformKey derives the secret-encryption key for this OS from the
// app's master key, creating the master key on first use.
func (sm *SecretManager) GeneratePlatformKey() (string, error) {
	return sm.platformKeyFor(runtime.GOOS)
}

// platformKeyFor derives the secret-encryption key for goos.
func (sm *SecretManager) platformKeyFor(goos string) (string, error) {
	switch goos {
	case goosLinux, goosDarwin:
		return sm.derivePlatformKey(goos, unixKeySalt)
	case goosWindows:
		return sm.derivePlatformKey(goos, windowsKeySalt)
	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupportedPlatform, goos)
	}
}

func (sm *SecretManager) derivePlatformKey(goos, salt string) (string, error) {
	masterkey, err := sm.getOrCreateMasterKey(goos)
	if err != nil {
		return "", fmt.Errorf("failed to get or create master key: %w", err)
	}

	h := sha256.Sum256(append(masterkey, []byte(salt)...))

	return string(h[:]), nil
}

func (sm *SecretManager) getOrCreateMasterKey(goos string) ([]byte, error) {
	key, err := sm.loadMasterKey(goos)
	if err == nil {
		return key, nil
	}

	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, keyring.ErrNotFound) {
		return nil, fmt.Errorf("failed to load master key: %w", err)
	}

	newKey, err := sm.GenerateMasterKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate new master key: %w", err)
	}

	err = sm.storeMasterKey(goos, newKey)
	if err != nil {
		return nil, fmt.Errorf("failed to store master key: %w", err)
	}

	return newKey, nil
}

func (sm *SecretManager) loadMasterKey(goos string) ([]byte, error) {
	switch goos {
	case goosLinux, goosDarwin:
		return sm.loadUnixKey()
	case goosWindows:
		return sm.loadWindowsKey()
	default:
		return nil, ErrUnsupportedPlatform
	}
}

func (sm *SecretManager) storeMasterKey(goos string, key []byte) error {
	switch goos {
	case goosLinux, goosDarwin:
		return sm.storeUnixKey(key)
	case goosWindows:
		return sm.storeWindowsKey(key)
	default:
		return ErrUnsupportedPlatform
	}
}

// appName returns the configured app name, or errAppNameNotSet.
func (sm *SecretManager) appName() (string, error) {
	if sm.cfg == nil || sm.cfg.App.Name == "" {
		return "", errAppNameNotSet
	}

	return sm.cfg.App.Name, nil
}

// appKeyDir returns ~/.nextdeploy/<app>, the directory holding the master key.
func (sm *SecretManager) appKeyDir() (string, error) {
	name, err := sm.appName()
	if err != nil {
		return "", err
	}

	homedir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}

	return filepath.Join(homedir, ".nextdeploy", name), nil
}

// writeKeyFile writes key to appDir/master.key with owner-only permissions,
// creating appDir if needed.
func writeKeyFile(appDir string, key []byte) error {
	err := os.MkdirAll(appDir, keyDirMode)
	if err != nil {
		return fmt.Errorf("failed to create app directory: %w", err)
	}

	keyPath := filepath.Join(appDir, masterKeyFile)

	err = os.WriteFile(keyPath, key, keyFileMode)
	if err != nil {
		return fmt.Errorf("failed to write master key to file: %w", err)
	}

	return nil
}

func (sm *SecretManager) storeUnixKey(key []byte) error {
	appDir, err := sm.appKeyDir()
	if err != nil {
		return err
	}

	return writeKeyFile(appDir, key)
}

// IsKeyExist reports whether the app's master key exists on this OS.
func (sm *SecretManager) IsKeyExist() bool {
	return sm.isKeyExistFor(runtime.GOOS)
}

func (sm *SecretManager) isKeyExistFor(goos string) bool {
	switch goos {
	case goosLinux, goosDarwin:
		return sm.isUnixKeyExist()
	case goosWindows:
		return sm.isWindowsKeyExist()
	default:
		return false
	}
}

func (sm *SecretManager) isWindowsKeyExist() bool {
	name, err := sm.appName()
	if err != nil {
		logger().Error("Invalid configuration: app name not set")

		return false
	}

	_, err = keyring.Get(name, keyringUser)

	return err == nil
}

func (sm *SecretManager) isUnixKeyExist() bool {
	appDir, err := sm.appKeyDir()
	if err != nil {
		if errors.Is(err, errAppNameNotSet) {
			logger().Error("Invalid configuration: app name not set")
		}

		return false
	}

	info, err := os.Stat(filepath.Join(appDir, masterKeyFile))
	if err != nil {
		return false
	}

	return !info.IsDir()
}

// loadUnixKey reads the master key file, creating a new key when it does not
// exist yet.
func (sm *SecretManager) loadUnixKey() ([]byte, error) {
	appDir, err := sm.appKeyDir()
	if err != nil {
		return nil, err
	}

	keyPath := filepath.Join(appDir, masterKeyFile)

	// #nosec G304 -- keyPath is ~/.nextdeploy/<app>/master.key.
	keyData, err := os.ReadFile(keyPath)
	if err == nil {
		if len(keyData) == 0 {
			return nil, errEmptyMasterKey
		}

		return keyData, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to read key file: %w", err)
	}

	newKey, err := sm.GenerateMasterKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate master key: %w", err)
	}

	err = writeKeyFile(appDir, newKey)
	if err != nil {
		return nil, err
	}

	return newKey, nil
}

func (sm *SecretManager) storeWindowsKey(key []byte) error {
	name, err := sm.appName()
	if err != nil {
		return err
	}

	err = keyring.Set(name, keyringUser, string(key))
	if err != nil {
		return fmt.Errorf("failed to store master key in Windows keyring: %w", err)
	}

	return nil
}

func (sm *SecretManager) loadWindowsKey() ([]byte, error) {
	name, err := sm.appName()
	if err != nil {
		return nil, err
	}

	encryptedKey, err := keyring.Get(name, keyringUser)
	if err != nil {
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, fmt.Errorf("master key not in keyring: %w", err)
		}

		return nil, fmt.Errorf("failed to load master key from Windows keyring: %w", err)
	}

	return []byte(encryptedKey), nil
}

// GetKeyOsAgnosticPath returns ~/.nextdeploy/<app>/master.key, or "" when the
// home directory is unknown.
func (sm *SecretManager) GetKeyOsAgnosticPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	return filepath.Join(home, ".nextdeploy", sm.GetAppName(), masterKeyFile)
}
