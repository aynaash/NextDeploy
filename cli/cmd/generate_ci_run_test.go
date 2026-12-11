package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cicd"
)

// ciTestOptions are generate-ci options with the cobra defaults.
func ciTestOptions() *ciOptions {
	return &ciOptions{force: false, preview: false, output: "", provider: ciProviderGitHub, target: "", multi: false}
}

// ciTestRun runs generate-ci with args in the current dir and returns its
// exit code (-1 for success) and log output.
func ciTestRun(t *testing.T, args ...string) (code int, logs string) {
	t.Helper()

	cmd := newGenerateCICmd()
	cmd.SetArgs(args)

	var err error

	_, logs = rootTestCaptureOutput(t, func() { err = cmd.Execute() })

	return rootTestExitCode(err), logs
}

const ciTestCloudflareYAML = "target_type: serverless\napp:\n  name: shop\nserverless:\n  provider: cloudflare\n"

func TestGenerateCIWritesWorkflows(t *testing.T) {
	rootTestProject(t, ciTestCloudflareYAML)

	code, logs := ciTestRun(t, "--preview")
	if code != -1 {
		t.Fatalf("generate-ci --preview: exit %d\n%s", code, logs)
	}

	for _, rel := range []string{cicd.WorkflowPath, cicd.PreviewWorkflowPath, cicd.PreviewCleanupWorkflowPath} {
		info, err := os.Stat(filepath.FromSlash(rel))
		if err != nil {
			t.Errorf("%s not written: %v", rel, err)

			continue
		}

		if info.Mode().Perm() != ciFileMode {
			t.Errorf("%s mode = %v, want %v", rel, info.Mode().Perm(), os.FileMode(ciFileMode))
		}
	}

	for _, want := range []string{"cloudflare-only workflow", "CLOUDFLARE_API_TOKEN", "CLOUDFLARE_WORKERS_SUBDOMAIN"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %q:\n%s", want, logs)
		}
	}

	// A second run refuses to overwrite without --force.
	code, logs = ciTestRun(t)
	if code != 1 || !strings.Contains(logs, "pass --force to overwrite") {
		t.Errorf("second run: exit %d\n%s", code, logs)
	}

	code, logs = ciTestRun(t, "--force", "--preview")
	if code != -1 {
		t.Errorf("--force run: exit %d\n%s", code, logs)
	}
}

func TestGenerateCIPreviewRefusesOverwrite(t *testing.T) {
	rootTestProject(t, ciTestCloudflareYAML)

	err := os.MkdirAll(filepath.Dir(filepath.FromSlash(cicd.PreviewWorkflowPath)), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.FromSlash(cicd.PreviewWorkflowPath), []byte("mine"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	code, logs := ciTestRun(t, "--preview")
	if code != 1 || !strings.Contains(logs, "pass --force to overwrite") {
		t.Errorf("exit %d\n%s", code, logs)
	}
}

func TestGenerateCIGitLabAndOutput(t *testing.T) {
	rootTestProject(t, "target_type: vps\napp:\n  name: shop\n")

	code, logs := ciTestRun(t, "--provider", "gitlab", "--preview", "--multi-target")
	if code != -1 {
		t.Fatalf("exit %d\n%s", code, logs)
	}

	_, err := os.Stat(filepath.FromSlash(cicd.GitLabWorkflowPath))
	if err != nil {
		t.Errorf("GitLab workflow not written: %v", err)
	}

	for _, want := range []string{"GitLab → Settings", "GitHub Actions only", "SSH_PRIVATE_KEY"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %q:\n%s", want, logs)
		}
	}

	custom := filepath.Join("ci", "deploy.yml")

	code, logs = ciTestRun(t, "--output", custom, "--target", "aws")
	if code != -1 {
		t.Fatalf("--output: exit %d\n%s", code, logs)
	}

	_, err = os.Stat(custom)
	if err != nil || !strings.Contains(logs, "AWS_ACCESS_KEY_ID") {
		t.Errorf("custom output: %v\n%s", err, logs)
	}
}

func TestGenerateCIFailures(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		args     []string
		wantLogs string
	}{
		{name: "no config", yaml: "", args: nil, wantLogs: "Run `nextdeploy init` first."},
		{name: "bad provider", yaml: ciTestCloudflareYAML, args: []string{"--provider", "jenkins"}, wantLogs: "jenkins"},
		{name: "bad target", yaml: ciTestCloudflareYAML, args: []string{"--target", "heroku"}, wantLogs: "heroku"},
		{
			name: "multi conflicts with target", yaml: ciTestCloudflareYAML,
			args: []string{"--multi-target", "--target", "vps"}, wantLogs: "--multi-target conflicts with --target vps",
		},
		{
			name: "output dir is a file", yaml: ciTestCloudflareYAML,
			args: []string{"--output", filepath.Join("nextdeploy.yml", "x.yml")}, wantLogs: "Failed to create",
		},
		{
			name: "preview dir missing", yaml: ciTestCloudflareYAML,
			args: []string{"--output", "deploy.yml", "--preview"}, wantLogs: "Failed to write",
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)

			code, logs := ciTestRun(t, tcase.args...)
			if code != 1 || !strings.Contains(logs, tcase.wantLogs) {
				t.Errorf("exit %d, want 1 with %q:\n%s", code, tcase.wantLogs, logs)
			}
		})
	}
}

