package cmd

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
)

func applyTestOptions(yes bool, environment string) applyOptions {
	return applyOptions{yes: yes, environment: environment}
}

func applyTestPlan(actions ...serverless.PlanAction) *serverless.PlanResult {
	items := make([]serverless.PlanItem, 0, len(actions))
	for _, action := range actions {
		items = append(items, serverless.PlanItem{Kind: "kv", Name: "cache", Action: action, Detail: ""})
	}

	return &serverless.PlanResult{Items: items, Warnings: nil}
}

// applyTestDeps returns deps that hand out plane as the Cloudflare provider.
func applyTestDeps(t *testing.T, plane *fakeCloudflarePlane) remoteCommandDeps {
	t.Helper()

	deps := failingRemoteDeps(t)
	deps.newCloudflare = func() cloudflareControlPlane { return plane }

	return deps
}

func TestRunApplyConfigErrors(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		environment string
	}{
		{name: "no nextdeploy.yml", yaml: "", environment: ""},
		{name: "invalid environment", yaml: remoteTestCloudflareYAML, environment: "-bad"},
		{name: "not a cloudflare app", yaml: remoteTestVPSYAML, environment: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, testCase.yaml)

			var err error

			captureCmdStreams(t, func() {
				err = runApply(applyTestOptions(true, testCase.environment), failingRemoteDeps(t))
			})

			wantExitCode(t, err, 1)
		})
	}
}

// TestRunApplyLogsInitializeError is the regression test for the
// Initialize failure being logged as "%!v(<nil>)": the log line used the
// config error variable (nil by then) instead of the Initialize error.
func TestRunApplyLogsInitializeError(t *testing.T) {
	chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)

	plane := newFakeCloudflarePlane()
	plane.initErr = errRemoteTestProvider

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runApply(applyTestOptions(true, ""), applyTestDeps(t, plane))
	})

	wantExitCode(t, err, 1)

	if !strings.Contains(stderr, "Cloudflare initialize failed: provider failed") {
		t.Errorf("the Initialize error must be logged, got:\n%s", stderr)
	}
}

func TestRunApplyOutcomes(t *testing.T) {
	driftResult := applyTestPlan(serverless.PlanImmutableDrift)

	tests := []struct {
		name        string
		plan        *serverless.PlanResult
		planErr     error
		applyErr    error
		applyRes    *serverless.PlanResult
		environment string
		wantCode    int
		wantApplied bool
		wantOut     string
	}{
		{
			name: "plan fails", plan: nil, planErr: errRemoteTestProvider, applyErr: nil, applyRes: nil,
			environment: "", wantCode: 1, wantApplied: false, wantOut: "",
		},
		{
			name: "drift stops before apply", plan: applyTestPlan(serverless.PlanImmutableDrift), planErr: nil,
			applyErr: nil, applyRes: nil, environment: "", wantCode: applyExitDrift, wantApplied: false, wantOut: "",
		},
		{
			name: "nothing to apply", plan: applyTestPlan(serverless.PlanNoOp), planErr: nil, applyErr: nil,
			applyRes: nil, environment: "", wantCode: 0, wantApplied: false, wantOut: "Nothing to apply",
		},
		{
			name: "applies creates", plan: applyTestPlan(serverless.PlanCreate, serverless.PlanUpdate), planErr: nil,
			applyErr: nil, applyRes: nil, environment: "pr-7", wantCode: 0, wantApplied: true,
			wantOut: "Reconcile complete",
		},
		{
			name: "apply fails", plan: applyTestPlan(serverless.PlanCreate), planErr: nil,
			applyErr: errRemoteTestProvider, applyRes: nil, environment: "", wantCode: 1, wantApplied: true,
			wantOut: "",
		},
		{
			name: "apply hits drift", plan: applyTestPlan(serverless.PlanCreate), planErr: nil,
			applyErr: &serverless.ApplyDriftError{Plan: driftResult}, applyRes: nil, environment: "", wantCode: applyExitDrift,
			wantApplied: true, wantOut: "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)

			plane := newFakeCloudflarePlane()
			plane.plan = testCase.plan
			plane.planErr = testCase.planErr
			plane.applyErr = testCase.applyErr
			plane.applyRes = testCase.applyRes

			var err error

			stdout, _ := captureCmdStreams(t, func() {
				err = runApply(applyTestOptions(true, testCase.environment), applyTestDeps(t, plane))
			})

			wantExitCode(t, err, testCase.wantCode)

			if plane.applied != testCase.wantApplied {
				t.Errorf("applied = %v, want %v", plane.applied, testCase.wantApplied)
			}

			if !strings.Contains(stdout, testCase.wantOut) {
				t.Errorf("stdout missing %q:\n%s", testCase.wantOut, stdout)
			}
		})
	}
}

func TestRunApplyConfirmation(t *testing.T) {
	tests := []struct {
		name        string
		answer      string
		wantApplied bool
	}{
		{name: "declined", answer: "n\n", wantApplied: false},
		{name: "no answer", answer: "", wantApplied: false},
		{name: "accepted", answer: "yes\n", wantApplied: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)
			withStdinText(t, testCase.answer)

			plane := newFakeCloudflarePlane()
			plane.plan = applyTestPlan(serverless.PlanCreate)

			var err error

			stdout, _ := captureCmdStreams(t, func() {
				err = runApply(applyTestOptions(false, ""), applyTestDeps(t, plane))
			})

			wantExitCode(t, err, 0)

			if plane.applied != testCase.wantApplied {
				t.Errorf("applied = %v, want %v", plane.applied, testCase.wantApplied)
			}

			if !strings.Contains(stdout, "Apply these changes to Cloudflare? [y/N]: ") {
				t.Errorf("prompt missing:\n%s", stdout)
			}
		})
	}
}

func TestConfirmAnswers(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{input: "y\n", want: true},
		{input: "Y\n", want: true},
		{input: "yes\n", want: true},
		{input: "YES\n", want: false},
		{input: "no\n", want: false},
		{input: "\n", want: false},
	}

	for _, testCase := range tests {
		t.Run(strings.TrimSpace(testCase.input), func(t *testing.T) {
			withStdinText(t, testCase.input)

			var got bool

			captureCmdStreams(t, func() { got = confirm("Proceed?") })

			if got != testCase.want {
				t.Errorf("confirm(%q) = %v, want %v", testCase.input, got, testCase.want)
			}
		})
	}
}

func TestPendingChanges(t *testing.T) {
	plan := applyTestPlan(serverless.PlanCreate, serverless.PlanUpdate, serverless.PlanNoOp, serverless.PlanImmutableDrift)
	if got := pendingChanges(plan); got != 2 {
		t.Errorf("pendingChanges() = %d, want 2", got)
	}
}

func TestNewApplyCmdFlags(t *testing.T) {
	cmd := newApplyCmd()
	if cmd.Use != applyCmdName || cmd.Flags().Lookup("yes") == nil || cmd.Flags().ShorthandLookup("e") == nil {
		t.Error("apply command is missing its name or flags")
	}
}
