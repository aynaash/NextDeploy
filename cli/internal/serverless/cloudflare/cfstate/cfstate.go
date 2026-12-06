// Package cfstate is the persistent, encrypted record of the Cloudflare
// resources NextDeploy has provisioned (D1, KV, Hyperdrive, Queues, Vectorize,
// …) keyed by kind+name → real CF ID.
//
// Why it exists: name-based `ensure*` already prevents duplicate creation, but a
// manifest lets the engine (a) skip live `list` round-trips on re-runs and
// (b) detect orphans — resources it recorded but the user no longer declares in
// nextdeploy.yml. The file is AES-256-GCM encrypted (the resource graph of an
// account is sensitive metadata) and written 0600.
package cfstate

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/aynaash/nextdeploy/shared/secrets"
)

const (
	stateDirPerm  = 0o750
	stateFilePerm = 0o600
)

// Record is one provisioned Cloudflare resource.
type Record struct {
	// Kind is one of r2, d1, kv, hyperdrive, queue, queue_consumer, vectorize,
	// ai_gateway, workflow, secrets_store, dispatch_namespace.
	Kind       string `json:"kind"`
	Name       string `json:"name"`                  // declared name.
	ID         string `json:"id"`                    // CF resource UUID / identifier.
	UpdatedAt  string `json:"updated_at"`            // RFC3339, stamped by the caller.
	DeletedAt  string `json:"deleted_at,omitempty"`  // RFC3339 tombstone when destroyed.
	ConfigHash string `json:"config_hash,omitempty"` // SHA-256 fingerprint for idempotent plan checks (e.g. Hyperdrive).
	Protected  bool   `json:"protected,omitempty"`   // Refuse deletion during teardown when true.
	// Adopted marks a resource that already existed when NextDeploy first
	// recorded it (matched by name, not created by us). Teardown never deletes
	// adopted resources: they may belong to another app or predate NextDeploy.
	Adopted bool `json:"adopted,omitempty"`
	// Jurisdiction is an R2 bucket's data jurisdiction (e.g. "eu"); every R2
	// API call for such a bucket must carry it.
	Jurisdiction string `json:"jurisdiction,omitempty"`
}

// EffectiveTimestamp returns the most recent mutation timestamp on r (DeletedAt
// if tombstoned more recently than UpdatedAt, otherwise UpdatedAt).
//
//nolint:gocritic // hugeParam: exported value receiver; callers invoke it on map values, which are not addressable.
func (r Record) EffectiveTimestamp() string {
	if r.DeletedAt != "" && r.DeletedAt >= r.UpdatedAt {
		return r.DeletedAt
	}

	return r.UpdatedAt
}

// IsDeleted reports whether this record is a deletion tombstone.
//
//nolint:gocritic // hugeParam: exported value receiver; callers invoke it on map values, which are not addressable.
func (r Record) IsDeleted() bool {
	return r.DeletedAt != "" && r.DeletedAt >= r.UpdatedAt
}

// Manifest maps "kind:name" → Record.
type Manifest struct {
	Version   int               `json:"version"`
	Resources map[string]Record `json:"resources"`
}

// New returns an empty manifest.
func New() *Manifest {
	return &Manifest{Version: 1, Resources: map[string]Record{}}
}

// Key is the canonical map key for a (kind, name) pair. Exported so callers can
// build the "declared" set passed to Orphans.
func Key(kind, name string) string { return kind + ":" + name }

// Set records (or replaces) an active resource, preserving ConfigHash/Protected
// if an existing non-deleted entry matches, and clearing any prior tombstone.
func (m *Manifest) Set(kind, name, resourceID, updatedAt string) {
	if m.Resources == nil {
		m.Resources = map[string]Record{}
	}

	key := Key(kind, name)
	prev := m.Resources[key]
	m.Resources[key] = Record{
		Kind:         kind,
		Name:         name,
		ID:           resourceID,
		UpdatedAt:    updatedAt,
		DeletedAt:    "",
		ConfigHash:   prev.ConfigHash,
		Protected:    prev.Protected,
		Adopted:      false,
		Jurisdiction: "",
	}
}

// SetRecord writes a full Record verbatim (used by drivers setting ConfigHash /
// Protected and by state_sync merges preserving tombstones).
//
//nolint:gocritic // hugeParam: exported API taking a Record value; changing it would break every caller.
func (m *Manifest) SetRecord(rec Record) {
	if m.Resources == nil {
		m.Resources = map[string]Record{}
	}

	m.Resources[Key(rec.Kind, rec.Name)] = rec
}

// Tombstone marks a resource as deleted at deletedAt so remote state merges
// never resurrect a destroyed resource from a stale peer copy.
func (m *Manifest) Tombstone(kind, name, deletedAt string) {
	if m.Resources == nil {
		m.Resources = map[string]Record{}
	}

	key := Key(kind, name)
	rec := m.Resources[key]
	rec.Kind = kind
	rec.Name = name
	rec.DeletedAt = deletedAt
	m.Resources[key] = rec
}

// Get returns the active (non-tombstoned) recorded resource, if any.
func (m *Manifest) Get(kind, name string) (Record, bool) {
	rec, found := m.Resources[Key(kind, name)]
	if !found || rec.IsDeleted() {
		var none Record

		return none, false
	}

	return rec, true
}

