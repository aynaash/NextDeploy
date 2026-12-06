package credstore

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var errNoEntropy = errors.New("no entropy")

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errNoEntropy }

func TestCredstore_HomeUnset(t *testing.T) {
	t.Setenv("HOME", "")

	_, err := Load("vps")
	if err == nil || !strings.HasPrefix(err.Error(), "get home:") {
		t.Fatalf("Load err = %v, want get home error", err)
	}

	err = Save("vps", map[string]string{"k": "v"})
	if err == nil || !strings.HasPrefix(err.Error(), "get home:") {
		t.Fatalf("Save err = %v, want get home error", err)
	}

	err = Delete("vps")
	if err == nil || !strings.HasPrefix(err.Error(), "get home:") {
		t.Fatalf("Delete err = %v, want get home error", err)
	}

	providers, err := List()
	if err == nil || providers != nil || !strings.HasPrefix(err.Error(), "get home:") {
		t.Fatalf("List = %v, %v; want get home error", providers, err)
	}
}

// storeDir saves one entry so the master key and store dir exist, and returns
// the store dir.
func storeDir(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)

	err := Save("seed", map[string]string{"k": "v"})
	if err != nil {
		t.Fatal(err)
	}

	return filepath.Join(home, ".nextdeploy", dirName)
}

func TestCredstore_EntryIsDirectory(t *testing.T) {
	dir := storeDir(t)
	// A non-empty directory where the entry file belongs: reads fail with
	// something other than "not exist", removes and renames fail too.
	writeTestFile(t, filepath.Join(dir, "vps.enc", "child"), []byte("x"))

	_, err := Load("vps")
	if err == nil || errors.Is(err, ErrNotFound) || !strings.HasPrefix(err.Error(), "read entry:") {
		t.Fatalf("Load err = %v, want read entry error", err)
	}

	err = Save("vps", map[string]string{"k": "v"})
	if err == nil || !strings.HasPrefix(err.Error(), "rename:") {
		t.Fatalf("Save err = %v, want rename error", err)
	}

	err = Delete("vps")
	if err == nil || !strings.HasPrefix(err.Error(), "remove entry:") {
		t.Fatalf("Delete err = %v, want remove entry error", err)
	}

	// The failed Save must not leave a temp file behind or break List.
	providers, err := List()
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range providers {
		if strings.HasPrefix(p, ".tmp-") {
			t.Fatalf("temp file leaked: %v", providers)
		}
	}
}

func TestCredstore_MasterKeyUnreadable(t *testing.T) {
	dir := storeDir(t)

	keyPath := filepath.Join(dir, masterFileName)

	err := os.Remove(keyPath)
	if err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, filepath.Join(keyPath, "child"), []byte("x"))

	_, err = Load("seed")
	if err == nil || errors.Is(err, ErrNotFound) || !strings.HasPrefix(err.Error(), "read master key:") {
		t.Fatalf("Load err = %v, want read master key error", err)
	}

	// Save must not silently replace an unreadable key with a fresh one.
	err = Save("seed", map[string]string{"k": "v2"})
	if err == nil || !strings.HasPrefix(err.Error(), "read master key:") {
		t.Fatalf("Save err = %v, want read master key error", err)
	}
}

func TestSave_WrongLengthMasterKeyIsNotReplaced(t *testing.T) {
	dir := storeDir(t)

	keyPath := filepath.Join(dir, masterFileName)
	writeTestFile(t, keyPath, []byte("short"))

	err := Save("vps", map[string]string{"k": "v"})
	if !errors.Is(err, errMasterKeyLength) {
		t.Fatalf("Save err = %v, want errMasterKeyLength", err)
	}

	got, err := os.ReadFile(filepath.Clean(keyPath))
	if err != nil || string(got) != "short" {
		t.Fatalf("master key = %q, %v; want untouched", got, err)
	}
}

func TestList_StoreDirIsFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	writeTestFile(t, filepath.Join(home, ".nextdeploy", dirName), []byte("x"))

	providers, err := List()
	if err == nil || providers != nil || !strings.HasPrefix(err.Error(), "read dir:") {
		t.Fatalf("List = %v, %v; want read dir error", providers, err)
	}
}

func TestSave_CannotCreateStoreDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)

	parent := filepath.Join(home, ".nextdeploy")

	err := os.Mkdir(parent, 0o500)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: restore traversal so t.TempDir cleanup can remove it.
		chmodErr := os.Chmod(parent, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	err = Save("vps", map[string]string{"k": "v"})
	if err == nil || !strings.HasPrefix(err.Error(), "create credstore dir:") {
		t.Fatalf("Save err = %v, want create credstore dir error", err)
	}

	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Save err = %v, want os.ErrPermission", err)
	}
}

// Not parallel: swaps the package-global crypto/rand.Reader. Parallel tests
// in this package only start after every sequential test has returned.
func TestRandFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	orig := rand.Reader
	rand.Reader = failingReader{}

	t.Cleanup(func() { rand.Reader = orig })

	err := Save("vps", map[string]string{"k": "v"})
	if !errors.Is(err, errNoEntropy) || !strings.HasPrefix(err.Error(), "generate master key:") {
		t.Fatalf("Save err = %v, want generate master key error", err)
	}

	_, statErr := os.Stat(filepath.Join(home, ".nextdeploy", dirName, masterFileName))
	if !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("master key written despite failure: %v", statErr)
	}

	_, err = encrypt([]byte("x"), make([]byte, masterKeyLen))
	if !errors.Is(err, errNoEntropy) || !strings.HasPrefix(err.Error(), "generate nonce:") {
		t.Fatalf("encrypt err = %v, want generate nonce error", err)
	}

	// With a key already on disk, Save fails at the encryption step instead.
	rand.Reader = orig

	err = Save("seed", map[string]string{"k": "v"})
	if err != nil {
		t.Fatal(err)
	}

	rand.Reader = failingReader{}

	err = Save("vps", map[string]string{"k": "v"})
	if !errors.Is(err, errNoEntropy) || !strings.HasPrefix(err.Error(), "encrypt: generate nonce:") {
		t.Fatalf("Save err = %v, want encrypt error", err)
	}
}
