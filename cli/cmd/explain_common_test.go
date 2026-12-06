package cmd

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// explainTestCommands returns every command in the tree that has an
// `explain` subcommand, keyed by its path.
func explainTestCommands(root *cobra.Command) map[string]*cobra.Command {
	found := map[string]*cobra.Command{}

	var walk func(cmd *cobra.Command)

	walk = func(cmd *cobra.Command) {
		for _, sub := range cmd.Commands() {
			if sub.Name() == "explain" {
				found[cmd.CommandPath()] = sub
			}

			walk(sub)
		}
	}
	walk(root)

	return found
}

func TestEveryExplainSubcommandRendersBothModes(t *testing.T) {
	commands := explainTestCommands(newRootCmd())

	for _, want := range []string{
		"nextdeploy build", "nextdeploy generate-ci", "nextdeploy init", "nextdeploy inspect",
		"nextdeploy logs", "nextdeploy prepare", "nextdeploy rollback", "nextdeploy secrets",
		"nextdeploy ship", "nextdeploy update", "nextdeploy upgrade-daemon", "nextdeploy version",
	} {
		if commands[want] == nil {
			t.Errorf("%s has no explain subcommand", want)
		}
	}

	for path, explainCmd := range commands {
		t.Run(path, func(t *testing.T) {
			stdout, _ := rootTestCaptureOutput(t, func() {
				err := explainCmd.RunE(explainCmd, nil)
				if err != nil {
					t.Errorf("explain: %v", err)
				}
			})
			if !strings.Contains(stdout, "end-to-end pipeline") {
				t.Errorf("narrative output missing header: %q", stdout)
			}

			err := explainCmd.Flags().Set("code", "true")
			if err != nil {
				t.Fatal(err)
			}

			stdout, _ = rootTestCaptureOutput(t, func() {
				runErr := explainCmd.RunE(explainCmd, nil)
				if runErr != nil {
					t.Errorf("explain --code: %v", runErr)
				}
			})
			if !strings.Contains(stdout, "code-level trace") {
				t.Errorf("--code output missing header: %q", stdout)
			}
		})
	}
}

// explainTestFixture is an explanation that uses every optional field.
func explainTestFixture() *explanation {
	return &explanation{
		Name:     "demo",
		Synopsis: "demo synopsis",
		Summary:  "A summary that is long enough to be wrapped across more than one line of output text.",
		Phases: []phase{{
			Num: 1, Title: "First", Narrative: "Does the first thing.", Ref: "demo.go:1",
			Function: "first()", Input: "in", Output: "out", Notes: []string{"a note"},
		}},
		SubPipeline: &subPipeline{
			Title: "Inner", Entry: "inner()",
			Phases: []phase{{
				Num: 1, Title: "Inner step", Narrative: "", Ref: "", Function: "", Input: "", Output: "", Notes: nil,
			}},
		},
		DataFlow: "a -> b",
	}
}

func TestRenderExplainNarrativeMode(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	renderExplainNarrativeMode(&out, explainTestFixture())

	got := out.String()
	for _, want := range []string{"nextdeploy demo", " 1. First", "— a note", "Tip: run with --code"} {
		if !strings.Contains(got, want) {
			t.Errorf("narrative output missing %q:\n%s", want, got)
		}
	}

	out.Reset()
	renderExplainNarrativeMode(&out, &explanation{
		Name: "atomic", Synopsis: "", Summary: "", Phases: nil, SubPipeline: nil, DataFlow: "",
	})

	if !strings.Contains(out.String(), "this command is atomic") {
		t.Errorf("empty explanation must say it is atomic:\n%s", out.String())
	}
}

func TestRenderExplainCodeMode(t *testing.T) {
	t.Parallel()

	var out strings.Builder

	renderExplainCodeMode(&out, explainTestFixture())

	got := out.String()
	for _, want := range []string{
		"ref:      demo.go:1", "func:     first()", "input:    in", "output:   out", "why:", "note:     a note",
		"Inner\n", "Entry: inner()", "[ 1] Inner step", "Data flow\n\na -> b\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("code output missing %q:\n%s", want, got)
		}
	}
}

func TestWrap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		width int
		want  string
	}{
		{name: "empty", input: "   ", width: 10, want: ""},
		{name: "fits", input: "one two", width: 10, want: "one two"},
		{name: "wraps", input: "one two three", width: 7, want: "one two\n>three"},
		{name: "collapses spaces", input: "a   b", width: 10, want: "a b"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			if got := wrap(tcase.input, tcase.width, ">"); got != tcase.want {
				t.Errorf("wrap(%q, %d) = %q, want %q", tcase.input, tcase.width, got, tcase.want)
			}
		})
	}
}
