package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
)

// planTestItem is one plan line.
func planTestItem(kind, name string, action serverless.PlanAction, detail string) serverless.PlanItem {
	return serverless.PlanItem{Kind: kind, Name: name, Action: action, Detail: detail}
}

// planTestResult is a plan with one item of every action plus an unknown one.
func planTestResult() *serverless.PlanResult {
	return &serverless.PlanResult{
		Items: []serverless.PlanItem{
			planTestItem("kv", "cache", serverless.PlanCreate, ""),
			planTestItem("d1", "db", serverless.PlanUpdate, "schema changed"),
			planTestItem("r2", "assets", serverless.PlanNoOp, ""),
			planTestItem("vectorize", "idx", serverless.PlanImmutableDrift, "dimensions 768 -> 1024"),
			planTestItem("dns", "www", serverless.PlanAction("mystery"), ""),
		},
		Warnings: []string{"orphaned queue: old-jobs"},
	}
}

// planTestOptions are plan options with only the output flags set.
func planTestOptions(asJSON, detailed bool) *planOptions {
	return &planOptions{only: "", detailedExitCode: detailed, json: asJSON, environment: ""}
}

func TestPlanCountActions(t *testing.T) {
	t.Parallel()

	got := planCountActions(planTestResult().Items)

	want := planActionCounts{creates: 1, updates: 1, noops: 1, drifts: 1}
	if got != want {
		t.Errorf("planCountActions = %+v, want %+v", got, want)
	}
}

func TestPlanActionMarker(t *testing.T) {
	t.Parallel()

	tests := []struct {
		action serverless.PlanAction
		want   string
	}{
		{action: serverless.PlanCreate, want: "+"},
		{action: serverless.PlanUpdate, want: "~"},
		{action: serverless.PlanNoOp, want: " "},
		{action: serverless.PlanImmutableDrift, want: "!"},
		{action: serverless.PlanAction("mystery"), want: ""},
	}

	for _, tcase := range tests {
		got := planActionMarker(tcase.action)
		if !strings.Contains(got, tcase.want) || (tcase.want == "" && got != "") {
			t.Errorf("planActionMarker(%q) = %q, want %q", tcase.action, got, tcase.want)
		}
	}
}

func TestRenderPlan(t *testing.T) {
	stdout, _ := rootTestCaptureOutput(t, func() { renderPlan(planTestResult()) })

	for _, want := range []string{
		"Cloudflare IaC Plan", "kv           cache", "schema changed", "Summary: 1 create, 1 update, 1 no-op, 1 drift",
		"Warnings", "orphaned queue: old-jobs", "Immutable drift detected",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("plan output missing %q:\n%s", want, stdout)
		}
	}

	empty := &serverless.PlanResult{Items: nil, Warnings: nil}

	stdout, _ = rootTestCaptureOutput(t, func() { renderPlan(empty) })
	if !strings.Contains(stdout, "No declared resources found") || strings.Contains(stdout, "Warnings") {
		t.Errorf("empty plan output:\n%s", stdout)
	}
}

func TestPlanReportExitCodes(t *testing.T) {
	clean := &serverless.PlanResult{
		Items:    []serverless.PlanItem{planTestItem("kv", "cache", serverless.PlanNoOp, "")},
		Warnings: nil,
	}
	changed := &serverless.PlanResult{
		Items:    []serverless.PlanItem{planTestItem("kv", "cache", serverless.PlanCreate, "")},
		Warnings: nil,
	}

	tests := []struct {
		name     string
		result   *serverless.PlanResult
		detailed bool
		want     int
	}{
		{name: "clean", result: clean, detailed: true, want: -1},
		{name: "changes without detailed exit code", result: changed, detailed: false, want: -1},
		{name: "changes with detailed exit code", result: changed, detailed: true, want: planExitDrift},
		{name: "drift", result: planTestResult(), detailed: false, want: planExitDrift},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			var (
				buf bytes.Buffer
				err error
			)

			_, _ = rootTestCaptureOutput(t, func() {
				err = planReport(rootTestLogger(&buf), tcase.result, planTestOptions(false, tcase.detailed))
			})

			if got := rootTestExitCode(err); got != tcase.want {
				t.Errorf("exit code = %d, want %d", got, tcase.want)
			}
		})
	}
}

func TestPlanReportJSON(t *testing.T) {
	var (
		buf bytes.Buffer
		err error
	)

	stdout, _ := rootTestCaptureOutput(t, func() {
		err = planReport(rootTestLogger(&buf), planTestResult(), planTestOptions(true, false))
	})
	if rootTestExitCode(err) != planExitDrift {
		t.Errorf("err = %v, want drift exit code", err)
	}

	var decoded serverless.PlanResult

	err = json.Unmarshal([]byte(stdout), &decoded)
	if err != nil {
		t.Fatalf("--json output is not a plan: %v\n%s", err, stdout)
	}

	if len(decoded.Items) != len(planTestResult().Items) {
		t.Errorf("decoded %d items, want %d", len(decoded.Items), len(planTestResult().Items))
	}
}

func TestRunPlanFailures(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		args     []string
		wantLogs string
	}{
		{name: "no config", yaml: "", args: nil, wantLogs: "Failed to load config"},
		{name: "bad environment", yaml: "app:\n  name: shop\n", args: []string{"-e", "Nope!"}, wantLogs: "lowercase"},
		{name: "not cloudflare", yaml: "app:\n  name: shop\n", args: nil, wantLogs: "plan only supports Cloudflare"},
		{
			name: "no credentials", yaml: ciTestCloudflareYAML + "  cloudflare:\n    compatibility_date: \"2026-01-01\"\n",
			args: nil, wantLogs: "Cloudflare initialize failed",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)
			logsTestNoCloudflareCreds(t)

			cmd := newPlanCmd()
			cmd.SetArgs(tcase.args)

			var err error

			_, logs := rootTestCaptureOutput(t, func() { err = cmd.Execute() })
			if rootTestExitCode(err) != 1 || !strings.Contains(logs, tcase.wantLogs) {
				t.Errorf("err = %v, want exit 1 with %q:\n%s", err, tcase.wantLogs, logs)
			}
		})
	}
}
