package agenttrace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// editorFallbacks are tried in order when neither --editor nor $EDITOR is set.
func editorFallbacks() []string {
	return []string{"nvim", "code", "vim", "nano"}
}

// deployStatus is the infrastructure section of a takeover brief.
type deployStatus struct {
	target      string
	environment string
	status      string
	liveURL     string
	deployErr   error
	at          time.Time
}

// UpdateTakeoverBrief appends or updates deployment status section in
// takeover.md and latest.md. ctx cancels the git process that lists modified files.
func UpdateTakeoverBrief(
	ctx context.Context, projectDir, target, environment, status, liveURL string, deployErr error,
) error {
	dir, err := EnsureTraceDir(projectDir)
	if err != nil {
		return err
	}

	deploy := deployStatus{
		target:      target,
		environment: environment,
		status:      status,
		liveURL:     liveURL,
		deployErr:   deployErr,
		at:          time.Now().UTC(),
	}
	content := []byte(renderTakeoverBrief(
		checkpointOrNil(projectDir),
		&deploy,
		modifiedFilesOrNil(ctx, projectDir),
	))

	// Write both files even if the first fails, and report every failure.
	return errors.Join(
		writeTraceFile(dir, TakeoverFile, content),
		writeTraceFile(dir, LatestBriefFile, content),
	)
}

// renderTakeoverBrief builds the takeover brief markdown.
func renderTakeoverBrief(checkpoint *HandoffCheckpoint, deploy *deployStatus, modFiles []string) string {
	var brief strings.Builder

	brief.WriteString("# Developer Takeover Brief\n\n")
	writeAgentSection(&brief, checkpoint)
	writeInfraSection(&brief, deploy)
	writeFilesSection(&brief, modFiles)
	writeQuickActions(&brief)

	return brief.String()
}

func writeAgentSection(brief *strings.Builder, checkpoint *HandoffCheckpoint) {
	brief.WriteString("## Active AI Coding Agent\n")

	if checkpoint == nil {
		brief.WriteString("- **Status**: Interactive session in progress\n")

		return
	}

	fmt.Fprintf(brief, "- **Agent & Model**: %s (%s)\n", checkpoint.Agent, checkpoint.Model)
	fmt.Fprintf(brief, "- **Session ID**: `%s`\n", checkpoint.SessionID)
	fmt.Fprintf(brief, "- **Objective**: %s\n", checkpoint.Objective)

	if checkpoint.UnfinishedWork != "" {
		fmt.Fprintf(brief, "- **Unfinished Work**: %s\n", checkpoint.UnfinishedWork)
	}
}

func writeInfraSection(brief *strings.Builder, deploy *deployStatus) {
	if deploy.target == "" && deploy.status == "" {
		return
	}

	brief.WriteString("\n## NextDeploy Infrastructure Status\n")
	fmt.Fprintf(brief, "- **Target**: `%s` (environment: `%s`)\n", deploy.target, deploy.environment)
	fmt.Fprintf(brief, "- **Status**: `%s` (at %s)\n", deploy.status, deploy.at.Format(time.RFC3339))

	if deploy.liveURL != "" {
		fmt.Fprintf(brief, "- **Deployment URL**: %s\n", deploy.liveURL)
	}

	if deploy.deployErr != nil {
		fmt.Fprintf(brief, "- **Failure**: `%v`\n", deploy.deployErr)
	}
}

func writeFilesSection(brief *strings.Builder, modFiles []string) {
	brief.WriteString("\n## Modified Files & Git State\n")

	if len(modFiles) == 0 {
		brief.WriteString("- Clean working directory (no uncommitted diffs)\n")

		return
	}

	for _, file := range modFiles {
		fmt.Fprintf(brief, "- `%s`\n", file)
	}
}

func writeQuickActions(brief *strings.Builder) {
	brief.WriteString("\n## Quick Actions\n")
	brief.WriteString("- Open touched files: `nextdeploy trace takeover -o`\n")
	brief.WriteString("- View local dashboard: `nextdeploy trace ui` (http://localhost:4044)\n")
	brief.WriteString("- Deploy changes: `nextdeploy ship`\n")
}

// GenerateTakeoverBrief returns the scannable takeover brief markdown. ctx
// cancels the git process used when a fresh brief has to be generated.
func GenerateTakeoverBrief(ctx context.Context, projectDir string) (string, error) {
	dir := GetTraceDir(projectDir)

	for _, name := range []string{TakeoverFile, LatestBriefFile} {
		data, err := readTraceFile(dir, name)
		if err == nil && len(data) > 0 {
			return string(data), nil
		}
	}

	// Generate fresh if neither exists.
	err := UpdateTakeoverBrief(ctx, projectDir, "", "", "IN_PROGRESS", "", nil)
	if err != nil {
		return "", err
	}

	fresh, err := readTraceFile(dir, TakeoverFile)
	if err != nil {
		return "", err
	}

	return string(fresh), nil
}

// OpenTakeoverInEditor launches $EDITOR with all modified files. ctx cancels
// the git process and the editor.
func OpenTakeoverInEditor(ctx context.Context, projectDir, editorOverride string) error {
	files := filesToOpen(ctx, projectDir)
	if len(files) == 0 {
		return errNoModifiedFiles
	}

	editor, err := resolveEditor(editorOverride, os.Getenv("EDITOR"), exec.LookPath)
	if err != nil {
		return err
	}

	return runEditor(ctx, projectDir, editor, files)
}

// filesToOpen lists the git-modified files, falling back to the files recorded
// in the latest checkpoint when git has nothing (or is unavailable).
func filesToOpen(ctx context.Context, projectDir string) []string {
	files := modifiedFilesOrNil(ctx, projectDir)
	if len(files) > 0 {
		return files
	}

	checkpoint := checkpointOrNil(projectDir)
	if checkpoint != nil && len(checkpoint.ModifiedFiles) > 0 {
		return checkpoint.ModifiedFiles
	}

	return nil
}

// resolveEditor picks the editor: the explicit override, then $EDITOR, then the
// first fallback found on PATH via lookPath.
func resolveEditor(override, envEditor string, lookPath func(string) (string, error)) (string, error) {
	if override != "" {
		return override, nil
	}

	if envEditor != "" {
		return envEditor, nil
	}

	for _, candidate := range editorFallbacks() {
		_, err := lookPath(candidate)
		if err == nil {
			return candidate, nil
		}
	}

	return "", errNoEditor
}

// runEditor opens files in editor attached to the current terminal.
func runEditor(ctx context.Context, projectDir, editor string, files []string) error {
	// The editor is chosen by the user (--editor or $EDITOR) and runs without a
	// shell, so file names cannot inject commands.
	cmd := exec.CommandContext(ctx, editor, files...) //nolint:gosec // G204/G702: user-chosen editor, no shell.
	cmd.Dir = projectDir
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("run editor %s: %w", editor, err)
	}

	return nil
}
