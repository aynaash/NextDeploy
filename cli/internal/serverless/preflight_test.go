package serverless

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

var (
	errFakeSecretSet   = errors.New("upload would delete live secrets")
	errFakePermissions = errors.New("token lacks D1 Edit")
)

// permissionCheckingProvider also checks its token's permissions.
type permissionCheckingProvider struct {
	*checkingProvider

	permErr error
}

func (c *permissionCheckingProvider) CheckPermissions(_ context.Context, _ *config.NextDeployConfig) error {
	c.record("CheckPermissions")

	return c.permErr
}

// checkingProvider is a capable provider that also checks the secret set.
type checkingProvider struct {
	*capableProvider

	checked  map[string]string
	checkErr error
}

func (c *checkingProvider) CheckSecretSet(_ context.Context, _ *config.NextDeployConfig, secrets map[string]string) error {
	c.record("CheckSecretSet")
	c.checked = secrets

	return c.checkErr
}

func newCheckingProvider() *checkingProvider {
	return &checkingProvider{capableProvider: newCapableProvider(), checked: nil, checkErr: nil}
}

func TestPreflightProvider(t *testing.T) {
	t.Run("initializes, loads secrets, checks them", func(t *testing.T) {
		setupProject(t)

		provider := newCheckingProvider()

		pre, err := preflightProvider(context.Background(), provider, serverlessConfig(providerCloudflare),
			deployOpts(true, false, 0))
		if err != nil {
			t.Fatalf("preflightProvider: %v", err)
		}

		if !slices.Equal(provider.calls, []string{"Initialize", "CheckSecretSet"}) {
			t.Errorf("calls = %v", provider.calls)
		}

		if pre.provider != provider || pre.secrets == nil || provider.checked == nil {
			t.Errorf("preflight result = %+v, checked = %v", pre, provider.checked)
		}
	})

	t.Run("a bad credential stops it", func(t *testing.T) {
		setupProject(t)

		provider := newCheckingProvider()
		provider.initErr = errFakeInit

		_, err := preflightProvider(context.Background(), provider, serverlessConfig(providerCloudflare),
			deployOpts(true, false, 0))
		if !errors.Is(err, errFakeInit) || slices.Contains(provider.calls, "CheckSecretSet") {
			t.Fatalf("err = %v, calls = %v", err, provider.calls)
		}
	})

	t.Run("a refused secret set stops it", func(t *testing.T) {
		setupProject(t)

		provider := newCheckingProvider()
		provider.checkErr = errFakeSecretSet

		_, err := preflightProvider(context.Background(), provider, serverlessConfig(providerCloudflare),
			deployOpts(true, false, 0))
		if !errors.Is(err, errFakeSecretSet) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("checks permissions after login, before the secrets", func(t *testing.T) {
		setupProject(t)

		provider := &permissionCheckingProvider{checkingProvider: newCheckingProvider(), permErr: nil}

		_, err := preflightProvider(context.Background(), provider, serverlessConfig(providerCloudflare),
			deployOpts(true, false, 0))
		if err != nil || !slices.Equal(provider.calls, []string{"Initialize", "CheckPermissions", "CheckSecretSet"}) {
			t.Fatalf("err = %v, calls = %v", err, provider.calls)
		}
	})

	t.Run("a missing permission stops it", func(t *testing.T) {
		setupProject(t)

		provider := &permissionCheckingProvider{checkingProvider: newCheckingProvider(), permErr: errFakePermissions}

		_, err := preflightProvider(context.Background(), provider, serverlessConfig(providerCloudflare),
			deployOpts(true, false, 0))
		if !errors.Is(err, errFakePermissions) || slices.Contains(provider.calls, "CheckSecretSet") {
			t.Fatalf("err = %v, calls = %v", err, provider.calls)
		}
	})

	t.Run("providers without a secret check still pass", func(t *testing.T) {
		setupProject(t)

		provider := newCapableProvider()

		_, err := preflightProvider(context.Background(), provider, serverlessConfig(providerCloudflare),
			deployOpts(true, false, 0))
		if err != nil || !slices.Equal(provider.calls, []string{"Initialize"}) {
			t.Fatalf("err = %v, calls = %v", err, provider.calls)
		}
	})
}

// A preflighted deploy reuses the provider and the secrets: no second
// Initialize, and the preloaded set is what gets pushed.
func TestDeployWithOptions_ReusesPreflight(t *testing.T) {
	meta := setupProject(t)

	provider := newCapableProvider()
	provider.resMap.Provider = providerCloudflare
	provider.resMap.WorkerURL = "https://demo.workers.dev"

	opts := deployOpts(true, false, 0)
	opts.Preflighted = &Preflighted{provider: provider, secrets: map[string]string{"FROM_PREFLIGHT": "x"}, dryRun: false}

	_, err := DeployWithOptions(context.Background(), serverlessConfig(providerCloudflare), meta, opts)
	if err != nil {
		t.Fatalf("DeployWithOptions: %v", err)
	}

	if slices.Contains(provider.calls, "Initialize") {
		t.Errorf("a preflighted deploy must not initialize again: %v", provider.calls)
	}

	if provider.pushed["FROM_PREFLIGHT"] != "x" {
		t.Errorf("pushed secrets = %v, want the preflight's set", provider.pushed)
	}
}

func TestPreflightProvider_SecretsThatFailToLoad(t *testing.T) {
	setupProject(t)

	cfg := serverlessConfig(providerCloudflare)
	cfg.Secrets.Files = []config.SecretFile{{Path: "missing.env", Secret: ""}}
	provider := newCheckingProvider()

	_, err := preflightProvider(context.Background(), provider, cfg, deployOpts(true, false, 0))
	if err == nil || !strings.Contains(err.Error(), "refusing to deploy") {
		t.Fatalf("err = %v", err)
	}

	if slices.Contains(provider.calls, "CheckSecretSet") {
		t.Errorf("secrets that failed to load must not reach the check: %v", provider.calls)
	}
}

func TestPreflight_RequiresProvider(t *testing.T) {
	_, err := Preflight(context.Background(), serverlessConfig(""), deployOpts(true, false, 0))
	if !errors.Is(err, errProviderRequired) {
		t.Fatalf("err = %v, want errProviderRequired", err)
	}
}

func TestPreflight_RejectsBadProvider(t *testing.T) {
	cfg := serverlessConfig("nope")

	pre, err := Preflight(context.Background(), cfg, deployOpts(true, false, 0))
	if err == nil || pre != nil {
		t.Fatal("an unknown provider must fail the preflight")
	}
}
