package cmd

import (
	"os"
	"strings"
	"testing"
)

func TestRunShipStopsAtBuildFailure(t *testing.T) {
	// A valid VPS config but no Next.js app: the build flow fails, and ship
	// reports it as a build-stage failure.
	rootTestProject(t, remoteTestVPSYAML)

	// .nextdeploy is a file, so the agent trace can't be updated either;
	// that is only a debug message and must not change the outcome.
	err := os.WriteFile(".nextdeploy", []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cmd := newShipCmd()
	cmd.SetArgs([]string{"--json"})

	stdout, logs := rootTestCaptureOutput(t, func() { err = cmd.Execute() })
	if rootTestExitCode(err) != 1 {
		t.Fatalf("exit %d, want 1:\n%s", rootTestExitCode(err), logs)
	}

	if !strings.Contains(stdout, `"stage": "build"`) && !strings.Contains(stdout, `"stage":"build"`) {
		t.Errorf("report should name the build stage:\nstdout=%s\nlogs=%s", stdout, logs)
	}
}
