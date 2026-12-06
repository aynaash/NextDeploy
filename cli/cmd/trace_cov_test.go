package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// traceCovBlockTraceDir makes .nextdeploy a regular file in the working
// directory, so the trace directory can be neither read nor created.
func traceCovBlockTraceDir(t *testing.T) {
	t.Helper()

	chdirWithNextDeployYAML(t, "")

	err := os.WriteFile(".nextdeploy", []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestTraceCommandsFailWhenTraceDirIsBlocked(t *testing.T) {
	traceCovBlockTraceDir(t)

	var err error

	stdout, _ := captureCmdStreams(t, func() {
		err = runTraceCheckpoint(t.Context(), traceTestCheckpointOptions("x", ""), nil)
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stdout, "Failed to save checkpoint") {
		t.Errorf("checkpoint stdout = %q", stdout)
	}

	stdout, _ = captureCmdStreams(t, func() {
		err = runTraceTakeover(t.Context(), traceTakeoverOptions{open: false, editor: ""})
	})
	wantExitCode(t, err, 1)

	if !strings.Contains(stdout, "Could not read takeover brief") {
		t.Errorf("takeover stdout = %q", stdout)
	}

	cmd := newTraceStatusCmd()
	cmd.SetContext(t.Context())

	stdout, _ = captureCmdStreams(t, func() { err = cmd.RunE(cmd, nil) })
	wantExitCode(t, err, 1)

	if !strings.Contains(stdout, "Could not read agent trace") {
		t.Errorf("status stdout = %q", stdout)
	}
}

func TestTraceResumeListsModifiedFiles(t *testing.T) {
	_, lookErr := exec.LookPath("git")
	if lookErr != nil {
		t.Skip("git not installed")
	}

	chdirWithNextDeployYAML(t, "")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	gitInit := exec.CommandContext(t.Context(), "git", "init", "-q", ".")

	out, err := gitInit.CombinedOutput()
	if err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	err = os.WriteFile(filepath.Join(".", "notes.txt"), []byte("draft"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	captureCmdStreams(t, func() {
		err = runTraceCheckpoint(t.Context(), traceTestCheckpointOptions("ship it", ""), nil)
	})
	wantExitCode(t, err, 0)

	stdout, _ := captureCmdStreams(t, func() { err = runTraceResume(t.Context(), "cursor") })
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "  - notes.txt\n") || strings.Contains(stdout, "Modified files (0)") {
		t.Errorf("resume should list the untracked file:\n%s", stdout)
	}
}
