package buildflow

// buildflow works on the current directory, so these tests t.Chdir into a
// temp project and are not parallel.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cachehandler"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextbuild"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

var (
	errFakeState    = errors.New("inputs changed")
	errFakeMetadata = errors.New("metadata failed")
	errFakeBuild    = errors.New("next build failed")
)

// fakeBuild records what buildflow asked of the outside world.
type fakeBuild struct {
	stateErr     error
	generated    nextcore.NextCorePayload
	generateErr  error
	refreshed    nextcore.NextCorePayload
	refreshErr   error
	buildErr     error
	builds       []nextbuild.Target
	refreshCalls int
	judged       []string
	judgeErr     error
	judgeWarn    []string
	// generateCalls counts metadata steps: each runs the build script.
	generateCalls int
	// onGenerate stands in for what that build leaves in .next.
	onGenerate func()
}

func (f *fakeBuild) deps() *deps {
	return &deps{
		validateBuildState: func(*config.NextDeployConfig) error { return f.stateErr },
		generateMetadata: func() (nextcore.NextCorePayload, error) {
			f.generateCalls++
			if f.onGenerate != nil && f.generateErr == nil {
				f.onGenerate()
			}

			return f.generated, f.generateErr
		},
		refreshMetadata: func() (nextcore.NextCorePayload, error) {
			f.refreshCalls++

			return f.refreshed, f.refreshErr
		},
		runNextBuild: func(_ context.Context, opts nextbuild.Opts) error {
			f.builds = append(f.builds, opts.Target)

			return f.buildErr
		},
		judgeNext: func(standaloneDir string) ([]string, error) {
			f.judged = append(f.judged, standaloneDir)

			return f.judgeWarn, f.judgeErr
		},
	}
}

func newFake() *fakeBuild {
	return &fakeBuild{
		stateErr:     errFakeState,
		generated:    payloadFor(nextcore.OutputModeStandalone),
		generateErr:  nil,
		refreshed:    payloadFor(nextcore.OutputModeStandalone),
		refreshErr:   nil,
		buildErr:     nil,
		builds:       nil,
		refreshCalls: 0,
		judged:       nil,
		judgeErr:     nil,
		judgeWarn:    nil,

		generateCalls: 0,
		onGenerate:    nil,
	}
}

func payloadFor(mode nextcore.OutputMode) nextcore.NextCorePayload {
	var payload nextcore.NextCorePayload

	payload.OutputMode = mode
	payload.DistDir = ".next"
	payload.ExportDir = "out"

	return payload
}

func testLogger() (*shared.Logger, *bytes.Buffer) {
	var buf bytes.Buffer

	return shared.New(&buf, "", 0, shared.LevelDebug), &buf
}

func vpsConfig() *config.NextDeployConfig {
	var cfg config.NextDeployConfig

	cfg.TargetType = targetVPS

	return &cfg
}

func serverlessConfig(provider, engine string) *config.NextDeployConfig {
	var (
		cfg        config.NextDeployConfig
		serverless config.ServerlessConfig
		cloudflare config.CloudflareConfig
	)

	serverless.Provider = provider
	cloudflare.Engine = engine
	serverless.Cloudflare = &cloudflare
	cfg.Serverless = &serverless

	return &cfg
}

// inTempProject moves the test into an empty project directory and clears
// the Cloudflare engine override so config decides, and the Server Actions
// key, so a key in the developer's environment never forces a rebuild.
func inTempProject(t *testing.T) {
	t.Helper()

	t.Chdir(t.TempDir())
	t.Setenv("NEXTDEPLOY_CF_ENGINE", "")
	t.Setenv("NEXT_SERVER_ACTIONS_ENCRYPTION_KEY", "")
}

