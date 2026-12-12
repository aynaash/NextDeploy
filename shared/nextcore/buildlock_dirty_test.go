package nextcore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dirtyProject is a committed pipeline project in a temp git repo, made the
// current directory, with one uncommitted edit.
func dirtyProject(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	writePipelineProject(t, dir)
	writeAssetTestFile(t, filepath.Join(dir, "app", "page.tsx"), "export default 1\n")
	initPipelineGitRepo(t, dir)
	t.Chdir(dir)

	writeAssetTestFile(t, filepath.Join(dir, "app", "page.tsx"), "export default 2\n")

	return dir
}

func TestValidateBuildStateDetectsEditAfterDirtyBuild(t *testing.T) {
	dir := dirtyProject(t)

	_, err := RefreshMetadata()
	if err != nil {
		t.Fatalf("RefreshMetadata: %v", err)
	}

	err = ValidateBuildState(fpConfig())
	if err != nil {
		t.Fatalf("the dirty build should be reusable before any new edit: %v", err)
	}

	// The second edit on the still-dirty tree: same commit, same dirty flag.
	writeAssetTestFile(t, filepath.Join(dir, "app", "page.tsx"), "export default 3\n")

	err = ValidateBuildState(fpConfig())
	if !errors.Is(err, errDirtyTreeChanged) {
		t.Fatalf("err = %v, want errDirtyTreeChanged", err)
	}
}

func TestValidateBuildStateDetectsNewUntrackedFile(t *testing.T) {
	dir := dirtyProject(t)

	_, err := RefreshMetadata()
	if err != nil {
		t.Fatalf("RefreshMetadata: %v", err)
	}

	writeAssetTestFile(t, filepath.Join(dir, "app", "new.tsx"), "export const x = 1\n")

	err = ValidateBuildState(fpConfig())
	if !errors.Is(err, errDirtyTreeChanged) {
		t.Fatalf("err = %v, want errDirtyTreeChanged", err)
	}
}

func TestValidateBuildStateDetectsRevertToClean(t *testing.T) {
	dir := dirtyProject(t)

	_, err := RefreshMetadata()
	if err != nil {
		t.Fatalf("RefreshMetadata: %v", err)
	}

	runPipelineGit(t, dir, "checkout", "--", "app/page.tsx")

	err = ValidateBuildState(fpConfig())
	if !errors.Is(err, errDirtyTreeChanged) {
		t.Fatalf("err = %v, want errDirtyTreeChanged after the edit was reverted", err)
	}
}

func TestDirtyTreeFingerprintIgnoresBuildOutput(t *testing.T) {
	dir := dirtyProject(t)

	before, err := dirtyTreeFingerprint(t.Context())
	if err != nil || before == "" {
		t.Fatalf("fingerprint = %q, %v; want a dirty hash", before, err)
	}

	writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy", "anything"), "x")
	writeAssetTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), "changed")

	after, err := dirtyTreeFingerprint(t.Context())
	if err != nil || after != before {
		t.Errorf("build output changed the fingerprint: %q -> %q (%v)", before, after, err)
	}
}

func TestDirtyTreeFingerprintCleanTree(t *testing.T) {
	dir := t.TempDir()
	initPipelineGitRepo(t, dir)
	t.Chdir(dir)

	got, err := dirtyTreeFingerprint(t.Context())
	if err != nil || got != "" {
		t.Errorf("fingerprint = %q, %v; want \"\" for a clean tree", got, err)
	}
}

func TestTreeFingerprintOrUnknownOutsideRepo(t *testing.T) {
	isolatePipelineGit(t)
	t.Chdir(t.TempDir())

	if got := treeFingerprintOrUnknown(t.Context()); got != dirtyHashUnknown {
		t.Errorf("got %q, want %q", got, dirtyHashUnknown)
	}
}

func TestValidateBuildStateFailsWhenFingerprintFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}

	dir := dirtyProject(t)

	_, err := RefreshMetadata()
	if err != nil {
		t.Fatalf("RefreshMetadata: %v", err)
	}

	// An untracked file git lists but we cannot read.
	path := filepath.Join(dir, "app", "secret.tsx")
	writeAssetTestFile(t, path, "x")

	err = os.Chmod(path, 0o000)
	if err != nil {
		t.Fatal(err)
	}

	err = ValidateBuildState(fpConfig())
	if !errors.Is(err, errDirtyTreeChanged) || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("err = %v, want a fingerprint failure", err)
	}
}

