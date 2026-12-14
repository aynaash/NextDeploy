package serverless

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

var (
	errFakeInit      = errors.New("init boom")
	errFakeStatic    = errors.New("static boom")
	errFakeCompute   = errors.New("compute boom")
	errFakeCache     = errors.New("cache boom")
	errFakeSecrets   = errors.New("secrets boom")
	errFakeRollback  = errors.New("rollback boom")
	errFakeResMap    = errors.New("resource map boom")
	errFakeSync      = errors.New("sync boom")
	errFakeProvision = errors.New("403 Forbidden")
)

// providerError is a raw provider error carrying arbitrary text.
type providerError string

func (e providerError) Error() string { return string(e) }

// fakeProvider is an in-memory Provider that records every call.
type fakeProvider struct {
	calls       []string
	initErr     error
	staticErr   error
	computeErr  error
	cacheErr    error
	secretsErr  error
	rollbackErr error
	resMapErr   error
	resMap      ServerlessResourceMap
	pushed      map[string]string
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{
		calls:       nil,
		initErr:     nil,
		staticErr:   nil,
		computeErr:  nil,
		cacheErr:    nil,
		secretsErr:  nil,
		rollbackErr: nil,
		resMapErr:   nil,
		resMap:      emptyResMap(),
		pushed:      nil,
	}
}

func (f *fakeProvider) Initialize(context.Context, *config.NextDeployConfig) error {
	f.record("Initialize")

	return f.initErr
}

func (f *fakeProvider) DeployStatic(
	context.Context, *packaging.PackageResult, *config.NextDeployConfig, *nextcore.NextCorePayload,
) error {
	f.record("DeployStatic")

	return f.staticErr
}

func (f *fakeProvider) GetSecrets(context.Context, string) (map[string]string, error) {
	f.record("GetSecrets")

	return f.pushed, nil
}

func (f *fakeProvider) SetSecret(context.Context, string, string, string) error {
	f.record("SetSecret")

	return nil
}

func (f *fakeProvider) UnsetSecret(context.Context, string, string) error {
	f.record("UnsetSecret")

	return nil
}

func (f *fakeProvider) UpdateSecrets(_ context.Context, _ string, secrets map[string]string) error {
	f.record("UpdateSecrets")
	f.pushed = secrets

	return f.secretsErr
}

func (f *fakeProvider) DeployCompute(
	context.Context, *packaging.PackageResult, *config.NextDeployConfig, *nextcore.NextCorePayload,
) error {
	f.record("DeployCompute")

	return f.computeErr
}

func (f *fakeProvider) InvalidateCache(context.Context, *config.NextDeployConfig) error {
	f.record("InvalidateCache")

	return f.cacheErr
}

func (f *fakeProvider) Rollback(context.Context, *config.NextDeployConfig, RollbackOptions) error {
	f.record("Rollback")

	return f.rollbackErr
}

func (f *fakeProvider) Destroy(context.Context, *config.NextDeployConfig) error {
	f.record("Destroy")

	return nil
}

func (f *fakeProvider) GetResourceMap(context.Context, *config.NextDeployConfig) (ServerlessResourceMap, error) {
	f.record("GetResourceMap")

	return f.resMap, f.resMapErr
}

func (f *fakeProvider) record(call string) { f.calls = append(f.calls, call) }

// capableProvider adds every optional capability Cloudflare implements.
type capableProvider struct {
	*fakeProvider

	canaryPercent int
	fullAssetSync bool
	syncErr       error
	provisionErr  error
	smokeURL      string
	smokePaths    []string
}

func newCapableProvider() *capableProvider {
	return &capableProvider{
		fakeProvider:  newFakeProvider(),
		canaryPercent: 0,
		fullAssetSync: false,
		syncErr:       nil,
		provisionErr:  nil,
		smokeURL:      "",
		smokePaths:    nil,
	}
}

func (c *capableProvider) SetCanaryPercent(percent int) { c.canaryPercent = percent }

