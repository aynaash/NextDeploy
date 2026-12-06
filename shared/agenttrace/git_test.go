package agenttrace

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParsePorcelain(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want []string
	}{
		{name: "empty", out: "", want: nil},
		{name: "staged and untracked", out: "M  cli/main.go\n?? notes.md\n", want: []string{"cli/main.go", "notes.md"}},
		{name: "unstaged modification", out: " M shared/a.go\n", want: []string{"shared/a.go"}},
		// Regression: trimming the line before slicing dropped one-character
		// paths with an unstaged status (" M a" became "M a", too short).
		{name: "unstaged one-char path", out: " M a\n", want: []string{"a"}},
		{name: "first line keeps leading space", out: " M x.go\n M y.go", want: []string{"x.go", "y.go"}},
		{name: "rename resolves to new path", out: "R  old.go -> new.go\n", want: []string{"new.go"}},
		{name: "crlf", out: "?? win.txt\r\n", want: []string{"win.txt"}},
		{name: "short lines skipped", out: "M \n\n", want: nil},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := parsePorcelain(testCase.out); !slices.Equal(got, testCase.want) {
				t.Errorf("parsePorcelain(%q) = %q, want %q", testCase.out, got, testCase.want)
			}
		})
	}
}

func TestGitHelpersHonourCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := GetGitModifiedFiles(ctx, t.TempDir())
	if err == nil {
		t.Error("GetGitModifiedFiles: expected an error with a cancelled context")
	}

	_, err = GetGitBranch(ctx, t.TempDir())
	if err == nil {
		t.Error("GetGitBranch: expected an error with a cancelled context")
	}
}

func TestGitHelpersOutsideRepo(t *testing.T) {
	dir := t.TempDir()

	_, err := GetGitModifiedFiles(t.Context(), dir)
	if err == nil {
		t.Error("GetGitModifiedFiles: expected an error outside a repo")
	}

	branch, err := GetGitBranch(t.Context(), dir)
	if err == nil || branch != defaultBranch {
		t.Errorf("GetGitBranch = %q, %v; want %q and an error", branch, err, defaultBranch)
	}

	if got := branchOrDefault(t.Context(), dir); got != defaultBranch {
		t.Errorf("branchOrDefault = %q", got)
	}

	if got := modifiedFilesOrNil(t.Context(), dir); got != nil {
		t.Errorf("modifiedFilesOrNil = %v", got)
	}

	_, err = gitDiffOrStatus(t.Context(), dir)
	if err == nil || !strings.Contains(err.Error(), "git diff") {
		t.Errorf("gitDiffOrStatus err = %v", err)
	}
}

func TestGitHelpersInRepo(t *testing.T) {
	repo := newGitRepo(t)

	// No commits yet: HEAD cannot be resolved.
	if got := branchOrDefault(t.Context(), repo); got != defaultBranch {
		t.Errorf("branchOrDefault before first commit = %q", got)
	}

	writeFile(t, filepath.Join(repo, "tracked.txt"), "one\n")
	runGit(t, repo, "add", "tracked.txt")
	runGit(t, repo, "commit", "-q", "-m", "init")
	runGit(t, repo, "checkout", "-q", "-b", "feature")

	branch, err := GetGitBranch(t.Context(), repo)
	if err != nil || branch != "feature" {
		t.Errorf("GetGitBranch = %q, %v", branch, err)
	}

	files, err := GetGitModifiedFiles(t.Context(), repo)
	if err != nil || files != nil {
		t.Errorf("clean tree: files = %v, err = %v", files, err)
	}

	// Untracked only: no diff, so the status listing is shown.
	writeFile(t, filepath.Join(repo, "untracked.txt"), "x")

	out, err := gitDiffOrStatus(t.Context(), repo)
	if err != nil || !strings.Contains(string(out), "?? untracked.txt") {
		t.Errorf("status fallback = %q, %v", out, err)
	}

	writeFile(t, filepath.Join(repo, "tracked.txt"), "two\n")

	out, err = gitDiffOrStatus(t.Context(), repo)
	if err != nil || !strings.Contains(string(out), "diff --git a/tracked.txt") {
		t.Errorf("diff = %q, %v", out, err)
	}

	files, err = GetGitModifiedFiles(t.Context(), repo)
	if err != nil || !slices.Equal(files, []string{"tracked.txt", "untracked.txt"}) {
		t.Errorf("files = %v, err = %v", files, err)
	}
}

func TestCombinedOutputKeepsOutputOnError(t *testing.T) {
	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}

	out, err := combinedOutput(newGitCmd(t.Context(), t.TempDir(), "status", "--short"))
	if err == nil || !strings.Contains(err.Error(), "git status --short") {
		t.Errorf("err = %v", err)
	}

	if len(out) == 0 {
		t.Error("expected git's error output to be returned")
	}
}
