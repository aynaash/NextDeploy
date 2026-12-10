package cloudflare

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"
)

// marshalBindingsMeta renders upload metadata as the JSON the SDK sends to
// CF — that's the contract that matters, not the struct shape.
func marshalBindingsMeta(t *testing.T, meta *workers.ScriptUpdateParamsMetadata) string {
	t.Helper()

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}

	return string(raw)
}

// cfgWithBindings returns a CloudflareConfig whose only populated block is bindings.
func cfgWithBindings(bindings *config.CFBindings) *config.CloudflareConfig {
	cfg := new(config.CloudflareConfig)
	cfg.Bindings = bindings

	return cfg
}

// cfgWithCompat returns a CloudflareConfig with only the compatibility settings set.
func cfgWithCompat(date string, flags ...string) *config.CloudflareConfig {
	cfg := new(config.CloudflareConfig)
	cfg.CompatibilityDate = date
	cfg.CompatibilityFlags = flags

	return cfg
}

func r2Binding(name, bucket, ref string) config.CFR2Binding {
	return config.CFR2Binding{Name: name, Bucket: bucket, Ref: ref}
}

func TestBuildScriptMetadata_PesastreamShape(t *testing.T) {
	bindings := new(config.CFBindings)
	bindings.R2 = []config.CFR2Binding{
		r2Binding("ASSETS", "pesastream-assets", ""),
		r2Binding("MEDIA", "pesastream-media", ""),
	}
	bindings.Hyperdrive = []config.CFHyperdriveBinding{{Name: "HYPERDRIVE_DB", ID: "abc-def-123", Ref: ""}}
	bindings.Queues = &config.CFQueueBindings{
		Producers: []config.CFQueueProducer{{Name: "WHATSAPP_QUEUE", Queue: "whatsapp-inbound", DeliveryDelay: 0}},
		Consumers: nil,
	}
	bindings.Vectorize = []config.CFVectorizeBinding{{Name: "MEMORY_INDEX", Index: "openclaw-memory", IndexNameAlias: ""}}
	bindings.AI = []config.CFAIBinding{{Name: "AI", Gateway: nil}}
	bindings.DurableObjects = []config.CFDOBinding{{
		Name: "SESSION_DO", ClassName: "SessionDurableObject", ClassNameAlias: "", Script: "", ScriptAlias: "",
	}}
	bindings.KV = []config.CFKVBinding{{Name: "CACHE", NamespaceID: "ns-uuid-1", IDAlias: "", Ref: ""}}
	bindings.PlainText = []config.CFPlainTextBinding{{Name: "ENVIRONMENT", Value: "production"}}

	cfg := cfgWithCompat("2025-09-01", "nodejs_compat_v2", "no_global_navigator")
	cfg.Bindings = bindings
	cfg.Migrations = []config.CFMigration{
		{
			Tag: "v1", NewSQLiteClasses: []string{"SessionDurableObject"},
			NewClasses: nil, DeletedClasses: nil, RenamedClasses: nil, TransferredClasses: nil,
		},
		{
			Tag: "v2", RenamedClasses: []config.CFRenamedDO{{From: "OldName", To: "NewName"}},
			NewSQLiteClasses: nil, NewClasses: nil, DeletedClasses: nil, TransferredClasses: nil,
		},
	}

	meta, err := buildScriptMetadata(cfg, "default-bucket", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)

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
	meta, err := buildScriptMetadata(nil, "auto-bucket", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)
	for _, frag := range []string{
		`"compatibility_date":"` + config.LatestCFCompatDate + `"`,
		`"compatibility_flags":[]`,
		`"name":"ASSETS"`, `"bucket_name":"auto-bucket"`,
		`"main_module":"worker.mjs"`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("default metadata JSON missing fragment %q\n--- got ---\n%s", frag, got)
		}
	}
}