func (c *capableProvider) SetFullAssetSync(full bool) { c.fullAssetSync = full }

func (c *capableProvider) SyncResourceState(context.Context, *config.NextDeployConfig) error {
	c.record("SyncResourceState")

	return c.syncErr
}

func (c *capableProvider) ProvisionResources(context.Context, *config.NextDeployConfig) error {
	c.record("ProvisionResources")

	return c.provisionErr
}

func (c *capableProvider) ResolveSmokeURL(*config.NextDeployConfig) string { return c.smokeURL }

func (c *capableProvider) SmokePaths() []string { return c.smokePaths }

func serverlessConfig(provider string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "demo"
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Provider = provider

	return cfg
}

func deployOpts(provision, verify bool, canary int) DeployOptions {
	return DeployOptions{Verbose: true, Provision: provision, Verify: verify, CanaryPercent: canary, FullAssetSync: false, Preflighted: nil, DryRun: false}
}

// setupProject makes the working directory a minimal built Next.js project in
// a temp dir and keeps every temp file the packager writes inside the test.
func setupProject(t *testing.T) *nextcore.NextCorePayload {
	t.Helper()

	clearDopplerEnv(t)
	t.Setenv("TMPDIR", t.TempDir())

	dir := t.TempDir()
	t.Chdir(dir)

	standalone := filepath.Join(dir, ".next", "standalone")

	err := os.MkdirAll(standalone, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	writeTestFile(t, filepath.Join(standalone, "server.js"), "// server")

	meta := new(nextcore.NextCorePayload)
	meta.DistDir = ".next"

	return meta
}

// hintCloudflarePermissions must turn a raw CF auth failure into actionable
// token-scope guidance, while passing non-auth errors through untouched. This
// is what makes a 403 during resource provisioning diagnosable.
func TestHintCloudflarePermissions(t *testing.T) {
	t.Parallel()

	cases := map[string]bool{ // error text -> should add the token-scope hint.
		"403 Forbidden": true,
		`{"code":10000,"message":"Authentication error"}`: true,
		"Authentication error":                            true,
		"connection refused":                              false,
		"bucket name is not valid":                        false,
	}
	for msg, wantHint := range cases {
		original := providerError(msg)
		got := hintCloudflarePermissions(original)

		if hasHint := strings.Contains(got.Error(), "api-tokens"); hasHint != wantHint {
			t.Errorf("hintCloudflarePermissions(%q): hint=%v, want %v", msg, hasHint, wantHint)
		}

		if !errors.Is(got, original) {
			t.Errorf("hintCloudflarePermissions(%q) must wrap the original error: %q", msg, got.Error())
		}
	}
}

func TestNew(t *testing.T) {
	t.Parallel()

	awsProvider, err := New(providerAWS, true)
	if err != nil || awsProvider == nil {
		t.Fatalf("New(aws) = %v, %v", awsProvider, err)
	}

	cfProvider, err := New(providerCloudflare, false)
	if err != nil || cfProvider == nil {
		t.Fatalf("New(cloudflare) = %v, %v", cfProvider, err)
	}

	_, err = New("gcp", false)
	if !errors.Is(err, errUnsupportedProvider) || !strings.Contains(err.Error(), "gcp (supported: aws, cloudflare)") {
		t.Errorf("New(gcp) error = %v", err)
	}
}

func TestValidateProviderConsistency(t *testing.T) {
	t.Parallel()

	withCloudProvider := func(serverlessProvider, cloudProvider string) *config.NextDeployConfig {
		cfg := serverlessConfig(serverlessProvider)
		cfg.CloudProvider = new(config.CloudProviderStruct)
		cfg.CloudProvider.Name = cloudProvider

		return cfg
	}

	tests := []struct {
		name    string
		cfg     *config.NextDeployConfig
		wantErr error
	}{
		{"nil config", nil, nil},
		{"no serverless block", new(config.NextDeployConfig), nil},
		{"missing provider", serverlessConfig(""), errProviderRequired},
		{"no CloudProvider", serverlessConfig(providerCloudflare), nil},
		{"empty CloudProvider name", withCloudProvider(providerCloudflare, ""), nil},
		{"matching", withCloudProvider(providerAWS, providerAWS), nil},
		{"mismatch", withCloudProvider(providerCloudflare, providerAWS), errProviderMismatch},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := validateProviderConsistency(testCase.cfg)
			if !errors.Is(err, testCase.wantErr) {
				t.Errorf("validateProviderConsistency = %v, want %v", err, testCase.wantErr)
			}
		})
	}

	want := `provider mismatch: CloudProvider.name="aws" but serverless.provider="cloudflare" — `

	err := validateProviderConsistency(withCloudProvider(providerCloudflare, providerAWS))
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("mismatch message changed: %v", err)
	}
}

