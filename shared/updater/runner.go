package updater

import (
	"context"
	"fmt"
	"io"
	"os/exec"
)

// commandRunner runs external programs. The real implementation shells out;
// tests substitute a fake so no sudo/mv/systemctl ever runs.
type commandRunner interface {
	// Run runs the command with its output streamed to the user.
	Run(ctx context.Context, name string, args ...string) error
	// Output runs the command and returns its stdout.
	Output(ctx context.Context, name string, args ...string) ([]byte, error)
	// CombinedOutput runs the command and returns stdout and stderr together.
	CombinedOutput(ctx context.Context, name string, args ...string) ([]byte, error)
}

// execRunner is the commandRunner backed by os/exec.
type execRunner struct {
	stdout io.Writer
	stderr io.Writer
}

func (r execRunner) Run(ctx context.Context, name string, args ...string) error {
	cmd := r.command(ctx, name, args...)
	cmd.Stdout = r.stdout
	cmd.Stderr = r.stderr

	err := cmd.Run()
	if err != nil {
		return fmt.Errorf("run %s: %w", name, err)
	}

	return nil
}

func (r execRunner) Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := r.command(ctx, name, args...).Output()
	if err != nil {
		return out, fmt.Errorf("run %s: %w", name, err)
	}

	return out, nil
}

func (r execRunner) CombinedOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := r.command(ctx, name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("run %s: %w", name, err)
	}

	return out, nil
}

func (execRunner) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	// Callers pass a fixed program (sudo, mv, systemctl, pgrep, bash, zsh) or
	// the path of the binary the updater just downloaded and verified.
	//nolint:gosec // G204: program and args come from the updater, never user input.
	return exec.CommandContext(ctx, name, args...)
}