func writeFile(t *testing.T, path, content string) {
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

func mkdir(t *testing.T, path string) {
	t.Helper()

	err := os.MkdirAll(path, 0o750)
	if err != nil {
		t.Fatal(err)
	}
}

// makeStandalone creates .next/standalone.
func makeStandalone(t *testing.T) {
	t.Helper()

	writeFile(t, ".next/standalone/server.js", "// server")
}

// makeTurbopackChunks adds Turbopack chunks to the project's
// .next/server/chunks, where nextcompile.IsTurbopackTree(".", "") looks.
func makeTurbopackChunks(t *testing.T) {
	t.Helper()

	writeFile(t, ".next/server/chunks/[turbopack]_runtime.js", "// chunk")
}

func opts(cfg *config.NextDeployConfig, log *shared.Logger) Opts {
	return Opts{ProjectDir: "", Cfg: cfg, Force: false, Log: log}
}

func TestRun_RequiresCfgAndLog(t *testing.T) {
	log, _ := testLogger()

	_, err := Run(context.Background(), Opts{ProjectDir: "", Cfg: nil, Force: false, Log: log})
	if !errors.Is(err, errCfgRequired) {
		t.Fatalf("err = %v, want errCfgRequired", err)
	}

	_, err = Run(context.Background(), Opts{ProjectDir: "", Cfg: vpsConfig(), Force: false, Log: nil})
	if !errors.Is(err, errLogRequired) {
		t.Fatalf("err = %v, want errLogRequired", err)
	}
}

func TestDefaultDeps_AreWired(t *testing.T) {
	dep := defaultDeps()
	if dep.validateBuildState == nil || dep.generateMetadata == nil || dep.refreshMetadata == nil ||
		dep.runNextBuild == nil {
		t.Fatal("defaultDeps left a dependency nil")
	}
}

func TestAnnounceProjectDir(t *testing.T) {
	inTempProject(t)

	err := announceProjectDir("")
	if err != nil {
		t.Fatalf("empty dir: %v", err)
	}

	err = announceProjectDir("/somewhere")
	if err != nil {
		t.Fatalf("set dir: %v", err)
	}
}

func TestSkipAllowed(t *testing.T) {
	inTempProject(t)

	log, _ := testLogger()
	forced := opts(vpsConfig(), log)
	forced.Force = true

	if skipAllowed(forced) {
		t.Error("Force must disable the incremental skip")
	}

	if !skipAllowed(opts(vpsConfig(), log)) {
		t.Error("VPS should allow the incremental skip")
	}

	legacy := opts(serverlessConfig(providerCloudflare, engineLegacy), log)
	if !skipAllowed(legacy) {
		t.Error("legacy engine without Turbopack output should allow the skip")
	}

	makeStandalone(t)
	makeTurbopackChunks(t)

	if skipAllowed(legacy) {
		t.Error("legacy engine on Turbopack output must rebuild")
	}

	if !skipAllowed(opts(serverlessConfig(providerCloudflare, "nextserver"), log)) {
		t.Error("nextserver engine on Turbopack output should allow the skip")
	}
}

func TestRun_IncrementalSkipRepackagesVPS(t *testing.T) {
	inTempProject(t)
	writeFile(t, metadataSource, `{"app_name":"demo"}`)
	writeFile(t, "out/index.html", "<html></html>")

	fake := newFake()
	fake.stateErr = nil
	fake.refreshed = payloadFor(nextcore.OutputModeExport)
	log, _ := testLogger()

	res, err := fake.deps().run(context.Background(), opts(vpsConfig(), log))
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if !res.Skipped || res.EffectiveTarget != targetVPS || res.ReleaseDir != "out" || res.TarballPath != tarballName {
		t.Fatalf("result = %+v", res)
	}

	if len(fake.builds) != 0 {
		t.Fatalf("next build ran %v on a skip", fake.builds)
	}

	_, statErr := os.Stat(filepath.Join("out", metadataFile))
	if statErr != nil {
		t.Fatalf("metadata.json not staged: %v", statErr)
	}

	_, statErr = os.Stat(tarballName)
	if statErr != nil {
		t.Fatalf("tarball not created: %v", statErr)
	}
}

func TestRun_IncrementalSkipServerlessNoArtifact(t *testing.T) {
	inTempProject(t)

	fake := newFake()
	fake.stateErr = nil
	log, _ := testLogger()

	res, err := fake.deps().run(context.Background(), opts(serverlessConfig("aws", ""), log))
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if !res.Skipped || res.EffectiveTarget != targetServerless || res.TarballPath != "" ||
		res.StandaloneDir != filepath.Join(".next", "standalone") {
		t.Fatalf("result = %+v", res)
	}
}

func TestRun_IncrementalSkipErrors(t *testing.T) {
	t.Run("refresh fails", func(t *testing.T) {
		inTempProject(t)

		fake := newFake()
		fake.stateErr = nil
		fake.refreshErr = errFakeMetadata
		log, _ := testLogger()

		_, err := fake.deps().run(context.Background(), opts(vpsConfig(), log))
		if !errors.Is(err, errFakeMetadata) || !strings.Contains(err.Error(), "incremental skip") {
			t.Fatalf("err = %v, want wrapped errFakeMetadata", err)
		}
	})

	t.Run("repackage fails", func(t *testing.T) {
		inTempProject(t)
		mkdir(t, metadataSource) // A directory is not a regular file, so the copy fails.

		fake := newFake()
		fake.stateErr = nil
		fake.refreshed = payloadFor(nextcore.OutputModeDefault)
		log, _ := testLogger()

		_, err := fake.deps().run(context.Background(), opts(vpsConfig(), log))
		if err == nil || !strings.Contains(err.Error(), "repackage on incremental skip") {
			t.Fatalf("err = %v, want a repackage error", err)
		}
	})
}

func TestRun_FullBuildErrors(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(fake *fakeBuild)
		cfg     *config.NextDeployConfig
		wantErr error
	}{
		{
			name:    "generate metadata fails",
			mutate:  func(fake *fakeBuild) { fake.generateErr = errFakeMetadata },
			cfg:     vpsConfig(),
			wantErr: errFakeMetadata,
		},
		{
			name:    "validation fails",
			mutate:  func(fake *fakeBuild) { fake.generated = payloadFor(nextcore.OutputModeDefault) },
			cfg:     serverlessConfig("aws", ""),
			wantErr: errServerlessNeedsStandalone,
		},
		{
			name:    "next build fails",
			mutate:  func(fake *fakeBuild) { fake.buildErr = errFakeBuild },
			cfg:     vpsConfig(),
			wantErr: errFakeBuild,
		},
		{
			name:    "refresh after build fails",
			mutate:  func(fake *fakeBuild) { fake.refreshErr = errFakeMetadata },
			cfg:     vpsConfig(),
			wantErr: errFakeMetadata,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			inTempProject(t)

			fake := newFake()
			testCase.mutate(fake)

			log, _ := testLogger()

			_, err := fake.deps().run(context.Background(), opts(testCase.cfg, log))
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}
}

func TestRun_FullBuildVPSStandalone(t *testing.T) {
	inTempProject(t)
	writeFile(t, metadataSource, `{"app_name":"demo"}`)
	writeFile(t, "public/robots.txt", "User-agent: *")
	writeFile(t, ".next/static/chunk.js", "// static")

	fake := newFake()
	log, buf := testLogger()

	res, err := fake.deps().run(context.Background(), opts(vpsConfig(), log))
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	if res.Skipped || len(fake.builds) != 1 || fake.builds[0] != nextbuild.TargetVPS || fake.refreshCalls != 1 {
		t.Fatalf("skipped=%v builds=%v refreshes=%d", res.Skipped, fake.builds, fake.refreshCalls)
	}

	release := filepath.Join(".next", "standalone")
	for _, want := range []string{
		filepath.Join(release, "public", "robots.txt"),
		filepath.Join(release, ".next", "static", "chunk.js"),
		filepath.Join(release, metadataFile),
		tarballName,
	} {
		_, statErr := os.Stat(want)
		if statErr != nil {
			t.Errorf("missing %s: %v", want, statErr)
		}
	}

	if !strings.Contains(buf.String(), "Bundle audit") {
		t.Errorf("standalone build was not audited; log:\n%s", buf.String())
	}
}

func TestRun_FullBuildVPSArtifactError(t *testing.T) {
	inTempProject(t)
	mkdir(t, metadataSource)

	fake := newFake()
	fake.generated = payloadFor(nextcore.OutputModeDefault)
	fake.refreshed = fake.generated
	log, _ := testLogger()

	_, err := fake.deps().run(context.Background(), opts(vpsConfig(), log))
	if err == nil || !strings.Contains(err.Error(), "copy metadata.json") {
		t.Fatalf("err = %v, want a metadata copy error", err)
	}
}

func TestEnsureNextBuild(t *testing.T) {
	cases := []struct {
		name       string
		cfg        *config.NextDeployConfig
		target     string
		standalone bool
		turbopack  bool
		wantBuild  []nextbuild.Target
	}{
		{"vps without build", vpsConfig(), targetVPS, false, false, []nextbuild.Target{nextbuild.TargetVPS}},
		{"vps with build", vpsConfig(), targetVPS, true, false, nil},
		{
			"aws without build", serverlessConfig("aws", ""), targetServerless, false, false,
			[]nextbuild.Target{nextbuild.TargetAWSLambda},
		},
		{
			"cloudflare legacy without build", serverlessConfig(providerCloudflare, engineLegacy), targetServerless,
			false, false,
			[]nextbuild.Target{nextbuild.TargetCloudflareWorker},
		},
		{
			"cloudflare legacy on webpack", serverlessConfig(providerCloudflare, engineLegacy), targetServerless,
			true, false, nil,
		},
		{
			"cloudflare legacy on turbopack", serverlessConfig(providerCloudflare, engineLegacy), targetServerless,
			true, true,
			[]nextbuild.Target{nextbuild.TargetCloudflareWorker},
		},
		{
			"cloudflare nextserver without build", serverlessConfig(providerCloudflare, "nextserver"),
			targetServerless, false, false,
			[]nextbuild.Target{nextbuild.TargetGeneric},
		},
		{
			"cloudflare nextserver on turbopack", serverlessConfig(providerCloudflare, "nextserver"),
			targetServerless, true, true, nil,
		},
		{
			"cloudflare nextserver on webpack", serverlessConfig(providerCloudflare, "nextserver"),
			targetServerless, true, false, nil,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			inTempProject(t)

			if testCase.standalone {
				makeStandalone(t)
			}

			if testCase.turbopack {
				makeTurbopackChunks(t)
			}

			fake := newFake()
			log, _ := testLogger()
			dep := fake.deps()

			rebuilt, err := dep.ensureNextBuild(context.Background(), testCase.target, nextcore.OutputModeStandalone, "",
				testCase.cfg, log)
			if err != nil {
				t.Fatalf("ensureNextBuild: %v", err)
			}

			if rebuilt != (len(testCase.wantBuild) > 0) {
				t.Fatalf("rebuilt = %v, want %v", rebuilt, len(testCase.wantBuild) > 0)
			}

			if len(fake.builds) != len(testCase.wantBuild) ||
				(len(fake.builds) == 1 && fake.builds[0] != testCase.wantBuild[0]) {
				t.Fatalf("builds = %v, want %v", fake.builds, testCase.wantBuild)
			}
		})
	}
}

