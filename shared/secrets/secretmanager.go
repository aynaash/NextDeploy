package secrets

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/envstore"
)

const (
	// defaultAppName is used when neither the config nor the environment names
	// the app.
	defaultAppName = "default"
	// appNameEnv overrides the app name when no nextdeploy.yml is present.
	appNameEnv = "NEXTDEPLOY_APP_NAME"
	// defaultEnvFile is loaded automatically when no config was provided.
	defaultEnvFile = ".env"
)

// logger returns the package logger. shared.PackageLogger builds a fresh,
// stateless logger on stderr, so creating one per call produces the same output
// as a shared instance without a mutable package-level variable.
func logger() *shared.Logger {
	return shared.PackageLogger("Secrets::", "🔐 Secrets Manager::")
}

// SecretManager holds an app's secrets in memory and encrypts them with a key
// derived from the per-app master key.
type SecretManager struct {
	keyPath  string
	envFile  string
	cfg      *config.NextDeployConfig
	secrets  map[string]*Secret
	keyCache map[string][]byte
	manager  *providerManager
	mu       sync.RWMutex
}

// CurrentEncryptionAlg identifies the encryption scheme stored in Secret.Alg.
const CurrentEncryptionAlg = "aes-256-gcm-v1"

// Secret represents a stored secret value and its encryption metadata.
type Secret struct {
	Value       string `json:"value"`
	Version     int    `json:"version"`
	CreatedAt   int64  `json:"created_at"`
	ModifiedAt  int64  `json:"modified_at"`
	IsEncrypted bool   `json:"is_encrypted"`
	Alg         string `json:"alg,omitempty"`
	Salt        string `json:"salt,omitempty"`
	IV          string `json:"iv,omitempty"`
}

type providerManager struct {
	providers map[string]SecretProvider
}

// SecretStore reads and writes secrets in an external backend.
type SecretStore interface {
	GetSecret(key string) (string, error)
	SetSecret(key, value string) error
	DeleteSecret(key string) error
	ListSecrets() ([]string, error)
}

// SecretCrypto encrypts secret data and manages the keys used for it.
type SecretCrypto interface {
	Encrypt(data []byte, key string) ([]byte, error)
	Decrypt(data []byte, key string) ([]byte, error)
	GenerateMasterKey() (string, error)
	DeriveKey(key string) ([]byte, error)
}

// SecretProvider is an external secret backend such as Doppler.
type SecretProvider interface {
	SecretStore
	SecretCrypto
	ValidateSecretFormat(secret string) error
}

// Option configures a SecretManager in NewSecretManager.
type Option func(*SecretManager)

// WithConfig sets the NextDeploy config the manager reads the app name from.
func WithConfig(cfg *config.NextDeployConfig) Option {
	return func(secretMgr *SecretManager) {
		secretMgr.cfg = cfg
	}
}

// WithKeyPath sets the key directory. An empty path selects
// ~/.nextdeploy/<app>.
func WithKeyPath(path string) Option {
	return func(secretMgr *SecretManager) {
		if path != "" {
			secretMgr.keyPath = path

			return
		}

		homedir, err := os.UserHomeDir()
		if err != nil {
			logger().Error("Failed to get home directory: %v", err)

			return
		}

		secretMgr.keyPath = filepath.Join(homedir, ".nextdeploy", secretMgr.GetAppName())
	}
}

// WithProvider registers an external secret provider under name.
func WithProvider(name string, provider SecretProvider) Option {
	return func(secretMgr *SecretManager) {
		secretMgr.ensureProviderManager()
		secretMgr.manager.providers[name] = provider
	}
}

// WithEnvFile configures a dotenv file path to load when initializing SecretManager.
func WithEnvFile(path string) Option {
	return func(secretMgr *SecretManager) {
		secretMgr.envFile = path
	}
}

// NewSecretManager creates and initializes a SecretManager with the given options.
func NewSecretManager(opts ...Option) (*SecretManager, error) {
	secretMgr := &SecretManager{
		keyPath:  "",
		envFile:  "",
		cfg:      nil,
		secrets:  make(map[string]*Secret),
		keyCache: make(map[string][]byte),
		manager:  nil,
		mu:       sync.RWMutex{},
	}

	for _, opt := range opts {
		opt(secretMgr)
	}

	noConfigProvided := secretMgr.cfg == nil
	if noConfigProvided {
		err := secretMgr.loadOrDefaultConfig()
		if err != nil {
			return nil, err
		}
	}

	// An explicit env file must load; the implicit ./.env is best effort and
	// only consulted when no config was provided.
	switch {
	case secretMgr.envFile != "":
		err := secretMgr.LoadEnvFile(secretMgr.envFile)
		if err != nil {
			return nil, err
		}
	case noConfigProvided:
		secretMgr.loadDefaultEnvFile()
	default:
		// A config was provided and no env file was requested: nothing to load.
	}

	return secretMgr, nil
}

// LoadEnvFile reads key/value pairs from a dotenv file and loads valid keys
// into the SecretManager without overwriting existing entries.
func (sm *SecretManager) LoadEnvFile(path string) error {
	envData, err := envstore.ReadEnvFile(path)
	if err != nil {
		return fmt.Errorf("read env file %s: %w", path, err)
	}

	sm.mu.Lock()
	defer sm.mu.Unlock()

	nowSec := time.Now().Unix()

	for name, value := range envData {
		nameErr := ValidateSecretName(name)
		if nameErr != nil {
			continue
		}

		if _, exists := sm.secrets[name]; exists {
			continue
		}

		sm.secrets[name] = newSecret(value, nowSec, false)
	}

	return nil
}

// loadDefaultEnvFile loads ./.env when it exists. Failures are logged, not
// returned, because the file is an optional source.
func (sm *SecretManager) loadDefaultEnvFile() {
	if !fileExists(defaultEnvFile) {
		return
	}

	err := sm.LoadEnvFile(defaultEnvFile)
	if err != nil {
		logger().Warn("Failed to load .env file: %v", err)
	}
}

// loadOrDefaultConfig loads nextdeploy.yml from the working directory, or
// falls back to a config naming the app from NEXTDEPLOY_APP_NAME.
func (sm *SecretManager) loadOrDefaultConfig() error {
	if fileExists(config.ConfigFile) {
		cfg, loadErr := config.Load()
		if loadErr != nil {
			return fmt.Errorf("%w: %w", ErrConfigNotFound, loadErr)
		}

		sm.cfg = cfg

		return nil
	}

	appName := os.Getenv(appNameEnv)
	if appName == "" {
		appName = defaultAppName
	}

	cfg := new(config.NextDeployConfig)
	cfg.App.Name = appName
	sm.cfg = cfg

	return nil
}

func (sm *SecretManager) ensureProviderManager() {
	if sm.manager == nil {
		sm.manager = &providerManager{
			providers: make(map[string]SecretProvider),
		}
	}
}

// fileExists reports whether path can be stat'ed.
func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}
