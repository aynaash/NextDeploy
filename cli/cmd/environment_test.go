package cmd

import (
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"
)

func TestApplyEnvironmentOverride(t *testing.T) {
	t.Run("empty keeps the configured value", func(t *testing.T) {
		cfg := &config.NextDeployConfig{}
		cfg.App.Environment = "production"
		if err := applyEnvironmentOverride(cfg, ""); err != nil {
			t.Fatal(err)
		}
		if cfg.App.Environment != "production" {
			t.Errorf("environment = %q, want production", cfg.App.Environment)
		}
	})

	t.Run("override wins", func(t *testing.T) {
		cfg := &config.NextDeployConfig{}
		cfg.App.Environment = "production"
		if err := applyEnvironmentOverride(cfg, "pr-42"); err != nil {
			t.Fatal(err)
		}
		if cfg.App.Environment != "pr-42" {
			t.Errorf("environment = %q, want pr-42", cfg.App.Environment)
		}
	})

	t.Run("surrounding whitespace is trimmed", func(t *testing.T) {
		cfg := &config.NextDeployConfig{}
		if err := applyEnvironmentOverride(cfg, "  staging  "); err != nil {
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
				continue // empty is the documented no-op
			}
			cfg := &config.NextDeployConfig{}
			cfg.App.Environment = "production"
			if err := applyEnvironmentOverride(cfg, bad); err == nil {
				t.Errorf("expected %q to be rejected", bad)
			}
			if cfg.App.Environment != "production" {
				t.Errorf("%q: config mutated despite the error", bad)
			}
		}
	})

	t.Run("accepts realistic environment names", func(t *testing.T) {
		for _, ok := range []string{"pr-42", "staging", "production", "pr-1", "a", "preview-2024-01"} {
			cfg := &config.NextDeployConfig{}
			if err := applyEnvironmentOverride(cfg, ok); err != nil {
				t.Errorf("%q should be accepted: %v", ok, err)
			}
		}
	})
}