func TestValidateForTarget(t *testing.T) {
	withFeatures := func(mode nextcore.OutputMode, features nextcore.DetectedFeatures, isr bool) *nextcore.NextCorePayload {
		payload := payloadFor(mode)
		payload.DetectedFeatures = &features

		if isr {
			payload.RouteInfo.ISRRoutes = map[string]string{"/blog": "blog.html"}
		}

		return &payload
	}

	var (
		none    nextcore.DetectedFeatures
		actions nextcore.DetectedFeatures
		stripe  nextcore.DetectedFeatures
	)

	actions.HasServerActions = true
	stripe.HasStripe = true

	standalone := payloadFor(nextcore.OutputModeStandalone)

	cases := []struct {
		name     string
		target   string
		payload  *nextcore.NextCorePayload
		wantErr  error
		wantWarn string
	}{
		{
			"serverless needs standalone", targetServerless, withFeatures(nextcore.OutputModeExport, none, false),
			errServerlessNeedsStandalone, "",
		},
		{"vps standalone warns", targetVPS, &standalone, nil, "Targeting 'vps' with 'output: standalone'"},
		{
			"server actions on export", targetVPS, withFeatures(nextcore.OutputModeExport, actions, false),
			errServerActionsOnExport, "",
		},
		{
			"isr without cdn", targetServerless, withFeatures(nextcore.OutputModeStandalone, none, true), nil,
			"ISR routes detected",
		},
		{
			"stripe without key", targetServerless, withFeatures(nextcore.OutputModeStandalone, stripe, false), nil,
			"STRIPE_SECRET_KEY is not set",
		},
		{"serverless without features", targetServerless, &standalone, nil, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("STRIPE_SECRET_KEY", "")

			log, buf := testLogger()

			err := validateForTarget(testCase.target, testCase.payload, vpsConfig(), log)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if testCase.wantWarn == "" && strings.Contains(buf.String(), "WARN") {
				t.Fatalf("unexpected warning:\n%s", buf.String())
			}

			if !strings.Contains(buf.String(), testCase.wantWarn) {
				t.Fatalf("log missing %q:\n%s", testCase.wantWarn, buf.String())
			}
		})
	}
}

