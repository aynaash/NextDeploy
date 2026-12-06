// Package git reads commit, branch and dirty-tree information from the git
// repository in the current working directory by shelling out to git.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// minCommits is how many commits GetSecondLatestCommitHash needs.
const minCommits = 2

// Errors returned by this package; check them with errors.Is.
var (
	ErrGitNotFound   = errors.New("git command not found")
	ErrNoBranch      = errors.New("not a git repository or unable to get branch")
	ErrEmptyBranch   = errors.New("could not determine current branch")
	ErrTooFewCommits = errors.New("not enough commits in repository")
)

type RepositoryInfo struct {
	CommitHash string
	BranchName string
	IsDirty    bool
}

func GetRepositoryInfo() (*RepositoryInfo, error) {
	ctx := context.Background()

	hash, err := exec.CommandContext(ctx, "git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("git rev-parse --short HEAD: %w", err)
	}

	branch, err := exec.CommandContext(ctx, "git", "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("git rev-parse --abbrev-ref HEAD: %w", err)
	}

	// A failing `git status` is treated as a clean tree.
	dirty, statusErr := exec.CommandContext(ctx, "git", "status", "--porcelain").Output()
	if statusErr != nil {
		dirty = nil
	}

	return &RepositoryInfo{
		CommitHash: strings.TrimSpace(string(hash)),
		BranchName: strings.TrimSpace(string(branch)),
		IsDirty:    strings.TrimSpace(string(dirty)) != "",
	}, nil
}

func GetCurrentBranch() (string, error) {
	_, err := exec.LookPath("git")
	if err != nil {
		return "", ErrGitNotFound
	}

	cmd := exec.CommandContext(context.Background(), "git", "rev-parse", "--abbrev-ref", "HEAD")

	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNoBranch, err)
	}

	branch := strings.TrimSpace(string(output))
	if branch == "" {
		return "", ErrEmptyBranch
	}

	return branch, nil
}

func GetSecondLatestCommitHash() (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", "log", "--pretty=format:%H", "-n", "2")

	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("failed to get git log: %w", err)
	}

	return secondLine(string(output))
}

// secondLine returns the second line of git log output (the parent commit).
func secondLine(output string) (string, error) {
	commits := strings.Split(strings.TrimSpace(output), "\n")

	if len(commits) < minCommits {
		return "", fmt.Errorf("%w (need at least 2, got %d)", ErrTooFewCommits, len(commits))
	}

	return commits[1], nil
}

func GetSecondLatestCommitHashAlt() (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", "rev-parse", "HEAD~1")

	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("failed to get parent commit: %w", err)
	}

	return strings.TrimSpace(string(output)), nil
}

func GetCommitHash() (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", "rev-parse", "--short=7", "HEAD")

	var out bytes.Buffer

	cmd.Stdout = &out

	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("git command failed: %w", err)
	}

	return strings.TrimSpace(out.String()), nil
}

// IsDirty reports whether the working tree has uncommitted changes. Outside a
// repository (or without git) it reports false.
func IsDirty() bool {
	cmd := exec.CommandContext(context.Background(), "git", "status", "--porcelain")

	var out bytes.Buffer

	cmd.Stdout = &out

	err := cmd.Run()
	if err != nil {
		return false
	}

	return out.Len() > 0
}

func GetGitCommitHash() (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", "rev-parse", "HEAD")

	var out bytes.Buffer

	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	if err != nil {
		return "", fmt.Errorf("failed to get Git commit hash: %w\n%s", err, out.String())
	}

	return strings.TrimSpace(out.String()), nil
}
