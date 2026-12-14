package adapter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcompile"
)

func TestHumanBytes(t *testing.T) {
	t.Parallel()

	cases := map[int64]string{
		0:               "0 B",
		1023:            "1023 B",
		1024:            "1.0 KB",
		1536:            "1.5 KB",
		bytesPerMiB:     "1.0 MB",
		5 * bytesPerMiB: "5.0 MB",
	}
	for size, want := range cases {
		if got := humanBytes(size); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", size, got, want)
		}
	}
}

func TestShortHash(t *testing.T) {
	t.Parallel()

	if got := shortHash("abc"); got != "abc" {
		t.Errorf("short input changed: %q", got)
	}

	if got := shortHash("0123456789abcdef"); got != "0123456789ab" {
		t.Errorf("shortHash = %q", got)
	}
}

func TestFeatureStatusLine(t *testing.T) {
	t.Parallel()

	var features nextcompile.ManifestFeatures

	features.RSC = true
	features.After = true

	want := "rsc:on actions:off middleware:off proxy:off isr:off imgopt:off i18n:off ppr:off after:on"
	if got := featureStatusLine(features); got != want {
		t.Errorf("featureStatusLine = %q, want %q", got, want)
	}
}

func TestShortenInputPath(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"../../node_modules/next/dist/x.js":                                       "node_modules/next/dist/x.js",
		"var/folders/ab/nextdeploy-cf-standalone-123/node_modules/react/index.js": "node_modules/react/index.js",
		".next/server/app/page.js":                                                ".next/server/app/page.js",
		"var/folders/nextdeploy-cf-standalone-only":                               "var/folders/nextdeploy-cf-standalone-only",
	}
	for in, want := range cases {
		if got := shortenInputPath(in); got != want {
			t.Errorf("shortenInputPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSharePercent(t *testing.T) {
	t.Parallel()

	if got := sharePercent(25, 100); got != 25 {
		t.Errorf("sharePercent(25, 100) = %v", got)
	}

	if got := sharePercent(25, 0); got != 0 {
		t.Errorf("sharePercent with zero total = %v", got)
	}
}

const sampleMetafile = `{"outputs":{
  "worker.mjs":{"bytes":1000,"inputs":{
    "a.js":{"bytesInOutput":100},
    "b.js":{"bytesInOutput":600},
    "c.js":{"bytesInOutput":300}}},
  "other.mjs":{"bytes":5,"inputs":{"z.js":{"bytesInOutput":5}}}}}`

func TestTopContributors(t *testing.T) {
	t.Parallel()

	contributions, total, err := topContributors([]byte(sampleMetafile), "worker.mjs", 2)
	if err != nil {
		t.Fatalf("topContributors: %v", err)
	}

	if total != 1000 || len(contributions) != 2 {
		t.Fatalf("total=%d contributions=%+v", total, contributions)
	}

	if contributions[0].path != "b.js" || contributions[1].path != "c.js" {
		t.Fatalf("not sorted largest first: %+v", contributions)
	}

	none, _, err := topContributors([]byte(sampleMetafile), "missing.mjs", 2)
	if err != nil || none != nil {
		t.Fatalf("missing output: %v %+v", err, none)
	}

	_, _, err = topContributors([]byte("{"), "worker.mjs", 2)
	if err == nil {
		t.Fatal("expected decode error")
	}
}

func TestLogBundleTopContributors(t *testing.T) {
	t.Parallel()

	log, buf := newCapturingLogger(t)
	dir := t.TempDir()

	metaPath := filepath.Join(dir, "meta.json")
	writeTestFile(t, metaPath, sampleMetafile)

	logBundleTopContributors(log, shared.LevelInfo, metaPath, filepath.Join(dir, "worker.mjs"))

	out := buf.String()
	for _, want := range []string{"bundle top contributors", "b.js", "60.0%"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}

	buf.Reset()
	logBundleTopContributors(log, shared.LevelInfo, filepath.Join(dir, "absent.json"), "worker.mjs")

	if !strings.Contains(buf.String(), "not readable") {
		t.Errorf("missing metafile not reported: %s", buf.String())
	}

	buf.Reset()

	badPath := filepath.Join(dir, "bad.json")
	writeTestFile(t, badPath, "{")
	logBundleTopContributors(log, shared.LevelInfo, badPath, "worker.mjs")

	if !strings.Contains(buf.String(), "parse failed") {
		t.Errorf("malformed metafile not reported: %s", buf.String())
	}
}

func TestCloudflareConfigAndVFSIncludes(t *testing.T) {
	t.Parallel()

	if cloudflareConfig(nil) != nil || cloudflareConfig(new(config.NextDeployConfig)) != nil {
		t.Error("expected nil cloudflare config")
	}

	cfCfg := new(config.CloudflareConfig)
	if cloudflareConfig(newCloudflareTestConfig("a", cfCfg)) != cfCfg {
		t.Error("cloudflare config not returned")
	}

	if vfsIncludes(nil) != nil || vfsIncludes(cfCfg) != nil {
		t.Error("expected nil VFS includes")
	}

	cfCfg.Bundle = new(config.CFBundleConfig)
	cfCfg.Bundle.VFSInclude = []string{"content/**"}

	if got := vfsIncludes(cfCfg); len(got) != 1 || got[0] != "content/**" {
		t.Errorf("vfsIncludes = %v", got)
	}
}

func TestMaxGzipMiBAndCheckGzipLimit(t *testing.T) {
	t.Parallel()

	if got := maxGzipMiB(nil); got != defaultMaxGzipMiB {
		t.Errorf("default limit = %v", got)
	}

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Bundle = new(config.CFBundleConfig)
	cfCfg.Bundle.MaxGzipMB = 2

	if got := maxGzipMiB(cfCfg); got != 2 {
		t.Errorf("configured limit = %v", got)
	}

	log, buf := newCapturingLogger(t)

	err := checkGzipLimit(log, cfCfg, 2*bytesPerMiB, "", "")
	if err != nil {
		t.Fatalf("at the limit must pass: %v", err)
	}

	err = checkGzipLimit(log, cfCfg, 3*bytesPerMiB, filepath.Join(t.TempDir(), "absent.json"), "worker.mjs")
	if !errors.Is(err, errBundleTooLarge) {
		t.Fatalf("expected errBundleTooLarge, got %v", err)
	}

	want := "worker bundle 3.00 MiB gzipped exceeds limit 2.0 MiB — externalize heavy packages via " +
		"serverless.cloudflare.bundle.external"
	if err.Error() != want {
		t.Fatalf("message = %q, want %q", err.Error(), want)
	}

	if !strings.Contains(buf.String(), "skipping size report") {
		t.Errorf("size report attempt not logged: %s", buf.String())
	}
}

func TestPromoteBuildDir(t *testing.T) {
	t.Parallel()

	log, _ := newCapturingLogger(t)
	root := t.TempDir()
	outDir := filepath.Join(root, "out")

	// First promotion: no prior build.
	staging := filepath.Join(root, "staging-1")
	writeTestFile(t, filepath.Join(staging, "worker.mjs"), "v1")

	err := promoteBuildDir(staging, outDir, log)
	if err != nil {
		t.Fatalf("first promote: %v", err)
	}

	// Second promotion replaces the prior build and removes the backup.
	staging = filepath.Join(root, "staging-2")
	writeTestFile(t, filepath.Join(staging, "worker.mjs"), "v2")

	err = promoteBuildDir(staging, outDir, log)
	if err != nil {
		t.Fatalf("second promote: %v", err)
	}

	if got := readTestFile(t, filepath.Join(outDir, "worker.mjs")); got != "v2" {
		t.Fatalf("worker.mjs = %q, want v2", got)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".prev-") {
			t.Errorf("backup dir left behind: %s", entry.Name())
		}
	}
}

func TestPromoteBuildDir_MissingStagingRestoresPrior(t *testing.T) {
	t.Parallel()

	log, _ := newCapturingLogger(t)
	root := t.TempDir()
	outDir := filepath.Join(root, "out")
	writeTestFile(t, filepath.Join(outDir, "worker.mjs"), "prior")

	err := promoteBuildDir(filepath.Join(root, "missing-staging"), outDir, log)
	if err == nil || !strings.Contains(err.Error(), "move staging build into place") {
		t.Fatalf("expected move error, got %v", err)
	}

	if got := readTestFile(t, filepath.Join(outDir, "worker.mjs")); got != "prior" {
		t.Fatalf("prior build not restored: %q", got)
	}

	err = promoteBuildDir(filepath.Join(root, "missing-staging"), filepath.Join(root, "fresh"), log)
	if err == nil {
		t.Fatal("expected move error without a prior build")
	}
}

func TestRemoveDirBestEffort(t *testing.T) {
	t.Parallel()

	log, _ := newCapturingLogger(t)
	dir := filepath.Join(t.TempDir(), "gone")
	writeTestFile(t, filepath.Join(dir, "f"), "x")

	removeDirBestEffort(log, dir)

	if fileOrDirExists(dir) {
		t.Fatal("dir not removed")
	}
}

func TestNewWorkerBuild_ValidatesInputs(t *testing.T) {
	t.Parallel()

	log, _ := newCapturingLogger(t)

	_, err := newWorkerBuild(context.Background(), filepath.Join(t.TempDir(), "missing"), nil, nil, log)
	if err == nil || !strings.Contains(err.Error(), "standalone dir not found") {
		t.Fatalf("expected missing dir error, got %v", err)
	}

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Protection = new(config.CFProtection)
	cfCfg.Protection.Enabled = true

	_, err = newWorkerBuild(context.Background(), t.TempDir(), nil, newCloudflareTestConfig("a", cfCfg), log)
	if err == nil || !strings.HasPrefix(err.Error(), "protection config: ") {
		t.Fatalf("expected protection config error, got %v", err)
	}

	cfCfg = new(config.CloudflareConfig)
	cfCfg.Extensions = []string{"does/not/exist.ts"}

	_, err = newWorkerBuild(context.Background(), t.TempDir(), nil, newCloudflareTestConfig("a", cfCfg), log)
	if !errors.Is(err, errExtensionNotFound) || !strings.HasPrefix(err.Error(), "cloudflare extensions: ") {
		t.Fatalf("expected extension error, got %v", err)
	}
}

func TestNewWorkerBuild_FillsCompileOptions(t *testing.T) {
	t.Parallel()

	log, _ := newCapturingLogger(t)
	dir := t.TempDir()

	cfCfg := new(config.CloudflareConfig)
	cfCfg.Engine = string(nextcompile.EngineNextServer)
	cfCfg.Bundle = new(config.CFBundleConfig)
	cfCfg.Bundle.VFSInclude = []string{"data/*.json"}

	build, err := newWorkerBuild(context.Background(), dir, newTestMeta("opts"), newCloudflareTestConfig("opts", cfCfg), log)
	if err != nil {
		t.Fatalf("newWorkerBuild: %v", err)
	}

	opts := build.compile
	if opts.StandaloneDir != dir || opts.Target != nextcompile.TargetCloudflareWorker || opts.OutDir != "" {
		t.Errorf("unexpected compile options: %+v", opts)
	}

	if opts.Engine != nextcompile.EngineNextServer || opts.Protection != nil || len(opts.VFSInclude) != 1 {
		t.Errorf("engine/protection/vfs not mapped: %+v", opts)
	}

	if opts.Payload.AppName != "opts" {
		t.Errorf("payload not mapped: %+v", opts.Payload)
	}
}
