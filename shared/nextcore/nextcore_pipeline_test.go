package nextcore

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// pipelineTestConfigYAML is a minimal valid nextdeploy.yml matching fpConfig().
const pipelineTestConfigYAML = `target_type: vps
app:
  name: exampleapp
  port: 3000
  environment: production
  domain:
    name: example.com
`

// errPipelineTestBuildExploded is what the fake build source fails with.
var errPipelineTestBuildExploded = errors.New("build exploded")

// isolatePipelineGit makes git ignore the developer's global/system config
// and never discover a repository above the test's temp dirs.
func isolatePipelineGit(t *testing.T) {
	t.Helper()

	_, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}

	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "nextcore-test")
	t.Setenv("GIT_AUTHOR_EMAIL", "nextcore-test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "nextcore-test")
	t.Setenv("GIT_COMMITTER_EMAIL", "nextcore-test@example.invalid")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(t.TempDir()))
}

// runPipelineGit runs git in dir and returns its trimmed stdout.
func runPipelineGit(t *testing.T, dir string, args ...string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // G204: test-only; args are literals from the tests.
	cmd.Dir = dir

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}

	return strings.TrimSpace(string(out))
}

// initPipelineGitRepo creates a git repo in dir with one commit of every file
// currently in it, and returns the short commit hash GetCommitHash reports.
func initPipelineGitRepo(t *testing.T, dir string) string {
	t.Helper()
	isolatePipelineGit(t)

	runPipelineGit(t, dir, "init", "-q")
	runPipelineGit(t, dir, "add", "-A")
	runPipelineGit(t, dir, "commit", "-q", "--allow-empty", "-m", "initial")

	return runPipelineGit(t, dir, "rev-parse", "--short=7", "HEAD")
}

func TestBuildCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		packageManager string
		want           string
		wantErr        bool
	}{
		{packageManager: "", want: "npm run build", wantErr: false},
		{packageManager: "npm", want: "npm run build", wantErr: false},
		{packageManager: "yarn", want: "yarn build", wantErr: false},
		{packageManager: "pnpm", want: "pnpm run build", wantErr: false},
		{packageManager: "bun", want: "bun run build", wantErr: false},
		{packageManager: "unknown", want: "npm run build", wantErr: true},
	}

	for _, testCase := range tests {
		t.Run("pm="+testCase.packageManager, func(t *testing.T) {
			t.Parallel()

			got, err := buildCommand(testCase.packageManager)
			if got != testCase.want {
				t.Errorf("buildCommand(%q) = %q, want %q", testCase.packageManager, got, testCase.want)
			}

			if testCase.wantErr {
				if !errors.Is(err, errUnsupportedPackageManager) {
					t.Errorf("err = %v, want errUnsupportedPackageManager", err)
				}

				if err != nil && err.Error() != "unsupported package manager: unknown" {
					t.Errorf("error text changed: %q", err)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// TestConfigFingerprintGolden pins the exact hash so a refactor of the
// format string can never silently force every project to rebuild.
func TestConfigFingerprintGolden(t *testing.T) {
	t.Parallel()

	cfg := fpConfig()
	if got := ConfigFingerprint(cfg); got != "77bed053f1393a34ea4cd2bf411096d491791428a160c29b7b229c5db32b2690" {
		t.Errorf("fingerprint changed: %s", got)
	}

	cfg.App.CDNEnabled = true
	if got := ConfigFingerprint(cfg); got != "7afd99c3131ae4180fefac59d8b93ca867a77a5215e0e6da9fd6d566fe3905f9" {
		t.Errorf("fingerprint with CDN changed: %s", got)
	}
}

func pipelineTestPayload() NextCorePayload {
	var payload NextCorePayload

	payload.AppName = "exampleapp"
	payload.GitCommit = "abc1234"
	payload.GitDirty = true
	payload.GeneratedAt = "2026-01-02T03:04:05Z"
	payload.DistDir = ".next"

	return payload
}

func TestCreateBuildLockAndLoadMetadata(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	err := os.MkdirAll(filepath.Join(dir, ".nextdeploy"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	payload := pipelineTestPayload()

	err = createBuildLock(&payload, "hash-1", "")
	if err != nil {
		t.Fatalf("createBuildLock: %v", err)
	}

	loaded, err := LoadMetadata()
	if err != nil {
		t.Fatalf("LoadMetadata: %v", err)
	}

	if loaded.AppName != "exampleapp" || loaded.GitCommit != "abc1234" || loaded.DistDir != ".next" {
		t.Errorf("round-trip lost data: %+v", loaded)
	}

	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, ".nextdeploy", "build.lock")))
	if err != nil {
		t.Fatal(err)
	}

	var lock BuildLock

	err = json.Unmarshal(data, &lock)
	if err != nil {
		t.Fatal(err)
	}

	want := BuildLock{
		GitCommit:   "abc1234",
		GitDirty:    true,
		GeneratedAt: "2026-01-02T03:04:05Z",
		Metadata:    MetadataFileName,
		ConfigHash:  "hash-1",
		DirtyHash:   "",
	}
	if lock != want {
		t.Errorf("lock = %+v, want %+v", lock, want)
	}
}

func TestCreateBuildLock_MissingOutputDir(t *testing.T) {
	t.Chdir(t.TempDir())

	payload := pipelineTestPayload()

	err := createBuildLock(&payload, "", "")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want os.ErrNotExist", err)
	}
}

func TestCreateBuildLock_LockPathBlocked(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// build.lock as a directory makes only the second write fail.
	err := os.MkdirAll(filepath.Join(dir, ".nextdeploy", "build.lock"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	payload := pipelineTestPayload()

	err = createBuildLock(&payload, "", "")
	if err == nil || !strings.Contains(err.Error(), "write "+BuildLockFileName) {
		t.Fatalf("err = %v, want build.lock write error", err)
	}
}

func TestLoadMetadata_Errors(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	_, err := LoadMetadata()
	if err == nil || !strings.Contains(err.Error(), "did you run 'nextdeploy build'?") {
		t.Fatalf("missing file: err = %v", err)
	}

	writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy", "metadata.json"), "{not json")

	_, err = LoadMetadata()
	if err == nil || !strings.Contains(err.Error(), "failed to unmarshal metadata") {
		t.Fatalf("bad json: err = %v", err)
	}
}

func TestWriteISRTagMap(t *testing.T) {
	t.Parallel()

	t.Run("no ISR routes is a no-op", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		err := writeISRTagMap(dir, nil)
		if err != nil {
			t.Fatal(err)
		}

		if staticAssetDirExists(filepath.Join(dir, ".nextdeploy")) {
			t.Error("nothing should be written without ISR routes")
		}
	})

	t.Run("writes the tag map", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		err := writeISRTagMap(dir, []ISRRoute{{Path: "/blog", Tags: []string{"/blog", "posts"}, Revalidate: 60}})
		if err != nil {
			t.Fatal(err)
		}

		data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, ".nextdeploy", "assets", "isr-tag-map.json")))
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(string(data), `"posts"`) {
			t.Errorf("tag map missing tag: %s", data)
		}
	})

	t.Run("assets dir blocked", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy"), "file")

		err := writeISRTagMap(dir, []ISRRoute{{Path: "/a", Tags: nil, Revalidate: 1}})
		if err == nil || !strings.Contains(err.Error(), "create ") {
			t.Fatalf("err = %v, want create error", err)
		}
	})

	t.Run("tag map path blocked", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		err := os.MkdirAll(filepath.Join(dir, ".nextdeploy", "assets", "isr-tag-map.json"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = writeISRTagMap(dir, []ISRRoute{{Path: "/a", Tags: nil, Revalidate: 1}})
		if err == nil || !strings.Contains(err.Error(), "write ") {
			t.Fatalf("err = %v, want write error", err)
		}
	})
}

func TestApplyNextConfigProjection(t *testing.T) {
	t.Parallel()

	var metadata NextCorePayload

	applyNextConfigProjection(&metadata, nil)

	if metadata.BasePath != "" || metadata.ImageConfig != nil {
		t.Fatalf("nil next config must not change the payload: %+v", metadata)
	}

	var nextConfig NextConfig

	nextConfig.BasePath = "/docs"
	nextConfig.AssetPrefix = "https://cdn.example.com"
	nextConfig.TrailingSlash = true
	nextConfig.SkipTrailingSlashRedirect = true
	nextConfig.I18n = &I18nConfig{Locales: []string{"en"}, DefaultLocale: "en", Domains: nil, LocaleDetection: false}

	var images ImageConfig

	images.Unoptimized = true
	nextConfig.Images = &images

	applyNextConfigProjection(&metadata, &nextConfig)

	if metadata.BasePath != "/docs" || metadata.AssetPrefix != "https://cdn.example.com" ||
		metadata.I18n != nextConfig.I18n || metadata.ImageConfig != nextConfig.Images ||
		!metadata.TrailingSlash || !metadata.SkipTrailingSlashRedirect {
		t.Errorf("projection incomplete: %+v", metadata)
	}
}

func pipelineTestInputs(t *testing.T) *metadataPayloadInputs {
	t.Helper()

	var (
		buildMeta  NextBuildMetadata
		routeInfo  RouteInfo
		images     ImageAssets
		nextConfig NextConfig
	)

	buildMeta.BuildID = "build-42"
	nextConfig.BasePath = "/base"

	return &metadataPayloadInputs{
		project: metadataProject{
			cfg:            fpConfig(),
			cwd:            t.TempDir(),
			nextConfig:     &nextConfig,
			features:       DetectFeatures(nil),
			packageManager: "pnpm",
		},
		buildMeta:        &buildMeta,
		routeInfo:        &routeInfo,
		imagesAssets:     &images,
		middlewareConfig: nil,
		proxyConfig:      nil,
		staticAssets:     nil,
		outputMode:       OutputModeStandalone,
		gitCommit:        "abc1234",
	}
}

func TestBuildMetadataPayload(t *testing.T) {
	isolatePipelineGit(t)
	t.Chdir(t.TempDir())

	metadata := buildMetadataPayload(pipelineTestInputs(t))

	if metadata.AppName != "exampleapp" || metadata.Config.AppName != "exampleapp" {
		t.Errorf("app name not projected: %+v", metadata)
	}

	if metadata.Domain != "example.com" || metadata.Config.Port != 3000 || metadata.Config.TargetType != "vps" {
		t.Errorf("config not projected: %+v", metadata.Config)
	}

	if metadata.NextBuildMetadata.BuildID != "build-42" || metadata.GitCommit != "abc1234" {
		t.Errorf("build data not projected: %+v", metadata)
	}

	if metadata.PackageManager != "pnpm" || metadata.OutputMode != OutputModeStandalone || metadata.DistDir != ".next" {
		t.Errorf("project data not projected: %+v", metadata)
	}

	if metadata.BasePath != "/base" {
		t.Errorf("next.config projection not applied: BasePath = %q", metadata.BasePath)
	}

	if metadata.GeneratedAt == "" {
		t.Error("GeneratedAt must be set")
	}

	if metadata.HealthPath != "" {
		t.Errorf("HealthPath = %q without deployment.health_path, want empty (the daemon probes /)", metadata.HealthPath)
	}
}

func TestBuildMetadataPayloadCarriesHealthPath(t *testing.T) {
	isolatePipelineGit(t)
	t.Chdir(t.TempDir())

	inputs := pipelineTestInputs(t)
	inputs.project.cfg.Deployment = &config.DeploymentConfig{
		BatchSize: 0, OnFailure: "", SharedCache: "", HealthPath: "/api/health",
	}

	if got := buildMetadataPayload(inputs).HealthPath; got != "/api/health" {
		t.Errorf("HealthPath = %q, want /api/health from deployment.health_path", got)
	}
}

// app.waf reaches the metadata the daemon renders Caddy from.
func TestBuildMetadataPayloadCarriesWAF(t *testing.T) {
	isolatePipelineGit(t)
	t.Chdir(t.TempDir())

	inputs := pipelineTestInputs(t)
	if got := buildMetadataPayload(inputs).Config.WAF; got != nil {
		t.Errorf("no app.waf: Config.WAF = %+v, want nil (detect)", got)
	}

	inputs.project.cfg.App.WAF = &config.WAFConfig{Mode: config.WAFModeBlock}
	if got := buildMetadataPayload(inputs).Config.WAF; got == nil || got.Mode != config.WAFModeBlock {
		t.Errorf("Config.WAF = %+v, want block", got)
	}
}

func TestValidateBuildState_GitChecks(t *testing.T) {
	dir := t.TempDir()
	commit := initPipelineGitRepo(t, dir)
	t.Chdir(dir)

	writeLockFile := func(lock BuildLock) {
		t.Helper()

		data, err := json.Marshal(lock)
		if err != nil {
			t.Fatal(err)
		}

		writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy", "build.lock"), string(data))
	}

	cfg := fpConfig()
	hash := ConfigFingerprint(cfg)

	// The lock file itself is untracked, so the tree is always dirty here.
	writeLockFile(BuildLock{GitCommit: commit, GitDirty: true, GeneratedAt: "", Metadata: "", ConfigHash: hash, DirtyHash: ""})

	err := ValidateBuildState(cfg)
	if err != nil {
		t.Fatalf("matching lock should be reusable, got %v", err)
	}

	writeLockFile(BuildLock{GitCommit: "0000000", GitDirty: true, GeneratedAt: "", Metadata: "", ConfigHash: hash, DirtyHash: ""})

	err = ValidateBuildState(cfg)
	if !errors.Is(err, errBuildLockCommitMismatch) {
		t.Fatalf("err = %v, want errBuildLockCommitMismatch", err)
	}

	if want := "git commit mismatch: expected 0000000, got " + commit; err.Error() != want {
		t.Errorf("error text = %q, want %q", err, want)
	}

	writeLockFile(BuildLock{GitCommit: commit, GitDirty: false, GeneratedAt: "", Metadata: "", ConfigHash: hash, DirtyHash: ""})

	err = ValidateBuildState(cfg)
	if !errors.Is(err, errBuildLockDirtyMismatch) {
		t.Fatalf("err = %v, want errBuildLockDirtyMismatch", err)
	}

	writeLockFile(BuildLock{GitCommit: commit, GitDirty: true, GeneratedAt: "", Metadata: "", ConfigHash: "stale", DirtyHash: ""})

	err = ValidateBuildState(cfg)
	if !errors.Is(err, errBuildConfigChanged) {
		t.Fatalf("err = %v, want errBuildConfigChanged", err)
	}
}

func TestValidateBuildState_LockProblems(t *testing.T) {
	isolatePipelineGit(t)

	dir := t.TempDir()
	t.Chdir(dir)

	err := ValidateBuildState(fpConfig())
	if err == nil || !strings.Contains(err.Error(), "failed to read build lock") {
		t.Fatalf("missing lock: err = %v", err)
	}

	writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy", "build.lock"), "{")

	err = ValidateBuildState(fpConfig())
	if err == nil || !strings.Contains(err.Error(), "failed to parse build lock") {
		t.Fatalf("bad lock: err = %v", err)
	}

	writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy", "build.lock"), "{}")

	err = ValidateBuildState(fpConfig())
	if err == nil || !strings.Contains(err.Error(), "failed to get current git commit") {
		t.Fatalf("not a repo: err = %v", err)
	}
}

func TestResolveReleaseCommit(t *testing.T) {
	dir := t.TempDir()
	commit := initPipelineGitRepo(t, dir)

	t.Chdir(dir)

	got, err := resolveReleaseCommit()
	if err != nil || got != commit {
		t.Fatalf("resolveReleaseCommit = (%q, %v), want %q", got, err, commit)
	}

	t.Chdir(t.TempDir())

	_, err = resolveReleaseCommit()
	if err == nil || !strings.Contains(err.Error(), "NextDeploy needs a git repository") {
		t.Fatalf("outside a repo: err = %v", err)
	}
}

func TestRunNextBuildForMetadata_UnsupportedPackageManager(t *testing.T) {
	t.Parallel()

	project := metadataProject{
		cfg:            nil,
		cwd:            t.TempDir(),
		nextConfig:     nil,
		features:       DetectFeatures(nil),
		packageManager: "unknown",
	}

	_, err := runNextBuildForMetadata(project)
	if !errors.Is(err, errUnsupportedPackageManager) {
		t.Fatalf("err = %v, want errUnsupportedPackageManager", err)
	}
}

func TestReuseExistingBuildMetadata(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	project := metadataProject{
		cfg:            nil,
		cwd:            dir,
		nextConfig:     nil,
		features:       DetectFeatures(nil),
		packageManager: "unknown",
	}

	// No BUILD_ID: falls back to a build, which fails fast on the package manager.
	_, err := reuseExistingBuildMetadata(project)
	if !errors.Is(err, errUnsupportedPackageManager) {
		t.Fatalf("fallback: err = %v, want errUnsupportedPackageManager", err)
	}

	writeAssetTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), "existing-build")

	buildMeta, err := reuseExistingBuildMetadata(project)
	if err != nil {
		t.Fatal(err)
	}

	if buildMeta.BuildID != "existing-build" {
		t.Errorf("BuildID = %q, want existing-build", buildMeta.BuildID)
	}
}

