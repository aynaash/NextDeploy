package secrets

import (
	"os"
	"path/filepath"
)

// noKeyPath is returned by GetKey when no master key path can be determined.
const noKeyPath = "nokey"

// GetAppName returns the configured app name, or "default".
func (sm *SecretManager) GetAppName() string {
	if sm.cfg != nil && sm.cfg.App.Name != "" {
		return sm.cfg.App.Name
	}

	return defaultAppName
}

// GetKey returns the path of the app's master key file, or "nokey" when the
// app name or home directory is unknown.
func (sm *SecretManager) GetKey() string {
	if sm.cfg == nil || sm.cfg.App.Name == "" {
		return noKeyPath
	}

	homedir, err := os.UserHomeDir()
	if err != nil {
		logger().Error("Failed to get home directory: %v", err)

		return noKeyPath
	}

	return filepath.Join(homedir, ".nextdeploy", sm.cfg.App.Name, masterKeyFile)
}
