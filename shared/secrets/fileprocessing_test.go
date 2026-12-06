package secrets

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEncryptFileDecryptFile_RoundTrip(t *testing.T) {
	mgr := newTestManager(t, "fileenc")
	dir := t.TempDir()
	path := filepath.Join(dir, "nextdeploy.yml")
	content := "app:\n  name: demo\n"

	err := os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	err = mgr.EncryptFile(path, []byte("file-password"))
	if err != nil {
		t.Fatalf("EncryptFile: %v", err)
	}

	encPath := path + encSuffix

	info, err := os.Stat(encPath)
	if err != nil || info.Mode().Perm() != secretFileMode {
		t.Fatalf("encrypted file mode = %v, err %v", info, err)
	}

	got, err := mgr.DecryptFile(encPath, []byte("file-password"))
	if err != nil || got != content {
		t.Fatalf("DecryptFile = %q, %v", got, err)
	}

	_, err = mgr.DecryptFile(encPath, []byte("wrong-password"))
	if err == nil {
		t.Fatal("DecryptFile with wrong key: want error")
	}
}

func TestDecryptFile_Errors(t *testing.T) {
	mgr := newTestManager(t, "filedec")
	dir := t.TempDir()

	_, err := mgr.DecryptFile(filepath.Join(dir, "plain.txt"), []byte("k"))
	if !errors.Is(err, errNotEncryptedFile) {
		t.Fatalf("DecryptFile(no .enc) = %v, want errNotEncryptedFile", err)
	}

	if err.Error() != "file "+filepath.Join(dir, "plain.txt")+" is not an encrypted file" {
		t.Fatalf("error text changed: %q", err.Error())
	}

	_, err = mgr.DecryptFile(filepath.Join(dir, "missing.enc"), []byte("k"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("DecryptFile(missing) = %v, want ErrNotExist", err)
	}

	shortPath := filepath.Join(dir, "short.enc")

	err = os.WriteFile(shortPath, []byte("tiny"), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, err = mgr.DecryptFile(shortPath, []byte("k"))
	if !errors.Is(err, errEncryptedFileTooShort) {
		t.Fatalf("DecryptFile(short) = %v, want errEncryptedFileTooShort", err)
	}

	if err.Error() != "file "+shortPath+" is too short to be a valid encrypted file" {
		t.Fatalf("error text changed: %q", err.Error())
	}
}

func TestEncryptToFile_Errors(t *testing.T) {
	mgr := newTestManager(t, "fileerr")
	dir := t.TempDir()

	err := mgr.encryptToFile(filepath.Join(dir, "missing"), filepath.Join(dir, "out.enc"), "pw")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("encryptToFile(missing input) = %v, want ErrNotExist", err)
	}

	input := filepath.Join(dir, "in.env")

	err = os.WriteFile(input, []byte("A=1\n"), 0o600)
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	err = mgr.encryptToFile(input, filepath.Join(dir, "no-such-dir", "out.enc"), "pw")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("encryptToFile(bad output dir) = %v, want ErrNotExist", err)
	}
}