func TestValidateForTarget_StripeKeySet(t *testing.T) {
	t.Setenv("STRIPE_SECRET_KEY", "sk_test")

	var stripe nextcore.DetectedFeatures

	stripe.HasStripe = true
	payload := payloadFor(nextcore.OutputModeStandalone)
	payload.DetectedFeatures = &stripe
	log, buf := testLogger()

	err := validateForTarget(targetServerless, &payload, vpsConfig(), log)
	if err != nil || strings.Contains(buf.String(), "STRIPE") {
		t.Fatalf("err=%v log=%s", err, buf.String())
	}
}

func TestWarnBundleSize(t *testing.T) {
	cases := map[float64]string{
		10:  "",
		201: "approaching AWS Lambda's 250MB limit",
		251: "exceeds AWS Lambda's 250MB limit",
	}
	for size, want := range cases {
		log, buf := testLogger()
		warnBundleSize(size, log)

		if want == "" && buf.Len() != 0 {
			t.Errorf("size %.0f: unexpected log %q", size, buf.String())
		}

		if !strings.Contains(buf.String(), want) {
			t.Errorf("size %.0f: log %q missing %q", size, buf.String(), want)
		}
	}
}

func TestAuditBundle_SkipsNonStandaloneAndMissingTree(t *testing.T) {
	inTempProject(t)

	log, buf := testLogger()
	payload := payloadFor(nextcore.OutputModeExport)
	auditBundle(&payload, ".next/standalone", log)

	payload = payloadFor(nextcore.OutputModeStandalone)
	auditBundle(&payload, "does-not-exist", log)

	if buf.Len() != 0 {
		t.Fatalf("unexpected audit output: %s", buf.String())
	}
}

