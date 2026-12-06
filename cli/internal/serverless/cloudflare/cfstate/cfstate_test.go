package cfstate

import (
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/secrets"
)

func testKey(t *testing.T) []byte {
	t.Helper()

	return deriveKey(t, "test-passphrase-for-cfstate")
}

func deriveKey(t *testing.T, passphrase string) []byte {
	t.Helper()

	key, err := secrets.DeriveKey(passphrase)
	if err != nil {
		t.Fatal(err)
	}

	return key
}

func TestSetGetList(t *testing.T) {
	t.Parallel()

	manifest := New()
	manifest.Set("d1", "app-db", "uuid-1", "2026-06-14T00:00:00Z")
	manifest.Set("kv", "rate-limit", "ns-1", "2026-06-14T00:00:00Z")

	rec, found := manifest.Get("d1", "app-db")
	if !found || rec.ID != "uuid-1" {
		t.Errorf("Get d1/app-db wrong: %+v found=%v", rec, found)
	}

	_, found = manifest.Get("d1", "missing")
	if found {
		t.Error("Get of missing resource should be !found")
	}

	list := manifest.List()
	if len(list) != 2 || list[0].Kind != "d1" || list[1].Kind != "kv" {
		t.Errorf("List not sorted/complete: %+v", list)
	}
}

func TestSet_Replaces(t *testing.T) {
	t.Parallel()

	manifest := New()
	manifest.Set("d1", "app-db", "old", "t1")
	manifest.Set("d1", "app-db", "new", "t2")

	if rec, _ := manifest.Get("d1", "app-db"); rec.ID != "new" {
		t.Errorf("Set should replace, got %q", rec.ID)
	}

	if len(manifest.List()) != 1 {
		t.Error("replacing must not add a second record")
	}
}

// Set keeps ConfigHash/Protected from the previous entry, clears the
// tombstone, and (as it always has) does not carry Adopted/Jurisdiction.
func TestSet_PreservesHashAndProtection(t *testing.T) {
	t.Parallel()

	manifest := New()
	manifest.SetRecord(&Record{
		Kind: "hyperdrive", Name: "primary", ID: "hd-1", UpdatedAt: "t1", DeletedAt: "t2",
		ConfigHash: "sha256-abc", Protected: true, Adopted: true, Jurisdiction: "eu",
	})
	manifest.Set("hyperdrive", "primary", "hd-2", "t3")

	raw, found := manifest.GetRaw("hyperdrive", "primary")
	if !found || raw.ID != "hd-2" || raw.ConfigHash != "sha256-abc" || !raw.Protected || raw.DeletedAt != "" {
		t.Fatalf("Set lost state: %+v", raw)
	}

	if raw.Adopted || raw.Jurisdiction != "" {
		t.Fatalf("Set carried Adopted/Jurisdiction, which it never did: %+v", raw)
	}
}

// SetRecord stores a copy: changing the caller's Record afterwards must not
// reach into the manifest.
func TestSetRecord_StoresCopy(t *testing.T) {
	t.Parallel()

	manifest := New()
	rec := &Record{
		Kind: "kv", Name: "cache", ID: "ns-1", UpdatedAt: "t1", DeletedAt: "",
		ConfigHash: "", Protected: false, Adopted: false, Jurisdiction: "",
	}
	manifest.SetRecord(rec)

	rec.ID = "ns-mutated"

	got, found := manifest.Get("kv", "cache")
	if !found || got.ID != "ns-1" {
		t.Fatalf("manifest aliased the caller's record: %+v (found=%v)", got, found)
	}
}

// The mutators must work on a zero Manifest (nil map), as one decoded from
// an old file might be.
func TestMutators_InitializeNilMap(t *testing.T) {
	t.Parallel()

	var viaSet, viaRecord, viaTombstone Manifest

	viaSet.Set("d1", "db", "1", "t")
	viaRecord.SetRecord(&Record{
		Kind: "kv", Name: "ns", ID: "2", UpdatedAt: "t", DeletedAt: "",
		ConfigHash: "", Protected: false, Adopted: false, Jurisdiction: "",
	})
	viaTombstone.Tombstone("r2", "bucket", "t")

	if len(viaSet.Resources) != 1 || len(viaRecord.Resources) != 1 || len(viaTombstone.Resources) != 1 {
		t.Fatalf("nil maps not initialized: %v %v %v", viaSet.Resources, viaRecord.Resources, viaTombstone.Resources)
	}

	if !viaTombstone.Resources[Key("r2", "bucket")].IsDeleted() {
		t.Fatal("tombstone on an unknown resource must still be a tombstone")
	}
}

