package cicd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestCLIVersionMatchesReleaseManifest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", ".release-please-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}

	var manifest map[string]string

	err = json.Unmarshal(data, &manifest)
	if err != nil {
		t.Fatalf("parse release manifest: %v", err)
	}

	if got, want := CLIVersion, "v"+manifest["."]; manifest["."] == "" || got != want {
		t.Errorf("CLIVersion = %q, release manifest version = %q; keep them synchronized", got, manifest["."])
	}
}

func TestRenderDeployWorkflow_TargetAware(t *testing.T) {
	yml := RenderDeployWorkflow()

	for _, want := range []string{
		"id: detect",
		"steps.detect.outputs.type == 'cloudflare'",
		"steps.detect.outputs.type == 'aws'",
		"steps.detect.outputs.type == 'vps'",
		`CLI_VERSION: "` + CLIVersion + `"`,
		"checksums.txt",
		"sha256sum --check --status",
		"nextdeploy_${VERSION}_linux_amd64.tar.gz",
		"nextdeploy ship --no-provision --verify", // cloudflare.
		"nextdeploy ship --verify",                // aws / vps.
		"cancel-in-progress: false",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("workflow missing %q", want)
		}
	}

	if strings.Contains(yml, "@latest") {
		t.Error("CLI release must be pinned, not @latest")
	}
	// Each target's creds must be present so the matching branch can run.
	for _, cred := range []string{"CLOUDFLARE_API_TOKEN", "NEXTDEPLOY_CF_STATE_KEY", "AWS_ACCESS_KEY_ID", "SSH_PRIVATE_KEY"} {
		if !strings.Contains(yml, cred) {
			t.Errorf("workflow missing %s branch creds", cred)
		}
	}
}

// The workflow lives inside a Go raw string, where a stray edit can break YAML
// indentation without breaking the Go build. Parse it to catch that.
func TestRenderDeployWorkflow_IsValidYAML(t *testing.T) {
	var doc map[string]any

	err := yaml.Unmarshal([]byte(RenderDeployWorkflow()), &doc)
	if err != nil {
		t.Fatalf("rendered workflow is not valid YAML: %v", err)
	}

	if doc["name"] != "deploy" {
		t.Errorf("name = %v, want deploy", doc["name"])
	}

	jobs, isMap := doc["jobs"].(map[string]any)
	if !isMap {
		t.Fatalf("jobs block missing or wrong shape: %T", doc["jobs"])
	}

	deploy, isMap := jobs["deploy"].(map[string]any)
	if !isMap {
		t.Fatalf("deploy job missing: %v", jobs)
	}

	steps, isList := deploy["steps"].([]any)
	if !isList {
		t.Fatalf("steps missing: %T", deploy["steps"])
	}
	// checkout, setup-node, deps, CLI, detect, + 3 deploy branches.
	if len(steps) != 8 {
		t.Errorf("want 8 steps, got %d", len(steps))
	}

	if deploy["timeout-minutes"] != 30 {
		t.Errorf("timeout-minutes = %v, want 30", deploy["timeout-minutes"])
	}
}

// App secrets belong in nextdeploy.yml so `secenv` folds them into every
// deploy, not just CI ones. The old scaffold template wired AUTH_SECRET here.
func TestRenderDeployWorkflow_CarriesNoAppSecrets(t *testing.T) {
	yml := RenderDeployWorkflow()
	for _, leaked := range []string{"AUTH_SECRET", "DATABASE_URL"} {
		if strings.Contains(yml, leaked) {
			t.Errorf("workflow wires app secret %s — it belongs in nextdeploy.yml", leaked)
		}
	}
}