func TestAuditBundle_ReportsTopOffender(t *testing.T) {
	inTempProject(t)
	writeFile(t, ".next/standalone/node_modules/left-pad/index.js", strings.Repeat("x", 2048))

	log, buf := testLogger()
	payload := payloadFor(nextcore.OutputModeStandalone)
	auditBundle(&payload, ".next/standalone", log)

	if !strings.Contains(buf.String(), "Top offender: left-pad") {
		t.Fatalf("log missing top offender:\n%s", buf.String())
	}
}

func TestNextbuildTargetFor(t *testing.T) {
	cases := map[string]nextbuild.Target{
		targetVPS:        nextbuild.TargetVPS,
		targetServerless: nextbuild.TargetAWSLambda,
		"":               nextbuild.TargetGeneric,
	}
	for target, want := range cases {
		if got := nextbuildTargetFor(target); got != want {
			t.Errorf("nextbuildTargetFor(%q) = %v, want %v", target, got, want)
		}
	}
}

func TestRequiresLegacyWebpackRebuild(t *testing.T) {
	t.Setenv("NEXTDEPLOY_CF_ENGINE", "")

	cases := []struct {
		name string
		cfg  *config.NextDeployConfig
		want bool
	}{
		{"nil config", nil, false},
		{"vps", vpsConfig(), false},
		{"aws", serverlessConfig("aws", engineLegacy), false},
		{"cloudflare legacy", serverlessConfig(providerCloudflare, engineLegacy), true},
		{"cloudflare nextserver", serverlessConfig(providerCloudflare, "nextserver"), false},
	}
	for _, testCase := range cases {
		if got := requiresLegacyWebpackRebuild(testCase.cfg); got != testCase.want {
			t.Errorf("%s: got %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestStageRelease(t *testing.T) {
	t.Run("default mode releases the project root", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, metadataSource, "{}")

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeDefault)

		dir, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err != nil || dir != projectRoot {
			t.Fatalf("stageRelease = %q, %v", dir, err)
		}

		_, statErr := os.Stat(metadataFile)
		if statErr != nil {
			t.Fatalf("metadata.json not copied to root: %v", statErr)
		}
	})

	t.Run("standalone without public dir", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, metadataSource, "{}")

		log, buf := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		dir, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err != nil || dir != filepath.Join(".next", "standalone") {
			t.Fatalf("stageRelease = %q, %v", dir, err)
		}

		if strings.Contains(buf.String(), "Copying public/") {
			t.Fatal("copied a public/ that does not exist")
		}
	})

	t.Run("standalone metadata copy fails", func(t *testing.T) {
		inTempProject(t)
		mkdir(t, metadataSource)

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err == nil || !strings.Contains(err.Error(), "copy metadata.json") {
			t.Fatalf("err = %v, want a metadata copy error", err)
		}
	})

	t.Run("standalone static copy fails", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, ".next/static/a.js", "x")
		// A file where the static destination directory must go.
		writeFile(t, ".next/standalone/.next", "not a dir")

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err == nil || !strings.Contains(err.Error(), "copy .next/static/") {
			t.Fatalf("err = %v, want a static copy error", err)
		}
	})

	t.Run("standalone nested app gets public, static and a root server.js", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, metadataSource, "{}")
		writeFile(t, "public/a.txt", "x")
		writeFile(t, ".next/static/a.js", "x")
		// A lockfile above the project made Next nest the app at standalone/frontend.
		writeFile(t, ".next/required-server-files.json", `{"relativeAppDir":"frontend"}`)
		writeFile(t, ".next/standalone/frontend/server.js", "")

		log, buf := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		dir, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err != nil || dir != filepath.Join(".next", "standalone") {
			t.Fatalf("stageRelease = %q, %v", dir, err)
		}

		for _, want := range []string{
			".next/standalone/frontend/public/a.txt",
			".next/standalone/frontend/.next/static/a.js",
			".next/standalone/server.js",
			".next/standalone/metadata.json",
		} {
			_, statErr := os.Stat(want)
			if statErr != nil {
				t.Errorf("missing %s: %v", want, statErr)
			}
		}

		if !strings.Contains(buf.String(), "standalone/frontend") {
			t.Fatalf("log does not explain the nested layout: %s", buf.String())
		}
	})

	t.Run("standalone with an invalid nested layout fails", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, ".next/required-server-files.json", `{"relativeAppDir":"../outside"}`)

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err == nil || !strings.Contains(err.Error(), "locate app in standalone output") {
			t.Fatalf("err = %v, want a layout error", err)
		}
	})

	t.Run("standalone root server.js cannot be written", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, ".next/static/a.js", "x")
		writeFile(t, ".next/required-server-files.json", `{"relativeAppDir":"frontend"}`)
		writeFile(t, ".next/standalone/frontend/server.js", "")
		// A directory where the root shim file must go.
		mkdir(t, ".next/standalone/server.js")

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err == nil || !strings.Contains(err.Error(), "server.js") {
			t.Fatalf("err = %v, want a shim write error", err)
		}
	})

	t.Run("standalone public copy fails", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, "public/a.txt", "x")
		writeFile(t, ".next/standalone/public", "not a dir")

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
		if err == nil || !strings.Contains(err.Error(), "copy public/") {
			t.Fatalf("err = %v, want a public copy error", err)
		}
	})
}

