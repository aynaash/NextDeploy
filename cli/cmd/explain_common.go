package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

type phase struct {
	Num       int
	Title     string
	Narrative string
	Ref       string
	Function  string
	Input     string
	Output    string
	Notes     []string
}

type explanation struct {
	Name        string
	Synopsis    string
	Summary     string
	Phases      []phase
	SubPipeline *subPipeline
	DataFlow    string
}

// Layout widths of the explain output, in characters.
const (
	// explainRuleWidth is how many times a rule character repeats.
	explainRuleWidth = 60
	// explainNarrativeWidth wraps a step's narrative in the plain-English mode.
	explainNarrativeWidth = 72
	// explainNoteWidth wraps a step's notes in the plain-English mode.
	explainNoteWidth = 70
	// explainCodeWidth wraps the why/note text in --code mode.
	explainCodeWidth = 60
)

type subPipeline struct {
	Title  string
	Entry  string
	Phases []phase
}

func registerExplain(parent *cobra.Command, expl *explanation) {
	var codeFlag bool

	explainCmd := &cobra.Command{
		Use:   "explain",
		Short: "Explain what `" + expl.Name + "` does end-to-end",
		Long: "Prints a step-by-step explanation of `" + expl.Name + "` so you\n" +
			"understand what will happen before you run it.\n\n" +
			"Default output is a plain-English narrative. With --code, each step is\n" +
			"annotated with the file:line of the Go function that runs it and the\n" +
			"input/output types — useful for tracing a real run through the codebase.",
		RunE: func(_ *cobra.Command, _ []string) error {
			var out strings.Builder
			if codeFlag {
				renderExplainCodeMode(&out, expl)
			} else {
				renderExplainNarrativeMode(&out, expl)
			}

			_, err := fmt.Fprint(os.Stdout, out.String())
			if err != nil {
				return fmt.Errorf("write explanation: %w", err)
			}

			return nil
		},
	}
	explainCmd.Flags().BoolVar(&codeFlag, "code", false,
		"Show file:line references + data flow + inner sub-pipeline")
	parent.AddCommand(explainCmd)
}

func renderExplainNarrativeMode(out *strings.Builder, expl *explanation) {
	fmt.Fprintf(out, "nextdeploy %s — end-to-end pipeline\n", expl.Name)
	out.WriteString(strings.Repeat("==", explainRuleWidth))
	out.WriteString("\n\n")

	if expl.Summary != "" {
		out.WriteString(wrap(expl.Summary, explainNarrativeWidth, "") + "\n\n")
	}

	if len(expl.Phases) == 0 {
		out.WriteString("  (no steps documented — this command is atomic)\n\n")
	}

	for i := range expl.Phases {
		step := &expl.Phases[i]
		fmt.Fprintf(out, "%2d. %s\n", step.Num, step.Title)
		fmt.Fprintf(out, "    %s\n", wrap(step.Narrative, explainNarrativeWidth, "    "))

		for _, note := range step.Notes {
			fmt.Fprintf(out, "    — %s\n", wrap(note, explainNoteWidth, "      "))
		}

		out.WriteString("\n")
	}

	out.WriteString(strings.Repeat("─", explainRuleWidth) + "\n")
	out.WriteString("Tip: run with --code for file:line refs and data flow.\n")
}

func renderExplainCodeMode(out *strings.Builder, expl *explanation) {
	fmt.Fprintf(out, "nextdeploy %s — code-level trace\n", expl.Name)
	out.WriteString(strings.Repeat("═", explainRuleWidth) + "\n\n")
	out.WriteString("Each phase annotated with the Go function that runs it and its\n")
	out.WriteString("primary input/output types. Line numbers reflect the current\n")
	out.WriteString("main branch and may drift — use the function names as the\n")
	out.WriteString("stable anchor.\n\n")

	for i := range expl.Phases {
		writeCodePhase(out, &expl.Phases[i])
	}

	if expl.SubPipeline != nil {
		out.WriteString(strings.Repeat("─", explainRuleWidth) + "\n")
		out.WriteString(expl.SubPipeline.Title + "\n")
		out.WriteString(strings.Repeat("─", explainRuleWidth) + "\n\n")

		if expl.SubPipeline.Entry != "" {
			fmt.Fprintf(out, "Entry: %s\n\n", expl.SubPipeline.Entry)
		}

		for i := range expl.SubPipeline.Phases {
			writeCodePhase(out, &expl.SubPipeline.Phases[i])
		}
	}

	if expl.DataFlow != "" {
		out.WriteString(strings.Repeat("─", explainRuleWidth) + "\n")
		out.WriteString("Data flow\n\n")
		out.WriteString(expl.DataFlow)

		if !strings.HasSuffix(expl.DataFlow, "\n") {
			out.WriteString("\n")
		}
	}
}

func writeCodePhase(out *strings.Builder, step *phase) {
	fmt.Fprintf(out, "  [%2d] %s\n", step.Num, step.Title)

	if step.Ref != "" {
		fmt.Fprintf(out, "       ref:      %s\n", step.Ref)
	}

	if step.Function != "" {
		fmt.Fprintf(out, "       func:     %s\n", step.Function)
	}

	if step.Input != "" {
		fmt.Fprintf(out, "       input:    %s\n", step.Input)
	}

	if step.Output != "" {
		fmt.Fprintf(out, "       output:   %s\n", step.Output)
	}

	if step.Narrative != "" {
		fmt.Fprintf(out, "       why:      %s\n", wrap(step.Narrative, explainCodeWidth, "                 "))
	}

	for _, note := range step.Notes {
		fmt.Fprintf(out, "       note:     %s\n", wrap(note, explainCodeWidth, "                 "))
	}

	out.WriteString("\n")
}

func wrap(s string, width int, indent string) string {
	words := strings.Fields(s)
	if len(words) == 0 {
		return ""
	}

	var out strings.Builder

	lineLen := 0
	for idx, word := range words {
		if idx > 0 && lineLen+1+len(word) > width {
			out.WriteString("\n")
			out.WriteString(indent)

			lineLen = 0
		} else if idx > 0 {
			out.WriteString(" ")

			lineLen++
		}

		out.WriteString(word)
		lineLen += len(word)
	}

	return out.String()
}