func TestDeployEntryPoints_RejectBadConfig(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	err := Deploy(ctx, serverlessConfig(""), nil, false, false, false)
	if !errors.Is(err, errProviderRequired) {
		t.Errorf("Deploy: %v", err)
	}

	_, err = DeployWithResult(ctx, serverlessConfig("gcp"), nil, false, false, false)
	if !errors.Is(err, errUnsupportedProvider) {
		t.Errorf("DeployWithResult: %v", err)
	}

	_, err = DeployWithOptions(ctx, serverlessConfig("gcp"), nil, deployOpts(true, true, 0))
	if !errors.Is(err, errUnsupportedProvider) {
		t.Errorf("DeployWithOptions: %v", err)
	}
}

func TestProvisionResources(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := serverlessConfig(providerCloudflare)

	err := provisionResources(ctx, newFakeProvider(), cfg, testLogger())
	if err != nil {
		t.Errorf("a provider without provisioning must be a no-op: %v", err)
	}

	capable := newCapableProvider()

	err = provisionResources(ctx, capable, cfg, testLogger())
	if err != nil || !slices.Equal(capable.calls, []string{"ProvisionResources"}) {
		t.Errorf("provisionResources = %v, calls %v", err, capable.calls)
	}

	capable.provisionErr = errFakeProvision

	err = provisionResources(ctx, capable, cfg, testLogger())
	if !errors.Is(err, errFakeProvision) {
		t.Fatalf("want wrapped provisioning error, got %v", err)
	}

	for _, want := range []string{"--no-provision", "api-tokens"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("provisioning error missing %q: %v", want, err)
		}
	}
}

func TestPrepareProvider(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := serverlessConfig(providerCloudflare)

	t.Run("canary unsupported", func(t *testing.T) {
		t.Parallel()

		err := initProvider(ctx, newFakeProvider(), cfg, deployOpts(false, false, 10))
		if !errors.Is(err, errCanaryUnsupported) {
			t.Errorf("want errCanaryUnsupported, got %v", err)
		}
	})

	t.Run("full preparation", func(t *testing.T) {
		t.Parallel()

		capable := newCapableProvider()

		err := initProvider(ctx, capable, cfg, deployOpts(true, false, 25))
		if err != nil {
			t.Fatal(err)
		}

		err = prepareProvider(ctx, capable, cfg, deployOpts(true, false, 25), testLogger())
		if err != nil {
			t.Fatal(err)
		}

		if capable.canaryPercent != 25 {
			t.Errorf("canary percent = %d, want 25", capable.canaryPercent)
		}

		want := []string{"Initialize", "SyncResourceState", "ProvisionResources"}
		if !slices.Equal(capable.calls, want) {
			t.Errorf("calls = %v, want %v", capable.calls, want)
		}
	})

	t.Run("full asset sync reaches the provider", func(t *testing.T) {
		t.Parallel()

		capable := newCapableProvider()
		opts := deployOpts(false, false, 0)
		opts.FullAssetSync = true

		err := initProvider(ctx, capable, cfg, opts)
		if err != nil || !capable.fullAssetSync {
			t.Errorf("err=%v fullAssetSync=%v", err, capable.fullAssetSync)
		}
	})

	t.Run("provision disabled", func(t *testing.T) {
		t.Parallel()

		capable := newCapableProvider()

		err := prepareProvider(ctx, capable, cfg, deployOpts(false, false, 0), testLogger())
		if err != nil || slices.Contains(capable.calls, "ProvisionResources") {
			t.Errorf("err=%v calls=%v", err, capable.calls)
		}
	})

	t.Run("initialize error", func(t *testing.T) {
		t.Parallel()

		capable := newCapableProvider()
		capable.initErr = errFakeInit

		err := initProvider(ctx, capable, cfg, deployOpts(true, false, 0))
		if !errors.Is(err, errFakeInit) || !strings.Contains(err.Error(), "provider initialization failed") {
			t.Errorf("got %v", err)
		}
	})

	t.Run("sync error", func(t *testing.T) {
		t.Parallel()

		capable := newCapableProvider()
		capable.syncErr = errFakeSync

		err := prepareProvider(ctx, capable, cfg, deployOpts(true, false, 0), testLogger())
		if !errors.Is(err, errFakeSync) || slices.Contains(capable.calls, "ProvisionResources") {
			t.Errorf("err=%v calls=%v", err, capable.calls)
		}
	})
}