func TestStageReleaseSharedCache(t *testing.T) {
	const serverJS = "const path = require('path')\nrequire('next')\nstartServer()\n"

	redis := releaseOpts{sharedCache: true, namespace: "shop"}
	off := releaseOpts{sharedCache: false, namespace: "shop"}

	t.Run("redis wires the handler into server.js, and turning it off takes it out", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, metadataSource, "{}")
		writeFile(t, ".next/standalone/server.js", serverJS)

		log, buf := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, redis, log)
		if err != nil {
			t.Fatal(err)
		}

		if !cachehandler.IsWired(".next/standalone") || !strings.Contains(buf.String(), "Shared cache:") {
			t.Fatalf("server.js not wired; log: %s", buf.String())
		}

		_, err = stageRelease(&payload, off, log)
		if err != nil {
			t.Fatal(err)
		}

		raw, err := os.ReadFile(".next/standalone/server.js")
		if err != nil || string(raw) != serverJS {
			t.Fatalf("server.js after shared_cache was turned off = %q, %v", raw, err)
		}

		_, statErr := os.Stat(filepath.Join(".next", "standalone", cachehandler.FileName))
		if !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("handler file left in the release: %v", statErr)
		}
	})

	t.Run("a nested app is wired where its own server.js is", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, metadataSource, "{}")
		writeFile(t, ".next/required-server-files.json", `{"relativeAppDir":"frontend"}`)
		writeFile(t, ".next/standalone/frontend/server.js", serverJS)

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, redis, log)
		if err != nil {
			t.Fatal(err)
		}

		if !cachehandler.IsWired(".next/standalone/frontend") {
			t.Fatal("nested server.js not wired")
		}
	})

	t.Run("a server.js without Next's require line fails the build", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, metadataSource, "{}")
		writeFile(t, ".next/standalone/server.js", "require('./custom')\n")

		log, _ := testLogger()
		payload := payloadFor(nextcore.OutputModeStandalone)

		_, err := stageRelease(&payload, redis, log)
		if !errors.Is(err, cachehandler.ErrNoNextAnchor) || !strings.Contains(err.Error(), "shared_cache: redis") {
			t.Fatalf("err = %v, want ErrNoNextAnchor naming the setting", err)
		}
	})

	t.Run("default output mode warns that it cannot share the cache", func(t *testing.T) {
		inTempProject(t)
		writeFile(t, metadataSource, "{}")

		log, buf := testLogger()
		payload := payloadFor(nextcore.OutputModeDefault)

		_, err := stageRelease(&payload, redis, log)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(buf.String(), "CACHE_NEEDS_STANDALONE") {
			t.Fatalf("no warning about the output mode: %s", buf.String())
		}
	})
}

