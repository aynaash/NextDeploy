// Package config provides all the config state nextdeploy needs.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	sharedfs "github.com/aynaash/nextdeploy/v2/shared/fs"

	"gopkg.in/yaml.v3"
)

// Defaults for a daemon running as root under systemd. The socket lives
// inside the RuntimeDirectory that systemd creates (/run/nextdeployd/) so
// ProtectSystem=strict doesn't block writes.
const (
	rootSocketPath = "/run/nextdeployd/nextdeployd.sock"
	rootLogDir     = "/var/log/nextdeployd"
)

// Per-user locations, relative to the home directory, for a non-root daemon.
const (
	userSocketSuffix = "/.nextdeploy/daemon.sock"
	userLogSuffix    = "/.nextdeploy/log"
)

// Defaults for the remaining DaemonConfig fields.
const (
	defaultSocketMode      = "0666"
	defaultDockerSocket    = "/var/run/docker.sock"
	defaultContainerPrefix = "nextdeploy_"
	defaultLogLevel        = "info"
	defaultRateLimitRate   = 10
	defaultRateLimitBurst  = 20
)

const (
	// securitySecretBytes is the length of a generated HMAC secret.
	securitySecretBytes = 32
	// configDirMode keeps the directory holding the secret owner-only.
	configDirMode = 0o700
	// configFileMode keeps the persisted secret owner-only.
	configFileMode = 0o600
	// rootUID is the effective uid of root.
	rootUID = 0
)

// LoadConfig returns the daemon configuration: the defaults, overlaid with
// the JSON at filePath when that file exists. A missing file is not an error.
func LoadConfig(filePath string) (*wire.DaemonConfig, error) {
	socketPath, logDir := defaultPaths(os.Geteuid(), os.UserHomeDir)
	cfg := defaultDaemonConfig(socketPath, logDir)

	if filePath == "" {
		return cfg, nil
	}

	err := overlayConfigFile(filePath, cfg)
	if err != nil {
		return nil, err
	}

	// A daemon run by hand restarts itself with --config=<ConfigPath>; left
	// empty, the replacement loads defaults and makes a new, unsaved secret.
	// Set after the overlay so the path actually loaded wins over the file.
	cfg.ConfigPath = filePath

	return cfg, nil
}

// defaultPaths picks the socket path and log directory: system locations for
// root, the user's ~/.nextdeploy otherwise. If the home directory cannot be
// found a non-root daemon falls back to the system locations.
func defaultPaths(euid int, homeDir func() (string, error)) (socketPath, logDir string) {
	if euid == rootUID {
		return rootSocketPath, rootLogDir
	}

	home, err := homeDir()
	if err != nil {
		return rootSocketPath, rootLogDir
	}

	return home + userSocketSuffix, home + userLogSuffix
}

// defaultDaemonConfig returns the built-in configuration.
func defaultDaemonConfig(socketPath, logDir string) *wire.DaemonConfig {
	return &wire.DaemonConfig{
		SocketPath:      socketPath,
		SocketMode:      defaultSocketMode,
		DockerSocket:    defaultDockerSocket,
		ContainerPrefix: defaultContainerPrefix,
		LogLevel:        defaultLogLevel,
		LogDir:          logDir,
		ConfigPath:      "",
		SecuritySecret:  "",
		IPWhitelist:     nil,
		RateLimitRate:   defaultRateLimitRate,
		RateLimitBurst:  defaultRateLimitBurst,
		TLSCertFile:     "",
		TLSKeyFile:      "",
		TLSCAFile:       "",
		TCPListenAddr:   "",
	}
}

// overlayConfigFile decodes the JSON file at path over cfg, so fields the
// file omits keep their defaults. A missing file leaves cfg unchanged.
func overlayConfigFile(path string, cfg *wire.DaemonConfig) (err error) {
	// #nosec G304 -- the path is the operator's own daemon config file.
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open daemon config %s: %w", path, err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close daemon config %s: %w", path, closeErr))
		}
	}()

	err = json.NewDecoder(file).Decode(cfg)
	if err != nil {
		return fmt.Errorf("decode daemon config %s: %w", path, err)
	}

	return nil
}

// EnsureSecuritySecret guarantees the daemon has a non-empty HMAC secret.
// If cfg.SecuritySecret is empty it generates a cryptographically random
// 32-byte secret, sets it on cfg, and persists the full config to configPath
// (mode 0600) so the local CLI client — which reads the same file — signs with
// a matching secret. This MUST only be called from the daemon startup path,
// never from the client, so the client never invents its own secret.
//
// Returns true when a new secret was generated.
func EnsureSecuritySecret(configPath string, cfg *wire.DaemonConfig) (bool, error) {
	if cfg.SecuritySecret != "" {
		return false, nil
	}

	buf := make([]byte, securitySecretBytes)

	_, err := rand.Read(buf)
	if err != nil {
		return false, fmt.Errorf("generate security secret: %w", err)
	}

	cfg.SecuritySecret = hex.EncodeToString(buf)

	if configPath == "" {
		// No file to persist to; the in-memory secret still secures this run.
		return true, nil
	}

	return true, persistConfig(configPath, cfg)
}

// persistConfig writes cfg as indented JSON to configPath, owner-only. The
// write is atomic: the file holds the daemon secret, and a truncated one
// leaves the CLI unable to talk to the daemon.
func persistConfig(configPath string, cfg *wire.DaemonConfig) error {
	err := os.MkdirAll(filepath.Dir(configPath), configDirMode)
	if err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	err = sharedfs.WriteFileAtomic(configPath, data, configFileMode, sharedfs.AtomicOptions{
		TempPattern: "", Prepare: nil, Check: nil,
	})
	if err != nil {
		return fmt.Errorf("persist config with generated secret: %w", err)
	}

	return nil
}

// ReadConfigInServer parses the nextdeploy.yml at path.
func ReadConfigInServer(path string) (*config.NextDeployConfig, error) {
	// #nosec G304
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config file not found: %w", err)
	}

	var cfg config.NextDeployConfig

	err = yaml.Unmarshal(data, &cfg)
	if err != nil {
		return nil, fmt.Errorf("invalid config format: %w", err)
	}

	return &cfg, nil
}
