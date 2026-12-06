package credstore

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestCredstore_RoundTripAndDelete(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	_, err := Load("vps")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load(missing) = %v, want ErrNotFound", err)
	}

	vpsFields := map[string]string{
		"host":     "203.0.113.10",
		"username": "ubuntu",
		"key_path": "~/.ssh/id_ed25519",
	}

	err = Save("vps", vpsFields)
	if err != nil {
		t.Fatalf("Save(vps): %v", err)
	}

	stagingFields := map[string]string{
		"host": "198.51.100.20",
	}

	err = Save("vps-staging", stagingFields)
	if err != nil {
		t.Fatalf("Save(vps-staging): %v", err)
	}

	gotVPS, err := Load("vps")
	if err != nil {
		t.Fatalf("Load(vps): %v", err)
	}

	if !reflect.DeepEqual(gotVPS, vpsFields) {
		t.Fatalf("Load(vps) = %v, want %v", gotVPS, vpsFields)
	}

	gotStaging, err := Load("vps-staging")
	if err != nil {
		t.Fatalf("Load(vps-staging): %v", err)
	}

	if !reflect.DeepEqual(gotStaging, stagingFields) {
		t.Fatalf("Load(vps-staging) = %v, want %v", gotStaging, stagingFields)
	}

	providers, err := List()
	if err != nil {
		t.Fatalf("List(): %v", err)
	}

	slices.Sort(providers)

	wantProviders := []string{"vps", "vps-staging"}
	if !reflect.DeepEqual(providers, wantProviders) {
		t.Fatalf("List() = %v, want %v", providers, wantProviders)
	}

	err = Delete("vps-staging")
	if err != nil {
		t.Fatalf("Delete(vps-staging): %v", err)
	}

	_, err = Load("vps-staging")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Load after Delete = %v, want ErrNotFound", err)
	}
	// Deleting a non-existent entry is a no-op.
	err = Delete("vps-staging")
	if err != nil {
		t.Fatalf("Delete(missing) = %v, want nil", err)
	}
}

func TestCredstore_RejectsInvalidProviderNames(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	invalid := []string{
		"",
		".",
		"..",
		"../evil",
		"a/b",
		`a\b`,
		"vps..staging",
		"vps staging",
	}

	for _, name := range invalid {
		err := Save(name, map[string]string{"host": "1.2.3.4"})
		if err == nil {
			t.Errorf("Save(%q) succeeded, want error", name)
		}

		_, err = Load(name)
		if err == nil {
			t.Errorf("Load(%q) succeeded, want error", name)
		}

		err = Delete(name)
		if err == nil {
			t.Errorf("Delete(%q) succeeded, want error", name)
		}
	}
}

func TestEntryPath_Errors(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	_, err := entryPath("")
	if !errors.Is(err, errProviderRequired) || err.Error() != "provider is required" {
		t.Fatalf("empty provider: %v", err)
	}

	_, err = entryPath("../x")
	want := `invalid provider name "../x": must match ^[a-zA-Z0-9._-]+$ without path traversal`

	if !errors.Is(err, errInvalidProvider) || err.Error() != want {
		t.Fatalf("invalid provider: %v", err)
	}
}

func TestList_NoStoreYet(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	providers, err := List()
	if err != nil || providers != nil {
		t.Fatalf("List() = %v, %v; want nil, nil", providers, err)
	}
}

func TestList_SkipsDirsAndOtherFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	err := Save("aws", map[string]string{"k": "v"})
	if err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(home, ".nextdeploy", dirName)

	err = os.Mkdir(filepath.Join(dir, "sub.enc"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	providers, err := List()
	if err != nil || !slices.Equal(providers, []string{"aws"}) {
		t.Fatalf("List() = %v, %v", providers, err)
	}
}

func TestLoad_CorruptStore(t *testing.T) {
	tests := []struct {
		name    string
		corrupt func(t *testing.T, dir string, key []byte)
		wantErr error
		wantMsg string
	}{
		{
			name: "short master key",
			corrupt: func(t *testing.T, dir string, _ []byte) {
				t.Helper()
				writeTestFile(t, filepath.Join(dir, masterFileName), []byte("short"))
			},
			wantErr: errMasterKeyLength,
			wantMsg: "master key has wrong length: 5 (want 32)",
		},
		{
			name: "truncated entry",
			corrupt: func(t *testing.T, dir string, _ []byte) {
				t.Helper()
				writeTestFile(t, filepath.Join(dir, "vps.enc"), []byte("abc"))
			},
			wantErr: errCiphertextShort,
			wantMsg: "decrypt entry: ciphertext too short",
		},
		{
			name: "tampered entry",
			corrupt: func(t *testing.T, dir string, _ []byte) {
				t.Helper()

				path := filepath.Join(dir, "vps.enc")

				blob, err := os.ReadFile(filepath.Clean(path))
				if err != nil {
					t.Fatal(err)
				}

				blob[len(blob)-1] ^= 0xff
				writeTestFile(t, path, blob)
			},
			wantErr: nil,
			wantMsg: "decrypt entry: open:",
		},
		{
			name: "entry is not JSON",
			corrupt: func(t *testing.T, dir string, key []byte) {
				t.Helper()

				blob, err := encrypt([]byte("not json"), key)
				if err != nil {
					t.Fatal(err)
				}

				writeTestFile(t, filepath.Join(dir, "vps.enc"), blob)
			},
			wantErr: nil,
			wantMsg: "parse entry:",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)

			err := Save("vps", map[string]string{"host": "h"})
			if err != nil {
				t.Fatal(err)
			}

			key, err := loadMasterKey()
			if err != nil {
				t.Fatal(err)
			}

			testCase.corrupt(t, filepath.Join(home, ".nextdeploy", dirName), key)

			_, err = Load("vps")
			if err == nil || !strings.HasPrefix(err.Error(), testCase.wantMsg) {
				t.Fatalf("Load err = %v, want prefix %q", err, testCase.wantMsg)
			}

			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Fatalf("Load err = %v, want %v", err, testCase.wantErr)
			}
		})
	}
}

func TestEncryptDecrypt(t *testing.T) {
	t.Parallel()

	key := make([]byte, masterKeyLen)

	blob, err := encrypt([]byte("secret"), key)
	if err != nil {
		t.Fatal(err)
	}

	plain, err := decrypt(blob, key)
	if err != nil || string(plain) != "secret" {
		t.Fatalf("decrypt = %q, %v", plain, err)
	}

	_, err = encrypt([]byte("x"), []byte("bad key"))
	if err == nil || !strings.HasPrefix(err.Error(), "aes cipher:") {
		t.Fatalf("bad key err = %v", err)
	}

	_, err = decrypt(blob, []byte("bad key"))
	if err == nil || !strings.HasPrefix(err.Error(), "aes cipher:") {
		t.Fatalf("bad key err = %v", err)
	}
}

func TestWriteFile0600(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "f")

	err := writeFile0600(path, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != storeFilePerm {
		t.Fatalf("stat = %v, %v", info, err)
	}

	// Renaming over a non-empty directory fails; the temp file must not leak.
	target := filepath.Join(dir, "occupied")
	writeTestFile(t, filepath.Join(target, "child"), []byte("x"))

	err = writeFile0600(target, []byte("data"))
	if err == nil || !strings.HasPrefix(err.Error(), "rename:") {
		t.Fatalf("err = %v, want rename error", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			t.Fatalf("temp file leaked: %s", entry.Name())
		}
	}

	err = writeFile0600(filepath.Join(dir, "missing", "f"), nil)
	if err == nil || !strings.HasPrefix(err.Error(), "create temp:") {
		t.Fatalf("err = %v, want create temp error", err)
	}
}

var errCause = errors.New("cause")

func TestAbandonTemp_AlreadyClosed(t *testing.T) {
	t.Parallel()

	tmp, err := os.CreateTemp(t.TempDir(), ".tmp-*")
	if err != nil {
		t.Fatal(err)
	}

	err = tmp.Close()
	if err != nil {
		t.Fatal(err)
	}

	got := abandonTemp(tmp, errCause)
	if !errors.Is(got, errCause) || got.Error() != "cause" {
		t.Fatalf("abandonTemp = %v, want only the cause", got)
	}

	_, statErr := os.Stat(tmp.Name())
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("temp file not removed: %v", statErr)
	}

	// Removing it a second time reports the failure alongside the cause.
	got = abandonTemp(tmp, errCause)
	if !errors.Is(got, errCause) || !strings.Contains(got.Error(), "remove abandoned temp") {
		t.Fatalf("abandonTemp = %v", got)
	}
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G703: test helper; every caller passes a path under t.TempDir().
	err = os.WriteFile(filepath.Clean(path), data, 0o600)
	if err != nil {
		t.Fatal(err)
	}
}
