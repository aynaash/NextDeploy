package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// typesTestRun runs `types` with args and returns its exit code (-1 for
// success) and its log output.
func typesTestRun(t *testing.T, args ...string) (code int, logs string) {
	t.Helper()

	cmd := newTypesCmd()
	cmd.SetArgs(args)

	var err error

	_, logs = rootTestCaptureOutput(t, func() { err = cmd.Execute() })

	return rootTestExitCode(err), logs
}

func TestTypesWritesDeclarations(t *testing.T) {
	rootTestProject(t, ciTestCloudflareYAML)

	err := os.WriteFile(".env", []byte("STRIPE_KEY=sk_test\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	code, logs := typesTestRun(t)
	if code != -1 {
		t.Fatalf("exit %d:\n%s", code, logs)
	}

	data, err := os.ReadFile(typesDefaultOutput)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(data), "STRIPE_KEY") {
		t.Errorf("declarations should list the local secret names:\n%s", data)
	}

	nested := filepath.Join("types", "gen", "env.d.ts")

	code, logs = typesTestRun(t, "-o", nested, "-e", "staging")
	if code != -1 {
		t.Fatalf("nested output: exit %d:\n%s", code, logs)
	}

	info, err := os.Stat(nested)
	if err != nil || info.Mode().Perm() != typesFilePerm {
		t.Errorf("nested output: %v, mode %v", err, info)
	}
}

func TestTypesFailures(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		args     []string
		wantLogs string
	}{
		{name: "no config", yaml: "", args: nil, wantLogs: "Failed to load config"},
		{name: "bad environment", yaml: ciTestCloudflareYAML, args: []string{"-e", "UPPER"}, wantLogs: "lowercase"},
		{name: "not cloudflare", yaml: "app:\n  name: shop\n", args: nil, wantLogs: "requires `serverless.provider"},
		{
			name: "dir is a file", yaml: ciTestCloudflareYAML,
			args: []string{"-o", filepath.Join("nextdeploy.yml", "env.d.ts")}, wantLogs: "Failed to create output directory",
		},
		{name: "path is a dir", yaml: ciTestCloudflareYAML, args: []string{"-o", "."}, wantLogs: "Failed to write"},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			rootTestProject(t, tcase.yaml)

			code, logs := typesTestRun(t, tcase.args...)
			if code != 1 || !strings.Contains(logs, tcase.wantLogs) {
				t.Errorf("exit %d, want 1 with %q:\n%s", code, tcase.wantLogs, logs)
			}
		})
	}
}

func TestTypesEmptyOutputUsesDefault(t *testing.T) {
	rootTestProject(t, ciTestCloudflareYAML)

	var err error

	_, _ = rootTestCaptureOutput(t, func() {
		err = runTypes(typesOptions{outputPath: "", environment: ""})
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(typesDefaultOutput)
	if err != nil {
		t.Errorf("default output not written: %v", err)
	}
}

func TestTypesSecretNamesSkipsUnreadableSecrets(t *testing.T) {
	rootTestProject(t, "")

	missing := new(config.SecretFile)
	missing.Path = "missing.env"

	cfg := logsTestServerlessConfig(providerCloudflare)
	cfg.Secrets.Files = []config.SecretFile{*missing}

	var names []string

	_, _ = rootTestCaptureOutput(t, func() { names = typesSecretNames(t.Context(), cfg) })
	if len(names) != 0 {
		t.Errorf("names = %q, want none", names)
	}
}

func TestTypesWriteFileInCurrentDir(t *testing.T) {
	rootTestProject(t, "")

	var buf bytes.Buffer

	err := typesWriteFile(rootTestLogger(&buf), "plain.d.ts", "x")
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile("plain.d.ts")
	if err != nil || string(data) != "x" {
		t.Errorf("read back %q, %v", data, err)
	}
}