func TestBuildScriptMetadata_UserR2OverridesAutoAssets(t *testing.T) {
	bindings := new(config.CFBindings)
	bindings.R2 = []config.CFR2Binding{r2Binding("ASSETS", "user-bucket", "")}

	meta, err := buildScriptMetadata(cfgWithBindings(bindings), "auto-bucket", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)
	if strings.Contains(got, `"bucket_name":"auto-bucket"`) {
		t.Errorf("user ASSETS binding declared but auto-bucket still injected:\n%s", got)
	}

	if !strings.Contains(got, `"name":"ASSETS"`) || !strings.Contains(got, `"bucket_name":"user-bucket"`) {
		t.Errorf("user R2 binding missing:\n%s", got)
	}
}

func TestBuildScriptMetadata_UserR2PreservesAutoAssetsWhenNameDiffers(t *testing.T) {
	bindings := new(config.CFBindings)
	bindings.R2 = []config.CFR2Binding{r2Binding("MEDIA", "media-bucket", "")}

	meta, err := buildScriptMetadata(cfgWithBindings(bindings), "auto-bucket", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)
	if !strings.Contains(got, `"name":"ASSETS"`) || !strings.Contains(got, `"bucket_name":"auto-bucket"`) {
		t.Errorf("auto ASSETS binding missing when user declares non-colliding R2 binding:\n%s", got)
	}

	if !strings.Contains(got, `"name":"MEDIA"`) || !strings.Contains(got, `"bucket_name":"media-bucket"`) {
		t.Errorf("user MEDIA binding missing:\n%s", got)
	}
}

func hyperdriveRefConfig() *config.CloudflareConfig {
	bindings := new(config.CFBindings)
	bindings.Hyperdrive = []config.CFHyperdriveBinding{{Name: "DB", ID: "", Ref: "pesastream-db"}}

	return cfgWithBindings(bindings)
}

func TestBuildScriptMetadata_HyperdriveRefUnresolvedErrors(t *testing.T) {
	_, err := buildScriptMetadata(hyperdriveRefConfig(), "bucket", noResolver, nil)
	if err == nil {
		t.Fatal("expected error for ref with no resolver match")
	}

	if !strings.Contains(err.Error(), "ref \"pesastream-db\" not found") {
		t.Errorf("wrong error: %v", err)
	}

	if !errors.Is(err, errCFBindingRefNotProvisioned) {
		t.Errorf("error %v does not wrap errCFBindingRefNotProvisioned", err)
	}
}

func TestBuildScriptMetadata_HyperdriveRefResolvedToID(t *testing.T) {
	resolver := func(kind, name string) (string, bool) {
		if kind == "hyperdrive" && name == "pesastream-db" {
			return "uuid-from-iac-layer", true
		}

		return "", false
	}

	meta, err := buildScriptMetadata(hyperdriveRefConfig(), "bucket", resolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)
	if !strings.Contains(got, `"id":"uuid-from-iac-layer"`) {
		t.Errorf("ref→id resolution missing in upload metadata:\n%s", got)
	}
}