func TestUntrackedFileDigest(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeAssetTestFile(t, filepath.Join(dir, "file"), "x")

	err := os.Symlink("file", filepath.Join(dir, "link"))
	if err != nil {
		t.Fatal(err)
	}

	err = os.Mkdir(filepath.Join(dir, "nested"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{
		"file":   "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881",
		"link":   "link:file",
		"nested": "dir",
	} {
		got, digestErr := untrackedFileDigest(name)
		if digestErr != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, digestErr, want)
		}
	}

	_, err = untrackedFileDigest("missing")
	if err == nil {
		t.Error("a missing file should fail")
	}
}

func TestInvalidateBuildLock(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	err := invalidateBuildLock()
	if err != nil {
		t.Fatalf("missing lock: %v", err)
	}

	writeAssetTestFile(t, filepath.Join(dir, BuildLockFileName), "{}")

	err = invalidateBuildLock()
	if err != nil {
		t.Fatalf("invalidateBuildLock: %v", err)
	}

	_, err = os.Stat(BuildLockFileName)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lock still present: %v", err)
	}

	// A non-empty directory where the lock goes cannot be removed.
	writeAssetTestFile(t, filepath.Join(dir, BuildLockFileName, "x"), "x")

	err = invalidateBuildLock()
	if err == nil {
		t.Error("want an error for an unremovable lock")
	}
}

// TestFailedBuildDropsOldLock pins the lock as the commit point: a build that
// fails part-way leaves no lock vouching for its half-written output.
func TestFailedBuildDropsOldLock(t *testing.T) {
	dir := t.TempDir()
	writePipelineProject(t, dir)

	err := os.Mkdir(filepath.Join(dir, "middleware.ts"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	commit := initPipelineGitRepo(t, dir)
	t.Chdir(dir)

	data, err := json.Marshal(BuildLock{
		GitCommit: commit, GitDirty: true, GeneratedAt: "", Metadata: MetadataFileName,
		ConfigHash: ConfigFingerprint(fpConfig()), DirtyHash: "",
	})
	if err != nil {
		t.Fatal(err)
	}

	writeAssetTestFile(t, filepath.Join(dir, BuildLockFileName), string(data))

	_, err = RefreshMetadata()
	if err == nil {
		t.Fatal("want the pipeline to fail")
	}

	_, err = os.Stat(BuildLockFileName)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old lock survived a failed build: %v", err)
	}
}

// TestCreateBuildLockReplacesFiles pins the atomic writes: metadata.json and
// build.lock are renamed over, never truncated in place, so a crash leaves
// the old pair whole.
func TestCreateBuildLockReplacesFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	for _, name := range []string{MetadataFileName, BuildLockFileName} {
		writeAssetTestFile(t, filepath.Join(dir, name), "old")

		err := os.Link(name, name+".old")
		if err != nil {
			t.Fatal(err)
		}
	}

	payload := pipelineTestPayload()

	err := createBuildLock(&payload, "hash", "dirty")
	if err != nil {
		t.Fatalf("createBuildLock: %v", err)
	}

	for _, name := range []string{MetadataFileName, BuildLockFileName} {
		kept, readErr := os.ReadFile(filepath.Clean(name + ".old"))
		if readErr != nil || string(kept) != "old" {
			t.Errorf("%s was written in place: old link now %q (%v)", name, kept, readErr)
		}
	}

	data, err := os.ReadFile(BuildLockFileName)
	if err != nil {
		t.Fatal(err)
	}

	var lock BuildLock

	err = json.Unmarshal(data, &lock)
	if err != nil || lock.DirtyHash != "dirty" || lock.ConfigHash != "hash" {
		t.Errorf("lock = %+v, %v", lock, err)
	}
}

// BuildLock itself carries dirty_hash, so any reader of build.lock (not only
// a private wrapper) sees the fingerprint the build was made from.
func TestBuildLockRoundTripsDirtyHash(t *testing.T) {
	t.Parallel()

	data, err := json.Marshal(BuildLock{
		GitCommit: "abc1234", GitDirty: true, GeneratedAt: "", Metadata: MetadataFileName,
		ConfigHash: "hash", DirtyHash: "fingerprint",
	})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(data), `"dirty_hash":"fingerprint"`) {
		t.Fatalf("build.lock JSON has no dirty_hash: %s", data)
	}

	var lock BuildLock

	err = json.Unmarshal(data, &lock)
	if err != nil || lock.DirtyHash != "fingerprint" {
		t.Fatalf("lock = %+v, %v", lock, err)
	}
}
