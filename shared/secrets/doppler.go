package secrets

// dopplerProviderName is the provider registry key for Doppler.
const dopplerProviderName = "doppler"

// IsDopplerEnabled reports whether a Doppler provider is registered.
func (sm *SecretManager) IsDopplerEnabled() bool {
	_, exists := sm.GetDopplerProvider()

	return exists
}

// GetDopplerProvider returns the registered Doppler provider, if any.
//
//nolint:ireturn // the registry stores providers by interface; there is no concrete type to return.
func (sm *SecretManager) GetDopplerProvider() (SecretProvider, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	if sm.manager == nil {
		return nil, false
	}

	provider, exists := sm.manager.providers[dopplerProviderName]

	return provider, exists
}
