package cmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared/agenttrace"
	"github.com/aynaash/nextdeploy/v2/shared/palette"
)

const (
	// traceProjectDir is the project the trace commands read and write: the current directory.
	traceProjectDir = "."
	// traceDefaultUIPort is where `trace ui` serves the dashboard.
	traceDefaultUIPort = 4044
	// traceDefaultAgent names the agent in a checkpoint when --agent is empty.
	traceDefaultAgent = "autonomous-agent"
	// traceDefaultModel names the model in a checkpoint when --model is empty.
	traceDefaultModel = "auto"
	// traceDefaultObjective is the checkpoint objective when none is given.
	traceDefaultObjective = "Autonomous engineering task"
	// traceDefaultResumeAgent is the agent `trace resume` hands off to.
	traceDefaultResumeAgent = "claude"
	// traceTakeoverName is the name of both `trace takeover` and the root `takeover` alias.
	traceTakeoverName = "takeover"
	// traceEditorUsage is the --editor help, shared by both takeover commands.
	traceEditorUsage = "Editor binary to use (default: $EDITOR, nvim, code, vim, nano)"
	// traceOpenUsage is the --open help, shared by both takeover commands.
	traceOpenUsage = "Open all modified files directly in $EDITOR"
)

// traceCheckpointOptions holds the `trace checkpoint` flag values.
type traceCheckpointOptions struct {
	objective  string
	agent      string
	model      string
	unfinished string
}

// traceTakeoverOptions holds the takeover flag values.
type traceTakeoverOptions struct {
	open   bool
	editor string
}

