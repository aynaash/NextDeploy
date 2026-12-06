package cmd

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// devTestAllBindings has one binding of every kind dev-wrangler.json maps,
// with IDs left out where the local placeholder should kick in.
func devTestAllBindings() *config.CFBindings {
	bindings := new(config.CFBindings)

	database := new(config.CFD1Binding)
	database.Name = "DB"
	bindings.D1 = []config.CFD1Binding{*database}

	hyperdrive := new(config.CFHyperdriveBinding)
	hyperdrive.Name = "PG"
	bindings.Hyperdrive = []config.CFHyperdriveBinding{*hyperdrive}

	assets := new(config.CFR2Binding)
	assets.Name, assets.Ref = "ASSETS", "shop-assets"
	media := new(config.CFR2Binding)
	media.Name = "MEDIA"
	bindings.R2 = []config.CFR2Binding{*assets, *media}

	producer := new(config.CFQueueProducer)
	producer.Name, producer.Queue = "JOBS", "jobs"
	bindings.Queues = new(config.CFQueueBindings)
	bindings.Queues.Producers = []config.CFQueueProducer{*producer}

	index := new(config.CFVectorizeBinding)
	index.Name, index.Index = "VEC", "docs"
	bindings.Vectorize = []config.CFVectorizeBinding{*index}

	model := new(config.CFAIBinding)
	model.Name = "AI"
	bindings.AI = []config.CFAIBinding{*model}

	object := new(config.CFDOBinding)
	object.Name, object.ClassName, object.Script = "ROOM", "Room", "rooms"
	bindings.DurableObjects = []config.CFDOBinding{*object}

	flow := new(config.CFWorkflowBinding)
	flow.Name, flow.Binding, flow.ClassName = "ingest", "INGEST", "Ingest"
	bindings.Workflows = []config.CFWorkflowBinding{*flow}

	bindings.PlainText = []config.CFPlainTextBinding{{Name: "MODE", Value: "dev"}}

	return bindings
}

func TestBuildDevWranglerConfigAllBindings(t *testing.T) {
	t.Parallel()

	cfg := devTestConfig()
	cfg.Serverless.Cloudflare.Bindings = devTestAllBindings()
	cfg.Serverless.Cloudflare.CompatibilityFlags = []string{"nodejs_als"}

	doc := buildDevWranglerConfig(cfg)

	if doc.D1Databases[0].DatabaseID != "local-DB" || doc.D1Databases[0].DatabaseName != "DB" {
		t.Errorf("d1 = %+v", doc.D1Databases)
	}

	if doc.Hyperdrive[0].ID != "local-PG" {
		t.Errorf("hyperdrive = %+v", doc.Hyperdrive)
	}

	if doc.R2Buckets[0].BucketName != "shop-assets" || doc.R2Buckets[1].BucketName != "media" {
		t.Errorf("r2 = %+v", doc.R2Buckets)
	}

	if doc.Queues == nil || doc.Queues.Producers[0].Queue != "jobs" {
		t.Errorf("queues = %+v", doc.Queues)
	}

	if doc.Vectorize[0].IndexName != "docs" || doc.AI == nil || doc.AI.Binding != "AI" {
		t.Errorf("vectorize = %+v, ai = %+v", doc.Vectorize, doc.AI)
	}

	if doc.DurableObjects == nil || doc.DurableObjects.Bindings[0].ScriptName != "rooms" {
		t.Errorf("durable objects = %+v", doc.DurableObjects)
	}

	if doc.Workflows[0].Binding != "INGEST" || doc.Vars["MODE"] != "dev" {
		t.Errorf("workflows = %+v, vars = %v", doc.Workflows, doc.Vars)
	}

	if !slices.Equal(doc.CompatibilityFlags, []string{"nodejs_als"}) || doc.Placement.Mode != "smart" {
		t.Errorf("flags = %v, placement = %+v", doc.CompatibilityFlags, doc.Placement)
	}
}

func TestBuildDevWranglerConfigDefaults(t *testing.T) {
	t.Parallel()

	doc := buildDevWranglerConfig(nil)
	if doc.Name != "nextdeploy-app-production" || doc.CompatibilityDate == "" || doc.Vars != nil {
		t.Errorf("nil config doc = %+v", doc)
	}

	if devQueueEntries(nil) != nil {
		t.Error("no queues block must mean no producers")
	}

	if devBindings(nil) != nil || devBindings(new(config.NextDeployConfig)) != nil {
		t.Error("devBindings must be nil when any level above it is missing")
	}

	if got := devOrLocal("real-id", "x"); got != "real-id" {
		t.Errorf("devOrLocal kept %q", got)
	}
}

func TestDevAbsPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	got := devAbsPath(filepath.Join(".nextdeploy", "dev.json"))

	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !filepath.IsAbs(got) || filepath.Base(got) != "dev.json" ||
		(!strings.HasPrefix(got, dir) && !strings.HasPrefix(got, resolved)) {
		t.Errorf("devAbsPath = %q, want an absolute path under %q", got, dir)
	}

	if abs := filepath.Join(dir, "x"); devAbsPath(abs) != abs {
		t.Error("an absolute path must come back unchanged")
	}
}