func TestCollectMetadataInputs_SourceError(t *testing.T) {
	t.Parallel()

	project := metadataProject{
		cfg:            nil,
		cwd:            t.TempDir(),
		nextConfig:     nil,
		features:       DetectFeatures(nil),
		packageManager: "npm",
	}

	_, err := collectMetadataInputs(project, func(metadataProject) (*NextBuildMetadata, error) {
		return nil, errPipelineTestBuildExploded
	})
	if !errors.Is(err, errPipelineTestBuildExploded) {
		t.Fatalf("err = %v, want %v", err, errPipelineTestBuildExploded)
	}
}

func TestCollectMetadataInputs_InterceptorError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	err := os.Mkdir(filepath.Join(dir, "middleware.ts"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	project := metadataProject{
		cfg:            nil,
		cwd:            dir,
		nextConfig:     nil,
		features:       DetectFeatures(nil),
		packageManager: "npm",
	}

	_, err = collectMetadataInputs(project, func(metadataProject) (*NextBuildMetadata, error) {
		var buildMeta NextBuildMetadata

		return &buildMeta, nil
	})
	if err == nil || !strings.Contains(err.Error(), "failed to read middleware.ts") {
		t.Fatalf("err = %v, want middleware read error", err)
	}
}

// writePipelineProject lays out a buildable-looking Next.js project with an
// existing build in dir.
func writePipelineProject(t *testing.T, dir string) {
	t.Helper()

	writeAssetTestFile(t, filepath.Join(dir, config.ConfigFile), pipelineTestConfigYAML)
	writeAssetTestFile(t, filepath.Join(dir, "package.json"),
		`{"name":"exampleapp","scripts":{"build":"next build"},"dependencies":{"next":"15.0.0"}}`)
	writeAssetTestFile(t, filepath.Join(dir, "package-lock.json"), "{}")
	writeAssetTestFile(t, filepath.Join(dir, "public", "logo.png"), "png")
	writeAssetTestFile(t, filepath.Join(dir, ".next", "BUILD_ID"), "build-77")
	writeAssetTestFile(t, filepath.Join(dir, ".next", "server", "app", "blog.html"), "<html></html>")
	// Real `next build` shape: no "tags" key in the manifest; the page's tags
	// are the x-next-cache-tags header in its .meta file.
	writeAssetTestFile(t, filepath.Join(dir, ".next", "server", "app", "blog.meta"),
		`{"headers":{"x-nextjs-stale-time":"300","x-nextjs-prerender":"1",`+
			`"x-next-cache-tags":"_N_T_/layout,_N_T_/blog/layout,_N_T_/blog/page,_N_T_/blog,posts"}}`)
	writeAssetTestFile(t, filepath.Join(dir, ".next", "prerender-manifest.json"),
		`{"version":4,"routes":{"/blog":{"routeType":"page","response":"complete","compute":"static",`+
			`"initialRevalidateSeconds":60,"initialExpireSeconds":31536000,"srcRoute":"/blog","dataRoute":"/blog.rsc"}},`+
			`"dynamicRoutes":{},"notFoundRoutes":[]}`)
}

func TestRefreshMetadata_EndToEnd(t *testing.T) {
	dir := t.TempDir()
	writePipelineProject(t, dir)
	commit := initPipelineGitRepo(t, dir)
	t.Chdir(dir)

	metadata, err := RefreshMetadata()
	if err != nil {
		t.Fatalf("RefreshMetadata: %v", err)
	}

	if metadata.AppName != "exampleapp" || metadata.GitCommit != commit || metadata.PackageManager != "npm" {
		t.Errorf("unexpected payload: app=%q commit=%q pm=%q", metadata.AppName, metadata.GitCommit, metadata.PackageManager)
	}

	if metadata.NextBuildMetadata.BuildID != "build-77" {
		t.Errorf("BuildID = %q", metadata.NextBuildMetadata.BuildID)
	}

	if metadata.RouteInfo.ISRRoutes["/blog"] != "blog.html" {
		t.Errorf("ISRRoutes = %v", metadata.RouteInfo.ISRRoutes)
	}

	for _, rel := range []string{
		MetadataFileName,
		BuildLockFileName,
		filepath.Join(AssetsOutputDir, "logo.png"),
		filepath.Join(AssetsOutputDir, "isr-tag-map.json"),
	} {
		_, statErr := os.Stat(filepath.Join(dir, rel))
		if statErr != nil {
			t.Errorf("expected %s to be written: %v", rel, statErr)
		}
	}

	err = ValidateBuildState(fpConfig())
	if err != nil {
		t.Errorf("a freshly written lock should validate: %v", err)
	}
}

func TestRunMetadataPipeline_Errors(t *testing.T) {
	isolatePipelineGit(t)

	t.Run("missing nextdeploy.yml", func(t *testing.T) {
		t.Chdir(t.TempDir())

		_, err := GenerateMetadata()
		if err == nil || !strings.Contains(err.Error(), "load nextdeploy config") {
			t.Fatalf("err = %v, want config load error", err)
		}
	})

	t.Run("missing package.json", func(t *testing.T) {
		dir := t.TempDir()
		writeAssetTestFile(t, filepath.Join(dir, config.ConfigFile), pipelineTestConfigYAML)
		t.Chdir(dir)

		_, err := RefreshMetadata()
		if err == nil {
			t.Fatal("expected package manager detection to fail")
		}
	})

	t.Run("not a git repository", func(t *testing.T) {
		dir := t.TempDir()
		writePipelineProject(t, dir)
		t.Chdir(dir)

		_, err := RefreshMetadata()
		if err == nil || !strings.Contains(err.Error(), "NextDeploy needs a git repository") {
			t.Fatalf("err = %v, want git error", err)
		}
	})

	t.Run("static asset copy fails", func(t *testing.T) {
		dir := t.TempDir()
		writePipelineProject(t, dir)
		// ReadBuildMetadata creates .nextdeploy; a file at .nextdeploy/assets blocks the copy.
		writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy", "assets"), "blocker")
		initPipelineGitRepo(t, dir)
		t.Chdir(dir)

		_, err := RefreshMetadata()
		if err == nil || !strings.Contains(err.Error(), "failed to copy static assets") {
			t.Fatalf("err = %v, want copy error", err)
		}
	})

	t.Run("build lock write fails", func(t *testing.T) {
		dir := t.TempDir()
		writePipelineProject(t, dir)
		writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy", "metadata.json", "blocker"), "x")
		initPipelineGitRepo(t, dir)
		t.Chdir(dir)

		_, err := RefreshMetadata()
		if err == nil || !strings.Contains(err.Error(), "failed to create build lock") {
			t.Fatalf("err = %v, want build lock error", err)
		}
	})
}
