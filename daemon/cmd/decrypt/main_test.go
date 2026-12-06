package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var (
	errInit    = errors.New("init failed")
	errNoHome  = errors.New("no home")
	errBadKey  = errors.New("bad key")
	errUnknown = errors.New("unexpected file")
)

// fakeDecrypter "decrypts" by prefixing the key to the file's base name.
type fakeDecrypter struct {
	doppler  bool
	failFile string
}

func (f fakeDecrypter) IsDopplerEnabled() bool { return f.doppler }

func (f fakeDecrypter) DecryptFile(filename string, key []byte) (string, error) {
	base := filepath.Base(filename)
	if base == f.failFile {
		return "", errBadKey
	}

	if !strings.HasSuffix(base, ".enc") {
		return "", errUnknown
	}

	return string(key) + ":" + base, nil
}

func managerOf(decrypter fakeDecrypter) func() (secretDecrypter, error) {
	return func() (secretDecrypter, error) { return decrypter, nil }
}

// homeWithKey returns a home directory holding a master key.
func homeWithKey(t *testing.T) func() (string, error) {
	t.Helper()

	home := t.TempDir()
	keyDir := filepath.Join(home, "app", ".nextdeploykeys")

	err := os.MkdirAll(keyDir, 0o700)
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	err = os.WriteFile(filepath.Join(keyDir, "master.key"), []byte("K"), 0o600)
	if err != nil {
		t.Fatalf("write key: %v", err)
	}

	return func() (string, error) { return home, nil }
}

func TestRun_DecryptsBothFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	got := run(managerOf(fakeDecrypter{doppler: false, failFile: ""}), homeWithKey(t), dir)
	if got != "Files decrypted successfully with mode 0600.\n" {
		t.Fatalf("run() = %q", got)
	}

	for name, want := range map[string]string{"nextdeploy.yml": "K:nextdeploy.yml.enc", ".env": "K:.env.enc"} {
		path := filepath.Join(dir, name)

		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		if string(data) != want {
			t.Errorf("%s = %q, want %q", name, data, want)
		}

		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}

		if info.Mode().Perm() != decryptedFileMode {
			t.Errorf("%s mode = %o, want %o", name, info.Mode().Perm(), decryptedFileMode)
		}
	}
}

func TestRun_Failures(t *testing.T) {
	t.Parallel()

	noHome := func() (string, error) { return "", errNoHome }
	emptyHome := func() (string, error) { return t.TempDir(), nil }
	failingInit := func() (secretDecrypter, error) { return nil, errInit }

	for _, testCase := range []struct {
		name       string
		newManager func() (secretDecrypter, error)
		homeDir    func() (string, error)
		want       string
	}{
		{
			name: "init", newManager: failingInit, homeDir: noHome,
			want: "Failed to initialize SecretManager: init failed\n",
		},
		{
			name: "doppler", newManager: managerOf(fakeDecrypter{doppler: true, failFile: ""}), homeDir: noHome,
			want: "Doppler is enabled, no need for this whole process...\n",
		},
		{
			name: "home", newManager: managerOf(fakeDecrypter{doppler: false, failFile: ""}), homeDir: noHome,
			want: "Failed to get home directory: no home\n",
		},
		{
			name: "key", newManager: managerOf(fakeDecrypter{doppler: false, failFile: ""}), homeDir: emptyHome,
			want: "Failed to read encryption key from ",
		},
		{
			name: "yml", newManager: managerOf(fakeDecrypter{doppler: false, failFile: "nextdeploy.yml.enc"}),
			homeDir: homeWithKey(t), want: "Failed to decrypt nextdeploy.yml: bad key\n",
		},
		{
			name: "env", newManager: managerOf(fakeDecrypter{doppler: false, failFile: ".env.enc"}),
			homeDir: homeWithKey(t), want: "Failed to decrypt .env file: bad key\n",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()

			got := run(testCase.newManager, testCase.homeDir, dir)
			if !strings.HasPrefix(got, testCase.want) {
				t.Errorf("run() = %q, want prefix %q", got, testCase.want)
			}

			// A failed run must not leave a half-restored pair behind.
			_, err := os.Stat(filepath.Join(dir, "nextdeploy.yml"))
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("nextdeploy.yml written despite failure (stat err %v)", err)
			}
		})
	}
}

func TestDecryptAll_WriteFailures(t *testing.T) {
	t.Parallel()

	manager := fakeDecrypter{doppler: false, failFile: ""}

	// nextdeploy.yml is a directory, so writing it fails.
	ymlBlocked := t.TempDir()

	err := os.Mkdir(filepath.Join(ymlBlocked, "nextdeploy.yml"), 0o700)
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	got := decryptAll(manager, []byte("K"), ymlBlocked)
	if !strings.HasPrefix(got, "Failed to write decrypted nextdeploy.yml:") {
		t.Errorf("decryptAll(yml blocked) = %q", got)
	}

	// .env is a directory, so the second write fails.
	envBlocked := t.TempDir()

	err = os.Mkdir(filepath.Join(envBlocked, ".env"), 0o700)
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	got = decryptAll(manager, []byte("K"), envBlocked)
	if !strings.HasPrefix(got, "Failed to write decrypted .env file:") {
		t.Errorf("decryptAll(env blocked) = %q", got)
	}
}
