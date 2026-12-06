package cmd

import (
	"context"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func traceTestCheckpointOptions(objective, unfinished string) traceCheckpointOptions {
	return traceCheckpointOptions{objective: objective, agent: "", model: "", unfinished: unfinished}
}

func TestTraceCheckpointThenResume(t *testing.T) {
	chdirWithNextDeployYAML(t, "")
	// Point git at a repo that doesn't exist so listing modified files fails
	// the same way everywhere, even if the temp dir sits inside a checkout.
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "no-repo"))

	var err error

	stdout, _ := captureCmdStreams(t, func() {
		err = runTraceCheckpoint(t.Context(), traceTestCheckpointOptions("", "write tests"), []string{"fix the build"})
	})
	wantExitCode(t, err, 0)

	for _, want := range []string{"Checkpoint saved", traceDefaultAgent, traceDefaultModel, "Objective: fix the build"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("checkpoint output missing %q:\n%s", want, stdout)
		}
	}

	stdout, stderr := captureCmdStreams(t, func() { err = runTraceResume(t.Context(), "") })
	wantExitCode(t, err, 0)

	for _, want := range []string{
		"Ready to transfer to " + traceDefaultResumeAgent, "Objective: fix the build",
		"Unfinished work: write tests", "Modified files (0):",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("resume output missing %q:\n%s", want, stdout)
		}
	}

	// The temp dir is not a git repo, so the file list can't be read: that is
	// reported on stderr and the prompt still goes out.
	if !strings.Contains(stderr, "Could not list modified files") {
		t.Errorf("stderr should explain the missing file list, got %q", stderr)
	}
}

func TestTraceCheckpointDefaultObjective(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	opts := traceCheckpointOptions{objective: "", agent: "claude", model: "opus", unfinished: ""}

	var err error

	stdout, _ := captureCmdStreams(t, func() { err = runTraceCheckpoint(t.Context(), opts, nil) })
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "Objective: "+traceDefaultObjective) || !strings.Contains(stdout, "claude") {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestTraceResumeWithoutCheckpoint(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	var err error

	stdout, _ := captureCmdStreams(t, func() { err = runTraceResume(t.Context(), "cursor") })
	wantExitCode(t, err, 1)

	if !strings.Contains(stdout, "No checkpoint found") {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestTraceTakeoverPrintsBrief(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	var err error

	// --open with nothing modified reports the editor problem but still succeeds.
	stdout, _ := captureCmdStreams(t, func() {
		err = runTraceTakeover(t.Context(), traceTakeoverOptions{open: true, editor: "true"})
	})
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "Opening modified files") || !strings.Contains(stdout, "Error opening editor") {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestTraceStatusCommandPrintsBrief(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	cmd := newTraceStatusCmd()
	cmd.SetContext(t.Context())

	var err error

	stdout, _ := captureCmdStreams(t, func() { err = cmd.RunE(cmd, nil) })
	wantExitCode(t, err, 0)

	if strings.TrimSpace(stdout) == "" {
		t.Error("status should print the takeover brief")
	}
}

func TestRunTraceUIPortInUse(t *testing.T) {
	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		closeErr := listener.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	}()

	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener address %v is not TCP", listener.Addr())
	}

	chdirWithNextDeployYAML(t, "")

	stdout, _ := captureCmdStreams(t, func() { err = runTraceUI(addr.Port) })
	wantExitCode(t, err, 1)

	if !strings.Contains(stdout, "Server error") {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestTraceCommandTree(t *testing.T) {
	cmd := newTraceCmd()

	for _, name := range []string{cmdStatus, "checkpoint", traceTakeoverName, "handoff", "ui", "resume"} {
		sub, _, err := cmd.Find([]string{name})
		if err != nil || sub == cmd {
			t.Errorf("trace subcommand %q missing: %v", name, err)
		}
	}

	alias := newTraceTakeoverAliasCmd()
	if alias.Use != traceTakeoverName || alias.Flags().ShorthandLookup("o") == nil {
		t.Error("takeover alias must accept -o")
	}

	var err error

	captureCmdStreams(t, func() { err = cmd.RunE(cmd, nil) })
	wantExitCode(t, err, 0)
}
