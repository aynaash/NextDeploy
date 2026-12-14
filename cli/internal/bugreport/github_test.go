package bugreport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var errFakeGH = errors.New("fake gh failed")

// ghCall is one call a fakeGH saw.
type ghCall struct {
	stdin string
	args  []string
}

// fakeGH answers gh calls from a script keyed by the subcommand pair
// ("issue create"); a value of "!" makes that call fail.
type fakeGH struct {
	calls   []ghCall
	answers map[string][]string
}

func (f *fakeGH) run(_ context.Context, stdin string, args ...string) (string, error) {
	f.calls = append(f.calls, ghCall{stdin: stdin, args: args})

	key := strings.Join(args[:2], " ")

	queue := f.answers[key]
	if len(queue) == 0 {
		return "", nil
	}

	answer := queue[0]
	f.answers[key] = queue[1:]

	if answer == "!" {
		return "", errFakeGH
	}

	return answer, nil
}

func TestNewGitHubWithoutGH(t *testing.T) {
	github := NewGitHub(func(string) (string, error) { return "", errFakeGH })

	if github.Run != nil {
		t.Fatal("Run set without gh")
	}

	err := github.Ready(t.Context())
	if !errors.Is(err, ErrNoGH) {
		t.Errorf("Ready = %v", err)
	}

	_, err = github.FindOpen(t.Context(), "nd-fp-1")
	if !errors.Is(err, ErrNoGH) {
		t.Errorf("FindOpen = %v", err)
	}
}

func TestGitHubReady(t *testing.T) {
	fake := &fakeGH{calls: nil, answers: map[string][]string{"auth status": {"!", "ok"}}}
	github := GitHub{Run: fake.run}

	err := github.Ready(t.Context())
	if err == nil || !strings.Contains(err.Error(), "gh auth login") {
		t.Errorf("Ready signed out = %v", err)
	}

	err = github.Ready(t.Context())
	if err != nil {
		t.Errorf("Ready signed in = %v", err)
	}
}

func TestGitHubFindOpen(t *testing.T) {
	fake := &fakeGH{calls: nil, answers: map[string][]string{
		"issue list": {"!", "not json", `[{"number":7,"title":"bug(x): y","url":"https://github.com/aynaash/nextdeploy/issues/7"}]`},
	}}
	github := GitHub{Run: fake.run}

	_, err := github.FindOpen(t.Context(), "nd-fp-1")
	if !errors.Is(err, errFakeGH) {
		t.Errorf("FindOpen with gh failing = %v", err)
	}

	_, err = github.FindOpen(t.Context(), "nd-fp-1")
	if err == nil {
		t.Error("FindOpen parsed invalid JSON")
	}

	issues, err := github.FindOpen(t.Context(), "nd-fp-1")
	if err != nil || len(issues) != 1 || issues[0].Number != 7 {
		t.Fatalf("FindOpen = %+v, %v", issues, err)
	}

	args := fake.calls[2].args
	if !slices.Contains(args, "nd-fp-1 in:body") || !slices.Contains(args, Repo) || !slices.Contains(args, "open") {
		t.Errorf("search argv = %v", args)
	}
}

func TestGitHubCreateRetriesWithoutLabels(t *testing.T) {
	fake := &fakeGH{calls: nil, answers: map[string][]string{
		"issue create": {"https://github.com/aynaash/nextdeploy/issues/1\n", "!", "Creating\nhttps://github.com/aynaash/nextdeploy/issues/2\n", "!", "!"},
	}}
	github := GitHub{Run: fake.run}

	issueURL, labeled, err := github.Create(t.Context(), "title", "the body")
	if err != nil || !labeled || issueURL != "https://github.com/aynaash/nextdeploy/issues/1" {
		t.Errorf("Create = %q %v %v", issueURL, labeled, err)
	}

	issueURL, labeled, err = github.Create(t.Context(), "title", "the body")
	if err != nil || labeled || issueURL != "https://github.com/aynaash/nextdeploy/issues/2" {
		t.Errorf("Create without labels = %q %v %v", issueURL, labeled, err)
	}

	_, _, err = github.Create(t.Context(), "title", "the body")
	if !errors.Is(err, errFakeGH) {
		t.Errorf("Create failing = %v", err)
	}

	for _, call := range fake.calls {
		if call.stdin != "the body" || slices.Contains(call.args, "the body") || !slices.Contains(call.args, "-") {
			t.Errorf("body must go on stdin only: %+v", call)
		}
	}

	if !slices.Contains(fake.calls[0].args, LabelAgentReported) || slices.Contains(fake.calls[2].args, "--label") {
		t.Errorf("labels: first %v, retry %v", fake.calls[0].args, fake.calls[2].args)
	}
}

func TestGitHubComment(t *testing.T) {
	fake := &fakeGH{calls: nil, answers: map[string][]string{
		"issue comment": {"https://github.com/aynaash/nextdeploy/issues/7#issuecomment-1", "!"},
	}}
	github := GitHub{Run: fake.run}

	commentURL, err := github.Comment(t.Context(), 7, "comment body")
	if err != nil || commentURL != "https://github.com/aynaash/nextdeploy/issues/7#issuecomment-1" {
		t.Errorf("Comment = %q %v", commentURL, err)
	}

	_, err = github.Comment(t.Context(), 7, "comment body")
	if !errors.Is(err, errFakeGH) {
		t.Errorf("Comment failing = %v", err)
	}

	if args := fake.calls[0].args; args[2] != "7" || slices.Contains(args, "comment body") {
		t.Errorf("comment argv = %v", args)
	}
}

// TestExecRunner runs a stand-in gh script, never the real gh.
func TestExecRunner(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "gh")

	//nolint:gosec // G306: the stand-in for gh must be executable.
	err := os.WriteFile(bin, []byte("#!/bin/sh\n"+
		"if [ \"$1\" = fail ]; then echo 'bad things' >&2; exit 3; fi\n"+
		"echo \"args:$* prompt:$GH_PROMPT_DISABLED\"\ncat\n"), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	github := NewGitHub(func(string) (string, error) { return bin, nil })

	out, err := github.Run(t.Context(), "from stdin", "issue", "list")
	if err != nil || out != "args:issue list prompt:1\nfrom stdin" {
		t.Errorf("run = %q, %v", out, err)
	}

	_, err = github.Run(t.Context(), "", "fail", "now")
	if !errors.Is(err, errGHFailed) || !strings.Contains(err.Error(), "bad things") {
		t.Errorf("failing run = %v", err)
	}
}
