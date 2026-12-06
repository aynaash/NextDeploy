package secrets

import (
	"encoding/base64"
	"errors"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var errFakeProvider = errors.New("fake provider failure")

// testConfig returns a minimal config naming the app.
func testConfig(appName string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = appName

	return cfg
}

// newTestManager points HOME at a fresh temp dir and returns a manager for
// appName, so master keys are written only inside the test's temp dir.
func newTestManager(t *testing.T, appName string, opts ...Option) *SecretManager {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	mgr, err := NewSecretManager(append([]Option{WithConfig(testConfig(appName))}, opts...)...)
	if err != nil {
		t.Fatalf("NewSecretManager: %v", err)
	}

	return mgr
}

// mustDeriveKey returns DeriveKey(input) or fails the test.
func mustDeriveKey(t *testing.T, input string) []byte {
	t.Helper()

	key, err := DeriveKey(input)
	if err != nil {
		t.Fatalf("DeriveKey(%q): %v", input, err)
	}

	return key
}

// mustEncryptRaw encrypts plaintext and returns the base64-decoded
// nonce||ciphertext that Decrypt expects.
func mustEncryptRaw(t *testing.T, plaintext, key []byte) []byte {
	t.Helper()

	enc, err := Encrypt(plaintext, key)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	raw, err := base64.StdEncoding.DecodeString(string(enc))
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}

	return raw
}

// Compile-time checks: the fake satisfies SecretProvider, and SecretProvider
// still includes the SecretStore and SecretCrypto method sets.
var (
	_ SecretProvider = (*fakeProvider)(nil)
	_ SecretStore    = SecretProvider(nil)
	_ SecretCrypto   = SecretProvider(nil)
)

// fakeProvider is an in-memory SecretProvider.
type fakeProvider struct {
	values      map[string]string
	setErr      error
	validateErr error
}

func newFakeProvider(values map[string]string) *fakeProvider {
	if values == nil {
		values = map[string]string{}
	}

	return &fakeProvider{values: values, setErr: nil, validateErr: nil}
}

func (p *fakeProvider) GetSecret(key string) (string, error) {
	value, ok := p.values[key]
	if !ok {
		return "", ErrSecretNotFound
	}

	return value, nil
}

func (p *fakeProvider) SetSecret(key, value string) error {
	if p.setErr != nil {
		return p.setErr
	}

	p.values[key] = value

	return nil
}

func (p *fakeProvider) DeleteSecret(key string) error {
	delete(p.values, key)

	return nil
}

func (p *fakeProvider) ListSecrets() ([]string, error) {
	names := make([]string, 0, len(p.values))
	for name := range p.values {
		names = append(names, name)
	}

	return names, nil
}

func (*fakeProvider) Encrypt(data []byte, _ string) ([]byte, error) { return data, nil }

func (*fakeProvider) Decrypt(data []byte, _ string) ([]byte, error) { return data, nil }

func (*fakeProvider) GenerateMasterKey() (string, error) { return "fake-master-key", nil }

func (*fakeProvider) DeriveKey(key string) ([]byte, error) { return []byte(key), nil }

func (p *fakeProvider) ValidateSecretFormat(_ string) error { return p.validateErr }
