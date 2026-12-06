package cmd

import (
	"encoding/json"
	"strings"
	"testing"
)

// targetTestRun runs `target` with args and returns its exit code (-1 for
// success), stdout and stderr.
func targetTestRun(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()

	cmd := newTargetCmd()
	cmd.SetArgs(args)

	var err error

	stdout, stderr = rootTestCaptureOutput(t, func() { err = cmd.Execute() })

	return rootTestExitCode(err), stdout, stderr
}

func TestTargetCommandText(t *testing.T) {
	rootTestProject(t, ciTestCloudflareYAML)

	code, stdout, _ := targetTestRun(t)
	if code != -1 || stdout != "cloudflare\n" {
		t.Errorf("exit %d, stdout %q, want cloudflare", code, stdout)
	}
}

func TestTargetCommandJSON(t *testing.T) {
	rootTestProject(t, "target_type: vps\napp:\n  name: shop\n")

	code, stdout, _ := targetTestRun(t, "--json")
	if code != -1 {
		t.Fatalf("exit %d", code)
	}

	// The key order is part of the contract: it matches the map it replaced.
	want := "{\n  \"deployment_type\": \"vps\",\n  \"provider\": \"\",\n  \"target\": \"vps\"\n}\n"
	if stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}

	var report targetReport

	err := json.Unmarshal([]byte(stdout), &report)
	if err != nil || report.Target != targetVPS {
		t.Errorf("report = %+v, err = %v", report, err)
	}
}

func TestTargetCommandWithoutConfig(t *testing.T) {
	rootTestProject(t, "")

	code, stdout, stderr := targetTestRun(t)
	if code != 1 || stdout != "" || !strings.Contains(stderr, "Error loading configuration") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

func TestTargetDeployType(t *testing.T) {
	t.Parallel()

	tests := []struct{ target, provider, want string }{
		{target: targetServerless, provider: providerAWS, want: providerAWS},
		{target: targetServerless, provider: "", want: targetServerless},
		{target: targetVPS, provider: "", want: targetVPS},
	}

	for _, tcase := range tests {
		if got := targetDeployType(tcase.target, tcase.provider); got != tcase.want {
			t.Errorf("targetDeployType(%q, %q) = %q, want %q", tcase.target, tcase.provider, got, tcase.want)
		}
	}
}
