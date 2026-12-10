package nextcore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/aynaash/nextdeploy/v2/shared/git"
)

// dirtyHashUnknown is stored in build.lock when the working tree could not be
// fingerprinted. It never equals a computed fingerprint ("" or hex), so such a
// build is never reused.
const dirtyHashUnknown = "unknown"

// treeFingerprintArgs appends the pathspec of the fingerprint to a git
// command: the whole repository, not only the project directory (a monorepo
// package outside it can change the build), minus the build's own outputs,
// which change on every build.
func treeFingerprintArgs(command ...string) []string {
	return append(command, "--", ":(top)", ":(exclude).nextdeploy", ":(exclude).next")
}

// errDirtyTreeChanged is returned by ValidateBuildState when the uncommitted
// changes differ from the ones the last build was made from.
var errDirtyTreeChanged = errors.New("uncommitted changes differ from the last build")

// buildLockRecord is the on-disk build.lock: BuildLock plus the fingerprint
// of the uncommitted changes the build was made from.
type buildLockRecord struct {
	BuildLock

	// DirtyHash fingerprints the uncommitted changes (tracked diff and
	// untracked files) the build was made from; "" for a clean tree. The
	// commit and the dirty flag alone let a second edit on an already dirty
	// tree reuse the first edit's build.
	DirtyHash string `json:"dirty_hash,omitempty"`
}

// dirtyTreeFingerprint hashes the uncommitted changes in the repository that
// holds the current directory: the binary diff against HEAD and the path and
// content of every untracked, non-ignored file. A clean tree returns "".
func dirtyTreeFingerprint(ctx context.Context) (string, error) {
	diff, err := gitOutput(ctx, treeFingerprintArgs(
		"diff", "HEAD", "--binary", "--no-color", "--no-ext-diff", "--no-textconv")...)
	if err != nil {
		return "", err
	}

	untracked, err := gitOutput(ctx, treeFingerprintArgs("ls-files", "-z", "--others", "--exclude-standard")...)
	if err != nil {
		return "", err
	}

	if len(diff) == 0 && len(untracked) == 0 {
		return "", nil
	}

	sum := sha256.New()
	_, _ = sum.Write(fmt.Appendf(nil, "v1\x00diff\x00%d\x00", len(diff)))
	_, _ = sum.Write(diff)

	for name := range bytes.SplitSeq(untracked, []byte{0}) {
		if len(name) == 0 {
			continue
		}

		content, digestErr := untrackedFileDigest(string(name))
		if digestErr != nil {
			return "", digestErr
		}

		_, _ = sum.Write(fmt.Appendf(nil, "untracked\x00%s\x00%s\x00", name, content))
	}

	return hex.EncodeToString(sum.Sum(nil)), nil
}

// untrackedFileDigest returns the sha256 of an untracked file's content, of a
// symlink's target, or a marker for a directory (a nested repository).
func untrackedFileDigest(path string) (string, error) {
	path = filepath.Clean(path)

	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("fingerprint %s: %w", path, err)
	}

	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, linkErr := os.Readlink(path)
		if linkErr != nil {
			return "", fmt.Errorf("fingerprint %s: %w", path, linkErr)
		}

		return "link:" + target, nil
	case info.IsDir():
		return "dir", nil
	}

	file, err := os.Open(path) // #nosec G304 -- path is an untracked file git listed in this repository.
	if err != nil {
		return "", fmt.Errorf("fingerprint %s: %w", path, err)
	}

	sum := sha256.New()

	_, err = io.Copy(sum, file)

	err = errors.Join(err, file.Close())
	if err != nil {
		return "", fmt.Errorf("fingerprint %s: %w", path, err)
	}

	return hex.EncodeToString(sum.Sum(nil)), nil
}

// gitOutput runs git with args in the current directory and returns stdout.
func gitOutput(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- args are literals from this file.

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}

	return out, nil
}

// checkDirtyTree compares the uncommitted changes with the ones lock's build
// was made from. A dirty tree against a clean build is
// errBuildLockDirtyMismatch. Same commit, both dirty: the dirty flag can't tell one
// uncommitted edit from the next, so the changes themselves are compared. A
// lock from before dirty_hash existed reads as "" (clean), so it is reused
// only on a tree whose changes are all build output.
func checkDirtyTree(lock *buildLockRecord) error {
	if git.IsDirty(context.Background()) && !lock.GitDirty {
		return errBuildLockDirtyMismatch
	}

	current, err := dirtyTreeFingerprint(context.Background())
	if err != nil {
		return fmt.Errorf("%w: %w", errDirtyTreeChanged, err)
	}

	if current != lock.DirtyHash {
		NextCoreLogger.Info("Uncommitted changes differ from the last build; rebuilding")

		return errDirtyTreeChanged
	}

	return nil
}

// treeFingerprintOrUnknown is dirtyTreeFingerprint for the build side: a
// failure records dirtyHashUnknown, which forces the next build instead of
// failing this one.
func treeFingerprintOrUnknown(ctx context.Context) string {
	hash, err := dirtyTreeFingerprint(ctx)
	if err != nil {
		NextCoreLogger.Debug("Could not fingerprint uncommitted changes (%v); the next build will not be skipped", err)

		return dirtyHashUnknown
	}

	return hash
}

// invalidateBuildLock removes build.lock before a build starts, so a build
// that fails or crashes part-way leaves no lock vouching for its half-written
// output. createBuildLock writes a new one as the last step.
func invalidateBuildLock() error {
	err := os.Remove(BuildLockFileName)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", BuildLockFileName, err)
	}

	return nil
}
