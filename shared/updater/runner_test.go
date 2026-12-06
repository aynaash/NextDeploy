package updater

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
)

// These run /bin/sh, which every supported platform for the updater has.
func newShellRunner(t *testing.T) (runner execRunner, stdout, stderr *bytes.Buffer) {
	t.Helper()

	_, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}

	stdout, stderr = new(bytes.Buffer), new(bytes.Buffer)

	return execRunner{stdout: stdout, stderr: stderr}, stdout, stderr
}

func TestExecRunner_Run(t *testing.T) {
	runner, stdout, stderr := newShellRunner(t)

	err := runner.Run(context.Background(), "sh", "-c", "echo out; echo err >&2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if stdout.String() != "out\n" || stderr.String() != "err\n" {
		t.Fatalf("stdout = %q, stderr = %q", stdout, stderr)
	}

	err = runner.Run(context.Background(), "sh", "-c", "exit 3")
	if err == nil || !strings.Contains(err.Error(), "run sh") {
		t.Fatalf("want wrapped exit error, got %v", err)
	}
}

func TestExecRunner_Output(t *testing.T) {
	runner, _, _ := newShellRunner(t)

	out, err := runner.Output(context.Background(), "sh", "-c", "echo nextdeploy v1.2.3")
	if err != nil || string(out) != "nextdeploy v1.2.3\n" {
		t.Fatalf("Output = %q, %v", out, err)
	}

	_, err = runner.Output(context.Background(), "sh", "-c", "exit 1")
	if err == nil {
		t.Fatal("want error for a failing command")
	}
}

func TestExecRunner_CombinedOutput(t *testing.T) {
	runner, _, _ := newShellRunner(t)

	out, err := runner.CombinedOutput(context.Background(), "sh", "-c", "echo a; echo b >&2")
	if err != nil || !strings.Contains(string(out), "a") || !strings.Contains(string(out), "b") {
		t.Fatalf("CombinedOutput = %q, %v", out, err)
	}

	out, err = runner.CombinedOutput(context.Background(), "sh", "-c", "echo boom >&2; exit 1")
	if err == nil || !strings.Contains(string(out), "boom") {
		t.Fatalf("want error with output, got %q, %v", out, err)
	}
}

func TestExecRunner_MissingProgram(t *testing.T) {
	runner, _, _ := newShellRunner(t)

	_, err := runner.Output(context.Background(), "nextdeploy-no-such-program-xyz")
	if err == nil {
		t.Fatal("want error for a missing program")
	}
}
