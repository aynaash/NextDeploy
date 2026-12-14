package bugreport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v3/shared/agenttrace"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// vpsConfig plants a password, an SSH key, env values, a comment and hosts.
const vpsConfig = `version: "1.0"
target_type: vps
app:
  name: shop
  environment: production
  domain:
    name: shop.example.com # the prod domain
servers:
  - name: web-01
    host: 203.0.113.7
    password: planted-server-password
    ssh_key: planted-ssh-key-material
    port: 22
environment:
  - name: STRIPE_SECRET_KEY
    value: planted-env-value-123
    secret: true
secrets:
  provider: doppler
  project: planted-doppler-project
anchors:
  shared: &shared planted-anchor-value
  api_key: *shared
ingress:
  origin: "${VPS_ORIGIN}"
`

// writeFile writes data to dir/name, creating parent directories.
func writeFile(t *testing.T, dir, name, data string) {
	t.Helper()

	path := filepath.Join(dir, name)

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(data), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCollectSanitizesConfigAndAttachesTrace(t *testing.T) {
	sensitive.Clear()
	t.Cleanup(sensitive.Clear)
	t.Setenv("REPORT_TEST_API_TOKEN", "planted-process-token")

	dir := t.TempDir()
	writeFile(t, dir, "nextdeploy.yml", vpsConfig)
	writeFile(t, dir, ".env", "DATABASE_URL=postgres://u:planted-db-pass@db/x\nVPS_HOST=origin.example.net\n")

	checkpoint := agenttrace.HandoffCheckpoint{
		SessionID: "s", Agent: "a", Model: "m", Objective: "ship planted-process-token",
		Timestamp: time.Now(), ModifiedFiles: []string{"x"}, LastCommand: "nextdeploy ship",
		LastExitCode: 1, UnfinishedWork: "deploy to origin.example.net",
	}

	err := agenttrace.SaveCheckpoint(t.Context(), dir, &checkpoint)
	if err != nil {
		t.Fatal(err)
	}

	err = agenttrace.RecordEvent(dir, &agenttrace.HandoffEvent{
		Type: "nextdeploy_ship_failure", Timestamp: time.Time{}, Source: "", Target: "vps",
		Environment: "production", Details: "", LiveURL: "", ErrorCode: "DEPLOY_FAILED",
		ErrorMsg: "dial 203.0.113.7: refused", Route: "", FixHint: "",
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, redactor := Collect(dir)

	if ctx.Area != AreaVPS || ctx.TargetType != "vps" || ctx.Environment != "production" {
		t.Errorf("context = %+v, want VPS production", ctx)
	}

	if ctx.Version == "" || !strings.Contains(ctx.Platform, "/") {
		t.Errorf("version %q platform %q", ctx.Version, ctx.Platform)
	}

	if !strings.Contains(ctx.LastEvent, "DEPLOY_FAILED") || !strings.Contains(ctx.Checkpoint, "nextdeploy ship") ||
		!strings.Contains(ctx.Brief, "CHECKPOINT_SAVED") {
		t.Errorf("trace not attached: %+v", ctx)
	}

	all := ctx.Config + ctx.Checkpoint + ctx.LastEvent + ctx.Brief +
		redactor.Scrub("x postgres://u:planted-db-pass@db/x y origin.example.net z planted-process-token")
	for _, leak := range []string{
		"planted-server-password", "planted-ssh-key-material", "planted-env-value-123", "planted-doppler-project",
		"planted-anchor-value", "planted-db-pass", "planted-process-token", "203.0.113.7", "shop.example.com",
		"origin.example.net", "the prod domain", dir,
	} {
		if strings.Contains(all, leak) {
			t.Errorf("report context kept %q:\n%s", leak, all)
		}
	}

	for _, kept := range []string{"name: STRIPE_SECRET_KEY", "secret: true", "port: 22", "origin: \"${VPS_ORIGIN}\""} {
		if !strings.Contains(ctx.Config, kept) {
			t.Errorf("sanitized config lost %q:\n%s", kept, ctx.Config)
		}
	}
}

func TestCollectWithoutConfigOrTrace(t *testing.T) {
	ctx, _ := Collect(t.TempDir())
	if ctx.Area != AreaCLI || ctx.Config != "" || ctx.Checkpoint != "" || ctx.LastEvent != "" || ctx.Brief != "" {
		t.Fatalf("context = %+v, want only the version and platform", ctx)
	}
}

func TestCollectWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")

	ctx, _ := Collect(t.TempDir())
	if ctx.Area != AreaCLI {
		t.Fatalf("context = %+v", ctx)
	}
}

func TestReadConfigTargets(t *testing.T) {
	cases := map[string]struct{ config, area, target string }{
		"aws":        {"serverless:\n  provider: aws\n", AreaAWS, "aws"},
		"cloudflare": {"target: serverless\nserverless:\n  provider: Cloudflare\n", AreaCloudflare, "cloudflare"},
		"serverless": {"target_type: serverless\n", AreaCLI, "serverless"},
		"vps":        {"app:\n  name: x\n", AreaVPS, "vps"},
	}

	for name, want := range cases {
		dir := t.TempDir()
		writeFile(t, dir, "nextdeploy.yml", want.config)

		cfg := readConfig(dir)
		if cfg.area != want.area || cfg.targetType != want.target {
			t.Errorf("%s: area %q target %q, want %q %q", name, cfg.area, cfg.targetType, want.area, want.target)
		}
	}
}

func TestReadConfigThatDoesNotParse(t *testing.T) {
	for _, data := range []string{"app: [unclosed\n", ""} {
		dir := t.TempDir()
		writeFile(t, dir, "nextdeploy.yml", data)

		if got := readConfig(dir).sanitized; got != configNotAttached {
			t.Errorf("readConfig(%q).sanitized = %q, want the not-attached note", data, got)
		}
	}
}

func TestRenderNodeThatCannotEncode(t *testing.T) {
	if got := renderNode(&yaml.Node{Kind: 99}); got != configNotAttached {
		t.Fatalf("renderNode = %q", got)
	}
}

func TestScalarAtMissesNonScalars(t *testing.T) {
	var doc yaml.Node

	err := yaml.Unmarshal([]byte("app:\n  domain:\n    name: x\nlist: [a]\n"), &doc)
	if err != nil {
		t.Fatal(err)
	}

	root := doc.Content[0]
	if scalarAt(root, "app", "domain") != "" || scalarAt(root, "list", "x") != "" || scalarAt(root, "nope") != "" {
		t.Fatal("scalarAt returned a value for a non-scalar or missing path")
	}
}

func TestHostOf(t *testing.T) {
	for value, want := range map[string]string{
		"${VPS_HOST}":                "",
		"https://app.example.com/x":  "app.example.com",
		"http://[::1":                "",
		"*.example.com/api/*":        "example.com",
		"10.0.0.5:22":                "10.0.0.5",
		"[2001:db8::1]:22":           "",
		"web":                        "",
		"shop.example.com\t":         "shop.example.com",
		"https://user:pw@h.io:8443/": "h.io",
	} {
		if got := hostOf(value); got != want {
			t.Errorf("hostOf(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestLastEventWithNoEvents(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, filepath.Join(agenttrace.NextDeployTraceDir, agenttrace.EventsFile), "[]")

	if got := lastEvent(dir); got != "" {
		t.Fatalf("lastEvent = %q", got)
	}
}

func TestCapTail(t *testing.T) {
	if got := capTail("  short ", 10); got != "short" {
		t.Errorf("capTail = %q", got)
	}

	got := capTail(strings.Repeat("a", 20)+"é"+"tail", 6)
	if !strings.HasPrefix(got, "…(truncated)…\n") || !strings.HasSuffix(got, "tail") {
		t.Errorf("capTail = %q", got)
	}
}
