package initialcommand

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const nextPackageJSON = `{"name":"demo","dependencies":{"next":"15.1.0"}}`

func TestSetGoSidecarEnabled(t *testing.T) {
	raw := config.GetSampleConfigTemplate("vps")

	got, err := setGoSidecarEnabled(raw)
	if err != nil {
		t.Fatalf("enable Go sidecar: %v", err)
	}

	if !strings.Contains(got, "enabled: true # Opt in after reviewing the sidecar's supported request paths") {
		t.Fatal("enabled Go sidecar setting or its comment was not preserved")
	}

	var cfg config.NextDeployConfig

	err = yaml.Unmarshal([]byte(got), &cfg)
	if err != nil {
		t.Fatalf("parse generated VPS config: %v", err)
	}

	if cfg.App.GoSidecar == nil || !cfg.App.GoSidecar.Enabled {
		t.Fatal("generated VPS config should enable the Go sidecar")
	}
}

func TestSetGoSidecarEnabledRequiresVPSSetting(t *testing.T) {
	_, err := setGoSidecarEnabled(config.GetSampleConfigTemplate("serverless"))
	if !errors.Is(err, errSidecarSettingMissing) {
		t.Fatalf("expected errSidecarSettingMissing, got %v", err)
	}
}

func TestNormalizeInitTarget(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "vps", want: "vps"},
		{input: " AWS ", want: "serverless"},
		{input: "serverless", want: "serverless"},
		{input: "Cloudflare", want: "cloudflare"},
		{input: "invalid", want: ""},
	}

	for _, tcase := range tests {
		t.Run(tcase.input, func(t *testing.T) {
			if got := normalizeInitTarget(tcase.input); got != tcase.want {
				t.Fatalf("normalizeInitTarget(%q) = %q, want %q", tcase.input, got, tcase.want)
			}
		})
	}
}