func TestRenderDeployWorkflow_DopplerFirst(t *testing.T) {
	yml := RenderDeployWorkflow()

	// DOPPLER_TOKEN must be mapped in env for all deploy targets.
	if n := strings.Count(yml, "DOPPLER_TOKEN: ${{ secrets.DOPPLER_TOKEN }}"); n != 3 {
		t.Errorf("want DOPPLER_TOKEN mapped in all 3 deploy steps, got %d", n)
	}

	// Must contain Doppler installation and fallback execution.
	for _, want := range []string{
		"cli.doppler.com/install.sh",
		`RUN_PREFIX="doppler run --"`,
		"$RUN_PREFIX nextdeploy apply --yes",
		"$RUN_PREFIX nextdeploy ship --no-provision --verify",
		"$RUN_PREFIX nextdeploy ship --verify",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("workflow missing Doppler-first pattern %q", want)
		}
	}
}

// `apply` reconciles D1/KV/R2/Vectorize and is Cloudflare-only; AWS provisions
// inside ship, VPS ships over SSH.
func TestRenderDeployWorkflow_ApplyIsCloudflareOnly(t *testing.T) {
	yml := RenderDeployWorkflow()
	if n := strings.Count(yml, "nextdeploy apply"); n != 1 {
		t.Errorf("want exactly one `nextdeploy apply` (the cloudflare branch), got %d", n)
	}

	cf := yml[strings.Index(yml, "Deploy to Cloudflare"):strings.Index(yml, "Deploy to AWS")]
	if !strings.Contains(cf, "nextdeploy apply") {
		t.Error("`nextdeploy apply` is not in the cloudflare branch")
	}
	// apply must pass --yes so the confirmation prompt doesn't hang CI.
	if !strings.Contains(cf, "apply --yes") {
		t.Error("cloudflare `apply` is missing --yes — in CI, the prompt reads EOF and aborts")
	}
}

func TestRenderPreviewWorkflows(t *testing.T) {
	preview := RenderPreviewWorkflow()
	cleanup := RenderPreviewCleanupWorkflow()

	for _, want := range []string{
		"pull_request:",
		"types: [opened, synchronize, reopened]",
		`--environment "$ENV_NAME"`,
		`apply --environment "$ENV_NAME" --yes`,
		"NEXTDEPLOY_WORKER_NAME=",
		"CLOUDFLARE_WORKERS_SUBDOMAIN",
		"<!-- nextdeploy-preview -->", // idempotent comment marker.
		"updateComment",
		"pull-requests: write",
		"cancel-in-progress: true",
	} {
		if !strings.Contains(preview, want) {
			t.Errorf("preview workflow missing %q", want)
		}
	}

	for _, want := range []string{
		"types: [closed]",
		`nextdeploy destroy --environment "pr-${{ github.event.number }}" --yes --force`,
	} {
		if !strings.Contains(cleanup, want) {
			t.Errorf("cleanup workflow missing %q", want)
		}
	}

	// Both must pin the CLI, like the main workflow, and verify its release checksum.
	for name, yml := range map[string]string{"preview": preview, "cleanup": cleanup} {
		if !strings.Contains(yml, `CLI_VERSION: "`+CLIVersion+`"`) {
			t.Errorf("%s workflow does not pin the CLI to %s", name, CLIVersion)
		}

		if !strings.Contains(yml, "sha256sum --check --status") {
			t.Errorf("%s workflow does not verify the downloaded CLI checksum", name)
		}
	}

	if !strings.Contains(preview, "NEXTDEPLOY_CF_STATE_KEY") || !strings.Contains(cleanup, "NEXTDEPLOY_CF_STATE_KEY") {
		t.Error("preview workflows must pass the optional shared resource-state secret")
	}

	// The jobs run the PR's own code with Cloudflare credentials. A fork PR
	// gets no secrets (and would fail confusingly), so it is skipped; the
	// preview environment lets the owner scope a preview-only token to it or
	// require a reviewer before a PR's code sees any secret.
	for name, yml := range map[string]string{"preview": preview, "cleanup": cleanup} {
		for _, want := range []string{
			"if: github.event.pull_request.head.repo.full_name == github.repository",
			"environment: preview",
		} {
			if !strings.Contains(yml, want) {
				t.Errorf("%s workflow missing %q", name, want)
			}
		}
	}
}

