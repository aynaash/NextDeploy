package cicd

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// goldenFileMode is the permission for rewritten golden files.
const goldenFileMode = 0o600

// goldenVersion stands in for CLIVersion in golden files. release-please bumps
// CLIVersion on every release but never the golden files, so pinning the real
// version made each release's own test run fail (v2.0.0 did).
const goldenVersion = "{{CLI_VERSION}}"

// compareGolden checks got against testdata/<file>. Run with
// UPDATE_GOLDEN=1 to rewrite the file after an intended change.
//
// The workflows are shell and YAML embedded in Go strings. Splitting a long
// literal to satisfy the linter must not change a single byte of output, and
// these golden files are what proves that.
func compareGolden(t *testing.T, file, got string) {
	t.Helper()

	got = strings.ReplaceAll(got, CLIVersion, goldenVersion)

	path := filepath.Join("testdata", file)

	if os.Getenv("UPDATE_GOLDEN") == "1" {
		err := os.WriteFile(path, []byte(got), goldenFileMode)
		if err != nil {
			t.Fatalf("update golden %s: %v", path, err)
		}
	}

	want, err := fs.ReadFile(os.DirFS("testdata"), file)
	if err != nil {
		t.Fatalf("read golden %s: %v (run with UPDATE_GOLDEN=1 to create it)", path, err)
	}

	if got != string(want) {
		t.Errorf("%s differs from golden file; run with UPDATE_GOLDEN=1 and review the diff.\n--- got ---\n%s", path, got)
	}
}

func TestRenderedWorkflowsMatchGolden(t *testing.T) {
	for _, testCase := range []struct {
		file string
		got  string
	}{
		{file: "github-auto.golden.yml", got: RenderDeployWorkflow()},
		{file: "github-cloudflare.golden.yml", got: RenderDeployWorkflow(TargetCloudflare)},
		{file: "github-aws.golden.yml", got: RenderDeployWorkflow(TargetAWS)},
		{file: "github-vps.golden.yml", got: RenderDeployWorkflow(TargetVPS)},
		{file: "github-vps-fleet.golden.yml", got: RenderDeployWorkflowForServers(TargetVPS, 3)},
		{file: "preview.golden.yml", got: RenderPreviewWorkflow()},
		{file: "preview-cleanup.golden.yml", got: RenderPreviewCleanupWorkflow()},
		{file: "gitlab-auto.golden.yml", got: RenderGitLabCIWorkflow()},
		{file: "gitlab-cloudflare.golden.yml", got: RenderGitLabCIWorkflow(TargetCloudflare)},
		{file: "gitlab-aws.golden.yml", got: RenderGitLabCIWorkflow(TargetAWS)},
		{file: "gitlab-vps.golden.yml", got: RenderGitLabCIWorkflow(TargetVPS)},
		{file: "gitlab-vps-fleet.golden.yml", got: RenderGitLabCIWorkflowForServers(TargetVPS, 3)},
	} {
		t.Run(testCase.file, func(t *testing.T) {
			compareGolden(t, testCase.file, testCase.got)
		})
	}
}