func TestOrphans(t *testing.T) {
	t.Parallel()

	manifest := New()
	manifest.Set("d1", "app-db", "1", "t")
	manifest.Set("kv", "old-cache", "2", "t")
	manifest.Set("queue", "jobs", "3", "t")
	manifest.Set("r2", "gone", "4", "t")
	manifest.Tombstone("r2", "gone", "u")

	// Only d1/app-db and queue/jobs still declared → kv/old-cache is orphaned;
	// the tombstoned r2/gone is not.
	declared := map[string]bool{
		Key("d1", "app-db"):  true,
		Key("queue", "jobs"): true,
	}

	orphans := manifest.Orphans(declared)
	if len(orphans) != 1 || orphans[0].Kind != "kv" || orphans[0].Name != "old-cache" {
		t.Errorf("expected kv/old-cache orphan, got %+v", orphans)
	}

	declared[Key("kv", "old-cache")] = true
	if got := manifest.Orphans(declared); got != nil {
		t.Errorf("Orphans with none left = %#v, want nil", got)
	}
}

func TestAllRecordsAndListSorting(t *testing.T) {
	t.Parallel()

	manifest := New()
	manifest.Set("queue", "b", "1", "t")
	manifest.Set("d1", "z", "2", "t")
	manifest.Set("d1", "a", "3", "t")
	manifest.Tombstone("d1", "z", "u")

	all := manifest.AllRecords()

	gotAll := make([]string, 0, len(all))
	for i := range all {
		gotAll = append(gotAll, Key(all[i].Kind, all[i].Name))
	}

	if strings.Join(gotAll, ",") != "d1:a,d1:z,queue:b" {
		t.Fatalf("AllRecords order = %v", gotAll)
	}

	if list := manifest.List(); len(list) != 2 || list[0].Name != "a" || list[1].Kind != "queue" {
		t.Fatalf("List = %+v", list)
	}
}

func TestEffectiveTimestampAndIsDeleted(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		updated     string
		deleted     string
		wantTS      string
		wantDeleted bool
	}{
		{"active", "2026-01-02", "", "2026-01-02", false},
		{"deleted later", "2026-01-02", "2026-01-03", "2026-01-03", true},
		{"deleted same time", "2026-01-02", "2026-01-02", "2026-01-02", true},
		{"revived after delete", "2026-01-04", "2026-01-03", "2026-01-04", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			rec := Record{
				Kind: "d1", Name: "db", ID: "1", UpdatedAt: testCase.updated, DeletedAt: testCase.deleted,
				ConfigHash: "", Protected: false, Adopted: false, Jurisdiction: "",
			}
			if got := rec.EffectiveTimestamp(); got != testCase.wantTS {
				t.Errorf("EffectiveTimestamp = %q, want %q", got, testCase.wantTS)
			}

			if got := rec.IsDeleted(); got != testCase.wantDeleted {
				t.Errorf("IsDeleted = %v, want %v", got, testCase.wantDeleted)
			}
		})
	}
}

func TestSaveLoad_RoundTrip(t *testing.T) {
	t.Parallel()

	key := testKey(t)
	path := filepath.Join(t.TempDir(), "cf-state.json.enc")

	manifest := New()
	manifest.Set("d1", "app-db", "uuid-1", "2026-06-14T00:00:00Z")

	err := Save(path, manifest, key)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	// File must be encrypted, not plaintext JSON.
	raw, err := os.ReadFile(path) // #nosec G304 -- path is inside t.TempDir().
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}

	if len(raw) == 0 {
		t.Fatal("nothing written")
	}

	if string(raw[:1]) == "{" {
		t.Error("manifest appears to be plaintext JSON — must be encrypted")
	}

	loaded, err := Load(path, key)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if rec, found := loaded.Get("d1", "app-db"); !found || rec.ID != "uuid-1" {
		t.Errorf("round-trip lost data: %+v found=%v", rec, found)
	}
}