func TestApplyEnvironmentOverride_ScopesSelfHostedWorkflows(t *testing.T) {
	newCfg := func() *config.NextDeployConfig {
		return &config.NextDeployConfig{
			App: config.AppConfig{Name: "myapp", Environment: "production"},
			Serverless: &config.ServerlessConfig{
				Provider: "cloudflare",
				Cloudflare: &config.CloudflareConfig{
					// No resources block: workflows must still be scoped.
					Bindings: &config.CFBindings{
						Workflows: []config.CFWorkflowBinding{
							{Name: "ingest", Binding: "INGEST", ClassName: "Ingest"},
							{Name: "billing", Binding: "BILLING", ClassName: "Billing", ScriptName: "billing-worker"},
						},
					},
				},
			},
		}
	}

	cfg := newCfg()
	if err := applyEnvironmentOverride(cfg, "pr-42"); err != nil {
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
	if err := applyEnvironmentOverride(prod, "production"); err != nil {
		t.Fatal(err)
	}
	if got := prod.Serverless.Cloudflare.Bindings.Workflows[0].Name; got != "ingest" {
		t.Fatalf("production workflow must keep its name, got %q", got)
	}
}

func TestApplyEnvironmentOverride_CloudflareIsolationAndOverrides(t *testing.T) {
	wdev := true
	cfg := &config.NextDeployConfig{
		App: config.AppConfig{
			Name:        "myapp",
			Environment: "production",
			Domain:      config.DomainConfig{Name: "myapp.com"},
		},
		Serverless: &config.ServerlessConfig{
			Provider: "cloudflare",
			Cloudflare: &config.CloudflareConfig{
				CustomDomains: []config.CFCustomDomain{{Hostname: "myapp.com"}},
				Routes:        []config.CFRoute{{Pattern: "myapp.com/*"}},
				Resources: &config.CFResources{
					D1: []config.CFD1Resource{
						{Name: "app-db"},
						{Name: "shared-analytics", Shared: true},
					},
					KV:           []config.CFKVResource{{Name: "sessions"}},
					R2:           []config.CFR2Resource{{Name: "uploads"}},
					Queues:       []config.CFQueueResource{{Name: "jobs"}, {Name: "jobs-dlq"}},
					Vectorize:    []config.CFVectorizeResource{{Name: "docs-idx", Dimensions: 768, Metric: "cosine"}},
					AIGateway:    []config.CFAIGatewayResource{{Slug: "main-gw"}},
					DNS:          []config.CFDNSRecord{{Zone: "myapp.com", Name: "@", Type: "A", Content: "1.2.3.4"}},
					ZoneSettings: &config.CFZoneSettings{Zone: "myapp.com", MinTTL: 60},
				},
				Bindings: &config.CFBindings{
					D1:        []config.CFD1Binding{{Name: "DB", Ref: "app-db"}, {Name: "ANALYTICS", Ref: "shared-analytics"}},
					KV:        []config.CFKVBinding{{Name: "SESSIONS", Ref: "sessions"}},
					R2:        []config.CFR2Binding{{Name: "UPLOADS", Ref: "uploads"}},
					Vectorize: []config.CFVectorizeBinding{{Name: "IDX", Index: "docs-idx"}},
					AI:        []config.CFAIBinding{{Name: "AI", Gateway: &config.CFAIGatewayID{ID: "main-gw"}}},
					Queues: &config.CFQueueBindings{
						Producers: []config.CFQueueProducer{{Name: "JOBS", Queue: "jobs"}},
						Consumers: []config.CFQueueConsumer{{Queue: "jobs", DeadLetterQueue: "jobs-dlq"}},
					},
				},
				Environments: map[string]*config.CFEnvironmentOverride{
					"preview": {
						WorkersDev: &wdev,
						Placement:  &config.CFPlacement{Mode: "smart"},
					},
				},
			},
		},
	}

	if err := applyEnvironmentOverride(cfg, "pr-42"); err != nil {
		t.Fatalf("applyEnvironmentOverride: %v", err)
	}
	cf := cfg.Serverless.Cloudflare
	if len(cf.CustomDomains) != 0 || len(cf.Routes) != 0 {
		t.Fatalf("expected prod custom_domains/routes stripped for preview, got %+v %+v", cf.CustomDomains, cf.Routes)
	}
	if len(cf.Resources.DNS) != 0 || cf.Resources.ZoneSettings != nil {
		t.Fatal("expected prod DNS and zone_settings stripped for preview")
	}
	if cf.WorkersDev == nil || !*cf.WorkersDev || cf.Placement == nil || cf.Placement.Mode != "smart" {
		t.Fatalf("expected preview fallback override to apply, got workersDev=%v placement=%+v", cf.WorkersDev, cf.Placement)
	}
	if cf.Resources.D1[0].Name != "app-db-pr-42" || cf.Resources.D1[1].Name != "shared-analytics" {
		t.Fatalf("unexpected D1 scoping: %+v", cf.Resources.D1)
	}
	if cf.Bindings.D1[0].Ref != "app-db-pr-42" || cf.Bindings.D1[1].Ref != "shared-analytics" {
		t.Fatalf("unexpected D1 binding rewrite: %+v", cf.Bindings.D1)
	}
	if cf.Bindings.KV[0].Ref != "sessions-pr-42" || cf.Bindings.R2[0].Ref != "uploads-pr-42" {
		t.Fatalf("unexpected KV/R2 binding rewrite: kv=%+v r2=%+v", cf.Bindings.KV, cf.Bindings.R2)
	}
	if cf.Bindings.Queues.Producers[0].Queue != "jobs-pr-42" || cf.Bindings.Queues.Consumers[0].DeadLetterQueue != "jobs-dlq-pr-42" {
		t.Fatalf("unexpected queue binding rewrite: %+v", cf.Bindings.Queues)
	}
	if cf.Bindings.Vectorize[0].Index != "docs-idx-pr-42" || cf.Bindings.AI[0].Gateway.ID != "main-gw-pr-42" {
		t.Fatalf("unexpected vectorize/ai rewrite: vec=%+v ai=%+v", cf.Bindings.Vectorize, cf.Bindings.AI)
	}
}
