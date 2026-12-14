package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared"
)

// ship logs one line per step and per finding; -v brings back the DEBUG
// detail (#172).
func TestShipOptionsLogLevel(t *testing.T) {
	t.Parallel()

	var opts shipOptions

	if got := opts.logLevel(); got != shared.LevelInfo {
		t.Errorf("default level = %v, want Info", got)
	}

	opts.verbose = true

	if got := opts.logLevel(); got != shared.LevelDebug {
		t.Errorf("-v level = %v, want Debug", got)
	}
}

// runShipCapturing runs `ship args...` on a VPS project with no Next.js app
// (the build fails) and returns stdout and the logs.
func runShipCapturing(t *testing.T, args ...string) (stdout, logs string) {
	t.Helper()

	rootTestProject(t, remoteTestVPSYAML)

	cmd := newShipCmd()
	cmd.SetArgs(args)

	var err error

	stdout, logs = rootTestCaptureOutput(t, func() { err = cmd.Execute() })
	if rootTestExitCode(err) != 1 {
		t.Fatalf("exit %d, want 1:\n%s", rootTestExitCode(err), logs)
	}

	return stdout, logs
}

// The run ends with the recap: every WARN and ERROR, after everything else
// ship logged, with a pointer to -v. --json carries each finding whole,
// including the long ones the printed recap shortens. ship puts the process
// level back when it returns.
func TestShipRecapEndsTheRunAndJSONKeepsEveryFinding(t *testing.T) {
	before := shared.DefaultLevel()

	stdout, logs := runShipCapturing(t, "--json")

	if shared.DefaultLevel() != before {
		t.Errorf("ship left the process level at %v, want %v", shared.DefaultLevel(), before)
	}

	recapAt := strings.Index(logs, "warning(s) in this run")
	errorAt := strings.Index(logs, "Build flow failed")

	if recapAt < 0 || errorAt < 0 || errorAt > recapAt {
		t.Fatalf("want the error logged, then the recap:\n%s", logs)
	}

	// Nothing is logged after the recap: no INFO, WARN or ERROR banner.
	recap := logs[recapAt:]
	for _, banner := range []string{"▃▃▃▃▃", "▅▅▅▅▅", "▆▆▆▆▆"} {
		if strings.Contains(recap, banner) {
			t.Errorf("a line was logged after the recap:\n%s", recap)
		}
	}

	if !strings.Contains(recap, "• Build flow failed") {
		t.Errorf("recap misses the run's error:\n%s", recap)
	}

	if !strings.Contains(recap, "nextdeploy ship -v") {
		t.Errorf("recap has no -v pointer:\n%s", recap)
	}

	var rep shipReport

	err := json.Unmarshal([]byte(stdout), &rep)
	if err != nil {
		t.Fatalf("stdout is not one JSON object: %q", stdout)
	}

	if len(rep.Warnings) == 0 || rep.Warnings[len(rep.Warnings)-1] != rep.Error {
		t.Errorf("warnings = %q, want them to end with the error %q", rep.Warnings, rep.Error)
	}

	if got := strings.Count(recap, "\n  • "); got != len(rep.Warnings) {
		t.Errorf("recap lists %d findings, --json %d:\n%s", got, len(rep.Warnings), recap)
	}

	for _, warning := range rep.Warnings {
		if strings.HasSuffix(warning, "…") {
			t.Errorf("--json cut a finding short: %q", warning)
		}
	}
}

// With -v the recap needs no pointer to -v.
func TestShipVerboseRecapHasNoHint(t *testing.T) {
	_, logs := runShipCapturing(t, "-v")

	if !strings.Contains(logs, "warning(s) in this run") || strings.Contains(logs, "nextdeploy ship -v") {
		t.Errorf("-v recap:\n%s", logs)
	}
}

// The printed recap shortens a long finding; the --json report has it whole.
func TestShipRecapClipsOnlyThePrintedLine(t *testing.T) {
	run, out := newTestShipRun(t, shipTestJSONOptions())

	var logged bytes.Buffer

	run.log = shared.New(&logged, "", 0, shared.LevelDebug)
	long := "Compatibility: Node built-ins were stubbed: " + strings.Repeat("os (12 files), ", 30) + "end-marker"

	shared.New(&bytes.Buffer{}, "", 0, shared.LevelInfo).Warn("%s", long)
	run.finish()

	var rep shipReport

	err := json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("stdout is not one JSON object: %q", out.String())
	}

	if len(rep.Warnings) != 1 || rep.Warnings[0] != long {
		t.Errorf("--json warnings = %q, want the whole line", rep.Warnings)
	}

	if strings.Contains(logged.String(), "end-marker") || !strings.Contains(logged.String(), "…") {
		t.Errorf("printed recap not shortened:\n%s", logged.String())
	}
}

// ship -v brings DEBUG lines back on the package loggers; without it they
// are not written.
func TestShipVerboseControlsPackageDebugLines(t *testing.T) {
	var buf bytes.Buffer

	probe := shared.PackageLogger("ship-quiet-test", "PROBE")
	probe.SetOutput(&buf)

	for _, verbose := range []bool{false, true} {
		var opts shipOptions

		opts.verbose = verbose
		previous := shared.SetDefaultLevel(opts.logLevel())

		probe.Debug("detail-verbose=%v", verbose)

		shared.SetDefaultLevel(previous)
	}

	if strings.Contains(buf.String(), "detail-verbose=false") || !strings.Contains(buf.String(), "detail-verbose=true") {
		t.Errorf("debug lines:\n%s", buf.String())
	}
}