func TestPushSecrets(t *testing.T) {
	t.Run("loads and pushes .env", func(t *testing.T) {
		setupProject(t)
		writeTestFile(t, ".env", "API_KEY=abc123\n")

		provider := newFakeProvider()

		err := pushSecrets(context.Background(), provider, serverlessConfig(providerCloudflare), nil, testLogger())
		if err != nil {
			t.Fatal(err)
		}

		if provider.pushed["API_KEY"] != "abc123" {
			t.Errorf("pushed secrets = %v", provider.pushed)
		}
	})

	t.Run("declared secrets that fail to load abort", func(t *testing.T) {
		setupProject(t)

		cfg := serverlessConfig(providerCloudflare)
		cfg.Secrets.Files = []config.SecretFile{{Path: "missing.env", Secret: ""}}
		provider := newFakeProvider()

		err := pushSecrets(context.Background(), provider, cfg, nil, testLogger())
		if err == nil || !strings.Contains(err.Error(), "refusing to deploy") {
			t.Errorf("want refusal, got %v", err)
		}

		if slices.Contains(provider.calls, "UpdateSecrets") {
			t.Error("must not push an empty secret set")
		}
	})

	t.Run("provider error", func(t *testing.T) {
		setupProject(t)

		provider := newFakeProvider()
		provider.secretsErr = errFakeSecrets

		err := pushSecrets(context.Background(), provider, serverlessConfig(providerCloudflare), nil, testLogger())
		if !errors.Is(err, errFakeSecrets) {
			t.Errorf("got %v", err)
		}
	})
}

func TestDeployArtifacts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	timer := stepTimer{log: testLogger(), verbose: true}

	tests := []struct {
		name      string
		provider  string
		setup     func(*fakeProvider)
		wantErr   error
		wantCalls []string
	}{
		{
			"cloudflare invalidates cache", providerCloudflare, func(*fakeProvider) {}, nil,
			[]string{"DeployStatic", "DeployCompute", "InvalidateCache"},
		},
		{
			"aws skips orchestration-level invalidation", providerAWS, func(*fakeProvider) {}, nil,
			[]string{"DeployStatic", "DeployCompute"},
		},
		{
			"cache failure is not fatal", providerCloudflare, func(f *fakeProvider) { f.cacheErr = errFakeCache }, nil,
			[]string{"DeployStatic", "DeployCompute", "InvalidateCache"},
		},
		{
			"static failure stops", providerCloudflare, func(f *fakeProvider) { f.staticErr = errFakeStatic },
			errFakeStatic,
			[]string{"DeployStatic"},
		},
		{
			"compute failure stops", providerCloudflare, func(f *fakeProvider) { f.computeErr = errFakeCompute },
			errFakeCompute,
			[]string{"DeployStatic", "DeployCompute"},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			provider := newFakeProvider()
			testCase.setup(provider)

			err := deployArtifacts(ctx, provider, new(packaging.PackageResult),
				serverlessConfig(testCase.provider), nil, timer)
			if !errors.Is(err, testCase.wantErr) {
				t.Errorf("err = %v, want %v", err, testCase.wantErr)
			}

			if !slices.Equal(provider.calls, testCase.wantCalls) {
				t.Errorf("calls = %v, want %v", provider.calls, testCase.wantCalls)
			}
		})
	}
}