// newTraceCmd returns a fresh `trace` command with all its subcommands.
func newTraceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trace",
		Short: "Agent Trace: continuity layer for AI coding agents and human takeover",
		Long: `Track the mental model, prompts, modified files, and deployment status 
of AI coding agents (Antigravity IDE, Claude Code, Cursor, Windsurf, Kiro) with NextDeploy.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}

	cmd.AddCommand(newTraceStatusCmd())
	cmd.AddCommand(newTraceCheckpointCmd())
	cmd.AddCommand(newTraceTakeoverCmd())
	cmd.AddCommand(newTraceUICmd())
	cmd.AddCommand(newTraceResumeCmd())

	return cmd
}

func newTraceStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   cmdStatus,
		Short: "Show active agent session, modified files, and deployment state",
		RunE: func(cmd *cobra.Command, _ []string) error {
			brief, err := agenttrace.GenerateTakeoverBrief(cmd.Context(), traceProjectDir)
			if err != nil {
				fmt.Printf("%s Could not read agent trace: %v\n", errorMsg("✗"), err)

				return exitWith(1)
			}

			fmt.Println(brief)

			return nil
		},
	}
}

func newTraceCheckpointCmd() *cobra.Command {
	var opts traceCheckpointOptions

	cmd := &cobra.Command{
		Use:   "checkpoint",
		Short: "Snapshot agent thought process, intent, and git diffs to .nextdeploy/trace/",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTraceCheckpoint(cmd.Context(), opts, args)
		},
	}

	cmd.Flags().StringVarP(&opts.objective, "objective", "m", "", "Intent or goal of the agent session")
	cmd.Flags().StringVar(&opts.agent, "agent", "", "Agent name (e.g. antigravity, claude, cursor)")
	cmd.Flags().StringVar(&opts.model, "model", "",
		"Model identifier (e.g. gemini-3.8-flash, claude-3-7-sonnet)")
	cmd.Flags().StringVar(&opts.unfinished, "unfinished", "", "Summary of remaining work")

	return cmd
}

func runTraceCheckpoint(ctx context.Context, opts traceCheckpointOptions, args []string) error {
	agentName := opts.agent
	if agentName == "" {
		agentName = traceDefaultAgent
	}

	modelName := opts.model
	if modelName == "" {
		modelName = traceDefaultModel
	}

	objective := opts.objective
	if objective == "" && len(args) > 0 {
		objective = args[0]
	}

	if objective == "" {
		objective = traceDefaultObjective
	}

	// SaveCheckpoint fills in a zero Timestamp and empty ModifiedFiles.
	checkpoint := agenttrace.HandoffCheckpoint{
		SessionID:      fmt.Sprintf("sess_%d", os.Getpid()),
		Agent:          agentName,
		Model:          modelName,
		Objective:      objective,
		Timestamp:      time.Time{},
		ModifiedFiles:  nil,
		LastCommand:    "",
		LastExitCode:   0,
		UnfinishedWork: opts.unfinished,
	}

	err := agenttrace.SaveCheckpoint(ctx, traceProjectDir, &checkpoint)
	if err != nil {
		fmt.Printf("%s Failed to save checkpoint: %v\n", errorMsg("✗"), err)

		return exitWith(1)
	}

	fmt.Printf("%s Checkpoint saved to %s\n", success("✓"), agenttrace.GetTraceDir(traceProjectDir))
	fmt.Printf("  Agent: %s (%s)\n", highlight(agentName), modelName)
	fmt.Printf("  Objective: %s\n", objective)
	fmt.Println("  Run `nextdeploy trace takeover` or `nextdeploy trace ui` to inspect.")

	return nil
}

func newTraceTakeoverCmd() *cobra.Command {
	var opts traceTakeoverOptions

	cmd := &cobra.Command{
		Use:     traceTakeoverName,
		Aliases: []string{"handoff"},
		Short:   "Print scannable Developer Takeover Brief and optionally open touched files in $EDITOR",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTraceTakeover(cmd.Context(), opts)
		},
	}

	traceAddTakeoverFlags(cmd, &opts)

	return cmd
}

// newTraceTakeoverAliasCmd returns the root alias `nextdeploy takeover [-o]`.
// It runs the same code as `trace takeover` and accepts the same flags.
func newTraceTakeoverAliasCmd() *cobra.Command {
	var opts traceTakeoverOptions

	cmd := &cobra.Command{
		Use:   traceTakeoverName,
		Short: "Print Developer Takeover Brief and optionally open touched files in $EDITOR",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTraceTakeover(cmd.Context(), opts)
		},
	}

	traceAddTakeoverFlags(cmd, &opts)

	return cmd
}

// traceAddTakeoverFlags binds --open/-o and --editor to opts.
func traceAddTakeoverFlags(cmd *cobra.Command, opts *traceTakeoverOptions) {
	cmd.Flags().BoolVarP(&opts.open, "open", "o", false, traceOpenUsage)
	cmd.Flags().StringVar(&opts.editor, "editor", "", traceEditorUsage)
}

func runTraceTakeover(ctx context.Context, opts traceTakeoverOptions) error {
	brief, err := agenttrace.GenerateTakeoverBrief(ctx, traceProjectDir)
	if err != nil {
		fmt.Printf("%s Could not read takeover brief: %v\n", errorMsg("✗"), err)

		return exitWith(1)
	}

	fmt.Println(brief)

	if opts.open {
		fmt.Println(command("→ Opening modified files in editor..."))

		err = agenttrace.OpenTakeoverInEditor(ctx, traceProjectDir, opts.editor)
		if err != nil {
			fmt.Printf("%s Error opening editor: %v\n", warning("!"), err)
		}
	}

	return nil
}

func newTraceUICmd() *cobra.Command {
	var port int

	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Launch interactive local web dashboard at http://localhost:4044",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runTraceUI(port)
		},
	}

	cmd.Flags().IntVarP(&port, "port", "p", traceDefaultUIPort, "Local port for the web dashboard")

	return cmd
}

func runTraceUI(port int) error {
	if port == 0 {
		port = traceDefaultUIPort
	}

	fmt.Printf("%s Starting NextDeploy Agent Trace Dashboard at %s...\n",
		title("🚀 NextDeploy"),
		palette.Amber.New().Sprintf("http://localhost:%d", port),
	)
	fmt.Println(palette.Muted.New().Sprint("Press Ctrl+C to stop."))

	err := agenttrace.StartTraceUI(traceProjectDir, port)
	if err != nil {
		fmt.Printf("%s Server error: %v\n", errorMsg("✗"), err)

		return exitWith(1)
	}

	return nil
}

func newTraceResumeCmd() *cobra.Command {
	var targetAgent string

	cmd := &cobra.Command{
		Use:   "resume",
		Short: "Resume the session in another AI agent without losing context",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTraceResume(cmd.Context(), targetAgent)
		},
	}

	cmd.Flags().StringVarP(&targetAgent, "agent", "a", traceDefaultResumeAgent,
		"Target AI agent (claude, cursor, antigravity)")

	return cmd
}

func runTraceResume(ctx context.Context, targetAgent string) error {
	if targetAgent == "" {
		targetAgent = traceDefaultResumeAgent
	}

	checkpoint, err := agenttrace.ReadLatestCheckpoint(traceProjectDir)
	if err != nil || checkpoint == nil {
		fmt.Printf("%s No checkpoint found in %s. Run `nextdeploy trace checkpoint` first.\n",
			warning("!"), agenttrace.GetTraceDir(traceProjectDir))

		return exitWith(1)
	}

	// Without git (or outside a repo) the prompt still goes out, just with no
	// file list; say why on stderr so the prompt on stdout stays clean.
	modFiles, gitErr := agenttrace.GetGitModifiedFiles(ctx, traceProjectDir)
	if gitErr != nil {
		fmt.Fprintf(os.Stderr, "%s Could not list modified files: %v\n", warning("!"), gitErr)
	}

	fmt.Printf("\n%s Ready to transfer to %s:\n\n", success("✓"), highlight(targetAgent))
	fmt.Println("--- AGENT HANDOFF PROMPT ---")
	fmt.Printf("Resume session %s (%s via %s)\n", checkpoint.SessionID, checkpoint.Model, checkpoint.Agent)
	fmt.Printf("Objective: %s\n", checkpoint.Objective)

	if checkpoint.UnfinishedWork != "" {
		fmt.Printf("Unfinished work: %s\n", checkpoint.UnfinishedWork)
	}

	fmt.Printf("Modified files (%d):\n", len(modFiles))

	for _, file := range modFiles {
		fmt.Printf("  - %s\n", file)
	}

	fmt.Print("----------------------------\n\n")

	return nil
}
