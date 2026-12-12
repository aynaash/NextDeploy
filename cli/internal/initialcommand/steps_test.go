package initialcommand

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/scaffold"
)

func TestNumberSteps(t *testing.T) {
	got := numberSteps([]string{"first", "second"})

	want := []string{"  1. first", "  2. second"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}

	if len(numberSteps(nil)) != 0 {
		t.Error("no steps should render no lines")
	}
}

func TestApplyStep(t *testing.T) {
	tests := []struct {
		variant scaffold.DBVariant
		want    string
	}{
		{variant: scaffold.DBNone, want: "nextdeploy apply  (provision KV from nextdeploy.yml)"},
		{variant: scaffold.DBBYO, want: "nextdeploy apply  (provision Hyperdrive/KV from nextdeploy.yml)"},
		{variant: scaffold.DBD1, want: "nextdeploy apply  (provision D1/KV from nextdeploy.yml)"},
		{variant: "", want: "nextdeploy apply  (provision D1/KV from nextdeploy.yml)"},
	}

	for _, tcase := range tests {
		t.Run(string(tcase.variant), func(t *testing.T) {
			if got := applyStep(tcase.variant); got != tcase.want {
				t.Errorf("got %q, want %q", got, tcase.want)
			}
		})
	}
}

// The expected lists are the exact lines the pre-refactor code printed.
func TestCloudflareScaffoldNextSteps(t *testing.T) {
	tests := []struct {
		name      string
		infraOnly bool
		variant   scaffold.DBVariant
		want      []string
	}{
		{
			name: "fullstack d1", infraOnly: false, variant: scaffold.DBD1,
			want: []string{
				"  1. npm install",
				"  2. npm run dev       (run locally at http://localhost:3000)",
				`  3. nextdeploy secrets set AUTH_SECRET "$(openssl rand -hex 32)"`,
				"  4. nextdeploy plan   (dry-run preview of Cloudflare resources)",
				"  5. nextdeploy apply  (provision D1/KV from nextdeploy.yml)",
				"  6. nextdeploy ship",
			},
		},
		{
			name: "infra only byo", infraOnly: true, variant: scaffold.DBBYO,
			want: []string{
				`  1. nextdeploy secrets set AUTH_SECRET "$(openssl rand -hex 32)"`,
				`  2. nextdeploy secrets set DATABASE_URL "postgres://user:pass@host:5432/db"  (or export DATABASE_URL)`,
				"  3. nextdeploy plan   (dry-run preview of Cloudflare resources)",
				"  4. nextdeploy apply  (provision Hyperdrive/KV from nextdeploy.yml)",
				"  5. nextdeploy ship",
			},
		},
		{
			name: "infra only none", infraOnly: true, variant: scaffold.DBNone,
			want: []string{
				`  1. nextdeploy secrets set AUTH_SECRET "$(openssl rand -hex 32)"`,
				"  2. nextdeploy plan   (dry-run preview of Cloudflare resources)",
				"  3. nextdeploy apply  (provision KV from nextdeploy.yml)",
				"  4. nextdeploy ship",
			},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			plan := cloudflareScaffold{appName: "app", flagDB: "", nextVersion: "", infraOnly: tcase.infraOnly}
			if got := plan.nextSteps(tcase.variant); !slices.Equal(got, tcase.want) {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tcase.want, "\n"))
			}
		})
	}
}

func TestCloudflareScaffoldBanner(t *testing.T) {
	infra := cloudflareScaffold{appName: "", flagDB: "", nextVersion: "", infraOnly: true}
	if !strings.Contains(infra.banner(), "deployment infra") {
		t.Errorf("infra-only banner = %q", infra.banner())
	}

	full := cloudflareScaffold{appName: "", flagDB: "", nextVersion: "", infraOnly: false}
	if !strings.Contains(full.banner(), "fullstack Next.js project") {
		t.Errorf("fullstack banner = %q", full.banner())
	}
}

func TestRenderTemplateConfig(t *testing.T) {
	plain, err := renderTemplateConfig(templateOptions{targetType: targetVPS, appName: "shop", goSidecar: false})
	if err != nil {
		t.Fatalf("render VPS template: %v", err)
	}

	if !strings.Contains(plain, "name: shop") || strings.Contains(plain, "enabled: true # Opt in") {
		t.Errorf("unexpected VPS template without sidecar:\n%s", plain)
	}

	withSidecar, err := renderTemplateConfig(templateOptions{targetType: targetVPS, appName: "shop", goSidecar: true})
	if err != nil {
		t.Fatalf("render VPS template with sidecar: %v", err)
	}

	if !strings.Contains(withSidecar, "enabled: true # Opt in") {
		t.Error("sidecar was not enabled in the rendered template")
	}

	_, err = renderTemplateConfig(templateOptions{targetType: targetServerless, appName: "shop", goSidecar: true})
	if !errors.Is(err, errSidecarSettingMissing) {
		t.Errorf("expected errSidecarSettingMissing for a serverless template, got %v", err)
	}
}

func TestWriteTemplateConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	runner, logs := newTestRunner(newFakePrompter(nil, nil))

	err := runner.writeTemplateConfig(templateOptions{targetType: targetServerless, appName: "shop", goSidecar: false})
	if err != nil {
		t.Fatalf("writeTemplateConfig: %v", err)
	}

	info, err := os.Stat(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != configFileMode {
		t.Errorf("config mode = %v, want %v", info.Mode().Perm(), configFileMode)
	}

	if !strings.Contains(logs.String(), "Setup complete") {
		t.Errorf("missing completion log:\n%s", logs)
	}
}

func TestWriteTemplateConfigErrors(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	runner, _ := newTestRunner(newFakePrompter(nil, nil))

	err := runner.writeTemplateConfig(templateOptions{targetType: targetServerless, appName: "x", goSidecar: true})
	if !errors.Is(err, errSidecarSettingMissing) {
		t.Errorf("expected errSidecarSettingMissing, got %v", err)
	}

	// A directory in the way makes the write fail.
	mkdirTest(t, filepath.Join(dir, configFileName))
	mkdirTest(t, filepath.Join(dir, suggestedConfigFileName))

	err = runner.writeTemplateConfig(templateOptions{targetType: targetVPS, appName: "x", goSidecar: false})
	if err == nil || !strings.Contains(err.Error(), "failed to save configuration") {
		t.Errorf("expected a save error, got %v", err)
	}
}

// TestWriteTemplateConfigKeepsExistingConfig: re-running init on an app that
// already has a tuned nextdeploy.yml must not replace it with the sample.
func TestWriteTemplateConfigKeepsExistingConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	const tuned = "app:\n  name: tuned\n"

	err := os.WriteFile(configFileName, []byte(tuned), configFileMode)
	if err != nil {
		t.Fatal(err)
	}

	runner, logs := newTestRunner(newFakePrompter(nil, nil))

	err = runner.writeTemplateConfig(templateOptions{targetType: targetVPS, appName: "shop", goSidecar: false})
	if err != nil {
		t.Fatalf("writeTemplateConfig: %v", err)
	}

	got, err := os.ReadFile(configFileName)
	if err != nil || string(got) != tuned {
		t.Errorf("nextdeploy.yml = %q (err %v), want it untouched", got, err)
	}

	suggested, err := os.ReadFile(suggestedConfigFileName)
	if err != nil || !strings.Contains(string(suggested), "name: shop") {
		t.Errorf("nextdeploy.suggested.yml = %q (err %v), want the generated config", suggested, err)
	}

	if !strings.Contains(logs.String(), suggestedConfigFileName) {
		t.Errorf("log does not say where the config went:\n%s", logs)
	}
}