func TestStepTimer_QuietWhenNotVerbose(t *testing.T) {
	t.Parallel()

	// A nil logger would panic if done tried to log; quiet mode must not.
	stepTimer{log: nil, verbose: false}.done("%s", time.Now())
}

func TestRunSmokeVerify(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := serverlessConfig(providerCloudflare)

	t.Run("no resolver and no domain", func(t *testing.T) {
		t.Parallel()

		url, err := runSmokeVerify(ctx, newFakeProvider(), cfg, nil, true, testLogger())
		if err != nil || url != "" {
			t.Errorf("got %q, %v", url, err)
		}
	})

	t.Run("resolved URL is probed and returned", func(t *testing.T) {
		t.Parallel()

		capable := newCapableProvider()
		capable.smokeURL = statusServer(t, http.StatusOK).URL

		url, err := runSmokeVerify(ctx, capable, cfg, nil, true, testLogger())
		if err != nil || url != capable.smokeURL {
			t.Errorf("got %q, %v", url, err)
		}
	})

	t.Run("provider smoke paths are probed", func(t *testing.T) {
		t.Parallel()

		var probedMu sync.Mutex

		var probed []string

		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
			probedMu.Lock()

			probed = append(probed, req.Method+" "+req.URL.Path)
			probedMu.Unlock()
			writer.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(server.Close)

		capable := newCapableProvider()
		capable.smokeURL = server.URL
		capable.smokePaths = []string{"/admin/agent"}

		_, err := runSmokeVerify(ctx, capable, cfg, nil, true, testLogger())

		probedMu.Lock()
		defer probedMu.Unlock()

		if err != nil || !slices.Equal(probed, []string{"GET /", "GET /admin/agent"}) {
			t.Errorf("err=%v probed=%v", err, probed)
		}
	})

	t.Run("verify gates on failure", func(t *testing.T) {
		t.Parallel()

		capable := newCapableProvider()
		// An unbuildable URL fails on the first attempt, so the default
		// retry delay never kicks in.
		capable.smokeURL = "http://bad host/"

		_, err := runSmokeVerify(ctx, capable, cfg, nil, true, testLogger())
		if !errors.Is(err, errSmokeVerifyFailed) || !strings.Contains(err.Error(), "post-deploy smoke verify failed") {
			t.Errorf("got %v", err)
		}
	})
}

func TestLiveURLFor(t *testing.T) {
	t.Parallel()

	resMap := emptyResMap()
	resMap.WorkerURL = "https://w.workers.dev"

	if got := liveURLFor("", &resMap); got != resMap.WorkerURL {
		t.Errorf("worker URL fallback = %q", got)
	}

	resMap.CustomDomain = "https://app.example.com"
	if got := liveURLFor("", &resMap); got != "https://app.example.com" {
		t.Errorf("custom domain = %q", got)
	}

	if got := liveURLFor("https://smoke", &resMap); got != "https://smoke" {
		t.Errorf("smoke URL = %q", got)
	}
}

