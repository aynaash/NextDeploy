package cloudflare

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/cloudflare/cloudflare-go/v6/workers"
)

func TestBuildScriptMetadata_PesastreamShape(t *testing.T) {
	cf := &config.CloudflareConfig{
		CompatibilityDate:  "2025-09-01",
		CompatibilityFlags: []string{"nodejs_compat_v2", "no_global_navigator"},
		Bindings: &config.CFBindings{
			R2: []config.CFR2Binding{
				{Name: "ASSETS", Bucket: "pesastream-assets"},
				{Name: "MEDIA", Bucket: "pesastream-media"},
			},
			Hyperdrive: []config.CFHyperdriveBinding{
				{Name: "HYPERDRIVE_DB", ID: "abc-def-123"},
			},
			Queues: &config.CFQueueBindings{
				Producers: []config.CFQueueProducer{
					{Name: "WHATSAPP_QUEUE", Queue: "whatsapp-inbound"},
				},
			},
			Vectorize: []config.CFVectorizeBinding{
				{Name: "MEMORY_INDEX", Index: "openclaw-memory"},
			},
			AI: []config.CFAIBinding{
				{Name: "AI"},
			},
			DurableObjects: []config.CFDOBinding{
				{Name: "SESSION_DO", ClassName: "SessionDurableObject"},
			},
			KV: []config.CFKVBinding{
				{Name: "CACHE", NamespaceID: "ns-uuid-1"},
			},
			PlainText: []config.CFPlainTextBinding{
				{Name: "ENVIRONMENT", Value: "production"},
			},
		},
		Migrations: []config.CFMigration{
			{Tag: "v1", NewSQLiteClasses: []string{"SessionDurableObject"}},
			{Tag: "v2", RenamedClasses: []config.CFRenamedDO{{From: "OldName", To: "NewName"}}},
		},
	}

	meta, err := buildScriptMetadata(cf, "default-bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	// Marshal the actual JSON wire format the SDK will send to CF — that's
	// the contract that matters, not the struct shape.
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}

	got := string(rawMeta)

	mustContain := []string{
		`"main_module":"worker.mjs"`,
		`"compatibility_date":"2025-09-01"`,
		`"compatibility_flags":["nodejs_compat_v2","no_global_navigator"]`,
		`"name":"ASSETS"`, `"bucket_name":"pesastream-assets"`,
		`"name":"MEDIA"`, `"bucket_name":"pesastream-media"`,
		`"name":"HYPERDRIVE_DB"`, `"id":"abc-def-123"`, `"type":"hyperdrive"`,
		`"name":"WHATSAPP_QUEUE"`, `"queue_name":"whatsapp-inbound"`, `"type":"queue"`,
		`"name":"MEMORY_INDEX"`, `"index_name":"openclaw-memory"`, `"type":"vectorize"`,
		`"name":"AI"`, `"type":"ai"`,
		`"name":"SESSION_DO"`, `"class_name":"SessionDurableObject"`, `"type":"durable_object_namespace"`,
		`"name":"CACHE"`, `"namespace_id":"ns-uuid-1"`, `"type":"kv_namespace"`,
		`"name":"ENVIRONMENT"`, `"text":"production"`, `"type":"plain_text"`,
		// Migrations: multi-step with new_tag pinned to last entry, two steps.
		`"new_tag":"v2"`,
		`"new_sqlite_classes":["SessionDurableObject"]`,
		`"renamed_classes":[{"from":"OldName","to":"NewName"}]`,
	}
	for _, frag := range mustContain {
		if !strings.Contains(got, frag) {
			t.Errorf("metadata JSON missing fragment %q\n--- got ---\n%s", frag, got)
		}
	}
}

