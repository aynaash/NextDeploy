package secrets

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var errNoEntropy = errors.New("no entropy")

// limitedReader serves up to n zero bytes, then fails with errNoEntropy.
type limitedReader struct{ n int }

func (r *limitedReader) Read(buf []byte) (int, error) {
	if r.n <= 0 {
		return 0, errNoEntropy
	}

	count := min(len(buf), r.n)
	clear(buf[:count])
	r.n -= count

	return count, nil
}

// withRandReader swaps the package-global crypto/rand.Reader. Callers must
// not use t.Parallel.
func withRandReader(t *testing.T, reader *limitedReader) {
	t.Helper()

	orig := rand.Reader
	rand.Reader = reader

	t.Cleanup(func() { rand.Reader = orig })
}

func TestEncrypt_RandFailures(t *testing.T) {
	key := mustDeriveKey(t, "k")

	tests := []struct {
		name  string
		avail int
		run   func() error
	}{
		{
			name:  "Encrypt nonce",
			avail: 0,
			run: func() error {
				_, err := Encrypt([]byte("x"), key)

				return err
			},
		},
		{
			name:  "secret salt",
			avail: 0,
			run: func() error {
				_, err := encryptSecretValue([]byte("x"), key)

				return err
			},
		},
		{
			// The salt is read, then the nonce inside Encrypt fails.
			name:  "secret nonce after salt",
			avail: secretSaltLen,
			run: func() error {
				_, err := encryptSecretValue([]byte("x"), key)

				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			withRandReader(t, &limitedReader{n: test.avail})

			err := test.run()
			if !errors.Is(err, ErrEncryptFailed) {
				t.Fatalf("err = %v, want ErrEncryptFailed", err)
			}
		})
	}
}

func TestSecretManager_EncryptFailuresLeaveStateUntouched(t *testing.T) {
	mgr := newTestManager(t, "randfail")

	err := mgr.SetEncryptedSecret("KEPT", "kept-value-123")
	if err != nil {
		t.Fatalf("SetEncryptedSecret: %v", err)
	}

	kept := *mgr.secrets["KEPT"]

	withRandReader(t, &limitedReader{n: 0})

	err = mgr.SetEncryptedSecret("NEW_KEY", "value-123456")
	if !errors.Is(err, ErrEncryptFailed) {
		t.Fatalf("SetEncryptedSecret = %v, want ErrEncryptFailed", err)
	}

	if _, ok := mgr.secrets["NEW_KEY"]; ok {
		t.Fatal("a secret that failed to encrypt must not be stored")
	}

	// Re-encryption fails for every secret: rotation is best effort, so it
	// reports success and leaves the secret exactly as it was.
	err = mgr.RotateSecrets()
	if err != nil {
		t.Fatalf("RotateSecrets: %v", err)
	}

	if *mgr.secrets["KEPT"] != kept {
		t.Fatalf("secret changed by failed rotation: %+v, want %+v", *mgr.secrets["KEPT"], kept)
	}
}

func TestRotateSecret_KeyLookupFails(t *testing.T) {
	mgr := newTestManager(t, "rotate-nokey")
	mgr.cfg.App.Name = ""

	secret := newSecret("x", 1, true)

	err := mgr.rotateSecret("UNCACHED", secret, "new-key")
	if !errors.Is(err, errAppNameNotSet) {
		t.Fatalf("rotateSecret = %v, want errAppNameNotSet", err)
	}

	if secret.Version != 1 || secret.Value != "x" {
		t.Fatalf("secret modified: %+v", secret)
	}
}

func TestGeneratePlatformKey_KeyDirNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	mgr := newTestManager(t, "readonly")

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}

	appDir := filepath.Join(home, ".nextdeploy", "readonly")

	err = os.MkdirAll(appDir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G302: a read-only key directory is the point of this test.
	err = os.Chmod(appDir, 0o500)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: restoring owner write access so t.TempDir cleanup can remove it.
		chmodErr := os.Chmod(appDir, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	key, err := mgr.GeneratePlatformKey()
	if key != "" || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("GeneratePlatformKey = %q, %v; want permission error", key, err)
	}

	if mgr.IsKeyExist() {
		t.Fatal("no key file should have been written")
	}
}

func TestNewSecretManager_LoadsConfigFromWorkingDir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv(appNameEnv, "from-env")

	const yml = `target_type: vps
app:
  name: fromfile
  port: 3000
  environment: production
  domain:
    name: example.com
`

	err := os.WriteFile(filepath.Join(dir, config.ConfigFile), []byte(yml), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := NewSecretManager()
	if err != nil {
		t.Fatalf("NewSecretManager: %v", err)
	}

	// The file wins over the environment fallback.
	if mgr.cfg == nil || mgr.cfg.App.Name != "fromfile" {
		t.Fatalf("cfg = %+v, want app name fromfile", mgr.cfg)
	}
}
