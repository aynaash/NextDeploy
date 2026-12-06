// Command decrypt restores nextdeploy.yml and .env in the current directory
// from their .enc copies, using the master key in ~/app/.nextdeploykeys. It
// does nothing when Doppler supplies the secrets instead.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/aynaash/nextdeploy/v2/shared/secrets"
)

// decryptedFileMode keeps the restored secrets owner-only.
const decryptedFileMode = 0o600

// secretDecrypter is the part of secrets.SecretManager this command uses.
type secretDecrypter interface {
	IsDopplerEnabled() bool
	DecryptFile(filename string, key []byte) (string, error)
}

func main() {
	newManager := func() (secretDecrypter, error) { return secrets.NewSecretManager() }

	fmt.Print(run(newManager, os.UserHomeDir, "."))
}

// run performs the whole command and returns the line to print: the success
// message or what went wrong. Files are read from and written to dir.
func run(newManager func() (secretDecrypter, error), homeDir func() (string, error), dir string) string {
	manager, err := newManager()
	if err != nil {
		return fmt.Sprintln("Failed to initialize SecretManager:", err)
	}

	if manager.IsDopplerEnabled() {
		return fmt.Sprintln("Doppler is enabled, no need for this whole process...")
	}

	master, failure := readMasterKey(homeDir)
	if failure != "" {
		return failure
	}

	return decryptAll(manager, master, dir)
}

// readMasterKey loads ~/app/.nextdeploykeys/master.key. On failure it
// returns the message to print instead.
func readMasterKey(homeDir func() (string, error)) (master []byte, failure string) {
	home, err := homeDir()
	if err != nil {
		return nil, fmt.Sprintln("Failed to get home directory:", err)
	}

	keyPath := filepath.Join(home, "app", ".nextdeploykeys", "master.key")

	master, err = os.ReadFile(filepath.Clean(keyPath))
	if err != nil {
		return nil, fmt.Sprintf("Failed to read encryption key from %s: %v\n", keyPath, err)
	}

	return master, ""
}

// decryptAll decrypts both files first and only then writes them, so a bad
// key never leaves one file restored and the other not. It returns the line
// to print.
func decryptAll(manager secretDecrypter, master []byte, dir string) string {
	nextdeployYML, err := manager.DecryptFile(filepath.Join(dir, "nextdeploy.yml.enc"), master)
	if err != nil {
		return fmt.Sprintln("Failed to decrypt nextdeploy.yml:", err)
	}

	envFile, err := manager.DecryptFile(filepath.Join(dir, ".env.enc"), master)
	if err != nil {
		return fmt.Sprintln("Failed to decrypt .env file:", err)
	}

	err = os.WriteFile(filepath.Join(dir, "nextdeploy.yml"), []byte(nextdeployYML), decryptedFileMode)
	if err != nil {
		return fmt.Sprintln("Failed to write decrypted nextdeploy.yml:", err)
	}

	err = os.WriteFile(filepath.Join(dir, ".env"), []byte(envFile), decryptedFileMode)
	if err != nil {
		return fmt.Sprintln("Failed to write decrypted .env file:", err)
	}

	return "Files decrypted successfully with mode 0600.\n"
}