func TestBuildScriptMetadata_DefaultsAppliedWhenCloudflareBlockNil(t *testing.T) {
	meta, err := buildScriptMetadata(nil, "auto-bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	rawMeta, _ := json.Marshal(meta)

	got := string(rawMeta)
	for _, frag := range []string{
		`"compatibility_date":"2026-05-01"`,
		`"compatibility_flags":["nodejs_compat"]`,
		`"name":"ASSETS"`, `"bucket_name":"auto-bucket"`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("default metadata JSON missing fragment %q\n--- got ---\n%s", frag, got)
		}
	}
}

func TestBuildScriptMetadata_UserR2OverridesAutoAssets(t *testing.T) {
	cf := &config.CloudflareConfig{
		Bindings: &config.CFBindings{
			R2: []config.CFR2Binding{{Name: "ASSETS", Bucket: "user-bucket"}},
		},
	}

	meta, err := buildScriptMetadata(cf, "auto-bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	rawMeta, _ := json.Marshal(meta)

	got := string(rawMeta)
	if strings.Contains(got, `"bucket_name":"auto-bucket"`) {
		t.Errorf("user ASSETS binding declared but auto-bucket still injected:\n%s", got)
	}

	if !strings.Contains(got, `"name":"ASSETS"`) || !strings.Contains(got, `"bucket_name":"user-bucket"`) {
		t.Errorf("user R2 binding missing:\n%s", got)
	}
}

func TestBuildScriptMetadata_UserR2PreservesAutoAssetsWhenNameDiffers(t *testing.T) {
	cf := &config.CloudflareConfig{
		Bindings: &config.CFBindings{
			R2: []config.CFR2Binding{{Name: "MEDIA", Bucket: "media-bucket"}},
		},
	}

	meta, err := buildScriptMetadata(cf, "auto-bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	rawMeta, _ := json.Marshal(meta)

	got := string(rawMeta)
	if !strings.Contains(got, `"name":"ASSETS"`) || !strings.Contains(got, `"bucket_name":"auto-bucket"`) {
		t.Errorf("auto ASSETS binding missing when user declares non-colliding R2 binding:\n%s", got)
	}

	if !strings.Contains(got, `"name":"MEDIA"`) || !strings.Contains(got, `"bucket_name":"media-bucket"`) {
		t.Errorf("user MEDIA binding missing:\n%s", got)
	}
}

func TestBuildScriptMetadata_HyperdriveRefUnresolvedErrors(t *testing.T) {
	cf := &config.CloudflareConfig{
		Bindings: &config.CFBindings{
			Hyperdrive: []config.CFHyperdriveBinding{
				{Name: "DB", Ref: "pesastream-db"},
			},
		},
	}

	_, err := buildScriptMetadata(cf, "bucket", "worker.mjs", noResolver, nil)
	if err == nil {
		t.Fatal("expected error for ref with no resolver match")
	}

	if !strings.Contains(err.Error(), "ref \"pesastream-db\" not found") {
		t.Errorf("wrong error: %v", err)
	}
}

func TestBuildScriptMetadata_HyperdriveRefResolvedToID(t *testing.T) {
	cf := &config.CloudflareConfig{
		Bindings: &config.CFBindings{
			Hyperdrive: []config.CFHyperdriveBinding{
				{Name: "DB", Ref: "pesastream-db"},
			},
		},
	}
	resolver := func(kind, name string) (string, bool) {
		if kind == "hyperdrive" && name == "pesastream-db" {
			return "uuid-from-iac-layer", true
		}

		return "", false
	}

	meta, err := buildScriptMetadata(cf, "bucket", "worker.mjs", resolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw, _ := json.Marshal(meta)
	if !strings.Contains(string(raw), `"id":"uuid-from-iac-layer"`) {
		t.Errorf("ref→id resolution missing in upload metadata:\n%s", raw)
	}
}

// Sanity check: the SDK's SingleStep migration shape carries the body of
// each migration step. We don't introspect the union directly; the JSON
// round-trip in PesastreamShape covers the wire contract.
var _ = workers.ScriptUpdateParamsMetadataMigrationsWorkersMultipleStepMigrations{}

func TestBuildScriptMetadata_SecretsFoldedAsSecretText(t *testing.T) {
	secrets := map[string]string{
		"DATABASE_URL": "postgres://u:p@h/db",
		"API_KEY":      "sk-live-xxx",
	}

	meta, err := buildScriptMetadata(nil, "auto-bucket", "worker.mjs", noResolver, secrets)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw, _ := json.Marshal(meta)

	got := string(raw)
	for _, frag := range []string{
		`"name":"API_KEY"`, `"text":"sk-live-xxx"`, `"type":"secret_text"`,
		`"name":"DATABASE_URL"`, `"text":"postgres://u:p@h/db"`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("secret_text binding missing fragment %q\n--- got ---\n%s", frag, got)
		}
	}
	// API_KEY must appear before DATABASE_URL because emit order is sorted.
	if strings.Index(got, `"name":"API_KEY"`) > strings.Index(got, `"name":"DATABASE_URL"`) {
		t.Error("secret_text bindings not emitted in sorted order")
	}
}

func TestBuildScriptMetadata_NilSecretsEmitsNoSecretText(t *testing.T) {
	meta, err := buildScriptMetadata(nil, "auto-bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw, _ := json.Marshal(meta)
	if strings.Contains(string(raw), `"type":"secret_text"`) {
		t.Errorf("nil secrets map produced secret_text bindings:\n%s", raw)
	}
}

func TestZoneNameFromHostname(t *testing.T) {
	cases := map[string]string{
		"example.com":          "example.com",
		"sub.example.com":      "example.com",
		"deep.sub.example.com": "example.com",
		"a.b.c.example.com":    "example.com",
		"pesastream.com":       "pesastream.com",
		"app.pesastream.com":   "pesastream.com",
	}
	for in, want := range cases {
		if got := zoneNameFromHostname(in); got != want {
			t.Errorf("zoneNameFromHostname(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestZoneNameFromPattern(t *testing.T) {
	cases := map[string]string{
		"example.com/*":         "example.com",
		"*.example.com/*":       "example.com",
		"app.example.com/api/*": "example.com",
		"pesastream.com/":       "pesastream.com",
		"*.pesastream.com/*":    "pesastream.com",
	}
	for in, want := range cases {
		if got := zoneNameFromPattern(in); got != want {
			t.Errorf("zoneNameFromPattern(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBuildScriptMetadata_RejectsInvalidCompatibilityDate(t *testing.T) {
	cf := &config.CloudflareConfig{
		CompatibilityDate:  "2025-4-1",
		CompatibilityFlags: []string{"nodejs_compat"},
	}

	_, err := buildScriptMetadata(cf, "auto-bucket", "worker.mjs", noResolver, nil)
	if err == nil {
		t.Fatal("expected error for invalid compatibility_date format")
	}

	if !strings.Contains(err.Error(), "YYYY-MM-DD") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildScriptMetadata_RejectsMissingNodeJSCompatFlag(t *testing.T) {
	cf := &config.CloudflareConfig{
		CompatibilityDate:  "2026-05-01",
		CompatibilityFlags: []string{"no_global_navigator"},
	}

	_, err := buildScriptMetadata(cf, "auto-bucket", "worker.mjs", noResolver, nil)
	if err == nil {
		t.Fatal("expected error when nodejs_compat / nodejs_compat_v2 is absent")
	}

	if !strings.Contains(err.Error(), "nodejs_compat") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildScriptMetadata_AcceptsNodeJSCompatFlag(t *testing.T) {
	cf := &config.CloudflareConfig{
		CompatibilityDate:  "2026-05-01",
		CompatibilityFlags: []string{"nodejs_compat"},
	}
	if _, err := buildScriptMetadata(cf, "auto-bucket", "worker.mjs", noResolver, nil); err != nil {
		t.Fatalf("expected nodejs_compat to be accepted, got: %v", err)
	}
}

func TestBuildScriptMetadata_AllFullstackBindingsAndWorkerControls(t *testing.T) {
	logpush := true
	cf := &config.CloudflareConfig{
		CompatibilityDate:  "2026-05-01",
		CompatibilityFlags: []string{"nodejs_compat"},
		Placement:          &config.CFPlacement{Mode: "smart"},
		Limits:             &config.CFLimits{CPUMs: 50000},
		TailConsumers:      []config.CFTailConsumer{{Service: "log-sink"}},
		Logpush:            &logpush,
		Bindings: &config.CFBindings{
			R2:                 []config.CFR2Binding{{Name: "UPLOADS", Ref: "uploads-bucket"}},
			Workflows:          []config.CFWorkflowBinding{{Name: "user-onboarding", Binding: "ONBOARDING", ClassName: "OnboardingWorkflow"}},
			Images:             []config.CFImagesBinding{{Name: "IMAGES"}},
			Services:           []config.CFServiceBinding{{Name: "AUTH_SVC", Service: "auth-worker", Entrypoint: "AuthRPC"}},
			Browser:            []config.CFBrowserBinding{{Name: "BROWSER"}},
			AnalyticsEngine:    []config.CFAnalyticsEngineBinding{{Name: "METRICS", Dataset: "app_metrics"}},
			DispatchNamespaces: []config.CFDispatchNamespaceBinding{{Name: "TENANTS", Namespace: "tenant-workers"}},
			MTLSCertificates:   []config.CFMTLSBinding{{Name: "PARTNER_CERT", CertificateID: "cert-123"}},
			RateLimiters:       []config.CFRateLimiterBinding{{Name: "API_RL", NamespaceID: "1001", Limit: 100, Period: 60}},
			SecretsStore:       []config.CFSecretStoreBinding{{Name: "STRIPE_SECRET", Ref: "prod-store", SecretName: "stripe_key"}},
			VersionMetadata:    &config.CFVersionMetadataBinding{Name: "CF_VERSION_METADATA"},
		},
	}
	resolver := func(kind, name string) (string, bool) {
		switch kind + ":" + name {
		case "r2:uploads-bucket":
			return "uploads-bucket", true
		case "secrets_store:prod-store":
			return "store-uuid-999", true
		}

		return "", false
	}

	meta, err := buildScriptMetadata(cf, "auto-bucket", "worker.mjs", resolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	got := string(raw)

	for _, frag := range []string{
		`"placement":{"mode":"smart"}`,
		`"limits":{"cpu_ms":50000}`,
		`"tail_consumers":[{"service":"log-sink"}]`,
		`"logpush":true`,
		`"name":"UPLOADS"`, `"bucket_name":"uploads-bucket"`,
		`"name":"ONBOARDING"`, `"workflow_name":"user-onboarding"`, `"class_name":"OnboardingWorkflow"`, `"type":"workflow"`,
		`"name":"IMAGES"`, `"type":"images"`,
		`"name":"AUTH_SVC"`, `"service":"auth-worker"`, `"entrypoint":"AuthRPC"`, `"type":"service"`,
		`"name":"BROWSER"`, `"type":"browser"`,
		`"name":"METRICS"`, `"dataset":"app_metrics"`, `"type":"analytics_engine"`,
		`"name":"TENANTS"`, `"namespace":"tenant-workers"`, `"type":"dispatch_namespace"`,
		`"name":"PARTNER_CERT"`, `"certificate_id":"cert-123"`, `"type":"mtls_certificate"`,
		`"name":"API_RL"`, `"namespace_id":"1001"`, `"type":"ratelimit"`,
		`"name":"STRIPE_SECRET"`, `"store_id":"store-uuid-999"`, `"secret_name":"stripe_key"`, `"type":"secrets_store_secret"`,
		`"name":"CF_VERSION_METADATA"`, `"type":"version_metadata"`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("metadata JSON missing %q\n--- got ---\n%s", frag, got)
		}
	}
}
