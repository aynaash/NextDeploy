package cicd

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRenderGitLabCIWorkflow_IsValidYAML(t *testing.T) {
	yml := RenderGitLabCIWorkflow()

	var doc map[string]any

	err := yaml.Unmarshal([]byte(yml), &doc)
	if err != nil {
		t.Fatalf("rendered GitLab CI workflow is not valid YAML: %v", err)
	}

	stages, isList := doc["stages"].([]any)
	if !isList || len(stages) == 0 {
		t.Fatal("stages missing or empty in GitLab CI workflow")
	}

	deploy, isMap := doc["deploy"].(map[string]any)
	if !isMap {
		t.Fatal("deploy job missing in GitLab CI workflow")
	}

	if deploy["stage"] != "deploy" {
		t.Errorf("deploy job stage = %v, want deploy", deploy["stage"])
	}
}

func TestRenderGitLabCIWorkflow_HardeningAndDopplerFirst(t *testing.T) {
	yml := RenderGitLabCIWorkflow()

	for _, want := range []string{
		`CLI_VERSION: "` + CLIVersion + `"`,
		"sha256sum --check --status",
		"nextdeploy_${VERSION}_linux_amd64.tar.gz",
		"nextdeploy target",
		"NEXTDEPLOY_TARGET_TYPE",
		"NEXTDEPLOY_DEPLOYMENT_TYPE",
		"cloudflare",
		"aws",
		"vps",
		"DOPPLER_TOKEN",
		"cli.doppler.com/install.sh",
		"doppler run --",
		"doppler secrets get VPS_HOST --plain",
		"SSH_PRIVATE_KEY",
		"SSH_KNOWN_HOSTS",
		"chmod 700 ~/.ssh",
		"chmod 600 ~/.ssh/known_hosts",
		"nextdeploy apply --yes",
		"nextdeploy ship --no-provision --verify",
		"nextdeploy ship --verify",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("GitLab CI workflow missing %q", want)
		}
	}
}

// The private key reaches nextdeploy as SSH_PRIVATE_KEY, the way it does on
// the developer's machine; CI never writes it to a file.
func TestRenderedWorkflowsKeepTheKeyOffDisk(t *testing.T) {
	for name, yml := range map[string]string{
		"github": RenderDeployWorkflow(),
		"gitlab": RenderGitLabCIWorkflow(TargetVPS),
	} {
		for _, gone := range []string{"id_ed25519", "id_rsa", `echo "$KEY"`} {
			if strings.Contains(yml, gone) {
				t.Errorf("%s workflow still writes the key to disk (%q)", name, gone)
			}
		}
	}

	if !strings.Contains(RenderDeployWorkflow(), "SSH_PRIVATE_KEY: ${{ secrets.SSH_PRIVATE_KEY }}") {
		t.Error("GitHub workflow no longer passes SSH_PRIVATE_KEY to nextdeploy")
	}
}

func TestRenderGitLabCIWorkflow_SingleTarget(t *testing.T) {
	for _, target := range []string{TargetCloudflare, TargetAWS, TargetVPS} {
		t.Run(target, func(t *testing.T) {
			yml := RenderGitLabCIWorkflow(target)

			var doc map[string]any

			err := yaml.Unmarshal([]byte(yml), &doc)
			if err != nil {
				t.Fatalf("not valid YAML: %v", err)
			}

			for _, gone := range []string{`case "$TYPE"`, "nextdeploy target", "Could not determine deployment type"} {
				if strings.Contains(yml, gone) {
					t.Errorf("single-target GitLab workflow still contains %q", gone)
				}
			}

			if !strings.Contains(yml, "export NEXTDEPLOY_DEPLOYMENT_TYPE="+target) {
				t.Errorf("deployment type not pinned to %s", target)
			}

			hasApply := strings.Contains(yml, "nextdeploy apply --yes")
			hasSSH := strings.Contains(yml, "~/.ssh/known_hosts")

			if hasApply != (target == TargetCloudflare) {
				t.Errorf("apply present = %v for %s", hasApply, target)
			}

			if hasSSH != (target == TargetVPS) {
				t.Errorf("SSH setup present = %v for %s", hasSSH, target)
			}
		})
	}
}

func TestRenderGitLabCIWorkflow_AutoIsMultiTarget(t *testing.T) {
	yml := RenderGitLabCIWorkflow("auto")
	for _, want := range []string{`case "$TYPE" in`, "cloudflare)", "aws)", "vps)", "esac", `NEXTDEPLOY_TARGET_TYPE: "auto"`} {
		if !strings.Contains(yml, want) {
			t.Errorf("multi-target GitLab workflow missing %q", want)
		}
	}
}
