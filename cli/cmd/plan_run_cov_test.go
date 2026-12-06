package cmd

import (
	"encoding/json"
	"strings"
	"testing"
)

const planCovCloudflareYAML = "target_type: serverless\napp:\n  name: shop\n" +
	"serverless:\n  provider: cloudflare\n  cloudflare: {}\n"

func TestRunPlanStopsOnSetupErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		env     string
		routes  map[string]cfFakeReply
		wantLog string
	}{
		{name: "no config", yaml: "", env: "", routes: nil, wantLog: "Failed to load config"},
		{name: "bad environment", yaml: planCovCloudflareYAML, env: "Bad Env", routes: nil, wantLog: "invalid"},
		{name: "no cloudflare block", yaml: ciTestCloudflareYAML, env: "", routes: nil, wantLog: "plan only supports Cloudflare"},
		{name: "token rejected", yaml: planCovCloudflareYAML, env: "", routes: cfFakeRejectToken(), wantLog: "Cloudflare initialize failed"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)
			cfFakeStart(t, tcase.routes)

			opts := planTestOptions(true, false)
			opts.environment = tcase.env

			var err error

			stdout, logs := rootTestCaptureOutput(t, func() { err = runPlan(opts) })
			if rootTestExitCode(err) != 1 || !strings.Contains(logs, tcase.wantLog) {
				t.Errorf("exit %d, logs missing %q:\n%s", rootTestExitCode(err), tcase.wantLog, logs)
			}

			if strings.TrimSpace(stdout) != "" {
				t.Errorf("a failed plan must print nothing on stdout: %q", stdout)
			}
		})
	}
}

func TestRunPlanAgainstFakeCloudflare(t *testing.T) {
	rootTestProject(t, planCovCloudflareYAML)
	fake := cfFakeStart(t, nil)

	opts := planTestOptions(true, false)
	opts.only = "edge"

	var err error

	stdout, logs := rootTestCaptureOutput(t, func() { err = runPlan(opts) })
	if err != nil && rootTestExitCode(err) != planExitDrift {
		t.Fatalf("runPlan: %v\n%s", err, logs)
	}

	var plan map[string]any

	jsonErr := json.Unmarshal([]byte(stdout), &plan)
	if jsonErr != nil {
		t.Fatalf("--json output is not JSON: %v\n%q", jsonErr, stdout)
	}

	if !fake.called(cfFakeVerifyRoute) {
		t.Error("the token was never verified")
	}

	opts.only = "nope"

	stdout, logs = rootTestCaptureOutput(t, func() { err = runPlan(opts) })
	if rootTestExitCode(err) != 1 || !strings.Contains(logs, "--only:") || strings.TrimSpace(stdout) != "" {
		t.Errorf("bad --only: exit %d, stdout %q, logs:\n%s", rootTestExitCode(err), stdout, logs)
	}
}
