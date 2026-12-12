package cloudflare

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/secrets"
)

// testCFStateKey is a well-formed NEXTDEPLOY_CF_STATE_KEY: base64 of the 32
// bytes 0x00..0x1f.
const testCFStateKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

// testCFStatePassphrase is a legacy NEXTDEPLOY_CF_STATE_KEY: long enough for
// older versions, but not a random key.
const testCFStatePassphrase = "correct horse battery staple, our team state"

// cfStateEncryptionKey is the write key, for tests that seal state by hand.
func (p *CloudflareProvider) cfStateEncryptionKey() ([]byte, error) {
	keys, err := p.cfStateKeys()
	if err != nil {
		return nil, err
	}

	return keys.writeKey()
}

// writeOnlyKeys wraps one key as the write key, with no legacy keys.
func writeOnlyKeys(key []byte) *stateKeys {
	return &stateKeys{write: key, writeErr: nil, legacy: nil, passphrase: false}
}

// mustStateKeys is provider.cfStateKeys or a fatal error.
func mustStateKeys(t *testing.T, provider *CloudflareProvider) *stateKeys {
	t.Helper()

	keys, err := provider.cfStateKeys()
	if err != nil {
		t.Fatal(err)
	}

	return keys
}

// saveLegacyState seals a one-record manifest under SHA-256 of secret, the
// key older versions used, and returns its path.
func saveLegacyState(t *testing.T, secret string) string {
	t.Helper()

	legacyKey, err := secrets.DeriveKey(secret)
	if err != nil {
		t.Fatal(err)
	}

	statePath := filepath.Join(t.TempDir(), "cf-state.json.enc")

	manifest := cfstate.New()
	manifest.Set("d1", "app-db", "uuid-old", "2026-11-06T10:00:00Z")

	err = cfstate.Save(statePath, manifest, legacyKey)
	if err != nil {
		t.Fatal(err)
	}

	return statePath
}

// assertStateUnder fails unless statePath decrypts under key and still holds
// the record saveLegacyState wrote.
func assertStateUnder(t *testing.T, statePath string, key []byte) {
	t.Helper()

	manifest, err := cfstate.Load(statePath, key)
	if err != nil {
		t.Fatalf("state does not decrypt under the expected key: %v", err)
	}

	if rec, ok := manifest.Get("d1", "app-db"); !ok || rec.ID != "uuid-old" {
		t.Fatalf("state lost its record: %+v ok=%v", rec, ok)
	}
}

// TestCFStateKeysOldCiphertextIsRewrittenUnderNewKey: state an older version
// wrote under SHA-256 of the same NEXTDEPLOY_CF_STATE_KEY still opens, and is
// rewritten under the HKDF key at once.
func TestCFStateKeysOldCiphertextIsRewrittenUnderNewKey(t *testing.T) {
	t.Setenv(cfStateKeyEnv, testCFStateKey)
	t.Setenv(cfStateKeyLegacyEnv, "")

	statePath := saveLegacyState(t, testCFStateKey)
	provider := newStateSyncKeyTestProvider("some-token")

	got, err := provider.loadResourceManifest(statePath, mustStateKeys(t, provider))
	if err != nil {
		t.Fatalf("old ciphertext must still decrypt: %v", err)
	}

	if _, ok := got.Get("d1", "app-db"); !ok {
		t.Fatal("old record lost")
	}

	newKey, err := secrets.DeriveRandomKey(testCFStateKey, cfStateKeyInfo)
	if err != nil {
		t.Fatal(err)
	}

	assertStateUnder(t, statePath, newKey)
}

// TestCFStateKeysLegacyPassphraseEnvMigrates: with a new random key and the
// old passphrase in NEXTDEPLOY_CF_STATE_KEY_LEGACY, the state moves to the
// new key.
func TestCFStateKeysLegacyPassphraseEnvMigrates(t *testing.T) {
	t.Setenv(cfStateKeyEnv, testCFStateKey)
	t.Setenv(cfStateKeyLegacyEnv, testCFStatePassphrase)

	statePath := saveLegacyState(t, testCFStatePassphrase)
	provider := newStateSyncKeyTestProvider("some-token")

	_, err := provider.loadResourceManifest(statePath, mustStateKeys(t, provider))
	if err != nil {
		t.Fatalf("load with legacy passphrase: %v", err)
	}

	newKey, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	assertStateUnder(t, statePath, newKey)
}