func TestReleaseOptsFor(t *testing.T) {
	t.Parallel()

	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "shop"

	if got := releaseOptsFor(cfg); got.sharedCache || got.namespace != "shop" {
		t.Errorf("no deployment block: %+v", got)
	}

	cfg.Deployment = &config.DeploymentConfig{
		BatchSize: 0, OnFailure: "", SharedCache: config.SharedCacheRedis, HealthPath: "",
	}

	if got := releaseOptsFor(cfg); !got.sharedCache {
		t.Errorf("shared_cache redis: %+v", got)
	}
}

func TestBuildVPSArtifact_TarballError(t *testing.T) {
	inTempProject(t)
	writeFile(t, metadataSource, "{}")
	mkdir(t, tarballName) // A directory where the tarball file must be created.

	log, _ := testLogger()
	payload := payloadFor(nextcore.OutputModeExport)

	_, _, err := buildVPSArtifact(&payload, releaseOpts{sharedCache: false, namespace: ""}, log)
	if err == nil || !strings.Contains(err.Error(), "create tarball") {
		t.Fatalf("err = %v, want a tarball error", err)
	}
}

func TestWriteRootServerShimLoadsNestedServer(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	app := nextcore.StandaloneApp{
		Root:          root,
		Subdir:        "frontend",
		Dir:           filepath.Join(root, "frontend"),
		WorkspaceRoot: "",
	}

	err := writeRootServerShim(app)
	if err != nil {
		t.Fatal(err)
	}

	release, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := release.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	data, err := release.ReadFile("server.js")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(data), `require("./frontend/server.js")`) {
		t.Fatalf("shim = %q, want it to require the nested server.js", data)
	}
}

func TestWriteRootServerShimSkipsFlatApp(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	err := writeRootServerShim(nextcore.StandaloneApp{Root: root, Subdir: "", Dir: root, WorkspaceRoot: ""})
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(filepath.Join(root, "server.js"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("flat app got a shim: %v", err)
	}
}