func TestRunInitCommandCloudflareScaffoldFlagsAreNonInteractive(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeTestFile(t, filepath.Join(dir, "package.json"), nextPackageJSON)
	// Simulate an existing src/app/ project to verify infra-only scaffolding
	// doesn't drop conflicting root app/ starter pages.
	mkdirTest(t, filepath.Join(dir, "src", "app"))

	err := RunInitCommand(newInitCmd("cloudflare", "", "scaffold", "d1"), nil)
	if err != nil {
		t.Fatalf("RunInitCommand with non-interactive flags: %v", err)
	}

	content := readTestFile(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(content, "provider: cloudflare") {
		t.Fatal("generated config does not target Cloudflare")
	}
	// Infra files should be written (src/middleware.ts for Next 15 src/app layout),
	// while root app/ starter pages must NOT be dropped into an existing Next.js repo.
	for _, rel := range []string{"src/middleware.ts", "lib/env.ts", "migrations/0001_example.sql", ".github/workflows/nextdeploy.yml"} {
		_, statErr := os.Stat(filepath.Join(dir, rel))
		if statErr != nil {
			t.Errorf("expected infra file %s: %v", rel, statErr)
		}
	}

	for _, unexpected := range []string{"app/page.tsx", "app/layout.tsx", "app/app/page.tsx", "app/login/page.tsx"} {
		_, statErr := os.Stat(filepath.Join(dir, unexpected))
		if statErr == nil {
			t.Errorf("existing-project scaffold must not create starter page %s", unexpected)
		}
	}
}

func TestRunInitCommand_CloudflareSniff_ExistingAppSanitizesScopedName(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"@acme/my_web","dependencies":{"next":"15.1.0"}}`)

	err := RunInitCommand(newInitCmd("cloudflare", "", "sniff", ""), nil)
	if err != nil {
		t.Fatalf("RunInitCommand sniff: %v", err)
	}

	raw := readTestFile(t, filepath.Join(dir, "nextdeploy.yml"))

	var cfg config.NextDeployConfig

	err = yaml.Unmarshal([]byte(raw), &cfg)
	if err != nil {
		t.Fatalf("unmarshal generated nextdeploy.yml: %v\n%s", err, raw)
	}

	err = config.ValidateAppName(cfg.App.Name)
	if err != nil {
		t.Fatalf("generated app.name %q failed ValidateAppName: %v", cfg.App.Name, err)
	}

	if cfg.App.Name != "acme-my-web" {
		t.Errorf("expected slugified app.name %q, got %q", "acme-my-web", cfg.App.Name)
	}
}

func TestRunInitCommand_CloudflareSniffRejectsDBFlag(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeTestFile(t, filepath.Join(dir, "package.json"), nextPackageJSON)

	err := RunInitCommand(newInitCmd("cloudflare", "", "sniff", "d1"), nil)
	if !errors.Is(err, errDBNeedsScaffold) {
		t.Fatalf("expected errDBNeedsScaffold when combining --mode=sniff with --db=d1, got %v", err)
	}
}

func TestRunInitCommand_CloudflareSniffFailsWithoutNextProject(t *testing.T) {
	t.Chdir(t.TempDir())

	err := RunInitCommand(newInitCmd("cloudflare", "", "sniff", ""), nil)
	if !errors.Is(err, errNeedsNextProject) {
		t.Fatalf("expected errNeedsNextProject outside a Next.js project, got %v", err)
	}

	if err.Error() != "--mode=sniff requires an existing Next.js project in this directory" {
		t.Errorf("error text changed: %q", err)
	}
}

func TestRunInitCommand_InvalidModeRejectedWithoutNextProject(t *testing.T) {
	t.Chdir(t.TempDir())

	err := RunInitCommand(newInitCmd("cloudflare", "", "bogus", ""), nil)
	if !errors.Is(err, errInvalidMode) {
		t.Fatalf("expected errInvalidMode for invalid --mode value, got %v", err)
	}
}

func TestRunInitCommand_CloudflareScaffold_NoDB(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"docs-site","dependencies":{"next":"15.1.0"}}`)

	err := RunInitCommand(newInitCmd("cloudflare", "", "scaffold", "none"), nil)
	if err != nil {
		t.Fatalf("RunInitCommand with --db=none: %v", err)
	}

	raw := readTestFile(t, filepath.Join(dir, "nextdeploy.yml"))

	var cfg config.NextDeployConfig

	err = yaml.Unmarshal([]byte(raw), &cfg)
	if err != nil {
		t.Fatalf("unmarshal nextdeploy.yml: %v\n%s", err, raw)
	}

	err = config.ValidateAppName(cfg.App.Name)
	if err != nil {
		t.Fatalf("invalid app.name: %v", err)
	}

	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		t.Fatalf("missing serverless.cloudflare block:\n%s", raw)
	}

	if b := cfg.Serverless.Cloudflare.Bindings; b != nil && (len(b.D1) > 0 || len(b.Hyperdrive) > 0) {
		t.Errorf("--db=none should not declare D1 or Hyperdrive bindings: %+v", b)
	}

	if r := cfg.Serverless.Cloudflare.Resources; r != nil && (len(r.D1) > 0 || len(r.Hyperdrive) > 0) {
		t.Errorf("--db=none should not declare D1 or Hyperdrive resources: %+v", r)
	}

	_, err = os.Stat(filepath.Join(dir, "migrations"))
	if err == nil {
		t.Error("--db=none should not create migrations/ directory")
	}
}