func TestRenderPreviewWorkflows_AreValidYAML(t *testing.T) {
	for name, yml := range map[string]string{
		"preview": RenderPreviewWorkflow(),
		"cleanup": RenderPreviewCleanupWorkflow(),
	} {
		var doc map[string]any

		err := yaml.Unmarshal([]byte(yml), &doc)
		if err != nil {
			t.Errorf("%s workflow is not valid YAML: %v", name, err)
		}
	}
}

// A preview must never be able to touch production. The teardown is scoped by
// the same environment mechanism that creates it.
func TestPreviewCleanup_IsEnvironmentScoped(t *testing.T) {
	cleanup := RenderPreviewCleanupWorkflow()
	if strings.Contains(cleanup, "nextdeploy destroy --yes") {
		t.Error("cleanup runs an unscoped destroy — that would target the configured environment")
	}

	if !strings.Contains(cleanup, "--environment") {
		t.Error("cleanup destroy is not environment-scoped")
	}
}

func TestRenderDeployWorkflow_VPSSSHHardening(t *testing.T) {
	yml := RenderDeployWorkflow()

	for _, want := range []string{
		"mkdir -p ~/.ssh",
		"chmod 700 ~/.ssh",
		"chmod 600 ~/.ssh/id_ed25519",
		"cp ~/.ssh/id_ed25519 ~/.ssh/id_rsa",
		"chmod 600 ~/.ssh/id_rsa",
		"VPS_HOST: ${{ secrets.VPS_HOST }}",
		"doppler secrets get VPS_HOST --plain",
		"SSH_KNOWN_HOSTS",
		"chmod 600 ~/.ssh/known_hosts",
		"SSH_KEY_PASSPHRASE",
		"NEXTDEPLOY_STRICT_HOST_KEY",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("VPS deploy step missing hardening assertion %q", want)
		}
	}
}

func TestRenderDeployWorkflow_TargetDetectionPatterns(t *testing.T) {
	yml := RenderDeployWorkflow()

	for _, want := range []string{
		`nextdeploy target`,
		`NEXTDEPLOY_TARGET_TYPE`,
		`NEXTDEPLOY_DEPLOYMENT_TYPE`,
		`grep -qE '^[[:space:]]*provider:[[:space:]]*["'\'']?cloudflare["'\'']?' nextdeploy.yml`,
		`grep -qE '^[[:space:]]*(target_type|target):[[:space:]]*["'\'']?vps["'\'']?' nextdeploy.yml`,
		`grep -qE '^[[:space:]]*(deployment|server|servers):' nextdeploy.yml`,
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("Detect step missing pattern %q", want)
		}
	}
}

// secretsByTarget is each target's deploy-only credentials: none of them may
// appear in a workflow pinned to a different target.
func secretsByTarget() map[string][]string {
	return map[string][]string{
		TargetCloudflare: {"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID", "R2_ACCESS_KEY_ID", "NEXTDEPLOY_CF_STATE_KEY"},
		TargetAWS:        {"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_REGION"},
		TargetVPS:        {"VPS_HOST", "SSH_PRIVATE_KEY", "SSH_KNOWN_HOSTS", "NEXTDEPLOY_STRICT_HOST_KEY"},
	}
}

// deployStepName is the display name of each target's deploy step.
func deployStepName(target string) string {
	return map[string]string{
		TargetCloudflare: "Deploy to Cloudflare",
		TargetAWS:        "Deploy to AWS",
		TargetVPS:        "Deploy to VPS",
	}[target]
}

// workflowDoc is the slice of a rendered deploy workflow the tests inspect.
type workflowDoc struct {
	Jobs workflowJobs `yaml:"jobs"`
}

type workflowJobs struct {
	Deploy workflowJob `yaml:"deploy"`
}

type workflowJob struct {
	Steps []map[string]any `yaml:"steps"`
}

