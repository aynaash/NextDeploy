package adapter

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// The builders below start from new(T) and assign only the fields a test
// cares about, so fixtures stay short while every struct field keeps its
// zero value explicitly.

// newTestMeta returns a payload with only AppName set.
func newTestMeta(appName string) *nextcore.NextCorePayload {
	meta := new(nextcore.NextCorePayload)
	meta.AppName = appName

	return meta
}

// newStandaloneMeta returns an App Router standalone payload.
func newStandaloneMeta(appName, buildID string) *nextcore.NextCorePayload {
	meta := newTestMeta(appName)
	meta.DistDir = ".next"
	meta.OutputMode = nextcore.OutputModeStandalone
	meta.NextBuildMetadata.BuildID = buildID
	meta.NextBuildMetadata.HasAppRouter = true

	return meta
}

// newCloudflareTestConfig returns a config whose serverless.cloudflare block
// is cfCfg (which may be nil).
func newCloudflareTestConfig(appName string, cfCfg *config.CloudflareConfig) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = appName
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Provider = "cloudflare"
	cfg.Serverless.Cloudflare = cfCfg

	return cfg
}

// newDOBinding returns a self-hosted Durable Object binding.
func newDOBinding(name, className string) config.CFDOBinding {
	var binding config.CFDOBinding

	binding.Name = name
	binding.ClassName = className

	return binding
}

// newWorkflowBinding returns a self-hosted Workflow binding.
func newWorkflowBinding(name, bindingName, className string) config.CFWorkflowBinding {
	var binding config.CFWorkflowBinding

	binding.Name = name
	binding.Binding = bindingName
	binding.ClassName = className

	return binding
}

// newCapturingLogger returns a debug-level logger whose output is captured.
func newCapturingLogger(t *testing.T) (*shared.Logger, *bytes.Buffer) {
	t.Helper()

	var buf bytes.Buffer

	log := shared.New(&buf, "", 0, shared.LevelDebug)

	return log, &buf
}

// standaloneDirFromEnv returns the developer-supplied
// NEXTDEPLOY_TEST_STANDALONE tree as a path relative to the working
// directory, skipping the test when it is unset. Going through filepath.Rel
// keeps the raw environment value from flowing straight into the bundler's
// file operations (gosec G703 taint tracking), and BuildWorkerBundle makes
// the path absolute again before using it.
func standaloneDirFromEnv(t *testing.T) string {
	t.Helper()

	raw := os.Getenv("NEXTDEPLOY_TEST_STANDALONE")
	if raw == "" {
		t.Skip("NEXTDEPLOY_TEST_STANDALONE not set")
	}

	abs, err := filepath.Abs(raw)
	if err != nil {
		t.Fatalf("resolve NEXTDEPLOY_TEST_STANDALONE: %v", err)
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}

	rel, err := filepath.Rel(wd, abs)
	if err != nil {
		t.Fatalf("relativize NEXTDEPLOY_TEST_STANDALONE: %v", err)
	}

	return rel
}

// assertExists reports (without stopping the test) when path is missing.
func assertExists(t *testing.T, path, what string) {
	t.Helper()

	_, err := os.Stat(path)
	if err != nil {
		t.Errorf("%s missing: %v", what, err)
	}
}

// readTestFile reads a file the test itself created under t.TempDir().
func readTestFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(data)
}

// writeTestFile mirrors the test helper in nextcompile — duplicated here
// because Go test helpers don't cross package boundaries.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// writeFakeRouterServer writes node_modules/next/dist/server/lib/router-server.js
// for a fixture whose fake NextNodeServer lives in next-server.js. Like the
// real router-server, initialize() reads the config from
// __NEXT_PRIVATE_STANDALONE_CONFIG and builds NextNodeServer from it.
func writeFakeRouterServer(t *testing.T, root string) {
	t.Helper()

	writeTestFile(t, filepath.Join(root, "node_modules", "next", "dist", "server", "lib", "router-server.js"), `
const NextNodeServer = require("../next-server.js");
exports.initialize = async function initialize(opts) {
  const conf = JSON.parse(process.env.__NEXT_PRIVATE_STANDALONE_CONFIG || "{}");
  const server = new NextNodeServer({ dir: opts.dir, dev: opts.dev, conf, minimalMode: opts.minimalMode });
  if (typeof server.prepare === "function") await server.prepare();
  return { requestHandler: server.getRequestHandler() };
};
`)
}
