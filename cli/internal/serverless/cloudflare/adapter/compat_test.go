package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/nextcompile"
	"github.com/aynaash/nextdeploy/shared/nextcore"
)

func TestInspectWorkerOutput_EmptyFileFails(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "worker.mjs")
	err := os.WriteFile(empty, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, _, err := inspectWorkerOutput(empty); err == nil {
		t.Fatal("expected error for 0-byte worker bundle")
	}
}

func TestBuildCompatibilityReport_TracksBuiltinsWarningsAndCapabilities(t *testing.T) {
	tracker := newCompatibilityTracker()
	tracker.recordNativeBuiltin("crypto")
	tracker.recordNativeBuiltin("net")
	tracker.recordNativeBuiltin("process")
	tracker.recordStubbedBuiltin("child_process", "/app/.next/server/app/api/run/route.js", false)
	tracker.recordStubbedBuiltin("worker_threads", "/app/node_modules/next/dist/server/lib.js", true)
	tracker.recordTrimmedPackage("sharp", "/app/node_modules/next/dist/server/image-optimizer.js")

	bundle := &nextcompile.CompiledBundle{
		ResolvedEngine:  nextcompile.EngineNextServer,
		DetectedVersion: nextcompile.NextVersion{Raw: "16.4.6"},
		DetectedReact:   nextcompile.ReactVersion{Raw: "19.2.0"},
	}
	features := nextcompile.ManifestFeatures{
		RSC: true,
		ISR: true,
		PPR: true,
	}
	cfg := &config.NextDeployConfig{
		Serverless: &config.ServerlessConfig{
			Cloudflare: &config.CloudflareConfig{
				CompatibilityDate: "2025-04-01",
			},
		},
	}

	report := buildCompatibilityReport(
		bundle, features, cfg, tracker,
		4*1024*1024, 3*1024*1024+1024, "abcdef1234567890",
		100*time.Millisecond, 250*time.Millisecond, 350*time.Millisecond,
	)

	if report.MinCompatibilityDate != minNextServerCompatDate {
		t.Errorf("MinCompatibilityDate = %q, want %q", report.MinCompatibilityDate, minNextServerCompatDate)
	}

	if len(report.NativeBuiltins) != 3 || report.NativeBuiltins[0] != "crypto" || report.NativeBuiltins[1] != "net" || report.NativeBuiltins[2] != "process" {
		t.Errorf("unexpected NativeBuiltins: %v", report.NativeBuiltins)
	}

	if len(report.PartialBuiltins) != 1 || report.PartialBuiltins[0] != "net" {
		t.Errorf("unexpected PartialBuiltins: %v", report.PartialBuiltins)
	}

	if len(report.StubbedAppModules) != 1 || report.StubbedAppModules[0].Specifier != "child_process" {
		t.Errorf("unexpected StubbedAppModules: %+v", report.StubbedAppModules)
	}

	if len(report.StubbedFrameworkModules) != 1 || report.StubbedFrameworkModules[0].Specifier != "worker_threads" {
		t.Errorf("unexpected StubbedFrameworkModules: %+v", report.StubbedFrameworkModules)
	}

	if len(report.TrimmedPackages) != 1 || report.TrimmedPackages[0].Specifier != "sharp" {
		t.Errorf("unexpected TrimmedPackages: %+v", report.TrimmedPackages)
	}

	joinedWarnings := strings.Join(report.Warnings, "\n")
	for _, want := range []string{
		"older than",
		"free-tier 3 MiB limit",
		"child_process",
	} {
		if !strings.Contains(joinedWarnings, want) {
			t.Errorf("expected warning containing %q, got:\n%s", want, joinedWarnings)
		}
	}

	// Verify legacy engine marks PPR as unsupported while nextserver marks it conditional.
	legacyCaps := evaluateFeatureCapabilities(nextcompile.EngineLegacy, features, nil)

	var legacyPPR FeatureCapability

	for _, c := range legacyCaps {
		if c.Feature == "ppr" {
			legacyPPR = c
		}
	}

	if legacyPPR.Status != CapabilityUnsupported {
		t.Errorf("expected legacy PPR status unsupported, got %q", legacyPPR.Status)
	}
}

func TestBuildWorkerBundle_EmitsCompatReportJSON(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "package.json"), `{
		"name": "compat-report-test",
		"dependencies": {"next":"16.4.6","react":"19.2.0"}
	}`)
	writeTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), `compat-1`)
	writeTestFile(t, filepath.Join(dir, ".next", "routes-manifest.json"), `{"version":3,"basePath":""}`)
	writeTestFile(t, filepath.Join(dir, ".next", "required-server-files.json"), `{"config":{}}`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "chunks", "ssr", "[turbopack]_runtime.js"), `module.exports = {};`)
	writeTestFile(t, filepath.Join(dir, ".next", "server", "app", "page.js"), `
const crypto = require("node:crypto");
const cp = require("child_process");
exports.hash = () => crypto.createHash("sha256").update("x").digest("hex");
exports.cp = cp;
`)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "next-server.js"), `
module.exports = class NextNodeServer {
  async prepare() {}
  getRequestHandler() { return async (_req, res) => { res.end("ok"); }; }
};
`)

	meta := &nextcore.NextCorePayload{
		AppName:    "compat-report-test",
		DistDir:    ".next",
		OutputMode: nextcore.OutputModeStandalone,
		NextBuildMetadata: nextcore.NextBuildMetadata{
			BuildID:      "compat-1",
			HasAppRouter: true,
		},
	}

	log := shared.PackageLogger("test", "TEST")

	workerOut, err := BuildWorkerBundle(context.Background(), dir, meta, nil, log)
	if err != nil {
		t.Fatalf("BuildWorkerBundle: %v", err)
	}

	reportPath := filepath.Join(filepath.Dir(workerOut), "_nextdeploy", "compat-report.json")

	raw, err := os.ReadFile(reportPath) // #nosec G304
	if err != nil {
		t.Fatalf("read compat-report.json: %v", err)
	}

	var report CompatibilityReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal compat-report.json: %v", err)
	}

	if report.Engine != "nextserver" {
		t.Errorf("Engine = %q, want nextserver", report.Engine)
	}

	if len(report.BundleSHA256) != 64 {
		t.Errorf("BundleSHA256 len = %d, want 64", len(report.BundleSHA256))
	}

	if report.BundleBytes <= 0 || report.BundleGzipBytes <= 0 {
		t.Errorf("invalid bundle sizes: raw=%d gzip=%d", report.BundleBytes, report.BundleGzipBytes)
	}

	foundChildProcess := false

	for _, m := range report.StubbedAppModules {
		if m.Specifier == "child_process" {
			foundChildProcess = true
		}
	}

	if !foundChildProcess {
		t.Errorf("expected child_process in StubbedAppModules, got %+v", report.StubbedAppModules)
	}
}
