package cloudflare

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"
)

// bindingsGoldenPath is the golden JSON for TestBuildScriptMetadata_GoldenWirePayload.
const bindingsGoldenPath = "testdata/bindings_metadata_golden.json"

// updateBindingsGolden rewrites testdata/bindings_metadata_golden.json. The
// golden file pins the exact JSON the Worker upload sends, so refactors of
// buildScriptMetadata cannot change the wire payload unnoticed.
//
//nolint:gochecknoglobals // test flags must be registered at package init.
var updateBindingsGolden = flag.Bool("update-bindings-golden", false, "rewrite the bindings metadata golden file")

// goldenBindingsFixture returns a CloudflareConfig that touches every branch
// of buildScriptMetadata and buildBindings: every binding kind, optional
// fields, jurisdictions, migrations and worker controls.
func goldenBindingsFixture() *config.CloudflareConfig {
	logpush := true
	enabled := true

	cfg := new(config.CloudflareConfig)
	cfg.CompatibilityDate = "2026-01-15"
	cfg.CompatibilityFlags = []string{"nodejs_compat_v2", "no_global_navigator"}
	cfg.Placement = &config.CFPlacement{Mode: "smart"}
	cfg.Limits = &config.CFLimits{CPUMs: 50000}
	cfg.Logpush = &logpush
	cfg.Observability = &config.CFObservability{Enabled: &enabled, HeadSamplingRate: 0.25}
	cfg.TailConsumers = []config.CFTailConsumer{
		{Service: "log-sink", Environment: "", Namespace: ""},
		{Service: "audit", Environment: "production", Namespace: "tenants"},
	}
	cfg.Migrations = []config.CFMigration{
		{
			Tag:                "v1",
			NewSQLiteClasses:   []string{"SessionDO"},
			NewClasses:         []string{"LegacyDO"},
			DeletedClasses:     []string{"GoneDO"},
			RenamedClasses:     []config.CFRenamedDO{{From: "Old", To: "New"}},
			TransferredClasses: []config.CFTransferredDO{{From: "A", FromScript: "other", To: "B"}},
		},
		{
			Tag:                "v2",
			NewSQLiteClasses:   nil,
			NewClasses:         nil,
			DeletedClasses:     nil,
			RenamedClasses:     nil,
			TransferredClasses: nil,
		},
	}
	cfg.Resources = new(config.CFResources)
	cfg.Resources.R2 = []config.CFR2Resource{
		goldenR2Resource("eu-media", "eu"),
		goldenR2Resource("plain-bucket", "default"),
	}
	cfg.Bindings = goldenBindingsBlock()

	return cfg
}

func goldenR2Resource(name, jurisdiction string) config.CFR2Resource {
	return config.CFR2Resource{
		Name:         name,
		Binding:      "",
		LocationHint: "",
		Jurisdiction: jurisdiction,
		StorageClass: "",
		PublicDomain: "",
		Zone:         "",
		CORS:         nil,
		Lifecycle:    nil,
		Shared:       false,
		Protect:      false,
	}
}

