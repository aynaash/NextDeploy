package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// telemetryTestConfigHome points the user config dir at a fresh temp dir and
// clears the env opt-outs, so the test sees only the marker file.
func telemetryTestConfigHome(t *testing.T) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("NEXTDEPLOY_TELEMETRY", "")
}

func TestRunTelemetryToggles(t *testing.T) {
	telemetryTestConfigHome(t)

	steps := []struct {
		action string
		want   string
	}{
		{action: telemetryActionOff, want: "telemetry disabled"},
		{action: telemetryActionStatus, want: "telemetry is OFF."},
		{action: telemetryActionOn, want: "telemetry enabled"},
		{action: telemetryActionStatus, want: "telemetry is ON"},
	}

	for _, step := range steps {
		var err error

		stdout, _ := captureCmdStreams(t, func() { err = runTelemetry(step.action) })
		wantExitCode(t, err, 0)

		if !strings.Contains(stdout, step.want) {
			t.Errorf("%s: stdout = %q, want %q", step.action, stdout, step.want)
		}
	}
}

func TestRunTelemetryFailures(t *testing.T) {
	// A regular file where the config dir should be makes every write fail.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")

	err := os.WriteFile(blocker, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", blocker)
	t.Setenv("XDG_CONFIG_HOME", blocker)

	for action, want := range map[string]string{
		telemetryActionOff: "failed to disable telemetry",
		telemetryActionOn:  "failed to enable telemetry",
	} {
		var runErr error

		_, stderr := captureCmdStreams(t, func() { runErr = runTelemetry(action) })
		wantExitCode(t, runErr, 1)

		if !strings.Contains(stderr, want) {
			t.Errorf("%s: stderr = %q", action, stderr)
		}
	}
}

func TestTelemetryCommandArgs(t *testing.T) {
	telemetryTestConfigHome(t)

	cmd := newTelemetryCmd()

	err := cmd.Args(cmd, []string{"maybe"})
	if err == nil {
		t.Error("an unknown action must be rejected")
	}

	stdout, _ := captureCmdStreams(t, func() { err = cmd.RunE(cmd, nil) })
	wantExitCode(t, err, 0)

	if !strings.Contains(stdout, "telemetry is") {
		t.Errorf("default action should print the status, got %q", stdout)
	}
}
