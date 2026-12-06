package prepare

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

var errWriterBroken = errors.New("writer broken")

// brokenWriter fails every write, like a closed stdout pipe.
type brokenWriter struct{ writes int }

func (w *brokenWriter) Write([]byte) (int, error) {
	w.writes++

	return 0, errWriterBroken
}

func TestSummaryLine(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		res  Result
		want string
	}{
		{Result{Name: "a", Status: StatusSkipped, Err: nil}, "  [skip] a (already satisfied)\n"},
		{Result{Name: "b", Status: StatusOK, Err: nil}, "  [ ok ] b\n"},
		{Result{Name: "c", Status: StatusWarned, Err: errInjected}, "  [warn] c: injected failure\n"},
		{Result{Name: "d", Status: StatusFailed, Err: errInjected}, "  [FAIL] d: injected failure\n"},
		{Result{Name: "e", Status: Status("weird"), Err: nil}, ""},
	} {
		if got := summaryLine(testCase.res); got != testCase.want {
			t.Errorf("summaryLine(%+v) = %q, want %q", testCase.res, got, testCase.want)
		}
	}
}

func TestReportCountsAndSummary(t *testing.T) {
	t.Parallel()

	report := &Report{Results: []Result{
		{Name: "ok", Status: StatusOK, Err: nil},
		{Name: "skip", Status: StatusSkipped, Err: nil},
		{Name: "skip2", Status: StatusSkipped, Err: nil},
		{Name: "warn", Status: StatusWarned, Err: errInjected},
		{Name: "odd", Status: Status("weird"), Err: nil},
	}}

	want := Tally{OK: 1, Skipped: 2, Warned: 1, Failed: 0}
	if got := report.Counts(); got != want {
		t.Errorf("Counts = %+v, want %+v", got, want)
	}

	if report.Failed() {
		t.Error("a report with no failed step reported Failed")
	}

	if !strings.HasSuffix(report.Summary(), "\n1 applied, 2 already satisfied, 1 warnings, 0 failed\n") {
		t.Errorf("unexpected summary ending:\n%s", report.Summary())
	}
}

func TestFailureTag(t *testing.T) {
	t.Parallel()

	if got := failureTag(StatusWarned); got != "warn" {
		t.Errorf("failureTag(warned) = %q", got)
	}

	if got := failureTag(StatusFailed); got != "FAIL" {
		t.Errorf("failureTag(failed) = %q", got)
	}
}

func TestProgressStopsWritingAfterTheFirstError(t *testing.T) {
	t.Parallel()

	writer := &brokenWriter{writes: 0}
	live := newProgress(writer)

	live.printf("one %d\n", 1)
	live.print("two\n")
	live.printf("three\n")

	if writer.writes != 1 {
		t.Errorf("progress wrote %d times after a failed write, want 1", writer.writes)
	}

	if !errors.Is(live.err, errWriterBroken) {
		t.Errorf("progress kept %v, want the first write error", live.err)
	}
}

func TestRunStepsIgnoresABrokenOutput(t *testing.T) {
	t.Parallel()

	// A closed stdout must not abort provisioning halfway: every step still
	// runs and the report still records it.
	applied := 0
	step := Step{
		Name: "count",
		Done: nil,
		Apply: func(Host) error {
			applied++

			return nil
		},
		Optional: false,
	}

	report := RunSteps(newFakeHost(), []Step{step, step}, &brokenWriter{writes: 0})
	if applied != 2 || len(report.Results) != 2 || report.Failed() {
		t.Errorf("applied=%d results=%+v; want both steps applied", applied, report.Results)
	}
}

func TestRunStepsLiveOutput(t *testing.T) {
	t.Parallel()

	steps := []Step{
		{Name: "done", Done: func(Host) bool { return true }, Apply: nil, Optional: false},
		{Name: "opt", Done: nil, Apply: func(Host) error { return errInjected }, Optional: true},
		{Name: "req", Done: nil, Apply: func(Host) error { return errInjected }, Optional: false},
		{Name: "never", Done: nil, Apply: func(Host) error { return nil }, Optional: false},
	}

	var out bytes.Buffer

	report := RunSteps(newFakeHost(), steps, &out)

	want := "  [skip] done\n" +
		"  [ .. ] opt\n  [warn] opt: injected failure\n" +
		"  [ .. ] req\n  [FAIL] req: injected failure\n"
	if out.String() != want {
		t.Errorf("live output:\n%s\nwant:\n%s", out.String(), want)
	}

	if !report.Failed() || len(report.Results) != 3 {
		t.Errorf("run should stop at the required failure: %+v", report.Results)
	}
}

func TestRunPrintsHeaderAndSummary(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name string
		host *fakeHost
		want string
	}{
		{"apt", aptHost(), "  package manager: apt\n"},
		{"none", newFakeHost(), "  package manager: none detected (apt/dnf/yum) — package steps will fail\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			report := runPlan(testCase.host, nil, &out)

			want := "nextdeployd prepare — provisioning this host\n" + testCase.want + "\n\n" + report.Summary()
			if out.String() != want {
				t.Errorf("output:\n%q\nwant:\n%q", out.String(), want)
			}
		})
	}
}

func TestRunWithABrokenOutputStillProvisions(t *testing.T) {
	t.Parallel()

	host := aptHost()
	host.onRun = installEverything

	report := Run(host, defaultOptions(), &brokenWriter{writes: 0})
	if report.Failed() {
		t.Fatalf("prepare failed with a broken output:\n%s", report.Summary())
	}
}

func TestRequireUID(t *testing.T) {
	t.Parallel()

	err := requireUID(0)
	if err != nil {
		t.Errorf("root should pass, got %v", err)
	}

	err = requireUID(1000)
	if !errors.Is(err, errNotRoot) {
		t.Fatalf("non-root = %v, want errNotRoot", err)
	}

	if !strings.Contains(err.Error(), "sudo nextdeployd prepare") {
		t.Errorf("the error should say how to re-run: %v", err)
	}
}

func TestRequireRootMatchesTheEffectiveUID(t *testing.T) {
	t.Parallel()

	err := RequireRoot()
	if (os.Geteuid() == 0) != (err == nil) {
		t.Errorf("RequireRoot() = %v with euid %d", err, os.Geteuid())
	}
}

// brokenWriter is an io.Writer.
var _ io.Writer = (*brokenWriter)(nil)
