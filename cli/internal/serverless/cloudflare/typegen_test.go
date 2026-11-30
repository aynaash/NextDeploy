package cloudflare

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"
)

func TestGenerateEnvDTS_AllBindingsAndSecrets(t *testing.T) {
	cfg := &config.NextDeployConfig{
		Serverless: &config.ServerlessConfig{
			Provider: "cloudflare",
			Cloudflare: &config.CloudflareConfig{
				StaticAssets: &config.CFStaticAssets{Mode: "workers_assets"},
				Bindings: &config.CFBindings{
					R2:                 []config.CFR2Binding{{Name: "UPLOADS", Bucket: "b"}},
					D1:                 []config.CFD1Binding{{Name: "DB", Ref: "db"}},
					KV:                 []config.CFKVBinding{{Name: "CACHE", Ref: "kv"}},
					Hyperdrive:         []config.CFHyperdriveBinding{{Name: "PG", Ref: "pg"}},
					Queues:             &config.CFQueueBindings{Producers: []config.CFQueueProducer{{Name: "JOBS", Queue: "jobs"}}},
					Vectorize:          []config.CFVectorizeBinding{{Name: "IDX", Index: "idx"}},
					AI:                 []config.CFAIBinding{{Name: "AI"}},
					DurableObjects:     []config.CFDOBinding{{Name: "ROOMS", ClassName: "RoomDO"}},
					Workflows:          []config.CFWorkflowBinding{{Name: "wf", Binding: "ONBOARD", ClassName: "OnboardWF"}},
					Images:             []config.CFImagesBinding{{Name: "IMAGES"}},
					Services:           []config.CFServiceBinding{{Name: "AUTH", Service: "auth"}},
					Browser:            []config.CFBrowserBinding{{Name: "BROWSER"}},
					AnalyticsEngine:    []config.CFAnalyticsEngineBinding{{Name: "METRICS", Dataset: "m"}},
					DispatchNamespaces: []config.CFDispatchNamespaceBinding{{Name: "TENANTS", Namespace: "t"}},
					MTLSCertificates:   []config.CFMTLSBinding{{Name: "CERT", CertificateID: "c"}},
					RateLimiters:       []config.CFRateLimiterBinding{{Name: "RL", NamespaceID: "1", Limit: 10, Period: 60}},
					SecretsStore:       []config.CFSecretStoreBinding{{Name: "STRIPE", StoreID: "s", SecretName: "k"}},
					VersionMetadata:    &config.CFVersionMetadataBinding{Name: "CF_VERSION_METADATA"},
					PlainText:          []config.CFPlainTextBinding{{Name: "APP_ENV", Value: "prod"}},
				},
			},
		},
	}

	dts := GenerateEnvDTS(cfg, []string{"DATABASE_URL", "APP_ENV"})
	for _, want := range []string{
		"ASSETS: R2Bucket;",
		"STATIC_ASSETS: Fetcher;",
		"UPLOADS: R2Bucket;",
		"DB: D1Database;",
		"CACHE: KVNamespace;",
		"PG: Hyperdrive;",
		"JOBS: Queue<unknown>;",
		"IDX: VectorizeIndex;",
		"AI: Ai;",
		"ROOMS: DurableObjectNamespace;",
		"ONBOARD: Workflow;",
		"IMAGES: ImagesBinding;",
		"AUTH: Fetcher;",
		"BROWSER: Fetcher;",
		"METRICS: AnalyticsEngineDataset;",
		"TENANTS: DispatchNamespace;",
		"CERT: Fetcher;",
		"RL: { limit(options: { key: string }): Promise<{ success: boolean }> };",
		"STRIPE: { get(): Promise<string> };",
		"CF_VERSION_METADATA: { id: string; tag: string; timestamp: string };",
		"APP_ENV: string;",
		"DATABASE_URL?: string;",
	} {
		if !strings.Contains(dts, want) {
			t.Errorf("generated d.ts missing %q\n--- got ---\n%s", want, dts)
		}
	}
	// PlainText APP_ENV must not be duplicated as optional secret.
	if strings.Contains(dts, "APP_ENV?: string;") {
		t.Error("PlainText binding should not be duplicated as optional secret")
	}
}
