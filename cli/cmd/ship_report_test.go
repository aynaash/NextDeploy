package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/nextbuild"
)

func withShipJSON(t *testing.T) (*bytes.Buffer, *int) {
	t.Helper()
	var out bytes.Buffer
	exitCode := -1
	oldJSON, oldOut, oldExit, oldStdout := shipJSON, shipJSONOut, shipExit, os.Stdout
	t.Cleanup(func() {
		shipJSON, shipJSONOut, shipExit, os.Stdout = oldJSON, oldOut, oldExit, oldStdout
	})
	shipJSON = true
	startShipReport()
	if os.Stdout != os.Stderr {
		t.Fatal("--json mode must point os.Stdout at stderr during the run")
	}
	shipJSONOut = &out
	shipExit = func(code int) { exitCode = code }
	return &out, &exitCode
}

func TestShipFailEmitsReport(t *testing.T) {
	out, exitCode := withShipJSON(t)
	shipRep.App = "my-app"
	shipRep.Target = "serverless"

	log := shared.New(&bytes.Buffer{}, "", 0, shared.LevelDebug)
	shipFail(log, "build", "Build flow failed: %v", "Type error in app/page.tsx")

	if *exitCode != 1 {
		t.Errorf("exit code = %d, want 1", *exitCode)
	}
	var rep shipReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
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
	out, exitCode := withShipJSON(t)
	shipRep.LiveURL = "https://app.example.com"
	shipRep.Verified = true
	finishShipReport()

	if *exitCode != -1 {
		t.Error("success must not exit")
	}
	var rep shipReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout is not one JSON object: %q", out.String())
	}
	if rep.Status != "success" || rep.LiveURL != "https://app.example.com" || !rep.Verified {
		t.Errorf("unexpected report: %+v", rep)
	}
}

func TestShipReportSilentWithoutJSON(t *testing.T) {
	oldJSON, oldOut := shipJSON, shipJSONOut
	t.Cleanup(func() { shipJSON, shipJSONOut = oldJSON, oldOut })
	var out bytes.Buffer
	shipJSON = false
	shipJSONOut = &out
	finishShipReport()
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
	out, _ := withShipJSON(t)
	log := shared.New(&bytes.Buffer{}, "", 0, shared.LevelDebug)

	buildOutput := "app/page.tsx(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\nFailed to type check.\n"
	err := fmt.Errorf("generate metadata: %w", nextbuild.NewBuildError(errors.New("exit status 1"), buildOutput, "."))

	first := recordBuildDiagnostics(log, err)
	if first == nil || first.Kind != nextbuild.KindTypeError {
		t.Fatalf("expected a type_error diagnostic, got %+v", first)
	}
	shipFail(log, "build", "Build flow failed: %v", err)

	var rep shipReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("bad report: %v", err)
	}
	if len(rep.Diagnostics) != 1 || rep.Diagnostics[0].File != "app/page.tsx" || rep.Diagnostics[0].Line != 1 {
		t.Errorf("diagnostics missing from report: %+v", rep.Diagnostics)
	}
	if rep.Error != "Build flow failed: generate metadata: next build failed: app/page.tsx:1:7 type_error: Type 'string' is not assignable to type 'number'." {
		t.Errorf("error = %q", rep.Error)
	}
}

func TestRecordBuildDiagnosticsIgnoresOtherErrors(t *testing.T) {
	_, _ = withShipJSON(t)
	log := shared.New(&bytes.Buffer{}, "", 0, shared.LevelDebug)
	if d := recordBuildDiagnostics(log, errors.New("not a build error")); d != nil || shipRep.Diagnostics != nil {
		t.Errorf("unexpected diagnostics: %+v", d)
	}
}
