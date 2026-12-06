package cloudflare

import (
	"slices"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// providerAllBindings declares one binding of every kind the summary knows.
func providerAllBindings() *config.CFBindings {
	bindings := new(config.CFBindings)
	bindings.R2 = []config.CFR2Binding{{Name: "UPLOADS", Bucket: "", Ref: "uploads-ref"}}
	bindings.D1 = []config.CFD1Binding{{Name: "DB", ID: "d1-id", Ref: ""}}
	bindings.KV = []config.CFKVBinding{{Name: "CACHE", NamespaceID: "kv-id", IDAlias: "", Ref: "kv-ref"}}
	bindings.Hyperdrive = []config.CFHyperdriveBinding{{Name: "PG", ID: "hd-id", Ref: ""}}
	bindings.Queues = &config.CFQueueBindings{
		Producers: []config.CFQueueProducer{{Name: "JOBS", Queue: "jobs", DeliveryDelay: 0}},
		Consumers: nil,
	}
	bindings.Vectorize = []config.CFVectorizeBinding{{Name: "VEC", Index: "idx", IndexNameAlias: ""}}
	bindings.AI = []config.CFAIBinding{
		{Name: "AI", Gateway: nil},
		{Name: "AI_GW", Gateway: &config.CFAIGatewayID{ID: "gw"}},
	}
	bindings.DurableObjects = []config.CFDOBinding{{
		Name: "ROOM", ClassName: "Room", ClassNameAlias: "", Script: "", ScriptAlias: "",
	}}
	bindings.Workflows = []config.CFWorkflowBinding{{Name: "flow", Binding: "FLOW", ClassName: "Flow", ScriptName: ""}}
	bindings.Images = []config.CFImagesBinding{{Name: "IMAGES"}}
	bindings.Services = []config.CFServiceBinding{{Name: "AUTH", Service: "auth-svc", Environment: "", Entrypoint: ""}}
	bindings.Browser = []config.CFBrowserBinding{{Name: "BROWSER"}}
	bindings.AnalyticsEngine = []config.CFAnalyticsEngineBinding{{Name: "EVENTS", Dataset: "events"}}
	bindings.DispatchNamespaces = []config.CFDispatchNamespaceBinding{{Name: "DISPATCH", Namespace: "", Ref: "ns-ref"}}
	bindings.MTLSCertificates = []config.CFMTLSBinding{{Name: "MTLS", CertificateID: "cert"}}
	bindings.RateLimiters = []config.CFRateLimiterBinding{{Name: "RL", NamespaceID: "1", Limit: 100, Period: 60}}
	bindings.SecretsStore = []config.CFSecretStoreBinding{{Name: "SS", StoreID: "store", Ref: "", SecretName: "key"}}
	bindings.VersionMetadata = &config.CFVersionMetadataBinding{Name: "VERSION"}
	bindings.PlainText = []config.CFPlainTextBinding{{Name: "MODE", Value: "prod"}}

	return bindings
}

func TestProviderSummarizeCloudflareBindings_AllKindsInOrder(t *testing.T) {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = providerAllBindings()

	got := summarizeCloudflareBindings(cfBlock, "assets-bucket")

	want := []core.BindingSummary{
		{Type: "r2", Name: defaultR2AssetsBindingName, Target: "assets-bucket"},
		{Type: "r2", Name: "UPLOADS", Target: "uploads-ref"},
		{Type: "d1", Name: "DB", Target: "d1-id"},
		{Type: "kv", Name: "CACHE", Target: "kv-ref"},
		{Type: "hyperdrive", Name: "PG", Target: "hd-id"},
		{Type: "queue", Name: "JOBS", Target: "jobs"},
		{Type: "vectorize", Name: "VEC", Target: "idx"},
		{Type: "ai", Name: "AI", Target: "workers-ai"},
		{Type: "ai", Name: "AI_GW", Target: "gateway:gw"},
		{Type: "durable_object", Name: "ROOM", Target: "Room"},
		{Type: "workflow", Name: "FLOW", Target: "flow"},
		{Type: "images", Name: "IMAGES", Target: "cloudflare-images"},
		{Type: "service", Name: "AUTH", Target: "auth-svc"},
		{Type: "browser", Name: "BROWSER", Target: "browser-rendering"},
		{Type: "analytics_engine", Name: "EVENTS", Target: "events"},
		{Type: "dispatch_namespace", Name: "DISPATCH", Target: "ns-ref"},
		{Type: "mtls_certificate", Name: "MTLS", Target: "cert"},
		{Type: "ratelimit", Name: "RL", Target: "100/60s"},
		{Type: "secrets_store", Name: "SS", Target: "store/key"},
		{Type: "version_metadata", Name: "VERSION", Target: "worker-version"},
		{Type: "plain_text", Name: "MODE", Target: "prod"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("summary mismatch\n got: %+v\nwant: %+v", got, want)
	}
}

func TestProviderSummarizeCloudflareBindings_Defaults(t *testing.T) {
	cfBlock := new(config.CloudflareConfig)

	if got := summarizeCloudflareBindings(cfBlock, ""); got != nil {
		t.Fatalf("no bindings and no bucket: got %+v", got)
	}

	got := summarizeCloudflareBindings(cfBlock, "bucket")
	if len(got) != 1 || got[0].Name != defaultR2AssetsBindingName {
		t.Fatalf("implicit ASSETS binding missing: %+v", got)
	}

	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.R2 = []config.CFR2Binding{{Name: defaultR2AssetsBindingName, Bucket: "", Ref: ""}}
	cfBlock.Bindings.VersionMetadata = &config.CFVersionMetadataBinding{Name: ""}

	got = summarizeCloudflareBindings(cfBlock, "bucket")
	if len(got) != 1 || got[0].Target != "bucket" {
		t.Fatalf("declared ASSETS must not be duplicated and must default to the bucket: %+v", got)
	}
}

func TestProviderBindingTargetOr(t *testing.T) {
	if bindingTargetOr("a", "b") != "a" || bindingTargetOr("", "b") != "b" || bindingTargetOr("", "") != "" {
		t.Fatal("bindingTargetOr")
	}
}

func TestProviderSummarizeProvisionedResources(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	provider, _ := newProviderTestProvider(t, nil)
	if got := provider.summarizeProvisionedResources(); got != nil {
		t.Fatalf("no token: got %+v", got)
	}

	provider.apiToken = "state-token"

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.Set("d1", "main-db", "d1-uuid", "2026-01-01T00:00:00Z")

	err = cfstate.Save(provider.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	got := provider.summarizeProvisionedResources()

	want := []core.ResourceSummary{{Kind: "d1", Name: "main-db", ID: "d1-uuid"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	t.Setenv(cfStateKeyEnv, "too-short")

	if badKey := provider.summarizeProvisionedResources(); badKey != nil {
		t.Fatalf("bad state key: got %+v", badKey)
	}
}
