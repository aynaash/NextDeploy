package agenttrace

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
)

const (
	// defaultBranch is reported when the current branch cannot be resolved.
	defaultBranch = "main"
	// porcelainPrefixLen is the width of the "XY " status prefix in
	// `git status --porcelain` output.
	porcelainPrefixLen = 3
)

// GetGitModifiedFiles parses `git status --porcelain -z` to return changed file
// paths. ctx cancels the git process.
func GetGitModifiedFiles(ctx context.Context, projectDir string) ([]string, error) {
	return gitModifiedFiles(ctx, projectDir)
}

// GetGitBranch returns the current active git branch. ctx cancels the git process.
func GetGitBranch(ctx context.Context, projectDir string) (string, error) {
	return gitBranch(ctx, projectDir)
}

func gitModifiedFiles(ctx context.Context, projectDir string) ([]string, error) {
	out, err := newGitCmd(ctx, projectDir, "status", "--porcelain", "-z").Output()
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}

	return parsePorcelain(string(out)), nil
}

// parsePorcelain extracts file paths from `git status --porcelain -z`
// output. Each NUL-terminated record is a two-character status, a space, then
// the path, written verbatim: -z turns off git's C-quoting, so spaces, quotes,
// non-ASCII names and a literal " -> " in a name come through unchanged. A
// rename or copy is followed by one extra record holding the original path,
// which is skipped so the entry resolves to the new path.
func parsePorcelain(out string) []string {
	var files []string

	skipSource := false

	for record := range strings.SplitSeq(out, "\x00") {
		if skipSource {
			skipSource = false

			continue
		}

		if len(record) <= porcelainPrefixLen {
			continue
		}

		files = append(files, record[porcelainPrefixLen:])
		// A rename or copy is followed by its source path.
		skipSource = isRenameOrCopy(record[:2])
	}

	return files
}

// isRenameOrCopy reports whether a porcelain XY status names a rename or copy
// in the index or the work tree.
func isRenameOrCopy(status string) bool {
	return strings.ContainsAny(status, "RC")
}

// modifiedFilesOrNil returns the modified files, or nil when git cannot list them
// (for example outside a git repository).
func modifiedFilesOrNil(ctx context.Context, projectDir string) []string {
	files, err := gitModifiedFiles(ctx, projectDir)
	if err != nil {
		return nil
	}

	return files
}

func gitBranch(ctx context.Context, projectDir string) (string, error) {
	out, err := newGitCmd(ctx, projectDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return defaultBranch, fmt.Errorf("git rev-parse: %w", err)
	}

	return strings.TrimSpace(string(out)), nil
}

// branchOrDefault returns the current branch, or defaultBranch when it cannot be resolved.
func branchOrDefault(ctx context.Context, projectDir string) string {
	branch, err := gitBranch(ctx, projectDir)
	if err != nil {
		return defaultBranch
	}

	return branch
}

// newGitCmd builds a git command that runs in projectDir. Every caller passes
// literal arguments; ctx may come from an HTTP request but only carries
// cancellation, never data that reaches argv.
func newGitCmd(ctx context.Context, projectDir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // G204/G702: literal args; ctx only cancels.
	cmd.Dir = projectDir

	return cmd
}

// combinedOutput runs cmd and returns stdout and stderr together. The output
// is returned even when the command fails.
func combinedOutput(cmd *exec.Cmd) ([]byte, error) {
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s: %w", strings.Join(cmd.Args, " "), err)
	}

	return out, nil
}

// gitDiffOrStatus returns `git diff`, or `git status --short` when there is no
// diff (so untracked files still show up). The status fallback is best effort:
// whatever git printed is returned even if it failed.
func gitDiffOrStatus(ctx context.Context, projectDir string) ([]byte, error) {
	diff, err := combinedOutput(newGitCmd(ctx, projectDir, "diff"))
	if err != nil {
		return nil, err
	}

	if len(diff) > 0 {
		return diff, nil
	}

	status, err := combinedOutput(newGitCmd(ctx, projectDir, "status", "--short"))
	if err != nil {
		log.Printf("agenttrace: git status fallback: %v", err)
	}

	return status, nil
}