func TestEncodeDecode_RoundTrip(t *testing.T) {
	t.Parallel()

	key := testKey(t)
	want := New()
	want.Set("d1", "app-db", "uuid-1", "2026-06-14T00:00:00Z")

	encoded, err := Encode(want, key)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	got, err := Decode(encoded, key)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if record, found := got.Get("d1", "app-db"); !found || record.ID != "uuid-1" {
		t.Fatalf("Decode lost state: %+v, %v", record, found)
	}
}

func TestEncode_BadKey(t *testing.T) {
	t.Parallel()

	_, err := Encode(New(), []byte("short"))
	if err == nil || !strings.Contains(err.Error(), "encrypt manifest") {
		t.Fatalf("err = %v, want an encrypt error", err)
	}
}

func TestDecode_Errors(t *testing.T) {
	t.Parallel()

	key := testKey(t)

	notJSON, err := secrets.Encrypt([]byte("not json"), key)
	if err != nil {
		t.Fatal(err)
	}

	nullResources, err := secrets.Encrypt([]byte(`{"version":1}`), key)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		data    []byte
		wantMsg string
	}{
		{"not base64", []byte("!!!"), "decode manifest (corrupt state)"},
		{"not ciphertext", []byte(base64.StdEncoding.EncodeToString([]byte("plain"))), "decrypt manifest"},
		{"not json", notJSON, "parse manifest"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, decodeErr := Decode(testCase.data, key)
			if decodeErr == nil || !strings.Contains(decodeErr.Error(), testCase.wantMsg) {
				t.Fatalf("err = %v, want %q", decodeErr, testCase.wantMsg)
			}
		})
	}

	manifest, err := Decode(nullResources, key)
	if err != nil || manifest.Resources == nil {
		t.Fatalf("missing resources must decode to an empty map: %+v, %v", manifest, err)
	}
}

func TestLoad_MissingFileIsFreshManifest(t *testing.T) {
	t.Parallel()

	manifest, err := Load(filepath.Join(t.TempDir(), "nope.enc"), testKey(t))
	if err != nil {
		t.Fatalf("missing file should not error: %v", err)
	}

	if manifest == nil || len(manifest.Resources) != 0 || manifest.Version != 1 {
		t.Errorf("expected empty manifest, got %+v", manifest)
	}
}

func TestLoad_UnreadablePathFails(t *testing.T) {
	t.Parallel()

	// A directory exists but cannot be read as a file.
	_, err := Load(t.TempDir(), testKey(t))
	if err == nil || !strings.Contains(err.Error(), "read state file") {
		t.Fatalf("err = %v, want a read error", err)
	}
}

func TestLoad_WrongKeyFails(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "s.enc")
	manifest := New()
	manifest.Set("d1", "x", "1", "t")

	err := Save(path, manifest, testKey(t))
	if err != nil {
		t.Fatal(err)
	}

	_, err = Load(path, deriveKey(t, "a-different-passphrase"))
	if err == nil {
		t.Error("decrypt with wrong key must fail (not silently return empty)")
	}
}

func TestTombstoneProtectedAndConfigHash(t *testing.T) {
	t.Parallel()

	manifest := New()
	manifest.SetRecord(&Record{
		Kind:         "hyperdrive",
		Name:         "primary",
		ID:           "hd-1",
		UpdatedAt:    "2026-11-27T10:00:00Z",
		DeletedAt:    "",
		ConfigHash:   "sha256-abc",
		Protected:    true,
		Adopted:      false,
		Jurisdiction: "",
	})

	rec, found := manifest.Get("hyperdrive", "primary")
	if !found || rec.ConfigHash != "sha256-abc" || !rec.Protected {
		t.Fatalf("expected ConfigHash and Protected to persist, got %+v found=%v", rec, found)
	}

	manifest.Tombstone("hyperdrive", "primary", "2026-11-27T11:00:00Z")

	if _, active := manifest.Get("hyperdrive", "primary"); active {
		t.Fatal("tombstoned record must not be returned by Get")
	}

	if len(manifest.List()) != 0 {
		t.Fatalf("tombstoned record must not be returned by List, got %+v", manifest.List())
	}

	raw, found := manifest.GetRaw("hyperdrive", "primary")
	if !found || !raw.IsDeleted() || raw.DeletedAt != "2026-11-27T11:00:00Z" {
		t.Fatalf("GetRaw should expose tombstone metadata, got %+v found=%v", raw, found)
	}

	if len(manifest.AllRecords()) != 1 {
		t.Fatalf("AllRecords should include tombstones, got %d", len(manifest.AllRecords()))
	}
}

