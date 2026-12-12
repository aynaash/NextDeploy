package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/nextbuild"
)

var (
	errShipTestExitStatus = errors.New("exit status 1")
	errShipTestNotBuild   = errors.New("not a build error")
)

// shipTestJSONOptions are the flags of `ship --json`.
func shipTestJSONOptions() shipOptions {
	var opts shipOptions

	opts.json = true

	return opts
}

func newTestShipRun(t *testing.T, opts shipOptions) (*shipRun, *bytes.Buffer) {
	t.Helper()

	oldStdout := os.Stdout

	t.Cleanup(func() { os.Stdout = oldStdout })

	log := shared.New(&bytes.Buffer{}, "", 0, shared.LevelDebug)
	run := newShipRun(t.Context(), opts, log)

	if opts.json && os.Stdout != os.Stderr {
		t.Fatal("--json mode must point os.Stdout at stderr during the run")
	}

	var buf bytes.Buffer

	run.jsonOut = &buf

	return run, &buf
}

// shipExitCode is the exit code err makes the CLI return, or -1 for nil.
func shipExitCode(err error) int {
	if err == nil {
		return -1
	}

	exitErr, ok := errors.AsType[exitCodeError](err)
	if ok {
		return exitErr.code
	}

	return 1
}

func TestShipFailEmitsReport(t *testing.T) {
	run, out := newTestShipRun(t, shipTestJSONOptions())
	run.rep.App = "my-app"
	run.rep.Target = "serverless"

	err := run.failf("build", "Build flow failed: %v", "Type error in app/page.tsx")
	if code := shipExitCode(err); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	var rep shipReport

	err = json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("stdout is not one JSON object: %q", out.String())
	}

	if rep.Status != "failed" || rep.Stage != "build" || rep.App != "my-app" {
		t.Errorf("unexpected report: %+v", rep)
	}

	if rep.Error != "Build flow failed: Type error in app/page.tsx" {
		t.Errorf("error = %q", rep.Error)
	}
}

func TestShipSuccessEmitsReport(t *testing.T) {
	run, out := newTestShipRun(t, shipTestJSONOptions())
	run.rep.LiveURL = "https://app.example.com"
	run.rep.Verified = true

	run.finish()

	var rep shipReport

	err := json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("stdout is not one JSON object: %q", out.String())
	}

	if rep.Status != "success" || rep.LiveURL != "https://app.example.com" || !rep.Verified {
		t.Errorf("unexpected report: %+v", rep)
	}
}

func TestShipReportSilentWithoutJSON(t *testing.T) {
	var opts shipOptions // --json not set.

	run, out := newTestShipRun(t, opts)

	run.finish()

	if out.Len() != 0 {
		t.Errorf("report printed without --json: %q", out.String())
	}
}

func TestParseDaemonStatus(t *testing.T) {
	got := parseDaemonStatus("Status: Online\nPID: 4242\nMemory: 52.10MB\nsome noise line\n")
	if got["status"] != "Online" || got["pid"] != "4242" || got["memory"] != "52.10MB" {
		t.Errorf("unexpected parse: %v", got)
	}

	if len(got) != 3 {
		t.Errorf("noise should be ignored: %v", got)
	}

	if parseDaemonStatus("Status: Failed")["status"] != "Failed" {
		t.Error("failed status not parsed")
	}
}

func TestShipReportIncludesBuildDiagnostics(t *testing.T) {
	run, out := newTestShipRun(t, shipTestJSONOptions())

	buildOutput := "app/page.tsx(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\n" +
		"Failed to type check.\n"
	buildErr := fmt.Errorf("generate metadata: %w", nextbuild.NewBuildError(errShipTestExitStatus, buildOutput, "."))

	first := run.recordBuildDiagnostics(buildErr)
	if first == nil || first.Kind != nextbuild.KindTypeError {
		t.Fatalf("expected a type_error diagnostic, got %+v", first)
	}

	if code := shipExitCode(run.failf("build", "Build flow failed: %v", buildErr)); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	var rep shipReport

	err := json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("bad report: %v", err)
	}

	if len(rep.Diagnostics) != 1 || rep.Diagnostics[0].File != "app/page.tsx" || rep.Diagnostics[0].Line != 1 {
		t.Errorf("diagnostics missing from report: %+v", rep.Diagnostics)
	}

	if rep.Error != "Build flow failed: generate metadata: next build failed: app/page.tsx:1:7 type_error: "+
		"Type 'string' is not assignable to type 'number'." {
		t.Errorf("error = %q", rep.Error)
	}
}

func TestRecordBuildDiagnosticsIgnoresOtherErrors(t *testing.T) {
	run, _ := newTestShipRun(t, shipTestJSONOptions())

	if d := run.recordBuildDiagnostics(errShipTestNotBuild); d != nil || run.rep.Diagnostics != nil {
		t.Errorf("unexpected diagnostics: %+v", d)
	}
}

// Warnings from any package's logger during the run are repeated at the end
// and land in the --json report, each once.
func TestShipRecapsWarnings(t *testing.T) {
	run, out := newTestShipRun(t, shipTestJSONOptions())

	var logged bytes.Buffer

	run.log = shared.New(&logged, "", 0, shared.LevelDebug)
	other := shared.New(&bytes.Buffer{}, "", 0, shared.LevelDebug)

	other.Warn("Cache invalidation failed (non-fatal): cache purge failed: 401")
	other.Warn("Cache invalidation failed (non-fatal): cache purge failed: 401")
	other.Info("not a problem")

	run.finish()

	var rep shipReport

	err := json.Unmarshal(out.Bytes(), &rep)
	if err != nil {
		t.Fatalf("stdout is not one JSON object: %q", out.String())
	}

	if len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "cache purge failed: 401") {
		t.Errorf("warnings = %q", rep.Warnings)
	}

	if !strings.Contains(logged.String(), "1 warning(s) in this run") ||
		!strings.Contains(logged.String(), "• Cache invalidation failed") {
		t.Errorf("recap not printed:\n%s", logged.String())
	}
}

// A clean run prints no recap.
func TestShipNoRecapWithoutWarnings(t *testing.T) {
	run, _ := newTestShipRun(t, shipTestJSONOptions())

	var logged bytes.Buffer

	run.log = shared.New(&logged, "", 0, shared.LevelDebug)

	run.finish()

	if strings.Contains(logged.String(), "warning(s) in this run") || run.rep.Warnings != nil {
		t.Errorf("clean run printed a recap:\n%s", logged.String())
	}
}