func TestReportDeployment(t *testing.T) {
	ctx := context.Background()
	cfg := serverlessConfig(providerCloudflare)

	t.Run("resource map error keeps smoke URL", func(t *testing.T) {
		t.Chdir(t.TempDir())

		provider := newFakeProvider()
		provider.resMapErr = errFakeResMap

		got := reportDeployment(ctx, provider, cfg, "https://smoke", testLogger())
		if *got != (DeployResult{WorkerName: "", WorkerURL: "", LiveURL: "https://smoke"}) {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("writes report and resolves endpoints", func(t *testing.T) {
		t.Chdir(t.TempDir())

		provider := newFakeProvider()
		provider.resMap.Provider = providerCloudflare
		provider.resMap.AppName = "demo"
		provider.resMap.WorkerName = "demo-production"
		provider.resMap.WorkerURL = "https://demo.workers.dev"
		provider.resMap.CustomDomain = "demo.example.com"

		got := reportDeployment(ctx, provider, cfg, "", testLogger())
		want := DeployResult{WorkerName: "demo-production", WorkerURL: "https://demo.workers.dev", LiveURL: "https://demo.example.com"}

		if *got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}

		_, err := os.Stat(filepath.Join(".nextdeploy", "reports", "demo-latest.html"))
		if err != nil {
			t.Errorf("report not written: %v", err)
		}
	})

	t.Run("report failure is not fatal", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeTestFile(t, ".nextdeploy", "not a directory")

		provider := newFakeProvider()
		provider.resMap.Provider = providerCloudflare
		provider.resMap.WorkerURL = "https://demo.workers.dev"

		got := reportDeployment(ctx, provider, cfg, "", testLogger())
		if got.LiveURL != "https://demo.workers.dev" {
			t.Errorf("got %+v", got)
		}
	})
}

func TestPackageProject(t *testing.T) {
	t.Run("packages a standalone build", func(t *testing.T) {
		meta := setupProject(t)

		for _, target := range []string{providerCloudflare, providerAWS, ""} {
			pkgResult, cleanup, err := packageProject(serverlessConfig(target), meta, testLogger())
			if err != nil {
				t.Fatalf("target %q: %v", target, err)
			}

			if pkgResult == nil {
				t.Fatalf("target %q: nil package result", target)
			}

			cleanup()
		}
	})

	t.Run("missing standalone dir", func(t *testing.T) {
		meta := setupProject(t)
		meta.DistDir = "does-not-exist"

		_, _, err := packageProject(serverlessConfig(providerCloudflare), meta, testLogger())
		if err == nil || !strings.Contains(err.Error(), "failed to initialize packager") {
			t.Errorf("got %v", err)
		}
	})
}

func TestDeployWithProvider_EndToEnd(t *testing.T) {
	meta := setupProject(t)

	capable := newCapableProvider()
	capable.smokeURL = statusServer(t, http.StatusOK).URL
	capable.resMap.Provider = providerCloudflare
	capable.resMap.AppName = "demo"
	capable.resMap.WorkerName = "demo-production"
	capable.resMap.WorkerURL = "https://demo.workers.dev"

	res, err := deployWithProvider(context.Background(), capable, serverlessConfig(providerCloudflare),
		meta, deployOpts(true, true, 10))
	if err != nil {
		t.Fatalf("deployWithProvider: %v", err)
	}

	want := DeployResult{WorkerName: "demo-production", WorkerURL: "https://demo.workers.dev", LiveURL: capable.smokeURL}
	if *res != want {
		t.Errorf("result = %+v, want %+v", res, want)
	}

	wantCalls := []string{
		"Initialize", "SyncResourceState", "ProvisionResources", "UpdateSecrets",
		"DeployStatic", "DeployCompute", "InvalidateCache", "GetResourceMap",
	}
	if !slices.Equal(capable.calls, wantCalls) {
		t.Errorf("calls = %v, want %v", capable.calls, wantCalls)
	}

	if capable.canaryPercent != 10 {
		t.Errorf("canary percent = %d", capable.canaryPercent)
	}
}

func TestDeployWithProvider_StopsAtFirstFailure(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(*capableProvider, *nextcore.NextCorePayload)
		wantText string
	}{
		{
			"initialize", func(c *capableProvider, _ *nextcore.NextCorePayload) { c.initErr = errFakeInit },
			"provider initialization failed",
		},
		{
			"sync state", func(c *capableProvider, _ *nextcore.NextCorePayload) { c.syncErr = errFakeSync },
			"synchronize provider state",
		},
		{
			"packaging", func(_ *capableProvider, meta *nextcore.NextCorePayload) { meta.DistDir = "missing" },
			"failed to initialize packager",
		},
		{
			"secrets", func(c *capableProvider, _ *nextcore.NextCorePayload) { c.secretsErr = errFakeSecrets },
			"failed to push secrets",
		},
		{
			"static", func(c *capableProvider, _ *nextcore.NextCorePayload) { c.staticErr = errFakeStatic },
			"failed to deploy static assets",
		},
		{
			"smoke", func(c *capableProvider, _ *nextcore.NextCorePayload) { c.smokeURL = "http://bad host/" },
			"post-deploy smoke verify failed",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			meta := setupProject(t)
			capable := newCapableProvider()
			testCase.setup(capable, meta)

			res, err := deployWithProvider(context.Background(), capable, serverlessConfig(providerCloudflare),
				meta, deployOpts(false, true, 0))
			if err == nil || !strings.Contains(err.Error(), testCase.wantText) || res != nil {
				t.Errorf("got %v, %v; want error containing %q", res, err, testCase.wantText)
			}

			if slices.Contains(capable.calls, "GetResourceMap") {
				t.Error("a failed deploy must not produce a report")
			}
		})
	}
}

