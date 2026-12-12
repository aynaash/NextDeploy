// Command releasesign signs a release's checksums.txt with the NextDeploy
// minisign release key. GoReleaser runs it from the `signs:` section of
// .goreleaser.yml:
//
//	go run ./tools/releasesign -in dist/checksums.txt -out dist/checksums.txt.minisig
//
// The key comes from the environment, never from a file in the repo:
//
//	MINISIGN_KEY       the encrypted minisign secret key file's contents
//	MINISIGN_PASSWORD  its password
//
// Both are GitHub secrets of the release workflow. Either one missing fails
// the release: an unsigned release would be refused by every binary from
// updater.FirstSignedVersion on. A real release (not -snapshot) must also be
// signed by the key whose public half the binaries embed, so a wrong secret
// fails here instead of shipping a release nobody can install.
//
// It is a Go program, not the minisign CLI, so CI needs nothing but the Go
// toolchain it already has, at the version go.mod pins (aead.dev/minisign).
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"aead.dev/minisign"

	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2

	envKey      = "MINISIGN_KEY"
	envPassword = "MINISIGN_PASSWORD"

	// sigPerm: the signature is a public release asset.
	sigPerm = 0o644
)

var (
	errMissingSecret = errors.New("missing signing secret")
	errForeignKey    = errors.New("the signing key is not the NextDeploy release key the binaries embed")
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stderr))
}

// run signs -in into -out with the key from getenv, and returns the exit
// code. Errors go to stderr.
func run(args []string, getenv func(string) string, stderr io.Writer) int {
	flags := flag.NewFlagSet("releasesign", flag.ContinueOnError)
	flags.SetOutput(stderr)
	inPath := flags.String("in", "", "file to sign (checksums.txt)")
	outPath := flags.String("out", "", "signature to write (checksums.txt.minisig)")
	snapshot := flags.Bool("snapshot", false,
		"a goreleaser --snapshot build: allow a key other than the release key (for testing the pipeline)")

	if flags.Parse(args) != nil || *inPath == "" || *outPath == "" {
		writeLine(stderr, "usage: releasesign -in FILE -out FILE.minisig [-snapshot]")

		return exitUsage
	}

	job := signJob{inPath: *inPath, outPath: *outPath, trusted: updater.VerifyReleaseSignature, now: time.Now()}
	if *snapshot {
		job.trusted = anyKey
	}

	err := sign(&job, getenv)
	if err != nil {
		writeLine(stderr, "releasesign: "+err.Error())

		return exitFail
	}

	return exitOK
}

// signJob is one signature to make.
type signJob struct {
	inPath  string
	outPath string
	// trusted reports whether a signature is by a key the binaries trust:
	// the embedded release key, or any key for a snapshot.
	trusted func(message, sig []byte) bool
	now     time.Time
}

// anyKey trusts every key: a snapshot build may sign with a throwaway key.
func anyKey([]byte, []byte) bool { return true }

// sign writes a minisign signature of job.inPath to job.outPath.
func sign(job *signJob, getenv func(string) string) error {
	key, err := loadKey(getenv)
	if err != nil {
		return err
	}

	message, err := os.ReadFile(filepath.Clean(job.inPath))
	if err != nil {
		return fmt.Errorf("read %s: %w", job.inPath, err)
	}

	trusted := "timestamp:" + strconv.FormatInt(job.now.Unix(), 10) + "\tfile:" + filepath.Base(job.inPath)
	sig := minisign.SignWithComments(key, message, trusted, "signature from the NextDeploy release key")

	if !job.trusted(message, sig) {
		return fmt.Errorf("%w (key ID %X): check the %s secret", errForeignKey, key.ID(), envKey)
	}

	// #nosec G703 -- the path is GoReleaser's own signature path, passed by .goreleaser.yml.
	err = os.WriteFile(filepath.Clean(job.outPath), sig, sigPerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", job.outPath, err)
	}

	return nil
}

// loadKey decrypts the secret key from the environment.
func loadKey(getenv func(string) string) (minisign.PrivateKey, error) {
	keyText := getenv(envKey)
	password := getenv(envPassword)

	if keyText == "" || password == "" {
		return minisign.PrivateKey{}, fmt.Errorf("%w: set both %s and %s (GitHub secrets of the release workflow)",
			errMissingSecret, envKey, envPassword)
	}

	key, err := minisign.DecryptKey(password, []byte(keyText))
	if err != nil {
		return minisign.PrivateKey{}, fmt.Errorf("decrypt %s: %w", envKey, err)
	}

	return key, nil
}

// writeLine writes msg and a newline; a failed write to stderr has nowhere
// else to go.
func writeLine(w io.Writer, msg string) {
	_, err := fmt.Fprintln(w, msg)
	if err != nil {
		return
	}
}
