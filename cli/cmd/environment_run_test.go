package cmd

import (
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestEnvApplyOverrideCopiesEveryField(t *testing.T) {
	cfg := new(config.NextDeployConfig)
	cloudflare := new(config.CloudflareConfig)

	workersDev, previewURLs := true, false
	override := new(config.CFEnvironmentOverride)
	override.Domain = "staging.example.com"
	override.CustomDomains = []config.CFCustomDomain{{Hostname: "staging.example.com", ZoneID: "", ZoneName: ""}}
	override.Routes = []config.CFRoute{{Pattern: "staging.example.com/*", Zone: ""}}
	override.WorkersDev = &workersDev
	override.PreviewURLs = &previewURLs
	override.Placement = &config.CFPlacement{Mode: "off"}
	override.Limits = new(config.CFLimits)
	override.Limits.CPUMs = 50

	envApplyOverride(cfg, cloudflare, override)

	if cfg.App.Domain.Name != "staging.example.com" || len(cloudflare.CustomDomains) != 1 || len(cloudflare.Routes) != 1 {
		t.Fatalf("domain/custom domains/routes not copied: %+v", cloudflare)
	}

	if cloudflare.PreviewURLs == nil || *cloudflare.PreviewURLs || cloudflare.Limits == nil || cloudflare.Limits.CPUMs != 50 {
		t.Fatalf("preview_urls/limits not copied: %+v", cloudflare)
	}

	// Copies, not aliases: changing the config must leave the override alone.
	cloudflare.Limits.CPUMs = 99
	*cloudflare.PreviewURLs = true
	cloudflare.Routes[0].Pattern = "changed"

	if override.Limits.CPUMs != 50 || *override.PreviewURLs || override.Routes[0].Pattern != "staging.example.com/*" {
		t.Error("envApplyOverride must not alias the override block")
	}
}

func TestSuffixEnv(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "adds suffix", in: "db", want: "db-pr-1"},
		{name: "already suffixed", in: "db-pr-1", want: "db-pr-1"},
		{name: "empty stays empty", in: "", want: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := suffixEnv(testCase.in, "pr-1"); got != testCase.want {
				t.Errorf("suffixEnv(%q) = %q, want %q", testCase.in, got, testCase.want)
			}
		})
	}
}

// envTestPlatformResources declares one scoped and one shared resource of
// each platform/data kind the isolation test does not cover.
func envTestPlatformResources() *config.CFResources {
	hyperdrive := new(config.CFHyperdriveResource)
	hyperdrive.Name = "pg"

	sharedHyperdrive := new(config.CFHyperdriveResource)
	sharedHyperdrive.Name, sharedHyperdrive.Shared = "pg-shared", true

	store := new(config.CFSecretsStoreResource)
	store.Name = "vault"

	sharedStore := new(config.CFSecretsStoreResource)
	sharedStore.Name, sharedStore.Shared = "vault-shared", true

	namespace := new(config.CFDispatchNamespaceResource)
	namespace.Name = "tenants"

	sharedGateway := new(config.CFAIGatewayResource)
	sharedGateway.Slug, sharedGateway.Shared = "gw-shared", true

	res := new(config.CFResources)
	res.Hyperdrive = []config.CFHyperdriveResource{*hyperdrive, *sharedHyperdrive}
	res.SecretsStore = []config.CFSecretsStoreResource{*store, *sharedStore}
	res.DispatchNamespaces = []config.CFDispatchNamespaceResource{*namespace}
	res.AIGateway = []config.CFAIGatewayResource{*sharedGateway}

	return res
}

func envTestPlatformBindings() *config.CFBindings {
	hyperdrive := new(config.CFHyperdriveBinding)
	hyperdrive.Name, hyperdrive.Ref = "PG", "pg"

	store := new(config.CFSecretStoreBinding)
	store.Name, store.Ref = "VAULT", "vault"

	namespace := new(config.CFDispatchNamespaceBinding)
	namespace.Name, namespace.Ref, namespace.Namespace = "TENANTS", "tenants", "tenants"

	bindings := new(config.CFBindings)
	bindings.Hyperdrive = []config.CFHyperdriveBinding{*hyperdrive}
	bindings.SecretsStore = []config.CFSecretStoreBinding{*store}
	bindings.DispatchNamespaces = []config.CFDispatchNamespaceBinding{*namespace}
	bindings.AI = []config.CFAIBinding{{Name: "AI", Gateway: nil}}

	return bindings
}

func TestScopeCloudflareResourcesPlatformKinds(t *testing.T) {
	cloudflare := new(config.CloudflareConfig)
	cloudflare.Resources = envTestPlatformResources()
	cloudflare.Bindings = envTestPlatformBindings()

	scopeCloudflareResources(cloudflare, "staging")

	res := cloudflare.Resources
	if res.Hyperdrive[0].Name != "pg-staging" || res.Hyperdrive[1].Name != "pg-shared" {
		t.Errorf("hyperdrive scoping = %+v", res.Hyperdrive)
	}

	if res.SecretsStore[0].Name != "vault-staging" || res.SecretsStore[1].Name != "vault-shared" {
		t.Errorf("secrets store scoping = %+v", res.SecretsStore)
	}

	if res.DispatchNamespaces[0].Name != "tenants-staging" || res.AIGateway[0].Slug != "gw-shared" {
		t.Errorf("dispatch/ai gateway scoping = %+v %+v", res.DispatchNamespaces, res.AIGateway)
	}

	bindings := cloudflare.Bindings
	if bindings.Hyperdrive[0].Ref != "pg-staging" || bindings.SecretsStore[0].Ref != "vault-staging" {
		t.Errorf("binding rewrite = %+v %+v", bindings.Hyperdrive, bindings.SecretsStore)
	}

	if bindings.DispatchNamespaces[0].Ref != "tenants-staging" || bindings.DispatchNamespaces[0].Namespace != "tenants-staging" {
		t.Errorf("dispatch binding rewrite = %+v", bindings.DispatchNamespaces)
	}
}

func TestScopeCloudflareResourcesWithoutBindings(t *testing.T) {
	cloudflare := new(config.CloudflareConfig)
	cloudflare.Resources = envTestPlatformResources()

	scopeCloudflareResources(cloudflare, "staging")

	if cloudflare.Resources.Hyperdrive[0].Name != "pg-staging" {
		t.Errorf("resources must be scoped even without bindings: %+v", cloudflare.Resources.Hyperdrive)
	}
}

func TestApplyEnvironmentOverrideResourceScopingNone(t *testing.T) {
	cfg := envTestIsolationConfig()
	cfg.Serverless.Cloudflare.Environments["staging"] = &config.CFEnvironmentOverride{
		Domain: "", CustomDomains: nil, Routes: nil, WorkersDev: nil, PreviewURLs: nil,
		ResourceScoping: "None", Placement: nil, Limits: nil,
	}

	err := applyEnvironmentOverride(cfg, "staging")
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Serverless.Cloudflare.Resources.D1[0].Name != "app-db" {
		t.Errorf("resource_scoping: none must keep names, got %q", cfg.Serverless.Cloudflare.Resources.D1[0].Name)
	}
}