func TestBuildScriptMetadata_SecretsFoldedAsSecretText(t *testing.T) {
	databaseURL := "postgres://" + "u:p@h/db"
	secrets := map[string]string{
		"DATABASE_URL": databaseURL,
		"API_KEY":      "sk-live-xxx",
	}

	meta, err := buildScriptMetadata(nil, "auto-bucket", noResolver, secrets)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)
	for _, frag := range []string{
		`"name":"API_KEY"`, `"text":"sk-live-xxx"`, `"type":"secret_text"`,
		`"name":"DATABASE_URL"`, `"text":"` + databaseURL + `"`,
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
	meta, err := buildScriptMetadata(nil, "auto-bucket", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)
	if strings.Contains(got, `"type":"secret_text"`) {
		t.Errorf("nil secrets map produced secret_text bindings:\n%s", got)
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
	for host, want := range cases {
		if got := zoneNameFromHostname(host); got != want {
			t.Errorf("zoneNameFromHostname(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestRoutePatternHost(t *testing.T) {
	cases := map[string]string{
		"example.com/*":           "example.com",
		"*.example.com/*":         "example.com",
		"app.example.com/api/*":   "app.example.com",
		"pesastream.com/":         "pesastream.com",
		"*.shop.pesastream.com/*": "shop.pesastream.com",
		"no-path.example.com":     "no-path.example.com",
	}
	for pattern, want := range cases {
		if got := routePatternHost(pattern); got != want {
			t.Errorf("routePatternHost(%q) = %q, want %q", pattern, got, want)
		}
	}
}

func TestBuildScriptMetadata_RejectsInvalidCompatibilityDate(t *testing.T) {
	_, err := buildScriptMetadata(cfgWithCompat("2025-4-1", "nodejs_compat"), "auto-bucket",
		noResolver, nil)
	if err == nil {
		t.Fatal("expected error for invalid compatibility_date format")
	}

	if !strings.Contains(err.Error(), "YYYY-MM-DD") {
		t.Fatalf("unexpected error: %v", err)
	}

	if !errors.Is(err, errInvalidWorkerCompatDate) {
		t.Errorf("error %v does not wrap errInvalidWorkerCompatDate", err)
	}
}

func TestBuildScriptMetadata_RejectsMissingNodeJSCompatFlag(t *testing.T) {
	_, err := buildScriptMetadata(cfgWithCompat("2026-05-01", "no_global_navigator"), "auto-bucket",
		noResolver, nil)
	if err == nil {
		t.Fatal("expected error when nodejs_compat / nodejs_compat_v2 is absent")
	}

	if !strings.Contains(err.Error(), "nodejs_compat") {
		t.Fatalf("unexpected error: %v", err)
	}

	if !errors.Is(err, errWorkerMissingNodeCompat) {
		t.Errorf("error %v does not wrap errWorkerMissingNodeCompat", err)
	}
}

func TestBuildScriptMetadata_AcceptsNodeJSCompatFlag(t *testing.T) {
	_, err := buildScriptMetadata(cfgWithCompat("2026-05-01", "nodejs_compat"), "auto-bucket",
		noResolver, nil)
	if err != nil {
		t.Fatalf("expected nodejs_compat to be accepted, got: %v", err)
	}
}

func fullstackBindingsConfig() *config.CloudflareConfig {
	logpush := true

	bindings := new(config.CFBindings)
	bindings.R2 = []config.CFR2Binding{r2Binding("UPLOADS", "", "uploads-bucket")}
	bindings.Workflows = []config.CFWorkflowBinding{{
		Name: "user-onboarding", Binding: "ONBOARDING", ClassName: "OnboardingWorkflow", ScriptName: "",
	}}
	bindings.Images = []config.CFImagesBinding{{Name: "IMAGES"}}
	bindings.Services = []config.CFServiceBinding{{
		Name: "AUTH_SVC", Service: "auth-worker", Environment: "", Entrypoint: "AuthRPC",
	}}
	bindings.Browser = []config.CFBrowserBinding{{Name: "BROWSER"}}
	bindings.AnalyticsEngine = []config.CFAnalyticsEngineBinding{{Name: "METRICS", Dataset: "app_metrics"}}
	bindings.DispatchNamespaces = []config.CFDispatchNamespaceBinding{{
		Name: "TENANTS", Namespace: "tenant-workers", Ref: "",
	}}
	bindings.MTLSCertificates = []config.CFMTLSBinding{{Name: "PARTNER_CERT", CertificateID: "cert-123"}}
	bindings.RateLimiters = []config.CFRateLimiterBinding{{Name: "API_RL", NamespaceID: "1001", Limit: 100, Period: 60}}
	bindings.SecretsStore = []config.CFSecretStoreBinding{{
		Name: "STRIPE_SECRET", StoreID: "", Ref: "prod-store", SecretName: "stripe_key",
	}}
	bindings.VersionMetadata = &config.CFVersionMetadataBinding{Name: "CF_VERSION_METADATA"}

	cfg := cfgWithCompat("2026-05-01", "nodejs_compat")
	cfg.Placement = &config.CFPlacement{Mode: "smart"}
	cfg.Limits = &config.CFLimits{CPUMs: 50000}
	cfg.TailConsumers = []config.CFTailConsumer{{Service: "log-sink", Environment: "", Namespace: ""}}
	cfg.Logpush = &logpush
	cfg.Bindings = bindings

	return cfg
}

func TestBuildScriptMetadata_AllFullstackBindingsAndWorkerControls(t *testing.T) {
	resolver := func(kind, name string) (string, bool) {
		switch kind + ":" + name {
		case "r2:uploads-bucket":
			return "uploads-bucket", true
		case "secrets_store:prod-store":
			return "store-uuid-999", true
		}

		return "", false
	}

	meta, err := buildScriptMetadata(fullstackBindingsConfig(), "auto-bucket", resolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	got := marshalBindingsMeta(t, &meta)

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

func TestBuildBindings_RequiredFieldErrors(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(bindings *config.CFBindings)
		bucket  string
		wantErr error
		wantSub string
	}{
		{
			name:    "r2 without bucket or default",
			mutate:  func(b *config.CFBindings) { b.R2 = []config.CFR2Binding{r2Binding("MEDIA", "", "")} },
			bucket:  "",
			wantErr: errCFBindingFieldRequired,
			wantSub: `r2 binding "MEDIA": bucket name required (no default)`,
		},
		{
			name:    "d1 without id or ref",
			mutate:  func(b *config.CFBindings) { b.D1 = []config.CFD1Binding{{Name: "DB", ID: "", Ref: ""}} },
			bucket:  "auto",
			wantErr: errCFBindingFieldRequired,
			wantSub: `d1 binding "DB": id or ref required`,
		},
		{
			name: "d1 unresolved ref",
			mutate: func(b *config.CFBindings) {
				b.D1 = []config.CFD1Binding{{Name: "DB", ID: "", Ref: "missing"}}
			},
			bucket:  "auto",
			wantErr: errCFBindingRefNotProvisioned,
			wantSub: `d1 binding "DB": ref "missing" not found in provisioned resources ` +
				`(run ProvisionResources first, or set id: explicitly)`,
		},
		{
			name: "hyperdrive without id or ref",
			mutate: func(b *config.CFBindings) {
				b.Hyperdrive = []config.CFHyperdriveBinding{{Name: "HD", ID: "", Ref: ""}}
			},
			bucket:  "auto",
			wantErr: errCFBindingFieldRequired,
			wantSub: `hyperdrive binding "HD": id or ref required`,
		},
		{
			name: "kv without namespace or ref",
			mutate: func(b *config.CFBindings) {
				b.KV = []config.CFKVBinding{{Name: "KV", NamespaceID: "", IDAlias: "", Ref: ""}}
			},
			bucket:  "auto",
			wantErr: errCFBindingFieldRequired,
			wantSub: `kv binding "KV": namespace_id or ref required`,
		},
		{
			name: "kv unresolved ref",
			mutate: func(b *config.CFBindings) {
				b.KV = []config.CFKVBinding{{Name: "KV", NamespaceID: "", IDAlias: "", Ref: "gone"}}
			},
			bucket:  "auto",
			wantErr: errCFBindingRefNotProvisioned,
			wantSub: `or set namespace_id: explicitly)`,
		},
		{
			name: "secrets store unresolved ref",
			mutate: func(b *config.CFBindings) {
				b.SecretsStore = []config.CFSecretStoreBinding{{Name: "S", StoreID: "", Ref: "gone", SecretName: "k"}}
			},
			bucket:  "auto",
			wantErr: errCFBindingRefNotProvisioned,
			wantSub: `secrets_store binding "S": ref "gone" not found`,
		},
		{
			name: "secrets store without secret name",
			mutate: func(b *config.CFBindings) {
				b.SecretsStore = []config.CFSecretStoreBinding{{Name: "S", StoreID: "id", Ref: "", SecretName: ""}}
			},
			bucket:  "auto",
			wantErr: errCFBindingFieldRequired,
			wantSub: `secrets_store binding "S": store_id (or ref) and secret_name are required`,
		},
		{
			name: "dispatch namespace without namespace or ref",
			mutate: func(b *config.CFBindings) {
				b.DispatchNamespaces = []config.CFDispatchNamespaceBinding{{Name: "T", Namespace: "", Ref: ""}}
			},
			bucket:  "auto",
			wantErr: errCFBindingFieldRequired,
			wantSub: `dispatch_namespace binding "T": namespace or ref required`,
		},
		{
			name: "mtls without certificate",
			mutate: func(b *config.CFBindings) {
				b.MTLSCertificates = []config.CFMTLSBinding{{Name: "C", CertificateID: ""}}
			},
			bucket:  "auto",
			wantErr: errCFBindingFieldRequired,
			wantSub: `mtls_certificates binding "C": certificate_id is required`,
		},
		{
			name: "ratelimit with bad period",
			mutate: func(b *config.CFBindings) {
				b.RateLimiters = []config.CFRateLimiterBinding{{Name: "RL", NamespaceID: "1", Limit: 1, Period: 30}}
			},
			bucket:  "auto",
			wantErr: errCFBindingFieldRequired,
			wantSub: `ratelimit binding "RL": namespace_id, limit > 0, and period (10 or 60) are required`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			bindings := new(config.CFBindings)
			testCase.mutate(bindings)

			out, err := buildBindings(cfgWithBindings(bindings), testCase.bucket, nil)
			if err == nil {
				t.Fatalf("expected error, got bindings %v", out)
			}

			if !errors.Is(err, testCase.wantErr) {
				t.Errorf("error %v does not wrap %v", err, testCase.wantErr)
			}

			if !strings.Contains(err.Error(), testCase.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), testCase.wantSub)
			}
		})
	}
}

func TestBuildBindings_NilConfigAndNoDefaultBucketIsNil(t *testing.T) {
	out, err := buildBindings(nil, "", nil)
	if err != nil || out != nil {
		t.Fatalf("buildBindings(nil, \"\") = %v, %v; want nil, nil", out, err)
	}

	out, err = buildBindings(cfgWithBindings(new(config.CFBindings)), "", nil)
	if err != nil || out != nil {
		t.Fatalf("buildBindings(empty bindings) = %v, %v; want nil, nil", out, err)
	}
}

func TestCheckDuplicateWorkerBindingNames(t *testing.T) {
	plain := func(name string) workerBindingUnion {
		return workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindPlainText{
			Name: cloudflare.F(name),
			Text: cloudflare.F("v"),
			Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindPlainTextTypePlainText),
		}
	}

	err := checkDuplicateWorkerBindingNames([]workerBindingUnion{plain("A"), plain("B"), plain("")})
	if err != nil {
		t.Fatalf("unique names rejected: %v", err)
	}

	err = checkDuplicateWorkerBindingNames([]workerBindingUnion{plain(""), plain(""), plain("A"), plain("A")})
	if !errors.Is(err, errDuplicateWorkerBindingName) {
		t.Fatalf("want errDuplicateWorkerBindingName, got %v", err)
	}

	want := `duplicate Worker binding name "A" — rename one, or remove the .env key ` +
		`that collides with a declared binding or the ASSETS bucket`
	if err.Error() != want {
		t.Errorf("error text changed:\n got %q\nwant %q", err.Error(), want)
	}
}

func TestBindingName(t *testing.T) {
	ptrBinding := &workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAI{
		Name: cloudflare.F("PTR_AI"),
		Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAITypeAI),
	}

	var nilPtr *workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAI

	cases := []struct {
		name  string
		union workerBindingUnion
		want  string
	}{
		{name: "nil union", union: nil, want: ""},
		{name: "nil pointer kind", union: nilPtr, want: ""},
		{name: "pointer kind", union: ptrBinding, want: "PTR_AI"},
		{name: "value kind", union: *ptrBinding, want: "PTR_AI"},
		{
			name: "kind outside the old switch",
			union: workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindJson{
				Name: cloudflare.F("JSON_CFG"),
				Json: cloudflare.F[any](map[string]any{}),
				Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindJsonTypeJson),
			},
			want: "JSON_CFG",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := bindingName(testCase.union); got != testCase.want {
				t.Errorf("bindingName() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestBindingName_CoversEveryEmittedKind(t *testing.T) {
	out, err := buildBindings(goldenBindingsFixture(), "auto-bucket", goldenBindingsResolver)
	if err != nil {
		t.Fatalf("buildBindings: %v", err)
	}

	for i, binding := range out {
		if bindingName(binding) == "" {
			t.Errorf("binding %d (%T) has no name via bindingName", i, binding)
		}
	}
}

func TestWorkerCompatSettings(t *testing.T) {
	date, flags := workerCompatSettings(nil)
	if date != config.LatestCFCompatDate || len(flags) != 0 {
		t.Errorf("nil cfg = %q %v, want latest date and no flags (Node compat is default)", date, flags)
	}

	date, flags = workerCompatSettings(cfgWithCompat("2025-01-02", "nodejs_compat_v2"))
	if date != "2025-01-02" || len(flags) != 1 || flags[0] != cfNodeCompatV2Flag {
		t.Errorf("custom cfg = %q %v", date, flags)
	}

	// An old date with no flags still gets nodejs_compat, or node:* breaks.
	date, flags = workerCompatSettings(cfgWithCompat("2025-09-01"))
	if date != "2025-09-01" || len(flags) != 1 || flags[0] != cfNodeCompatFlag {
		t.Errorf("old date = %q %v, want nodejs_compat", date, flags)
	}

	// Mutating the returned default must not leak into the next call.
	old := cfgWithCompat("2025-09-01")
	_, first := workerCompatSettings(old)
	first[0] = "mutated"

	if _, second := workerCompatSettings(old); second[0] != cfNodeCompatFlag {
		t.Errorf("default flags shared between calls: %v", second)
	}
}

func TestValidateWorkerCompatibility_NodeCompatDefaultDate(t *testing.T) {
	err := validateWorkerCompatibility(config.CFNodeCompatDefaultDate, nil)
	if err != nil {
		t.Errorf("no flags on %s should pass: %v", config.CFNodeCompatDefaultDate, err)
	}

	err = validateWorkerCompatibility("2026-08-03", nil)
	if !errors.Is(err, errWorkerMissingNodeCompat) {
		t.Errorf("no flags the day before must fail with errWorkerMissingNodeCompat, got %v", err)
	}

	err = validateWorkerCompatibility("2026-08-03", []string{cfNodeCompatFlag})
	if err != nil {
		t.Errorf("flag before the default date should pass: %v", err)
	}
}

func TestBuildObservability_Clamp(t *testing.T) {
	cases := []struct {
		rate float64
		want float64
	}{
		{rate: 0, want: 1},
		{rate: -1, want: 1},
		{rate: 0.5, want: 0.5},
		{rate: 7, want: 1},
	}

	for _, testCase := range cases {
		cfg := new(config.CloudflareConfig)
		cfg.Observability = &config.CFObservability{Enabled: nil, HeadSamplingRate: testCase.rate}

		if got := buildObservability(cfg).HeadSamplingRate.Value; got != testCase.want {
			t.Errorf("rate %v → %v, want %v", testCase.rate, got, testCase.want)
		}
	}
}

func TestSortedKeys(t *testing.T) {
	if got := sortedKeys(nil); got != nil {
		t.Errorf("sortedKeys(nil) = %v, want nil", got)
	}

	got := sortedKeys(map[string]string{"c": "", "a": "", "b": ""})
	if strings.Join(got, ",") != "a,b,c" {
		t.Errorf("sortedKeys = %v, want [a b c]", got)
	}
}

func TestResolveLenientBindingRef(t *testing.T) {
	resolve := func(kind, name string) (string, bool) {
		return kind + "/" + name, name == "known"
	}

	if got := resolveLenientBindingRef(resolve, "r2", "known"); got != "r2/known" {
		t.Errorf("known ref = %q", got)
	}

	if got := resolveLenientBindingRef(resolve, "r2", "literal"); got != "literal" {
		t.Errorf("unknown ref should fall back to itself, got %q", got)
	}
}

func TestResolveProvisionedBindingRef(t *testing.T) {
	resolve := func(_, name string) (string, bool) { return "uuid-" + name, name == "ok" }

	cases := []struct {
		name    string
		spec    provisionedBindingRef
		want    string
		wantErr bool
	}{
		{
			name:    "explicit wins",
			spec:    provisionedBindingRef{kind: "kv", bindingName: "K", explicitID: "x", ref: "ok", explicitField: "id"},
			want:    "x",
			wantErr: false,
		},
		{
			name:    "neither set",
			spec:    provisionedBindingRef{kind: "kv", bindingName: "K", explicitID: "", ref: "", explicitField: "id"},
			want:    "",
			wantErr: false,
		},
		{
			name:    "ref resolves",
			spec:    provisionedBindingRef{kind: "kv", bindingName: "K", explicitID: "", ref: "ok", explicitField: "id"},
			want:    "uuid-ok",
			wantErr: false,
		},
		{
			name:    "ref unknown",
			spec:    provisionedBindingRef{kind: "kv", bindingName: "K", explicitID: "", ref: "no", explicitField: "id"},
			want:    "",
			wantErr: true,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := resolveProvisionedBindingRef(resolve, &testCase.spec)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}

			if got != testCase.want {
				t.Errorf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestValidRateLimiterBinding(t *testing.T) {
	cases := []struct {
		limiter config.CFRateLimiterBinding
		want    bool
	}{
		{limiter: config.CFRateLimiterBinding{Name: "a", NamespaceID: "1", Limit: 1, Period: 10}, want: true},
		{limiter: config.CFRateLimiterBinding{Name: "b", NamespaceID: "1", Limit: 1, Period: 60}, want: true},
		{limiter: config.CFRateLimiterBinding{Name: "c", NamespaceID: "", Limit: 1, Period: 60}, want: false},
		{limiter: config.CFRateLimiterBinding{Name: "d", NamespaceID: "1", Limit: 0, Period: 60}, want: false},
		{limiter: config.CFRateLimiterBinding{Name: "e", NamespaceID: "1", Limit: 1, Period: 30}, want: false},
	}

	for _, testCase := range cases {
		if got := validRateLimiterBinding(testCase.limiter); got != testCase.want {
			t.Errorf("validRateLimiterBinding(%+v) = %v, want %v", testCase.limiter, got, testCase.want)
		}
	}
}

func TestBuildMigrations_EmptyHasNoNewTag(t *testing.T) {
	out := buildMigrations(nil)
	if out.NewTag.Present {
		t.Errorf("empty migrations set new_tag %q", out.NewTag.Value)
	}

	if len(out.Steps.Value) != 0 {
		t.Errorf("empty migrations produced %d steps", len(out.Steps.Value))
	}
}

func TestDeclaredR2Jurisdiction(t *testing.T) {
	if got := declaredR2Jurisdiction(nil, "b"); got != "" {
		t.Errorf("nil cfg = %q", got)
	}

	cfg := goldenBindingsFixture()
	if got := declaredR2Jurisdiction(cfg, "eu-media"); got != "eu" {
		t.Errorf("eu bucket = %q, want eu", got)
	}

	if got := declaredR2Jurisdiction(cfg, "unknown"); got != "" {
		t.Errorf("unknown bucket = %q, want empty", got)
	}
}
