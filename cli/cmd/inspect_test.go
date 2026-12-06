package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/internal/packaging"
)

// inspectTestStandalone writes a tiny .next/standalone tree with one
// dependency into the current dir.
func inspectTestStandalone(t *testing.T) {
	t.Helper()

	pkgDir := filepath.Join(".next", "standalone", "node_modules", "left-pad")

	err := os.MkdirAll(pkgDir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for path, body := range map[string]string{
		filepath.Join(pkgDir, "index.js"):                 "module.exports = 1",
		filepath.Join(".next", "standalone", "server.js"): "require('http')",
	} {
		err = os.WriteFile(path, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestInspectReportsEachTarget(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{name: "no config is vps", yaml: "", want: "VPS Standalone Bundle Analysis"},
		{
			name: "aws",
			yaml: "target_type: serverless\napp:\n  name: shop\nserverless:\n  provider: aws\n",
			want: "AWS Lambda Package Analysis",
		},
		{name: "cloudflare", yaml: ciTestCloudflareYAML, want: "Cloudflare Workers Bundle Analysis"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)
			inspectTestStandalone(t)

			cmd := newInspectCmd()
			cmd.SetArgs(nil)

			var err error

			stdout, _ := rootTestCaptureOutput(t, func() { err = cmd.Execute() })
			if err != nil {
				t.Fatalf("inspect: %v\n%s", err, stdout)
			}

			for _, want := range []string{tcase.want, "Top Dependencies by Size", "Tips to reduce size"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout missing %q:\n%s", want, stdout)
				}
			}
		})
	}
}

func TestInspectWithoutStandalone(t *testing.T) {
	rootTestProject(t, "")

	var err error

	stdout, _ := rootTestCaptureOutput(t, func() { err = runInspect() })
	if rootTestExitCode(err) != 1 || !strings.Contains(stdout, "standalone directory not found") {
		t.Errorf("err = %v, stdout = %q", err, stdout)
	}
}

func TestInspectUsesMetadataDistDir(t *testing.T) {
	rootTestProject(t, "")

	err := os.MkdirAll(".nextdeploy", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(".nextdeploy", "metadata.json"), []byte(`{"dist_dir":"build"}`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	stdout, _ := rootTestCaptureOutput(t, func() { err = runInspect() })
	if rootTestExitCode(err) != 1 || !strings.Contains(stdout, filepath.Join("build", "standalone")) {
		t.Errorf("inspect should look under the metadata distDir: err = %v, stdout = %q", err, stdout)
	}
}

func TestInspectPrintSizesLambdaWarnings(t *testing.T) {
	tests := []struct {
		totalMB float64
		want    string
	}{
		{totalMB: 300, want: "exceeds the AWS Lambda 250MB unzipped limit"},
		{totalMB: 220, want: "approaching the 250MB limit"},
		{totalMB: 10, want: ""},
	}

	for _, tcase := range tests {
		report := &packaging.SizeReport{TotalMB: tcase.totalMB, NodeModulesMB: 1, ServerCodeMB: 1, TopOffenders: nil}

		stdout, _ := rootTestCaptureOutput(t, func() { inspectPrintSizes(targetServerless, providerAWS, report) })

		if tcase.want == "" {
			if strings.Contains(stdout, "WARNING") {
				t.Errorf("%v MB must not warn:\n%s", tcase.totalMB, stdout)
			}

			continue
		}

		if !strings.Contains(stdout, tcase.want) {
			t.Errorf("%v MB: stdout missing %q:\n%s", tcase.totalMB, tcase.want, stdout)
		}
	}
}

func TestInspectFail(t *testing.T) {
	var err error

	stdout, _ := rootTestCaptureOutput(t, func() { err = inspectFail("✗ boom: %v\n", os.ErrNotExist) })
	if rootTestExitCode(err) != 1 || !strings.Contains(stdout, "boom: file does not exist") {
		t.Errorf("err = %v, stdout = %q", err, stdout)
	}
}