// GetRaw returns the raw record including tombstones (for state sync).
func (m *Manifest) GetRaw(kind, name string) (Record, bool) {
	rec, found := m.Resources[Key(kind, name)]

	return rec, found
}

// List returns all active (non-tombstoned) records sorted by kind:name.
func (m *Manifest) List() []Record {
	return m.collect(isActive)
}

// AllRecords returns every record including deletion tombstones, sorted by kind:name.
func (m *Manifest) AllRecords() []Record {
	return m.collect(func(string, *Record) bool { return true })
}

// Orphans returns active recorded resources whose key is NOT in declared (the set of
// "kind:name" the user currently declares). These were provisioned earlier but
// dropped from nextdeploy.yml — candidates for manual cleanup.
func (m *Manifest) Orphans(declared map[string]bool) []Record {
	out := m.collect(func(key string, rec *Record) bool { return isActive(key, rec) && !declared[key] })
	if len(out) == 0 {
		return nil // Orphans has always returned nil when there are none.
	}

	return out
}

func isActive(_ string, rec *Record) bool { return !rec.IsDeleted() }

// collect returns the records keep accepts, sorted by kind:name.
func (m *Manifest) collect(keep func(key string, rec *Record) bool) []Record {
	out := make([]Record, 0, len(m.Resources))

	for key := range m.Resources {
		rec := m.Resources[key]
		if keep(key, &rec) {
			out = append(out, rec)
		}
	}

	slices.SortFunc(out, compareRecords)

	return out
}

//nolint:gocritic // hugeParam: slices.SortFunc fixes this signature to take values.
func compareRecords(left, right Record) int {
	return cmp.Compare(Key(left.Kind, left.Name), Key(right.Kind, right.Name))
}

// Save writes the manifest AES-256-GCM encrypted (key must be 32 bytes) to path,
// mode 0600. Parent dirs are created. The write is atomic (temp file in the
// same directory, fsync, rename), so a crash mid-write can never leave a
// truncated manifest that would later fail to decrypt.
func Save(path string, m *Manifest, encKey []byte) error {
	ciphertext, err := Encode(m, encKey)
	if err != nil {
		return err
	}

	return writeFileAtomic(path, ciphertext)
}

// writeFileAtomic writes data to path through a 0600 temp file in the same
// directory: write, fsync, close, rename.
func writeFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)

	err = os.MkdirAll(dir, stateDirPerm)
	if err != nil {
		return fmt.Errorf("create state dir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp state file in %s: %w", dir, err)
	}

	tmpName := tmp.Name()

	defer func() {
		// After a successful rename the temp file is gone, so "not exist" is
		// the expected outcome; anything else is a leftover worth reporting.
		removeErr := os.Remove(tmpName)
		if removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove temp state file: %w", removeErr))
		}
	}()

	err = writeAndClose(tmp, data)
	if err != nil {
		return err
	}

	err = os.Rename(tmpName, path)
	if err != nil {
		return fmt.Errorf("move state file into place: %w", err)
	}

	return nil
}

// writeAndClose writes data to file, syncs it and always closes it, reporting
// the first write failure together with any close failure.
func writeAndClose(file *os.File, data []byte) error {
	writeErr := writeSynced(file, data)
	closeErr := file.Close()

	if writeErr != nil {
		return errors.Join(writeErr, closeErr)
	}

	if closeErr != nil {
		return fmt.Errorf("close temp state file: %w", closeErr)
	}

	return nil
}

func writeSynced(file *os.File, data []byte) error {
	err := file.Chmod(stateFilePerm)
	if err != nil {
		return fmt.Errorf("chmod temp state file: %w", err)
	}

	_, err = file.Write(data)
	if err != nil {
		return fmt.Errorf("write temp state file: %w", err)
	}

	err = file.Sync()
	if err != nil {
		return fmt.Errorf("sync temp state file: %w", err)
	}

	return nil
}

// Encode serializes and encrypts a manifest for local or remote storage.
func Encode(m *Manifest, encKey []byte) ([]byte, error) {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}

	ciphertext, err := secrets.Encrypt(data, encKey)
	if err != nil {
		return nil, fmt.Errorf("encrypt manifest: %w", err)
	}

	return ciphertext, nil
}

// Load reads + decrypts the manifest. A missing file yields a fresh (empty)
// manifest, not an error — first run is normal. A decrypt failure (wrong key or
// corruption) IS an error so a split-brain isn't silently masked.
func Load(path string, encKey []byte) (*Manifest, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- caller-controlled state path
	if os.IsNotExist(err) {
		return New(), nil
	}

	if err != nil {
		return nil, fmt.Errorf("read state file %s: %w", path, err)
	}

	return Decode(data, encKey)
}

// Decode decrypts and parses a manifest from its encrypted representation.
func Decode(data, encKey []byte) (*Manifest, error) {
	// secrets.Encrypt base64-encodes its output, but secrets.Decrypt expects raw
	// ciphertext — decode here so the pair round-trips correctly.
	rawCipher, err := base64.StdEncoding.DecodeString(string(data))
	if err != nil {
		return nil, fmt.Errorf("decode manifest (corrupt state): %w", err)
	}

	plain, err := secrets.Decrypt(rawCipher, encKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt manifest (wrong key or corrupt state): %w", err)
	}

	var manifest Manifest

	err = json.Unmarshal(plain, &manifest)
	if err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}

	if manifest.Resources == nil {
		manifest.Resources = map[string]Record{}
	}

	return &manifest, nil
}