func TestRunInitCommand_NoNextProject_ScaffoldsVPS(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	err := RunInitCommand(newInitCmd("vps", "", "", ""), nil)
	if err != nil {
		t.Fatalf("RunInitCommand VPS: %v", err)
	}

	for _, expectedFile := range []string{
		"package.json", "next.config.mjs", "tsconfig.json", "Dockerfile",
		"nextdeploy.yml", "app/globals.css", "app/page.tsx", "app/api/health/route.ts",
	} {
		_, statErr := os.Stat(filepath.Join(dir, expectedFile))
		if statErr != nil {
			t.Errorf("expected scaffolded file %s: %v", expectedFile, statErr)
		}
	}

	content := readTestFile(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(content, "target: vps") {
		t.Errorf("expected target: vps in nextdeploy.yml:\n%s", content)
	}
}

func TestRunInitCommand_NoNextProject_ScaffoldsAWS(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	err := RunInitCommand(newInitCmd("aws", "", "", ""), nil)
	if err != nil {
		t.Fatalf("RunInitCommand AWS: %v", err)
	}

	for _, expectedFile := range []string{
		"package.json", "next.config.mjs", "tsconfig.json",
		"nextdeploy.yml", "app/globals.css", "app/page.tsx", "app/api/health/route.ts",
	} {
		_, statErr := os.Stat(filepath.Join(dir, expectedFile))
		if statErr != nil {
			t.Errorf("expected scaffolded file %s: %v", expectedFile, statErr)
		}
	}

	content := readTestFile(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(content, "target: serverless") || !strings.Contains(content, "provider: aws") {
		t.Errorf("expected AWS serverless in nextdeploy.yml:\n%s", content)
	}
}

func TestRunInitCommand_AutoDetectsWranglerWithoutPrompts(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// Write a wrangler.json in the project.
	wranglerContent := `{
  "name": "masomolab-web-dev",
  "d1_databases": [{ "binding": "DB", "database_name": "app-db", "database_id": "uuid-123" }],
  "kv_namespaces": [{ "binding": "CACHE", "id": "kv-123" }]
}`
	writeTestFile(t, filepath.Join(dir, "wrangler.json"), wranglerContent)
	// Also simulate monorepo subfolder with package.json.
	mkdirTest(t, filepath.Join(dir, "apps", "web"))
	writeTestFile(t, filepath.Join(dir, "apps", "web", "package.json"),
		`{"name":"masomolab-web","dependencies":{"next":"15.1.0"}}`)

	// Run with NO flags and NO user input — must automatically detect Cloudflare and adopt wrangler.
	err := RunInitCommand(newInitCmd("", "", "", ""), nil)
	if err != nil {
		t.Fatalf("RunInitCommand failed on wrangler project: %v", err)
	}

	content := readTestFile(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(content, "provider: cloudflare") {
		t.Errorf("expected cloudflare provider in nextdeploy.yml:\n%s", content)
	}

	if !strings.Contains(content, "uuid-123") || !strings.Contains(content, "kv-123") {
		t.Errorf("expected sniffed wrangler bindings in nextdeploy.yml:\n%s", content)
	}
}

func TestRunInitCommand_BareWranglerProjectIsSniffed(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeTestFile(t, filepath.Join(dir, "wrangler.toml"), "name = \"edge-only\"\n")

	err := RunInitCommand(newInitCmd("", "", "", ""), nil)
	if err != nil {
		t.Fatalf("RunInitCommand on a Wrangler-only project: %v", err)
	}

	if !strings.Contains(readTestFile(t, filepath.Join(dir, "nextdeploy.yml")), "provider: cloudflare") {
		t.Error("expected a Cloudflare config sniffed from wrangler.toml")
	}
}

func TestRunInitCommand_ExistingProjectWritesTemplate(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeTestFile(t, filepath.Join(dir, "package.json"), nextPackageJSON)

	err := RunInitCommand(newInitCmd("vps", "", "", ""), nil)
	if err != nil {
		t.Fatalf("RunInitCommand on an existing VPS app: %v", err)
	}

	content := readTestFile(t, filepath.Join(dir, "nextdeploy.yml"))
	if !strings.Contains(content, "name: demo") {
		t.Errorf("app name not substituted into template:\n%s", content)
	}

	if strings.Contains(content, "name: example-app") {
		t.Error("template placeholder name left in config")
	}
}

func TestRunInitCommand_FlagErrors(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		mode    string
		db      string
		wantErr error
	}{
		{name: "mode without target", target: "", mode: "scaffold", db: "", wantErr: errModeDBNeedTarget},
		{name: "db with vps", target: "vps", mode: "", db: "d1", wantErr: errModeDBOnlyCloudflare},
		{name: "invalid db", target: "cloudflare", mode: "", db: "mongo", wantErr: errInvalidDB},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			err := RunInitCommand(newInitCmd(tcase.target, "", tcase.mode, tcase.db), nil)
			if !errors.Is(err, tcase.wantErr) {
				t.Fatalf("got %v, want %v", err, tcase.wantErr)
			}
		})
	}
}
