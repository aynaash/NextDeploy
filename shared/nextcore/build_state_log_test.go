package nextcore

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// captureNextCoreLog sends NextCoreLogger to a buffer for the test.
func captureNextCoreLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer

	NextCoreLogger.SetOutput(&buf)
	t.Cleanup(func() { NextCoreLogger.SetOutput(os.Stderr) })

	return &buf
}

// Smoke repro: every first `ship` printed "ERROR Failed to read build lock
// file: ... no such file or directory". No lock yet is the normal first-build
// state; it only means "build", so it is not logged as an error.
func TestValidateBuildStateNoLockIsNotAnError(t *testing.T) {
	t.Chdir(t.TempDir())

	buf := captureNextCoreLog(t)

	err := ValidateBuildState(fpConfig())
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing lock must still force a build, got %v", err)
	}

	if strings.Contains(buf.String(), "ERROR") {
		t.Errorf("a missing build lock is logged as an error:\n%s", buf.String())
	}
}

// A new commit since the last build is the ordinary reason to rebuild, not an
// error.
func TestValidateBuildStateCommitChangeIsNotAnError(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}

	lock := fpBuildLock("0000000000000000000000000000000000000000", ConfigFingerprint(fpConfig()))
	writeLock(t, &lock)

	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "x"},
	} {
		out, runErr := exec.CommandContext(t.Context(), gitBin, args...).CombinedOutput() // #nosec G204 -- test-only, fixed binary.
		if runErr != nil {
			t.Fatalf("git %v: %v\n%s", args, runErr, out)
		}
	}

	buf := captureNextCoreLog(t)

	err = ValidateBuildState(fpConfig())
	if !errors.Is(err, errBuildLockCommitMismatch) {
		t.Fatalf("want a commit mismatch, got %v", err)
	}

	if strings.Contains(buf.String(), "ERROR") {
		t.Errorf("a commit change is logged as an error:\n%s", buf.String())
	}
}