func TestRollback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cfg := serverlessConfig(providerCloudflare)
	opts := RollbackOptions{Steps: 1, ToCommit: ""}

	err := Rollback(ctx, serverlessConfig("gcp"), opts)
	if !errors.Is(err, errUnsupportedProvider) {
		t.Errorf("Rollback(gcp) = %v", err)
	}

	tests := []struct {
		name    string
		setup   func(*fakeProvider)
		wantErr error
	}{
		{"success", func(*fakeProvider) {}, nil},
		{"initialize error", func(f *fakeProvider) { f.initErr = errFakeInit }, errFakeInit},
		{"rollback error", func(f *fakeProvider) { f.rollbackErr = errFakeRollback }, errFakeRollback},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			provider := newFakeProvider()
			testCase.setup(provider)

			gotErr := rollbackWithProvider(ctx, provider, cfg, opts)
			if !errors.Is(gotErr, testCase.wantErr) {
				t.Errorf("err = %v, want %v", gotErr, testCase.wantErr)
			}
		})
	}
}

func TestLoadLocalSecrets(t *testing.T) {
	setupProject(t)
	writeTestFile(t, ".env", "TOKEN=xyz\n")

	secrets, err := LoadLocalSecrets(t.Context(), serverlessConfig(providerCloudflare))
	if err != nil || secrets["TOKEN"] != "xyz" {
		t.Errorf("LoadLocalSecrets = %v, %v", secrets, err)
	}

	cfg := serverlessConfig(providerCloudflare)
	cfg.Secrets.Files = []config.SecretFile{{Path: "missing.env", Secret: ""}}

	_, err = LoadLocalSecrets(t.Context(), cfg)
	if err == nil || !strings.HasPrefix(err.Error(), "read secret sources: ") {
		t.Errorf("want wrapped error, got %v", err)
	}
}

func TestSecretSourcesPresent(t *testing.T) {
	setupProject(t)
	writeTestFile(t, ".env", "TOKEN=xyz\n")

	if !SecretSourcesPresent(serverlessConfig(providerCloudflare)) {
		t.Error("a project with a .env has a secret source")
	}
}

func TestLogPackageSplit(t *testing.T) {
	t.Parallel()

	pkgResult := new(packaging.PackageResult)
	pkgResult.LambdaZipSize = 3 * bytesPerMB

	logPackageSplit(testLogger(), providerCloudflare, pkgResult)
	logPackageSplit(testLogger(), providerAWS, pkgResult)
}