func TestRenderDeployWorkflow_SingleTarget(t *testing.T) {
	for _, target := range []string{TargetCloudflare, TargetAWS, TargetVPS} {
		t.Run(target, func(t *testing.T) {
			yml := RenderDeployWorkflow(target)

			var doc workflowDoc

			err := yaml.Unmarshal([]byte(yml), &doc)
			if err != nil {
				t.Fatalf("not valid YAML: %v", err)
			}

			steps := doc.Jobs.Deploy.Steps
			// checkout, setup-node, deps, CLI, deploy.
			if len(steps) != 5 {
				t.Fatalf("want 5 steps, got %d", len(steps))
			}

			last := steps[len(steps)-1]
			if last["name"] != deployStepName(target) {
				t.Errorf("last step = %v, want %q", last["name"], deployStepName(target))
			}

			if _, gated := last["if"]; gated {
				t.Error("single-target deploy step must not be gated on a detect step")
			}

			for _, gone := range []string{"Detect deployment type", "steps.detect", "NEXTDEPLOY_TARGET_TYPE"} {
				if strings.Contains(yml, gone) {
					t.Errorf("single-target workflow still contains %q", gone)
				}
			}

			assertOnlyOwnSecrets(t, yml, target)

			if !strings.Contains(yml, "DOPPLER_TOKEN: ${{ secrets.DOPPLER_TOKEN }}") {
				t.Error("Doppler-first token missing")
			}

			if got := strings.Count(yml, "nextdeploy apply"); (target == TargetCloudflare) != (got == 1) {
				t.Errorf("`nextdeploy apply` count = %d for %s; only cloudflare runs apply", got, target)
			}
		})
	}
}

func assertOnlyOwnSecrets(t *testing.T, yml, target string) {
	t.Helper()

	for other, secrets := range secretsByTarget() {
		for _, sec := range secrets {
			has := strings.Contains(yml, "secrets."+sec+" ")
			if other == target && !has {
				t.Errorf("missing own secret %s", sec)
			}

			if other != target && has {
				t.Errorf("%s workflow wires %s secret %s", target, other, sec)
			}
		}
	}
}

func TestRenderDeployWorkflow_AutoIsMultiTarget(t *testing.T) {
	for _, target := range []string{"", "auto", " AUTO "} {
		yml := RenderDeployWorkflow(target)
		for _, want := range []string{"id: detect", "Deploy to Cloudflare", "Deploy to AWS", "Deploy to VPS"} {
			if !strings.Contains(yml, want) {
				t.Errorf("target %q: multi-target workflow missing %q", target, want)
			}
		}
	}

	if !strings.Contains(RenderDeployWorkflow("auto"), `NEXTDEPLOY_TARGET_TYPE: "auto"`) {
		t.Error("auto target should be passed to the detect step")
	}
}

func TestSingleTarget(t *testing.T) {
	for _, testCase := range []struct {
		in   string
		want bool
	}{
		{"vps", true},
		{"cloudflare", true},
		{"aws", true},
		{" VPS ", true},
		{"", false},
		{"auto", false},
		{"serverless", false},
		{"gcp", false},
	} {
		if got := SingleTarget(testCase.in); got != testCase.want {
			t.Errorf("SingleTarget(%q) = %v, want %v", testCase.in, got, testCase.want)
		}
	}
}

// Every renderer must install with the repo's own package manager; a yarn
// repo has no package-lock.json, so falling through to `npm ci` fails.
func TestInstallStep_CoversEveryPackageManager(t *testing.T) {
	for name, yml := range map[string]string{
		"github":     RenderDeployWorkflow(),
		"github-vps": RenderDeployWorkflow(TargetVPS),
		"gitlab":     RenderGitLabCIWorkflow(),
		"preview":    RenderPreviewWorkflow(),
	} {
		for _, want := range []string{
			"[ -f bun.lock ]",
			"pnpm install --frozen-lockfile",
			"[ -f yarn.lock ]",
			"yarn install --immutable",       // yarn berry.
			"yarn install --frozen-lockfile", // yarn classic.
			"npm ci",
		} {
			if !strings.Contains(yml, want) {
				t.Errorf("%s workflow install step missing %q", name, want)
			}
		}
	}
}