func TestSealFileContents(t *testing.T) {
	plaintext := []byte("payload")

	first, err := sealFileContents(plaintext, "pw")
	if err != nil {
		t.Fatalf("sealFileContents: %v", err)
	}

	second, err := sealFileContents(plaintext, "pw")
	if err != nil {
		t.Fatalf("sealFileContents: %v", err)
	}

	if bytes.Equal(first[:encSaltLen], second[:encSaltLen]) {
		t.Fatal("salt reused across encryptions")
	}

	gcm, err := newGCM("pw", first[:encSaltLen])
	if err != nil {
		t.Fatalf("newGCM: %v", err)
	}

	if want := encSaltLen + encNonceLen + len(plaintext) + gcm.Overhead(); len(first) != want {
		t.Fatalf("sealed length = %d, want %d", len(first), want)
	}

	nonce := first[encSaltLen : encSaltLen+encNonceLen]

	got, err := gcm.Open(nil, nonce, first[encSaltLen+encNonceLen:], nil)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

func TestEncryptEnvFile(t *testing.T) {
	t.Run("no env files returns empty map", func(t *testing.T) {
		t.Chdir(t.TempDir())

		mgr := newTestManager(t, "envenc")

		results, err := mgr.EncryptEnvFile("master")
		if err != nil {
			t.Fatalf("EncryptEnvFile: %v", err)
		}

		if len(results) != 0 {
			t.Fatalf("results = %v, want empty", results)
		}
	})

	t.Run("encrypts each env file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		err := os.WriteFile(filepath.Join(dir, "prod.env"), []byte("A=1\n"), 0o600)
		if err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		mgr := newTestManager(t, "envenc")

		results, err := mgr.EncryptEnvFile("master")
		if err != nil {
			t.Fatalf("EncryptEnvFile: %v", err)
		}

		cwd, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}

		src := filepath.Join(cwd, "prod.env")
		if results[src] != src+encSuffix || len(results) != 1 {
			t.Fatalf("results = %v", results)
		}

		got, err := mgr.DecryptFile(results[src], []byte("master"))
		if err != nil || got != "A=1\n" {
			t.Fatalf("DecryptFile = %q, %v", got, err)
		}
	})

	t.Run("unreadable env file fails", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		if os.Geteuid() == 0 {
			t.Skip("root reads mode-0 files")
		}

		err := os.WriteFile(filepath.Join(dir, "broken.env"), []byte("A=1\n"), 0)
		if err != nil {
			t.Fatalf("WriteFile: %v", err)
		}

		mgr := newTestManager(t, "envenc")

		_, err = mgr.EncryptEnvFile("master")
		if !errors.Is(err, ErrEncryptionFailed) {
			t.Fatalf("EncryptEnvFile = %v, want ErrEncryptionFailed", err)
		}
	})

	t.Run("glob characters in the directory path are literal", func(t *testing.T) {
		// Globbing cwd/*.env used to fail with ErrBadPattern for "app[1"
		// and match the wrong paths for "app[1]".
		dir := filepath.Join(t.TempDir(), "app[1]")

		err := os.Mkdir(dir, 0o700)
		if err != nil {
			t.Fatalf("Mkdir: %v", err)
		}

		t.Chdir(dir)

		for name, data := range map[string]string{"prod.env": "A=1\n", ".env": "B=2\n", "notes.txt": "x"} {
			err = os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600)
			if err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}

		// A directory named like an env file is skipped, not encrypted.
		err = os.Mkdir(filepath.Join(dir, "dir.env"), 0o700)
		if err != nil {
			t.Fatalf("Mkdir: %v", err)
		}

		mgr := newTestManager(t, "envenc")

		results, err := mgr.EncryptEnvFile("master")
		if err != nil {
			t.Fatalf("EncryptEnvFile: %v", err)
		}

		cwd, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}

		if len(results) != 2 || results[filepath.Join(cwd, "prod.env")] == "" || results[filepath.Join(cwd, ".env")] == "" {
			t.Fatalf("results = %v, want prod.env and .env", results)
		}
	})

	t.Run("unreadable working directory fails", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root lists mode-0 directories")
		}

		dir := t.TempDir()
		t.Chdir(dir)

		err := os.Chmod(dir, 0o300) //nolint:gosec // G302: write+search but no read, so the listing fails.
		if err != nil {
			t.Fatalf("Chmod: %v", err)
		}

		t.Cleanup(func() {
			restoreErr := os.Chmod(dir, 0o700) //nolint:gosec // G302: restore so TempDir cleanup works.
			if restoreErr != nil {
				t.Logf("restore %s: %v", dir, restoreErr)
			}
		})

		_, err = newTestManager(t, "envenc").EncryptEnvFile("master")
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("EncryptEnvFile = %v, want a permission error", err)
		}
	})
}