// TestCFStateKeysPassphraseReadsButRefusesWrites: a passphrase still opens
// the state it wrote, leaves the file as it was, and refuses every write.
func TestCFStateKeysPassphraseReadsButRefusesWrites(t *testing.T) {
	t.Setenv(cfStateKeyEnv, testCFStatePassphrase)
	t.Setenv(cfStateKeyLegacyEnv, "")

	statePath := saveLegacyState(t, testCFStatePassphrase)
	provider := newStateSyncKeyTestProvider("some-token")
	keys := mustStateKeys(t, provider)

	if !keys.passphrase {
		t.Fatal("a passphrase must be flagged")
	}

	got, err := provider.loadResourceManifest(statePath, keys)
	if err != nil {
		t.Fatalf("passphrase state must still be read: %v", err)
	}

	legacyKey, err := secrets.DeriveKey(testCFStatePassphrase)
	if err != nil {
		t.Fatal(err)
	}

	assertStateUnder(t, statePath, legacyKey)

	err = keys.save(statePath, got)
	if !errors.Is(err, errCFStateKeyPassphrase) {
		t.Fatalf("write with a passphrase: got %v, want errCFStateKeyPassphrase", err)
	}

	if !strings.Contains(err.Error(), "openssl rand -base64 32") || !strings.Contains(err.Error(), cfStateKeyLegacyEnv) {
		t.Errorf("refusal does not say how to move to a random key: %v", err)
	}
}

// TestCFStateKeysLowEntropyEncodingIsAPassphrase: base64 of 32 identical
// bytes decodes, but is not random, so writes are refused.
func TestCFStateKeysLowEntropyEncodingIsAPassphrase(t *testing.T) {
	t.Setenv(cfStateKeyEnv, strings.Repeat("A", 43)+"=")
	t.Setenv(cfStateKeyLegacyEnv, "")

	_, err := newStateSyncKeyTestProvider("some-token").cfStateEncryptionKey()
	if !errors.Is(err, errCFStateKeyPassphrase) {
		t.Fatalf("got %v, want errCFStateKeyPassphrase", err)
	}
}

// TestSyncRemoteStateRewritesLegacyRemote: a remote manifest opened with a
// legacy key is written back under the new key even when nothing changed.
func TestSyncRemoteStateRewritesLegacyRemote(t *testing.T) {
	t.Setenv(cfStateKeyEnv, testCFStateKey)
	t.Setenv(cfStateKeyLegacyEnv, "")

	fake := newStateSyncFakeR2(t)
	provider := newStateSyncTestProvider(t, fake)

	legacyKey, err := secrets.DeriveKey(testCFStateKey)
	if err != nil {
		t.Fatal(err)
	}

	fake.store(stateSyncTestManifest(t, legacyKey, map[string]string{"shop-db": "uuid-1"}))
	saveStateSyncLocal(t, provider, stateSyncTestKey(t), map[string]string{"shop-db": "uuid-1"})

	err = provider.syncRemoteState(t.Context(), stateSyncTestBucket, stateSyncTestObjectKey, mustStateKeys(t, provider))
	if err != nil {
		t.Fatalf("syncRemoteState: %v", err)
	}

	if len(fake.putHeaders) != 1 {
		t.Fatalf("want the legacy remote rewritten once, got %d PUTs", len(fake.putHeaders))
	}

	if _, ok := decodeStateSyncObject(t, fake.object, stateSyncTestKey(t)).Get("d1", "shop-db"); !ok {
		t.Error("rewritten remote lost its record")
	}
}

// TestSyncResourceStateRefusesPassphrase: with a passphrase key a deploy
// stops before provisioning, rather than after, when the state save would
// fail and leave new resources unrecorded.
func TestSyncResourceStateRefusesPassphrase(t *testing.T) {
	t.Setenv(cfStateKeyEnv, testCFStatePassphrase)
	t.Setenv(cfStateKeyLegacyEnv, "")

	fake := newStateSyncFakeR2(t)
	provider := newStateSyncTestProvider(t, fake)

	err := provider.SyncResourceState(t.Context(), newPlanTestConfig("shop", nil))
	if !errors.Is(err, errCFStateKeyPassphrase) {
		t.Fatalf("SyncResourceState = %v, want errCFStateKeyPassphrase", err)
	}

	if len(fake.putHeaders) != 0 {
		t.Errorf("a passphrase must not write remote state, got %d PUTs", len(fake.putHeaders))
	}
}