// TestVPSShipCommandPicksEveryServerInAFleet: ship refuses to guess a server
// when nextdeploy.yml lists several, so the generated CI step used to fail
// on every push. With several servers it runs `ship --all`; with one (or a
// count nobody knows) it keeps the plain command.
func TestVPSShipCommandPicksEveryServerInAFleet(t *testing.T) {
	t.Parallel()

	for servers, want := range map[int]string{
		0: "$RUN_PREFIX nextdeploy ship --verify",
		1: "$RUN_PREFIX nextdeploy ship --verify",
		2: "$RUN_PREFIX nextdeploy ship --verify --all",
		5: "$RUN_PREFIX nextdeploy ship --verify --all",
	} {
		if got := VPSShipCommand(servers); got != want {
			t.Errorf("VPSShipCommand(%d) = %q, want %q", servers, got, want)
		}
	}

	for name, yml := range map[string]string{
		"github vps":   RenderDeployWorkflowForServers(TargetVPS, 2),
		"github auto":  RenderDeployWorkflowForServers("", 2),
		"gitlab vps":   RenderGitLabCIWorkflowForServers(TargetVPS, 2),
		"gitlab auto":  RenderGitLabCIWorkflowForServers("auto", 2),
		"github aws":   RenderDeployWorkflowForServers(TargetAWS, 2),
		"github alone": RenderDeployWorkflowForServers(TargetVPS, 1),
	} {
		wantAll := !strings.Contains(name, "aws") && !strings.Contains(name, "alone")
		if strings.Contains(yml, "ship --verify --all") != wantAll {
			t.Errorf("%s: ship --all present = %v, want %v", name, !wantAll, wantAll)
		}
	}
}

// TestGeneratedWorkflowsPinActionsToCommits: the jobs hold deploy
// credentials, and a tag can be moved to other code. Every action is pinned
// to a full commit SHA (the comment keeps the tag readable for Dependabot).
func TestGeneratedWorkflowsPinActionsToCommits(t *testing.T) {
	usesLine := regexp.MustCompile(`uses:\s*(\S+)`)
	pinned := regexp.MustCompile(`^[\w.-]+/[\w.-]+@[0-9a-f]{40}$`)

	workflows := map[string]string{
		"preview": RenderPreviewWorkflow(),
		"cleanup": RenderPreviewCleanupWorkflow(),
	}

	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "github-") {
			data, readErr := os.ReadFile(filepath.Join("testdata", entry.Name()))
			if readErr != nil {
				t.Fatal(readErr)
			}

			workflows[entry.Name()] = string(data)
		}
	}

	for name, yml := range workflows {
		for _, match := range usesLine.FindAllStringSubmatch(yml, -1) {
			if !pinned.MatchString(match[1]) {
				t.Errorf("%s: %q is not pinned to a commit SHA", name, match[1])
			}
		}
	}
}

// TestGeneratedWorkflowsDoNotPipeBunInstaller: bun.sh/install downloads the
// bun binary with no checksum, while the job holds deploy credentials. Bun
// comes from the npm registry instead, which checks each tarball's integrity
// hash. (Doppler's installer verifies a GPG signature itself.)
func TestGeneratedWorkflowsDoNotPipeBunInstaller(t *testing.T) {
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		data, readErr := os.ReadFile(filepath.Join("testdata", entry.Name()))
		if readErr != nil {
			t.Fatal(readErr)
		}

		yml := string(data)
		if strings.Contains(yml, "bun.sh/install") {
			t.Errorf("%s pipes the unverified bun installer", entry.Name())
		}

		if strings.Contains(yml, "bun.lock") && !strings.Contains(yml, "npm install --global bun") {
			t.Errorf("%s handles bun.lock but does not install bun from npm", entry.Name())
		}
	}
}