func TestBuildDevEnv(t *testing.T) {
	t.Parallel()

	cfg := devTestConfig()

	env := buildDevEnv([]string{"PATH=/bin", "NODE_OPTIONS=--max-old-space-size=4096"}, "/p/w.json", "/p/pre.mjs", cfg)

	want := []string{
		"PATH=/bin",
		"NODE_OPTIONS=--max-old-space-size=4096 --import=/p/pre.mjs",
		"NEXTDEPLOY_DEV_CONFIG=/p/w.json",
		"APP_MODE=local",
	}
	if !slices.Equal(env, want) {
		t.Errorf("env = %q, want %q", env, want)
	}

	env = buildDevEnv(nil, "/p/w.json", "/p/pre.mjs", nil)
	if !slices.Equal(env, []string{"NEXTDEPLOY_DEV_CONFIG=/p/w.json", "NODE_OPTIONS=--import=/p/pre.mjs"}) {
		t.Errorf("env without NODE_OPTIONS = %q", env)
	}
}

func TestDetectDevServerCommand(t *testing.T) {
	tests := []struct {
		name     string
		lockfile string
		bins     []string
		port     int
		wantBin  string
		wantArgs []string
	}{
		{
			name: "bun", lockfile: "bun.lockb", bins: []string{"bun"}, port: 3001, wantBin: "bun",
			wantArgs: []string{"run", "dev", "--", "-p", "3001"},
		},
		{
			name: "pnpm", lockfile: "pnpm-lock.yaml", bins: []string{"pnpm"}, port: 0, wantBin: "pnpm",
			wantArgs: []string{"dev"},
		},
		{
			name: "yarn", lockfile: "yarn.lock", bins: []string{"yarn"}, port: 4000, wantBin: "yarn",
			wantArgs: []string{"dev", "-p", "4000"},
		},
		{
			name: "lockfile without tool", lockfile: "bun.lockb", bins: nil, port: 0, wantBin: "npm",
			wantArgs: []string{"run", "dev"},
		},
		{
			name: "npm with port", lockfile: "", bins: nil, port: 5000, wantBin: "npm",
			wantArgs: []string{"run", "dev", "--", "-p", "5000"},
		},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			dir := t.TempDir()
			if tcase.lockfile != "" {
				err := os.WriteFile(filepath.Join(dir, tcase.lockfile), nil, 0o600)
				if err != nil {
					t.Fatal(err)
				}
			}

			logsTestFakeBins(t, 0, tcase.bins...)

			bin, args := detectDevServerCommand(dir, tcase.port)
			if bin != tcase.wantBin || !slices.Equal(args, tcase.wantArgs) {
				t.Errorf("detectDevServerCommand = %s %q, want %s %q", bin, args, tcase.wantBin, tcase.wantArgs)
			}
		})
	}
}

func TestWriteDevBridgeFilesFailsOnFile(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "project")

	err := os.WriteFile(file, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = writeDevBridgeFiles(file, devTestConfig())
	if err == nil || !strings.Contains(err.Error(), "create .nextdeploy dir") {
		t.Errorf("err = %v", err)
	}
}

// devTestRun runs `dev` with args and returns its exit code (-1 for success)
// and its log output.
func devTestRun(t *testing.T, args ...string) (code int, logs string) {
	t.Helper()

	cmd := newDevCmd()
	cmd.SetArgs(args)
	cmd.SetContext(context.Background())

	var err error

	_, logs = rootTestCaptureOutput(t, func() { err = cmd.Execute() })

	return rootTestExitCode(err), logs
}

func TestRunDev(t *testing.T) {
	t.Run("no config", func(t *testing.T) {
		rootTestProject(t, "")

		code, logs := devTestRun(t)
		if code != 1 || !strings.Contains(logs, "Failed to load config") {
			t.Errorf("exit %d:\n%s", code, logs)
		}
	})

	t.Run("bad environment", func(t *testing.T) {
		rootTestProject(t, "app:\n  name: shop\n")

		code, logs := devTestRun(t, "-e", "NOT OK")
		if code != 1 || !strings.Contains(logs, "lowercase") {
			t.Errorf("exit %d:\n%s", code, logs)
		}
	})

	t.Run("write config only", func(t *testing.T) {
		rootTestProject(t, ciTestCloudflareYAML)

		code, logs := devTestRun(t, "--write-config-only")
		if code != -1 {
			t.Fatalf("exit %d:\n%s", code, logs)
		}

		_, err := os.Stat(filepath.Join(".nextdeploy", "dev-wrangler.json"))
		if err != nil {
			t.Errorf("dev-wrangler.json not written: %v", err)
		}
	})

	t.Run("bridge files fail", func(t *testing.T) {
		rootTestProject(t, ciTestCloudflareYAML)

		err := os.WriteFile(".nextdeploy", nil, 0o600)
		if err != nil {
			t.Fatal(err)
		}

		code, logs := devTestRun(t)
		if code != 1 || !strings.Contains(logs, "Failed to prepare local dev bridge") {
			t.Errorf("exit %d:\n%s", code, logs)
		}
	})
}

func TestRunDevStartsServer(t *testing.T) {
	rootTestProject(t, ciTestCloudflareYAML)

	argsFile := logsTestFakeBins(t, 0, "npm")

	code, logs := devTestRun(t, "-p", "3100")
	if code != -1 {
		t.Fatalf("exit %d:\n%s", code, logs)
	}

	want := []string{"npm", "run", "dev", "--", "-p", "3100"}
	if got := logsTestReadArgs(t, argsFile); !slices.Equal(got, want) {
		t.Errorf("argv = %q, want %q", got, want)
	}
}

func TestRunDevServerFails(t *testing.T) {
	rootTestProject(t, ciTestCloudflareYAML)
	logsTestFakeBins(t, 2, "npm")

	code, logs := devTestRun(t)
	if code != 1 || !strings.Contains(logs, "Dev server exited with error") {
		t.Errorf("exit %d:\n%s", code, logs)
	}
}
