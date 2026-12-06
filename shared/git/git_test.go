package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hermeticGit isolates git from the developer's config and from any repo the
// test binary happens to run inside, then chdirs into a fresh temp dir.
func hermeticGit(t *testing.T) string {
	t.Helper()

	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}

	dir := t.TempDir()

	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(name, "")

		unsetErr := os.Unsetenv(name)
		if unsetErr != nil {
			t.Fatal(unsetErr)
		}
	}

	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "no-global-config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Setenv("GIT_AUTHOR_NAME", "test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")

	t.Chdir(dir)

	return dir
}

func runGit(t *testing.T, args ...string) {
	t.Helper()

	//nolint:gosec // G204: test helper; every caller passes literal git subcommands and test-owned file names.
	out, err := exec.CommandContext(context.Background(), "git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func commit(t *testing.T, dir, name string) {
	t.Helper()

	err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	runGit(t, "add", name)
	runGit(t, "commit", "-q", "-m", name)
}

func initRepo(t *testing.T) string {
	t.Helper()

	dir := hermeticGit(t)
	runGit(t, "init", "-q", "-b", "main")

	return dir
}

func TestRepoWithTwoCommits(t *testing.T) {
	dir := initRepo(t)
	commit(t, dir, "a.txt")
	commit(t, dir, "b.txt")

	full, err := GetGitCommitHash(t.Context())
	if err != nil || len(full) != 40 {
		t.Fatalf("GetGitCommitHash(t.Context()) = %q, %v", full, err)
	}

	short, err := GetCommitHash(t.Context())
	if err != nil || short != full[:7] {
		t.Errorf("GetCommitHash(t.Context()) = %q, %v; want %q", short, err, full[:7])
	}

	branch, err := GetCurrentBranch(t.Context())
	if err != nil || branch != "main" {
		t.Errorf("GetCurrentBranch(t.Context()) = %q, %v", branch, err)
	}

	parent, err := GetSecondLatestCommitHash(t.Context())
	if err != nil || len(parent) != 40 || parent == full {
		t.Errorf("GetSecondLatestCommitHash(t.Context()) = %q, %v", parent, err)
	}

	alt, err := GetSecondLatestCommitHashAlt(t.Context())
	if err != nil || alt != parent {
		t.Errorf("GetSecondLatestCommitHashAlt(t.Context()) = %q, %v; want %q", alt, err, parent)
	}

	info, err := GetRepositoryInfo(t.Context())
	if err != nil {
		t.Fatalf("GetRepositoryInfo: %v", err)
	}

	if info.BranchName != "main" || !strings.HasPrefix(full, info.CommitHash) || info.IsDirty {
		t.Errorf("GetRepositoryInfo(t.Context()) = %+v", info)
	}

	if IsDirty(t.Context()) {
		t.Error("IsDirty(t.Context()) = true on a clean tree")
	}

	err = os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if !IsDirty(t.Context()) {
		t.Error("IsDirty(t.Context()) = false with an untracked file")
	}

	info, err = GetRepositoryInfo(t.Context())
	if err != nil || !info.IsDirty {
		t.Errorf("GetRepositoryInfo(t.Context()) dirty = %+v, %v", info, err)
	}
}

func TestRepoWithOneCommit(t *testing.T) {
	dir := initRepo(t)
	commit(t, dir, "a.txt")

	_, err := GetSecondLatestCommitHash(t.Context())
	if !errors.Is(err, ErrTooFewCommits) {
		t.Errorf("err = %v, want ErrTooFewCommits", err)
	}

	_, err = GetSecondLatestCommitHashAlt(t.Context())
	if err == nil {
		t.Error("GetSecondLatestCommitHashAlt(t.Context()) should fail with one commit")
	}
}

func TestNotARepo(t *testing.T) {
	hermeticGit(t)

	if IsDirty(t.Context()) {
		t.Error("IsDirty(t.Context()) outside a repo should be false")
	}

	_, err := GetCurrentBranch(t.Context())
	if !errors.Is(err, ErrNoBranch) {
		t.Errorf("GetCurrentBranch(t.Context()) err = %v, want ErrNoBranch", err)
	}

	_, err = GetCommitHash(t.Context())
	if err == nil {
		t.Error("GetCommitHash(t.Context()) outside a repo should fail")
	}

	_, err = GetGitCommitHash(t.Context())
	if err == nil || !strings.Contains(err.Error(), "failed to get Git commit hash") {
		t.Errorf("GetGitCommitHash(t.Context()) err = %v", err)
	}

	_, err = GetSecondLatestCommitHash(t.Context())
	if err == nil {
		t.Error("GetSecondLatestCommitHash(t.Context()) outside a repo should fail")
	}

	_, err = GetRepositoryInfo(t.Context())
	if err == nil {
		t.Error("GetRepositoryInfo(t.Context()) outside a repo should fail")
	}
}

func TestEmptyRepoRepositoryInfo(t *testing.T) {
	initRepo(t)

	// HEAD exists as a symbolic ref but resolves to nothing, so the short
	// hash lookup fails first.
	_, err := GetRepositoryInfo(t.Context())
	if err == nil {
		t.Error("GetRepositoryInfo(t.Context()) in an empty repo should fail")
	}
}

func TestGitNotOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	_, err := GetCurrentBranch(t.Context())
	if !errors.Is(err, ErrGitNotFound) {
		t.Errorf("err = %v, want ErrGitNotFound", err)
	}

	if IsDirty(t.Context()) {
		t.Error("IsDirty(t.Context()) without git should be false")
	}
}

func TestSecondLine(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    string
		wantErr bool
	}{
		{name: "two", output: "aaa\nbbb\n", want: "bbb", wantErr: false},
		{name: "one", output: "aaa\n", want: "", wantErr: true},
		{name: "empty", output: "", want: "", wantErr: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := secondLine(testCase.output)
			if (err != nil) != testCase.wantErr || got != testCase.want {
				t.Errorf("secondLine(%q) = %q, %v", testCase.output, got, err)
			}
		})
	}
}

func TestCancelledContext(t *testing.T) {
	dir := initRepo(t)
	commit(t, dir, "a.txt")

	err := os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if IsDirty(ctx) {
		t.Error("IsDirty() with a cancelled context should report false (git never ran)")
	}

	_, err = GetCommitHash(ctx)
	if err == nil {
		t.Error("GetCommitHash() with a cancelled context should fail")
	}

	_, err = GetRepositoryInfo(ctx)
	if err == nil {
		t.Error("GetRepositoryInfo() with a cancelled context should fail")
	}
}
