package cloudflare

import (
	"errors"
	"fmt"
	"os"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/secrets"
	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	// cfStateKeyLegacyEnv holds the previous NEXTDEPLOY_CF_STATE_KEY during a
	// key change. It is only read with: state it can open is rewritten under
	// the new key on the next save.
	cfStateKeyLegacyEnv = "NEXTDEPLOY_CF_STATE_KEY_LEGACY"
	// cfStateKeyInfo binds the HKDF-derived state key to this one use.
	cfStateKeyInfo = "nextdeploy cloudflare state v2"
)

// errCFStateKeyPassphrase refuses writes under a NEXTDEPLOY_CF_STATE_KEY that
// is not a random key.
var errCFStateKeyPassphrase = errors.New(cfStateKeyEnv + " is a passphrase, not a random key")

// cfStatePassphraseAdvice says how to move off a passphrase state key.
const cfStatePassphraseAdvice = "NextDeploy reads state with it but no longer writes with it, because a " +
	"passphrase hashed once with SHA-256 can be guessed offline by anyone holding the state file. " +
	"Generate a key (openssl rand -base64 32), set it as " + cfStateKeyEnv + " on every machine and CI runner, " +
	"and move the old value to " + cfStateKeyLegacyEnv + ": the next deploy re-encrypts the state under the new key."

// stateKeys are the keys for the encrypted Cloudflare resource state: one to
// write with, and older ones that only read state written before.
type stateKeys struct {
	// write encrypts every save. Nil means writes are refused with writeErr.
	write []byte
	// writeErr is why there is no write key.
	writeErr error
	// legacy keys decrypt state written under an older derivation; a manifest
	// opened with one is rewritten under write.
	legacy [][]byte
	// passphrase is set when NEXTDEPLOY_CF_STATE_KEY is a legacy passphrase.
	passphrase bool
}

// readKeys lists the keys to try when decrypting, the write key first.
func (k *stateKeys) readKeys() [][]byte {
	if k.write == nil {
		return k.legacy
	}

	return append([][]byte{k.write}, k.legacy...)
}

// writeKey is the key to encrypt with, or the reason there is none.
func (k *stateKeys) writeKey() ([]byte, error) {
	if k.write == nil {
		return nil, k.writeErr
	}

	return k.write, nil
}

// save encrypts manifest under the write key and writes it to path.
func (k *stateKeys) save(path string, manifest *cfstate.Manifest) error {
	key, err := k.writeKey()
	if err != nil {
		return err
	}

	err = cfstate.Save(path, manifest, key)
	if err != nil {
		return fmt.Errorf("save state %s: %w", path, err)
	}

	return nil
}

// decode decrypts data with each read key in turn. legacy reports that a key
// other than the write key opened it, so the caller rewrites it.
func (k *stateKeys) decode(data []byte) (manifest *cfstate.Manifest, legacy bool, err error) {
	var firstErr error

	for i, key := range k.readKeys() {
		manifest, err = cfstate.Decode(data, key)
		if err == nil {
			return manifest, i > 0 || k.write == nil, nil
		}

		if firstErr == nil {
			firstErr = err
		}
	}

	if firstErr == nil {
		firstErr = k.writeErr
	}

	return nil, false, firstErr
}

// load reads the state file at path like cfstate.Load, trying each read key.
// A missing file is a fresh manifest.
func (k *stateKeys) load(path string) (manifest *cfstate.Manifest, legacy bool, err error) {
	data, err := os.ReadFile(path) // #nosec G304 -- caller-controlled state path
	if errors.Is(err, os.ErrNotExist) {
		return cfstate.New(), false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("read state file %s: %w", path, err)
	}

	return k.decode(data)
}

// cfStateKeys returns the state keys.
//
// Without NEXTDEPLOY_CF_STATE_KEY the state is local only and keyed by
// SHA-256 of the Cloudflare API token, which is itself random.
//
// NEXTDEPLOY_CF_STATE_KEY must be base64 or hex of at least 32 random bytes;
// the write key is HKDF-SHA256 of those bytes. Older versions keyed the state
// with one unsalted SHA-256 of the variable's text, so that key, the same of
// NEXTDEPLOY_CF_STATE_KEY_LEGACY and of the API token stay as read-only keys:
// state written before is still read, and rewritten under the new key on the
// next save. A value that is not a random key is a legacy passphrase: it still
// reads, but writes are refused until a random key is set.
func (p *CloudflareProvider) cfStateKeys() (*stateKeys, error) {
	secret := os.Getenv(cfStateKeyEnv)
	if secret == "" {
		key, err := secrets.DeriveKey(p.apiToken)
		if err != nil {
			return nil, fmt.Errorf("derive state encryption key: %w", err)
		}

		return &stateKeys{write: key, writeErr: nil, legacy: nil, passphrase: false}, nil
	}

	sensitive.RegisterCredential(secret)

	keys := &stateKeys{write: nil, writeErr: nil, legacy: nil, passphrase: false}

	key, err := secrets.DeriveRandomKey(secret, cfStateKeyInfo)

	switch {
	case err == nil:
		keys.write = key
	case len(secret) < cfStateKeyMinBytes:
		return nil, fmt.Errorf("%s %w (%s)", cfStateKeyEnv, errCFStateKeyTooShort, secrets.KeyGenerateHint)
	default:
		keys.passphrase = true
		keys.writeErr = fmt.Errorf("%w. %s", errCFStateKeyPassphrase, cfStatePassphraseAdvice)
	}

	keys.legacy = append(keys.legacy, legacySHA256Key(secret))

	if old := os.Getenv(cfStateKeyLegacyEnv); old != "" {
		sensitive.RegisterCredential(old)

		keys.legacy = append(keys.legacy, legacySHA256Key(old))
	}

	if p.apiToken != "" {
		keys.legacy = append(keys.legacy, legacySHA256Key(p.apiToken))
	}

	return keys, nil
}

// legacySHA256Key is the key older versions derived from secret.
func legacySHA256Key(secret string) []byte {
	key, err := secrets.DeriveKey(secret)
	if err != nil {
		return nil // only for "", which callers never pass.
	}

	return key
}
