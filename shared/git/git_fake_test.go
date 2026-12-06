package git

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGitOnPath puts a /bin/sh script named git first on PATH (and alone on
// it). The script's body receives git's arguments as "$*".
func fakeGitOnPath(t *testing.T, body string) {
	t.Helper()

	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not installed")
	}

	dir := t.TempDir()
	script := "#!" + shPath + "\n" + body + "\n"

	//nolint:gosec // G306: the fake git must be executable to be found on PATH.
	err = os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir)
}

func TestGetRepositoryInfo_FakeGit(t *testing.T) {
	tests := []struct {
		name      string
		script    string
		wantInfo  *RepositoryInfo
		wantErrIn string
	}{
		{
			name: "branch lookup fails",
			script: `case "$*" in
  "rev-parse --short HEAD") echo abc1234 ;;
  *) exit 1 ;;
esac`,
			wantInfo:  nil,
			wantErrIn: "git rev-parse --abbrev-ref HEAD:",
		},
		{
			name: "status fails counts as clean",
			script: `case "$*" in
  "rev-parse --short HEAD") echo abc1234 ;;
  "rev-parse --abbrev-ref HEAD") echo main ;;
  *) echo " M dirty.txt"; exit 1 ;;
esac`,
			wantInfo:  &RepositoryInfo{CommitHash: "abc1234", BranchName: "main", IsDirty: false},
			wantErrIn: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fakeGitOnPath(t, test.script)

			info, err := GetRepositoryInfo(t.Context())

			if test.wantErrIn != "" {
				var exitErr *exec.ExitError
				if info != nil || !errors.As(err, &exitErr) || !strings.HasPrefix(err.Error(), test.wantErrIn) {
					t.Fatalf("GetRepositoryInfo = %+v, %v; want %q exit error", info, err, test.wantErrIn)
				}

				return
			}

			if err != nil || *info != *test.wantInfo {
				t.Fatalf("GetRepositoryInfo = %+v, %v; want %+v", info, err, test.wantInfo)
			}
		})
	}
}

func TestGetCurrentBranch_EmptyOutput(t *testing.T) {
	fakeGitOnPath(t, "exit 0")

	branch, err := GetCurrentBranch(t.Context())
	if branch != "" || !errors.Is(err, ErrEmptyBranch) {
		t.Fatalf("GetCurrentBranch = %q, %v; want ErrEmptyBranch", branch, err)
	}
}
