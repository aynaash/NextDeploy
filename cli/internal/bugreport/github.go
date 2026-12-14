package bugreport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ghTimeout bounds one gh call, so a hung network cannot hang the tool.
const ghTimeout = 60 * time.Second

// maxDuplicates is how many open issues a duplicate search returns.
const maxDuplicates = 5

// maxStderrBytes is how much of gh's stderr an error keeps.
const maxStderrBytes = 500

var (
	// ErrNoGH is gh missing from PATH.
	ErrNoGH = errors.New("the GitHub CLI (gh) is not installed")
	// errGHFailed is a gh command that exited non-zero.
	errGHFailed = errors.New("gh failed")
)

// Runner runs gh with args, feeding stdin to it, and returns its stdout.
// Report bodies always travel on stdin (--body-file -), never on argv, so
// they never show up in a process listing.
type Runner func(ctx context.Context, stdin string, args ...string) (string, error)

// GitHub files reports with the user's own gh CLI.
type GitHub struct {
	// Run is nil when gh is not installed.
	Run Runner
}

// Issue is an open issue a duplicate search found.
type Issue struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
}

// NewGitHub finds gh with lookPath (exec.LookPath outside tests).
func NewGitHub(lookPath func(file string) (string, error)) GitHub {
	bin, err := lookPath("gh")
	if err != nil {
		return GitHub{Run: nil}
	}

	return GitHub{Run: execRunner(bin)}
}

// execRunner runs the gh binary at bin. gh never prompts: GH_PROMPT_DISABLED
// makes it fail instead, and stdin carries only the body.
func execRunner(bin string) Runner {
	return func(ctx context.Context, stdin string, args ...string) (string, error) {
		runCtx, cancel := context.WithTimeout(ctx, ghTimeout)
		defer cancel()

		cmd := exec.CommandContext(runCtx, bin, args...) // #nosec G204 -- gh from PATH with fixed subcommands.
		cmd.Stdin = strings.NewReader(stdin)

		cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1")

		var stdout, stderr bytes.Buffer

		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		err := cmd.Run()
		if err != nil {
			return "", fmt.Errorf("%w: gh %s: %w: %s", errGHFailed, args[0], err,
				capTail(stderr.String(), maxStderrBytes))
		}

		return stdout.String(), nil
	}
}

// Ready reports whether gh is installed and signed in. When it is not, the
// error says which, for the user.
func (g GitHub) Ready(ctx context.Context) error {
	if g.Run == nil {
		return ErrNoGH
	}

	_, err := g.Run(ctx, "", "auth", "status", "--hostname", "github.com")
	if err != nil {
		return fmt.Errorf("gh is not signed in to github.com (run `gh auth login`): %w", err)
	}

	return nil
}

// FindOpen searches the open issues for fingerprint.
func (g GitHub) FindOpen(ctx context.Context, fingerprint string) ([]Issue, error) {
	if g.Run == nil {
		return nil, ErrNoGH
	}

	out, err := g.Run(ctx, "", "issue", "list", "--repo", Repo, "--state", "open",
		"--search", fingerprint+" in:body", "--json", "number,title,url", "--limit", strconv.Itoa(maxDuplicates))
	if err != nil {
		return nil, err
	}

	var issues []Issue

	err = json.Unmarshal([]byte(out), &issues)
	if err != nil {
		return nil, fmt.Errorf("parse gh issue list output: %w", err)
	}

	return issues, nil
}

// Create files a new issue and returns its URL. labeled is false when gh
// refused the labels (they do not exist, or the user may not add labels)
// and the issue was filed without them.
func (g GitHub) Create(ctx context.Context, title, body string) (issueURL string, labeled bool, err error) {
	args := []string{"issue", "create", "--repo", Repo, "--title", title, "--body-file", "-"}

	out, err := g.Run(ctx, body, append(args, "--label", LabelAgentReported, "--label", LabelNeedsTriage)...)
	if err == nil {
		return lastLine(out), true, nil
	}

	out, err = g.Run(ctx, body, args...)
	if err != nil {
		return "", false, err
	}

	return lastLine(out), false, nil
}

// Comment adds body as a comment on issue number and returns the comment's URL.
func (g GitHub) Comment(ctx context.Context, number int, body string) (string, error) {
	out, err := g.Run(ctx, body, "issue", "comment", strconv.Itoa(number), "--repo", Repo, "--body-file", "-")
	if err != nil {
		return "", err
	}

	return lastLine(out), nil
}

// lastLine is the URL gh prints last.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")

	return strings.TrimSpace(lines[len(lines)-1])
}