func TestSave_AtomicOverwriteLeavesNoTempFiles(t *testing.T) {
	t.Parallel()

	key := make([]byte, 32)
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "cf-state.json.enc")

	first := New()
	first.Set("d1", "db", "uuid-1", "2026-12-01T00:00:00Z")

	err := Save(path, first, key)
	if err != nil {
		t.Fatal(err)
	}

	second := New()
	second.Set("d1", "db", "uuid-2", "2026-12-01T00:00:01Z")
	second.Set("kv", "ns", "ns-1", "2026-12-01T00:00:01Z")

	err = Save(path, second, key)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Load(path, key)
	if err != nil {
		t.Fatal(err)
	}

	if rec, _ := got.Get("d1", "db"); rec.ID != "uuid-2" || len(got.List()) != 2 {
		t.Fatalf("overwrite not applied: %+v", got.List())
	}

	assertOnlyFile(t, filepath.Dir(path), filepath.Base(path))

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state file mode = %o, want 600", perm)
	}
}

func assertOnlyFile(t *testing.T, dir, want string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	if len(names) != 1 || names[0] != want {
		t.Fatalf("expected only %s in %s, found %v", want, dir, names)
	}
}

func TestSave_Errors(t *testing.T) {
	t.Parallel()

	key := make([]byte, 32)

	t.Run("bad key", func(t *testing.T) {
		t.Parallel()

		err := Save(filepath.Join(t.TempDir(), "s.enc"), New(), []byte("short"))
		if err == nil || !strings.Contains(err.Error(), "encrypt manifest") {
			t.Fatalf("err = %v, want an encrypt error", err)
		}
	})

	t.Run("parent is a file", func(t *testing.T) {
		t.Parallel()

		blocker := filepath.Join(t.TempDir(), "blocker")
		writeTestFile(t, blocker)

		err := Save(filepath.Join(blocker, "state", "s.enc"), New(), key)
		if err == nil || !strings.Contains(err.Error(), "create state dir") {
			t.Fatalf("err = %v, want a mkdir error", err)
		}
	})

	t.Run("target is a non-empty directory", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		target := filepath.Join(dir, "s.enc")
		writeTestFile(t, filepath.Join(target, "inside"))

		err := Save(target, New(), key)
		if err == nil || !strings.Contains(err.Error(), "move state file into place") {
			t.Fatalf("err = %v, want a rename error", err)
		}

		// The temp file must still be cleaned up after the failed rename.
		assertOnlyFile(t, dir, "s.enc")
	})

	t.Run("directory not writable", func(t *testing.T) {
		t.Parallel()

		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("permission bits are not enforced here")
		}

		dir := filepath.Join(t.TempDir(), "ro")

		err := os.Mkdir(dir, 0o500)
		if err != nil {
			t.Fatal(err)
		}

		err = Save(filepath.Join(dir, "s.enc"), New(), key)
		if err == nil || !strings.Contains(err.Error(), "create temp state file") {
			t.Fatalf("err = %v, want a temp file error", err)
		}
	})
}

func TestWriteAndClose_ClosedFile(t *testing.T) {
	t.Parallel()

	file, err := os.CreateTemp(t.TempDir(), "closed-*")
	if err != nil {
		t.Fatal(err)
	}

	err = file.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = writeAndClose(file, []byte("data"))
	if err == nil || !strings.Contains(err.Error(), "chmod temp state file") || !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("err = %v, want chmod and close failures", err)
	}
}

func writeTestFile(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}
