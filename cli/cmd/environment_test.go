package cmd

import (
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestApplyEnvironmentOverride(t *testing.T) {
	t.Run("empty keeps the configured value", func(t *testing.T) {
		cfg := new(config.NextDeployConfig)

		cfg.App.Environment = "production"

		err := applyEnvironmentOverride(cfg, "")
		if err != nil {
			t.Fatal(err)
		}

		if cfg.App.Environment != "production" {
			t.Errorf("environment = %q, want production", cfg.App.Environment)
		}
	})

	t.Run("override wins", func(t *testing.T) {
		cfg := new(config.NextDeployConfig)

		cfg.App.Environment = "production"

		err := applyEnvironmentOverride(cfg, "pr-42")
		if err != nil {
			t.Fatal(err)
		}

		if cfg.App.Environment != "pr-42" {
			t.Errorf("environment = %q, want pr-42", cfg.App.Environment)
		}
	})

	t.Run("surrounding whitespace is trimmed", func(t *testing.T) {
		cfg := new(config.NextDeployConfig)

		err := applyEnvironmentOverride(cfg, "  staging  ")
		if err != nil {
			t.Fatal(err)
		}

		if cfg.App.Environment != "staging" {
			t.Errorf("environment = %q, want staging", cfg.App.Environment)
		}
	})

	// The value is concatenated into Cloudflare resource names. Rejecting
	// early beats letting sanitizeCFName mangle it — otherwise `-e Foo/Bar`
	// and `-e foo-bar` would silently collide on one stack.
	t.Run("rejects values that would be mangled", func(t *testing.T) {
		for _, bad := range []string{"Foo/Bar", "PR-42", "pr_42", "-lead", "trail-", "a b", ""} {
			if bad == "" {
				continue // empty is the documented no-op.
			}

			cfg := new(config.NextDeployConfig)

			cfg.App.Environment = "production"

			err := applyEnvironmentOverride(cfg, bad)
			if err == nil {
				t.Errorf("expected %q to be rejected", bad)
			}

			if cfg.App.Environment != "production" {
				t.Errorf("%q: config mutated despite the error", bad)
			}
		}
	})

	t.Run("accepts realistic environment names", func(t *testing.T) {
		for _, ok := range []string{"pr-42", "staging", "production", "pr-1", "a", "preview-2024-01"} {
			cfg := new(config.NextDeployConfig)

			err := applyEnvironmentOverride(cfg, ok)
			if err != nil {
				t.Errorf("%q should be accepted: %v", ok, err)
			}
		}
	})
}

func TestApplyEnvironmentOverride_ScopesSelfHostedWorkflows(t *testing.T) {
	newCfg := func() *config.NextDeployConfig {
		cfg := new(config.NextDeployConfig)
		cfg.App.Name = "myapp"
		cfg.App.Environment = "production"
		cfg.Serverless = new(config.ServerlessConfig)
		cfg.Serverless.Provider = providerCloudflare
		// No resources block: workflows must still be scoped.
		cfg.Serverless.Cloudflare = new(config.CloudflareConfig)
		cfg.Serverless.Cloudflare.Bindings = new(config.CFBindings)
		cfg.Serverless.Cloudflare.Bindings.Workflows = []config.CFWorkflowBinding{
			{Name: "ingest", Binding: "INGEST", ClassName: "Ingest", ScriptName: ""},
			{Name: "billing", Binding: "BILLING", ClassName: "Billing", ScriptName: "billing-worker"},
		}

		return cfg
	}

	cfg := newCfg()

	err := applyEnvironmentOverride(cfg, "pr-42")
	if err != nil {
		t.Fatal(err)
	}

	wfs := cfg.Serverless.Cloudflare.Bindings.Workflows
	if wfs[0].Name != "ingest-pr-42" {
		t.Fatalf("self-hosted workflow not env-scoped: %q", wfs[0].Name)
	}

	if wfs[1].Name != "billing" {
		t.Fatalf("workflow on an explicit script_name must not be renamed: %q", wfs[1].Name)
	}

	prod := newCfg()

	err = applyEnvironmentOverride(prod, "production")
	if err != nil {
		t.Fatal(err)
	}

	if got := prod.Serverless.Cloudflare.Bindings.Workflows[0].Name; got != "ingest" {
		t.Fatalf("production workflow must keep its name, got %q", got)
	}
}

func TestApplyEnvironmentOverride_CloudflareIsolationAndOverrides(t *testing.T) {
	cfg := envTestIsolationConfig()

	err := applyEnvironmentOverride(cfg, "pr-42")
	if err != nil {
		t.Fatalf("applyEnvironmentOverride: %v", err)
	}

	cloudflare := cfg.Serverless.Cloudflare
	if len(cloudflare.CustomDomains) != 0 || len(cloudflare.Routes) != 0 {
		t.Fatalf("expected prod custom_domains/routes stripped for preview, got %+v %+v", cloudflare.CustomDomains, cloudflare.Routes)
	}

	if len(cloudflare.Resources.DNS) != 0 || cloudflare.Resources.ZoneSettings != nil {
		t.Fatal("expected prod DNS and zone_settings stripped for preview")
	}

	if cloudflare.WorkersDev == nil || !*cloudflare.WorkersDev || cloudflare.Placement == nil || cloudflare.Placement.Mode != "smart" {
		t.Fatalf("expected preview fallback override to apply, got workersDev=%v placement=%+v", cloudflare.WorkersDev, cloudflare.Placement)
	}

	if cloudflare.Resources.D1[0].Name != "app-db-pr-42" || cloudflare.Resources.D1[1].Name != "shared-analytics" {
		t.Fatalf("unexpected D1 scoping: %+v", cloudflare.Resources.D1)
	}

	if cloudflare.Bindings.D1[0].Ref != "app-db-pr-42" || cloudflare.Bindings.D1[1].Ref != "shared-analytics" {
		t.Fatalf("unexpected D1 binding rewrite: %+v", cloudflare.Bindings.D1)
	}

	if cloudflare.Bindings.KV[0].Ref != "sessions-pr-42" || cloudflare.Bindings.R2[0].Ref != "uploads-pr-42" {
		t.Fatalf("unexpected KV/R2 binding rewrite: kv=%+v r2=%+v", cloudflare.Bindings.KV, cloudflare.Bindings.R2)
	}

	if cloudflare.Bindings.Queues.Producers[0].Queue != "jobs-pr-42" || cloudflare.Bindings.Queues.Consumers[0].DeadLetterQueue != "jobs-dlq-pr-42" {
		t.Fatalf("unexpected queue binding rewrite: %+v", cloudflare.Bindings.Queues)
	}

	if cloudflare.Bindings.Vectorize[0].Index != "docs-idx-pr-42" || cloudflare.Bindings.AI[0].Gateway.ID != "main-gw-pr-42" {
		t.Fatalf("unexpected vectorize/ai rewrite: vec=%+v ai=%+v", cloudflare.Bindings.Vectorize, cloudflare.Bindings.AI)
	}
}

// envTestIsolationConfig is a production Cloudflare config with routing,
// resources (one shared) and bindings that reference them, plus a "preview"
// override for pr-* environments. Built with new() so only the fields under
// test are set.
func envTestIsolationConfig() *config.NextDeployConfig {
	cloudflare := new(config.CloudflareConfig)
	cloudflare.CustomDomains = []config.CFCustomDomain{{Hostname: "myapp.com", ZoneID: "", ZoneName: ""}}
	cloudflare.Routes = []config.CFRoute{{Pattern: "myapp.com/*", Zone: ""}}
	cloudflare.Resources = envTestResources()
	cloudflare.Bindings = envTestBindings()

	workersDev := true
	preview := new(config.CFEnvironmentOverride)
	preview.WorkersDev = &workersDev
	preview.Placement = &config.CFPlacement{Mode: "smart"}
	cloudflare.Environments = map[string]*config.CFEnvironmentOverride{"preview": preview}

	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "myapp"
	cfg.App.Environment = "production"
	cfg.App.Domain.Name = "myapp.com"
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Provider = providerCloudflare
	cfg.Serverless.Cloudflare = cloudflare

	return cfg
}

func envTestResources() *config.CFResources {
	appDB := new(config.CFD1Resource)
	appDB.Name = "app-db"

	analytics := new(config.CFD1Resource)
	analytics.Name = "shared-analytics"
	analytics.Shared = true

	sessions := new(config.CFKVResource)
	sessions.Name = "sessions"

	uploads := new(config.CFR2Resource)
	uploads.Name = "uploads"

	jobs := new(config.CFQueueResource)
	jobs.Name = "jobs"

	jobsDLQ := new(config.CFQueueResource)
	jobsDLQ.Name = "jobs-dlq"

	docsIdx := new(config.CFVectorizeResource)
	docsIdx.Name, docsIdx.Dimensions, docsIdx.Metric = "docs-idx", 768, "cosine"

	gateway := new(config.CFAIGatewayResource)
	gateway.Slug = "main-gw"

	record := new(config.CFDNSRecord)
	record.Zone, record.Name, record.Type, record.Content = "myapp.com", "@", "A", "1.2.3.4"

	res := new(config.CFResources)
	res.D1 = []config.CFD1Resource{*appDB, *analytics}
	res.KV = []config.CFKVResource{*sessions}
	res.R2 = []config.CFR2Resource{*uploads}
	res.Queues = []config.CFQueueResource{*jobs, *jobsDLQ}
	res.Vectorize = []config.CFVectorizeResource{*docsIdx}
	res.AIGateway = []config.CFAIGatewayResource{*gateway}
	res.DNS = []config.CFDNSRecord{*record}
	res.ZoneSettings = &config.CFZoneSettings{Zone: "myapp.com", MinTTL: 60}

	return res
}

func envTestBindings() *config.CFBindings {
	sessions := new(config.CFKVBinding)
	sessions.Name, sessions.Ref = "SESSIONS", "sessions"

	uploads := new(config.CFR2Binding)
	uploads.Name, uploads.Ref = "UPLOADS", "uploads"

	vec := new(config.CFVectorizeBinding)
	vec.Name, vec.Index = "IDX", "docs-idx"

	producer := new(config.CFQueueProducer)
	producer.Name, producer.Queue = "JOBS", "jobs"

	consumer := new(config.CFQueueConsumer)
	consumer.Queue, consumer.DeadLetterQueue = "jobs", "jobs-dlq"

	bindings := new(config.CFBindings)
	bindings.D1 = []config.CFD1Binding{
		{Name: "DB", Ref: "app-db", ID: ""},
		{Name: "ANALYTICS", Ref: "shared-analytics", ID: ""},
	}
	bindings.KV = []config.CFKVBinding{*sessions}
	bindings.R2 = []config.CFR2Binding{*uploads}
	bindings.Vectorize = []config.CFVectorizeBinding{*vec}
	bindings.AI = []config.CFAIBinding{{Name: "AI", Gateway: &config.CFAIGatewayID{ID: "main-gw"}}}
	bindings.Queues = &config.CFQueueBindings{
		Producers: []config.CFQueueProducer{*producer},
		Consumers: []config.CFQueueConsumer{*consumer},
	}

	return bindings
}
