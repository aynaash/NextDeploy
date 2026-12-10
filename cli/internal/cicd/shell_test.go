package cicd

import (
	"strings"
	"testing"
)

func TestIndentLines(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		script string
		want   string
	}{
		{name: "empty", script: "", want: ""},
		{name: "one line", script: "echo hi\n", want: "  echo hi\n"},
		{name: "no trailing newline", script: "a\nb", want: "  a\n  b"},
		{name: "blank lines stay blank", script: "a\n\nb\n", want: "  a\n\n  b\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := indentLines(testCase.script, "  "); got != testCase.want {
				t.Errorf("indentLines(%q) = %q, want %q", testCase.script, got, testCase.want)
			}
		})
	}
}

func TestDetectTargetScript_UsesVariableAndPrefix(t *testing.T) {
	t.Parallel()

	got := detectTargetScript("    ", "TYPE", "::error::")

	for _, want := range []string{
		`    TYPE="${NEXTDEPLOY_TARGET_TYPE:-}"` + "\n",
		`    if [ -z "$TYPE" ] || [ "$TYPE" = "auto" ]; then` + "\n",
		"        TYPE=$(nextdeploy target 2>/dev/null || true)\n",
		"        TYPE=cloudflare\n",
		"        TYPE=aws\n",
		"        TYPE=vps\n",
		`echo "::error::Could not determine deployment type from nextdeploy.yml"; exit 1`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("detect script missing %q:\n%s", want, got)
		}
	}

	// Every block the script opens, it closes: nested if/fi must balance.
	opened, closed := 0, 0

	for line := range strings.Lines(got) {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "if ") {
			opened++
		}

		if trimmed == "fi" {
			closed++
		}
	}

	if opened != closed {
		t.Errorf("unbalanced shell: %d `if` vs %d `fi`:\n%s", opened, closed, got)
	}
}

func TestUnknownTargetRendersNothing(t *testing.T) {
	t.Parallel()

	if got := deployStep("gcp", 1); got != "" {
		t.Errorf("deployStep(gcp) = %q, want empty", got)
	}

	if got := gatedDeployStep("gcp", 1); got != "" {
		t.Errorf("gatedDeployStep(gcp) = %q, want empty", got)
	}

	if got := gitlabDeployCommands("gcp", 1); got != "" {
		t.Errorf("gitlabDeployCommands(gcp) = %q, want empty", got)
	}

	if _, known := deployStepFor("gcp", 1); known {
		t.Error("deployStepFor(gcp) reported a known target")
	}
}

func TestGatedDeployStep_GatesOnDetectOutput(t *testing.T) {
	t.Parallel()

	for _, target := range []string{TargetCloudflare, TargetAWS, TargetVPS} {
		gated := gatedDeployStep(target, 1)
		if !strings.Contains(gated, "if: steps.detect.outputs.type == '"+target+"'") {
			t.Errorf("%s gated step is not gated on the detect output:\n%s", target, gated)
		}

		if strings.Contains(deployStep(target, 1), "if:") {
			t.Errorf("%s ungated step carries an if:", target)
		}
	}
}

func TestRenderGitLabCIWorkflow_NormalizesSingleTarget(t *testing.T) {
	t.Parallel()

	yml := RenderGitLabCIWorkflow(" AWS ")
	if !strings.Contains(yml, "export NEXTDEPLOY_DEPLOYMENT_TYPE=aws\n") {
		t.Errorf("target not normalized:\n%s", yml)
	}

	if !strings.Contains(yml, `NEXTDEPLOY_TARGET_TYPE: "aws"`) {
		t.Error("variables block does not carry the normalized target")
	}
}

func TestRenderGitLabCIWorkflow_SingleTargetHeader(t *testing.T) {
	t.Parallel()

	yml := RenderGitLabCIWorkflow(TargetVPS)
	if !strings.Contains(yml, "# Deploys to vps on every push") {
		t.Error("single-target header does not name the pinned target")
	}

	if strings.Contains(yml, "Target-aware") {
		t.Error("single-target header still claims to be target-aware")
	}
}