func goldenBindingsBlock() *config.CFBindings {
	return &config.CFBindings{
		R2: []config.CFR2Binding{
			{Name: "MEDIA", Bucket: "eu-media", Ref: ""},
			{Name: "UPLOADS", Bucket: "", Ref: "uploads"},
			{Name: "RAW", Bucket: "", Ref: "unresolved-ref"},
			{Name: "FALLBACK", Bucket: "", Ref: ""},
			{Name: "PLAIN", Bucket: "plain-bucket", Ref: ""},
		},
		D1: []config.CFD1Binding{
			{Name: "DB", ID: "d1-explicit", Ref: ""},
			{Name: "DB2", ID: "", Ref: "app-db"},
		},
		Hyperdrive: []config.CFHyperdriveBinding{
			{Name: "HD", ID: "hd-explicit", Ref: ""},
			{Name: "HD2", ID: "", Ref: "pg"},
		},
		Queues: &config.CFQueueBindings{
			Producers: []config.CFQueueProducer{{Name: "Q", Queue: "jobs", DeliveryDelay: 0}},
			Consumers: nil,
		},
		Vectorize: []config.CFVectorizeBinding{{Name: "VEC", Index: "idx", IndexNameAlias: ""}},
		AI:        []config.CFAIBinding{{Name: "AI", Gateway: &config.CFAIGatewayID{ID: "gw"}}},
		DurableObjects: []config.CFDOBinding{
			{Name: "SESSION", ClassName: "SessionDO", ClassNameAlias: "", Script: "", ScriptAlias: ""},
			{Name: "REMOTE", ClassName: "RemoteDO", ClassNameAlias: "", Script: "other-worker", ScriptAlias: ""},
		},
		Workflows: []config.CFWorkflowBinding{
			{Name: "onboard", Binding: "ONBOARD", ClassName: "OnboardWF", ScriptName: ""},
			{Name: "remote-wf", Binding: "REMOTE_WF", ClassName: "RemoteWF", ScriptName: "wf-worker"},
		},
		KV: []config.CFKVBinding{
			{Name: "CACHE", NamespaceID: "kv-explicit", IDAlias: "", Ref: ""},
			{Name: "CACHE2", NamespaceID: "", IDAlias: "", Ref: "sessions"},
		},
		PlainText: []config.CFPlainTextBinding{{Name: "ENVIRONMENT", Value: "production"}},
		SecretsStore: []config.CFSecretStoreBinding{
			{Name: "STRIPE", StoreID: "", Ref: "prod-store", SecretName: "stripe_key"},
		},
		Images: []config.CFImagesBinding{{Name: "IMAGES"}},
		Services: []config.CFServiceBinding{
			{Name: "AUTH", Service: "auth-worker", Environment: "", Entrypoint: ""},
			{Name: "BILLING", Service: "billing", Environment: "staging", Entrypoint: "BillingRPC"},
		},
		Browser:         []config.CFBrowserBinding{{Name: "BROWSER"}},
		AnalyticsEngine: []config.CFAnalyticsEngineBinding{{Name: "METRICS", Dataset: "app_metrics"}},
		DispatchNamespaces: []config.CFDispatchNamespaceBinding{
			{Name: "TENANTS", Namespace: "tenant-workers", Ref: ""},
			{Name: "TENANTS2", Namespace: "", Ref: "tenants-ref"},
			{Name: "TENANTS3", Namespace: "", Ref: "unresolved-ns"},
		},
		MTLSCertificates: []config.CFMTLSBinding{{Name: "CERT", CertificateID: "cert-1"}},
		RateLimiters: []config.CFRateLimiterBinding{
			{Name: "RL10", NamespaceID: "1001", Limit: 5, Period: 10},
			{Name: "RL60", NamespaceID: "1002", Limit: 100, Period: 60},
		},
		VersionMetadata: &config.CFVersionMetadataBinding{Name: "CF_VERSION_METADATA"},
	}
}

func goldenBindingsResolver(kind, name string) (string, bool) {
	known := map[string]string{
		"r2:uploads":                     "uploads-resolved",
		"d1:app-db":                      "d1-resolved",
		"hyperdrive:pg":                  "hd-resolved",
		"kv:sessions":                    "kv-resolved",
		"secrets_store:prod-store":       "store-resolved",
		"dispatch_namespace:tenants-ref": "ns-resolved",
	}
	id, ok := known[kind+":"+name]

	return id, ok
}

func TestBuildScriptMetadata_GoldenWirePayload(t *testing.T) {
	secrets := map[string]string{"Z_SECRET": "z", "A_SECRET": "a"}

	meta, err := buildScriptMetadata(goldenBindingsFixture(), "auto-bucket", "worker.mjs",
		goldenBindingsResolver, secrets)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if *updateBindingsGolden {
		err = os.WriteFile(bindingsGoldenPath, got, 0o600)
		if err != nil {
			t.Fatalf("write golden: %v", err)
		}
	}

	want, err := os.ReadFile(bindingsGoldenPath)
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}

	if !bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want)) {
		t.Errorf("metadata JSON drifted from %s\n--- got ---\n%s", bindingsGoldenPath, got)
	}
}