func TestCIChooseTarget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		target string
		multi  bool
		want   ciTargetChoice
		wantOK bool
	}{
		{
			name: "config", target: "", multi: false, wantOK: true,
			want: ciTargetChoice{target: targetServerless, provider: providerCloudflare, effective: providerCloudflare},
		},
		{
			name: "vps override", target: " VPS ", multi: false, wantOK: true,
			want: ciTargetChoice{target: targetVPS, provider: "", effective: targetVPS},
		},
		{
			name: "aws override", target: "aws", multi: false, wantOK: true,
			want: ciTargetChoice{target: targetServerless, provider: providerAWS, effective: providerAWS},
		},
		{
			name: "auto keeps secrets target", target: "auto", multi: true, wantOK: true,
			want: ciTargetChoice{target: targetServerless, provider: providerCloudflare, effective: ciTargetAuto},
		},
		{
			name: "multi", target: "", multi: true, wantOK: true,
			want: ciTargetChoice{target: targetServerless, provider: providerCloudflare, effective: ciTargetAuto},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Parallel()

			opts := ciTestOptions()
			opts.target = tcase.target
			opts.multi = tcase.multi

			var buf bytes.Buffer

			got, ok := ciChooseTarget(rootTestLogger(&buf), ciTestConfig("serverless", "shop", "cloudflare"), opts)
			if got != tcase.want || ok != tcase.wantOK {
				t.Errorf("ciChooseTarget = %+v, %v; want %+v, %v", got, ok, tcase.want, tcase.wantOK)
			}
		})
	}
}

func TestSecretsForTargetFallbacks(t *testing.T) {
	t.Parallel()

	none := ciNoSecrets()

	for _, pair := range [][2]string{{targetServerless, "gcp"}, {"bare-metal", ""}} {
		got := secretsForTarget(pair[0], pair[1])
		if len(got) != 1 || got[0] != none[0] {
			t.Errorf("secretsForTarget(%q, %q) = %q, want %q", pair[0], pair[1], got, none)
		}
	}

	aws := secretsForTarget(targetServerless, providerAWS)
	if len(aws) != 3 || !strings.HasPrefix(aws[0], "AWS_ACCESS_KEY_ID") {
		t.Errorf("aws secrets = %q", aws)
	}
}

func TestCIFileExists(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if !ciFileExists(dir) {
		t.Error("a dir that exists must report true")
	}

	if ciFileExists(filepath.Join(dir, "missing")) {
		t.Error("a missing path must report false")
	}
}

// TestGenerateCIShipsEveryServerOfAFleet: with several servers the VPS step
// runs `ship --all` (ship refuses to guess one); with one it stays plain.
func TestGenerateCIShipsEveryServerOfAFleet(t *testing.T) {
	rootTestProject(t, fleetTestYAML)

	code, logs := ciTestRun(t)
	if code != -1 {
		t.Fatalf("exit %d\n%s", code, logs)
	}

	workflow, err := os.ReadFile(filepath.FromSlash(cicd.WorkflowPath))
	if err != nil || !strings.Contains(string(workflow), "nextdeploy ship --verify --all\n") {
		t.Errorf("workflow has no ship --all (%v):\n%s", err, workflow)
	}

	if !strings.Contains(logs, "nextdeploy.yml lists 3 servers") {
		t.Errorf("logs = %s", logs)
	}

	rootTestProject(t, "target_type: vps\napp:\n  name: shop\nservers:\n  - name: web-01\n    host: 203.0.113.11\n")

	code, logs = ciTestRun(t, "--provider", "gitlab")
	if code != -1 {
		t.Fatalf("exit %d\n%s", code, logs)
	}

	workflow, err = os.ReadFile(filepath.FromSlash(cicd.GitLabWorkflowPath))
	if err != nil || !strings.Contains(string(workflow), "nextdeploy ship --verify\n") ||
		strings.Contains(string(workflow), "--all") || strings.Contains(logs, "lists 1 servers") {
		t.Errorf("one server must ship plainly (%v):\n%s\n%s", err, workflow, logs)
	}
}
