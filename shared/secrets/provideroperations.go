package secrets

import (
	"fmt"
)

// MigrateToProvider exports all secrets into the named SecretProvider.
// Encrypted secrets that cannot be decrypted are logged and skipped.
func (sm *SecretManager) MigrateToProvider(providerName string) error {
	// Take the lock before reading sm.manager: PrepareSecretsContext creates
	// it under the lock, so an unlocked read is a data race.
	sm.mu.Lock()
	defer sm.mu.Unlock()

	if sm.manager == nil {
		return ErrProviderNotConfigured
	}

	provider, exists := sm.manager.providers[providerName]
	if !exists {
		return fmt.Errorf("%w: %s", ErrInvalidProvider, providerName)
	}

	for name, secret := range sm.secrets {
		value, ok := sm.plaintextForMigration(name, secret)
		if !ok {
			continue
		}

		err := provider.SetSecret(name, value)
		if err != nil {
			return fmt.Errorf("failed to migrate secret %s: %w", name, err)
		}
	}

	return nil
}

// plaintextForMigration returns secret's plaintext value. It logs and reports
// false when an encrypted secret cannot be decrypted. The caller must hold
// sm.mu.
func (sm *SecretManager) plaintextForMigration(name string, secret *Secret) (string, bool) {
	if !secret.IsEncrypted {
		return secret.Value, true
	}

	key, err := sm.getCachedKey(name)
	if err != nil {
		logger().Warn("Failed to get key for %s during migration: %v", name, err)

		return "", false
	}

	decrypted, err := decryptSecretValue(secret, []byte(key))
	if err != nil {
		logger().Warn("Failed to decrypt %s during migration: %v", name, err)

		return "", false
	}

	return string(decrypted), true
}
