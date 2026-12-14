package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcompile"
)

func TestInspectWorkerOutput_EmptyFileFails(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "worker.mjs")

	err := os.WriteFile(empty, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = inspectWorkerOutput(empty)
	if !errors.Is(err, errEmptyBundle) {
		t.Fatalf("expected errEmptyBundle for 0-byte worker bundle, got %v", err)
	}

	if !strings.Contains(err.Error(), "worker bundle "+empty+" is empty (0 bytes)") {
		t.Fatalf("unexpected message: %v", err)
	}
}

func TestBuildCompatibilityReport_TracksBuiltinsWarningsAndCapabilities(t *testing.T) {
	tracker := newCompatibilityTracker()
	tracker.recordNativeBuiltin("crypto")
	tracker.recordNativeBuiltin("net")
	tracker.recordNativeBuiltin("process")
	tracker.recordStubbedAppBuiltin("child_process", "/app/.next/server/app/api/run/route.js")
	tracker.recordStubbedFrameworkBuiltin("worker_threads", "/app/node_modules/next/dist/server/lib.js")
	tracker.recordTrimmedPackage("sharp", "/app/node_modules/next/dist/server/image-optimizer.js")

	bundle := new(nextcompile.CompiledBundle)
	bundle.ResolvedEngine = nextcompile.EngineNextServer
	bundle.DetectedVersion.Raw = "16.4.6"
	bundle.DetectedReact.Raw = "19.2.0"

	var features nextcompile.ManifestFeatures

	features.RSC = true
	features.ISR = true
	features.PPR = true

	cfCfg := new(config.CloudflareConfig)
	cfCfg.CompatibilityDate = "2025-04-01"
	cfg := newCloudflareTestConfig("compat", cfCfg)

	report := buildCompatibilityReport(bundle, features, cfg, tracker, nil, bundleMetrics{
		output:     bundleOutput{rawBytes: 4 * 1024 * 1024, gzipBytes: 3*1024*1024 + 1024, sha256: "abcdef1234567890"},
		compileDur: 100 * time.Millisecond,
		esbuildDur: 250 * time.Millisecond,
		totalDur:   350 * time.Millisecond,
	})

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

	for _, capability := range legacyCaps {
		if capability.Feature == "ppr" {
			legacyPPR = capability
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
	writeFakeRouterServer(t, dir)
	writeTestFile(t, filepath.Join(dir, "node_modules", "next", "dist", "server", "next-server.js"), `
module.exports = class NextNodeServer {
  async prepare() {}
  getRequestHandler() { return async (_req, res) => { res.end("ok"); }; }
};
`)

	meta := newStandaloneMeta("compat-report-test", "compat-1")

	log := shared.PackageLogger("test", "TEST")

	workerOut, err := BuildWorkerBundle(context.Background(), dir, meta, nil, log)
	if err != nil {
		t.Fatalf("BuildWorkerBundle: %v", err)
	}

	reportPath := filepath.Join(filepath.Dir(workerOut), "_nextdeploy", "compat-report.json")

	raw := readTestFile(t, reportPath)

	var report CompatibilityReport

	err = json.Unmarshal([]byte(raw), &report)
	if err != nil {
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

	for _, module := range report.StubbedAppModules {
		if module.Specifier == "child_process" {
			foundChildProcess = true
		}
	}

	if !foundChildProcess {
		t.Errorf("expected child_process in StubbedAppModules, got %+v", report.StubbedAppModules)
	}
}

func TestCompatWarnings_OutdatedDateIsLoud(t *testing.T) {
	var features nextcompile.ManifestFeatures

	got := compatWarnings(nextcompile.EngineNextServer, "nextserver", features,
		"2025-04-01", minNextServerCompatDate, 0, nil, nil)
	joined := strings.Join(got, "\n")

	if !strings.Contains(joined, "OUTDATED") || !strings.Contains(joined, config.LatestCFCompatDate) {
		t.Errorf("old date must warn loudly with the latest date, got %q", joined)
	}

	quiet := compatWarnings(nextcompile.EngineNextServer, "nextserver", features,
		config.LatestCFCompatDate, minNextServerCompatDate, 0, nil, nil)
	if len(quiet) != 0 {
		t.Errorf("latest date must be quiet, got %q", quiet)
	}
}

func TestRequiredCompatFlags(t *testing.T) {
	if got := requiredCompatFlags(""); len(got) != 0 {
		t.Errorf("unset date uses the latest default, which needs no flag: %v", got)
	}

	if got := requiredCompatFlags(config.CFNodeCompatDefaultDate); len(got) != 0 {
		t.Errorf("node-compat default date needs no flag: %v", got)
	}

	if got := requiredCompatFlags("2025-09-01"); len(got) != 1 || got[0] != "nodejs_compat" {
		t.Errorf("old date needs nodejs_compat: %v", got)
	}
}

// A VULNERABLE banner from nextcompile is printed on every deploy, first.
func TestBuildCompatibilityReport_SecurityWarningsComeFirst(t *testing.T) {
	bundle := new(nextcompile.CompiledBundle)
	bundle.ResolvedEngine = nextcompile.EngineNextServer
	bundle.SecurityWarnings = []string{"VULNERABLE: next 16.3.0 is affected by published advisories"}

	cfCfg := new(config.CloudflareConfig)
	cfCfg.CompatibilityDate = "2025-04-01"

	var (
		features nextcompile.ManifestFeatures
		metrics  bundleMetrics
	)

	report := buildCompatibilityReport(bundle, features, newCloudflareTestConfig("sec", cfCfg),
		newCompatibilityTracker(), nil, metrics)

	if len(report.Warnings) < 2 || report.Warnings[0] != bundle.SecurityWarnings[0] {
		t.Fatalf("Warnings = %q, want the VULNERABLE banner first, then the others", report.Warnings)
	}
}

// Every stubbed module goes in one line with the routes that load it (or
// its file count when none is known), not one line per importing file.
func TestStubbedModulesWarning(t *testing.T) {
	if got := stubbedModulesWarning(nil); got != "" {
		t.Errorf("no stubs must be quiet, got %q", got)
	}

	got := stubbedModulesWarning([]ModuleClassification{
		{
			Specifier: "child_process", Category: categoryStubbedBuiltin, FrameworkInternal: false,
			Importers: []string{"a.js"}, Routes: []string{"/admin/agent", "/api/agent/webhook"},
		},
		{
			Specifier: "os", Category: categoryStubbedBuiltin, FrameworkInternal: false,
			Importers: []string{"a.js", "b.js", "c.js"}, Routes: nil,
		},
		{
			Specifier: "punycode", Category: categoryStubbedBuiltin, FrameworkInternal: false,
			Importers: []string{"d.js"}, Routes: []string{"/a", "/b", "/c", "/d", "/e", "/f", "/g"},
		},
	})

	for _, want := range []string{
		"child_process stubbed. Used by: /admin/agent, /api/agent/webhook.",
		"os stubbed (3 files, no route found).",
		"punycode stubbed. Used by: /a, /b, /c, /d, /e and 2 more.",
		"Test these routes after deploy.", "compat-report.json",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("warning %q lacks %q", got, want)
		}
	}

	if strings.Count(got, "\n") != 0 {
		t.Errorf("want one line, got %q", got)
	}
}

// A trimmed package (sharp, typescript, @babel/*, ...) imported by app code
// is stubbed like one Next.js requires behind a dead branch; only the app
// import can run, so only it must be warned about.
func TestBuildCompatibilityReport_WarnsAboutTrimmedPackagesInAppCode(t *testing.T) {
	tracker := newCompatibilityTracker()
	tracker.recordTrimmedPackage("sharp", "/app/.next/server/app/api/thumb/route.js")
	tracker.recordTrimmedPackage("webpack", "/app/node_modules/next/dist/build/webpack-config.js")

	bundle := new(nextcompile.CompiledBundle)
	bundle.ResolvedEngine = nextcompile.EngineNextServer

	var features nextcompile.ManifestFeatures

	cfCfg := new(config.CloudflareConfig)
	cfCfg.CompatibilityDate = config.LatestCFCompatDate
	cfg := newCloudflareTestConfig("compat", cfCfg)

	report := buildCompatibilityReport(bundle, features, cfg, tracker, nil, bundleMetrics{
		output:     bundleOutput{rawBytes: 1024, gzipBytes: 512, sha256: "abc"},
		compileDur: 0,
		esbuildDur: 0,
		totalDur:   0,
	})

	joined := strings.Join(report.Warnings, "\n")
	if !strings.Contains(joined, "sharp (1 file)") {
		t.Errorf("app import of a trimmed package must warn, got:\n%s", joined)
	}

	if strings.Contains(joined, "webpack") {
		t.Errorf("Next.js's own trimmed imports must stay quiet, got:\n%s", joined)
	}
}
