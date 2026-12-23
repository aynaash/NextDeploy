package cloudflare

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/cache"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

const (
	providerDomainsKey = "PUT /accounts/" + providerTestAccountID + "/workers/domains"
	providerZonesKey   = "GET /zones"
	providerRoutesKey  = "GET /zones/zone-1/workers/routes"
	providerRouteNew   = "POST /zones/zone-1/workers/routes"
	providerPurgeKey   = "POST /zones/zone-1/purge_cache"
)

func providerZoneReply(ids ...string) providerFakeReply {
	zones := make([]any, 0, len(ids))
	for _, id := range ids {
		zones = append(zones, map[string]any{"id": id, "name": "example.com"})
	}

	return providerFakeReply{status: http.StatusOK, body: map[string]any{
		"success": true, "errors": []any{}, "messages": []any{}, "result": zones,
		"result_info": map[string]any{"page": 1, "per_page": 20, "count": len(ids), "total_count": len(ids)},
	}}
}

func providerDomainOK() providerFakeRoute {
	return providerStatic(providerCFOK(map[string]any{"id": "dom-1", "hostname": "example.com"}))
}

func TestProviderCloudflareBlockHelpers(t *testing.T) {
	cfg := newProviderTestConfig("")
	if providerCloudflareBlock(cfg) != nil || firstCustomDomainHostname(nil) != "" {
		t.Fatal("no serverless block must yield nil / empty")
	}

	cfBlock := newProviderTestCloudflareConfig(cfg)
	if providerCloudflareBlock(cfg) != cfBlock || firstCustomDomainHostname(cfBlock) != "" {
		t.Fatal("empty cloudflare block")
	}

	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "a.example.com", ZoneID: "", ZoneName: ""}}
	if firstCustomDomainHostname(cfBlock) != "a.example.com" {
		t.Fatal("first custom domain")
	}
}

func TestProviderAttachEdgeRoutes_NonProduction(t *testing.T) {
	t.Run("nothing declared stays on workers.dev", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, nil)
		provider, logs := newProviderTestProvider(t, srv)
		provider.environment = "pr-7"

		cfg := newProviderTestConfig("pr-7")
		cfg.App.Domain.Name = "example.com"

		provider.attachEdgeRoutes(t.Context(), providerTestWorker, cfg, nil)

		if len(fake.calls) != 0 || !strings.Contains(logs.String(), `non-production environment "pr-7"`) {
			t.Fatalf("calls=%v logs:\n%s", fake.calls, logs.String())
		}
	})

	t.Run("declared edge is attached with env-scoped warnings", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, logs := newProviderTestProvider(t, srv)
		provider.environment = "staging"

		cfBlock := new(config.CloudflareConfig)
		cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "staging.example.com", ZoneID: "", ZoneName: ""}}
		cfBlock.Routes = []config.CFRoute{{Pattern: "staging.example.com/*", Zone: "example.com"}}

		provider.attachEdgeRoutes(t.Context(), providerTestWorker, newProviderTestConfig("staging"), cfBlock)

		if !strings.Contains(logs.String(), "Failed to attach env custom domain staging.example.com") ||
			!strings.Contains(logs.String(), "Failed to set env worker route staging.example.com/*") {
			t.Fatalf("logs:\n%s", logs.String())
		}
	})
}

func TestProviderAttachEdgeRoutes_ProductionDeclared(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerDomainsKey: providerDomainOK()})
	provider, logs := newProviderTestProvider(t, srv)

	cfBlock := new(config.CloudflareConfig)
	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "app.example.com", ZoneID: "zone-9", ZoneName: ""}}
	cfBlock.Routes = []config.CFRoute{{Pattern: "api.example.com/*", Zone: ""}}

	cfg := newProviderTestConfig("")
	cfg.App.Domain.Name = "example.com" // ignored: an explicit edge block wins.

	provider.attachEdgeRoutes(t.Context(), providerTestWorker, cfg, cfBlock)

	body := string(fake.bodyOf(providerDomainsKey))
	if !strings.Contains(body, `"zone_id":"zone-9"`) || !strings.Contains(body, `"override_existing_origin":true`) {
		t.Fatalf("declared domain body = %s", body)
	}

	if !strings.Contains(logs.String(), "Custom domain attached: app.example.com") ||
		!strings.Contains(logs.String(), "Failed to set worker route api.example.com/*") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

func TestProviderAttachEdgeRoutes_AutoAttach(t *testing.T) {
	tests := []struct {
		name     string
		reply    providerFakeRoute
		wantLog  string
		attached bool
	}{
		{name: "success", reply: providerDomainOK(), wantLog: "Custom domain attached: www.example.com", attached: true},
		{
			name:    "conflict is skipped",
			reply:   providerStatic(providerCFError(http.StatusConflict, 100117, "in use")),
			wantLog: "Auto-attach custom domain example.com skipped", attached: false,
		},
		{
			name:    "other failure is reported",
			reply:   providerStatic(providerCFError(http.StatusForbidden, 10000, "denied")),
			wantLog: "Auto-attach custom domain www.example.com failed (non-fatal)", attached: false,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerDomainsKey: testCase.reply})
			provider, logs := newProviderTestProvider(t, srv)

			cfg := newProviderTestConfig("")
			cfg.App.Domain.Name = "example.com"

			attached := provider.attachEdgeRoutes(t.Context(), providerTestWorker, cfg, nil)
			if attached != testCase.attached {
				t.Fatalf("attached = %v, want %v", attached, testCase.attached)
			}

			if !strings.Contains(logs.String(), testCase.wantLog) {
				t.Fatalf("logs:\n%s", logs.String())
			}

			body := string(fake.bodyOf(providerDomainsKey))
			if !strings.Contains(body, `"override_existing_dns_record":false`) {
				t.Fatalf("derived hostnames must not take over records; body = %s", body)
			}
		})
	}
}

func TestProviderZoneNameFromHostnameFallbacks(t *testing.T) {
	tests := map[string]string{
		"":                  "",
		"shop.example.com.": "example.com",
		"example.co.uk":     "example.co.uk",
		"co.uk":             "co.uk",
		"x..example.com":    "example.com",
	}
	for host, want := range tests {
		if got := zoneNameFromHostname(host); got != want {
			t.Fatalf("zoneNameFromHostname(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestProviderEnsureWorkerRouteForZone(t *testing.T) {
	existing := providerStatic(providerCFOK([]any{
		map[string]any{"id": "r1", "pattern": "example.com/*", "script": providerTestWorker},
	}))

	tests := []struct {
		name       string
		routes     map[string]providerFakeRoute
		wantCreate bool
		wantErr    string
	}{
		{
			name:       "identical route exists",
			routes:     map[string]providerFakeRoute{providerZonesKey: providerStatic(providerZoneReply("zone-1")), providerRoutesKey: existing},
			wantCreate: false,
			wantErr:    "",
		},
		{
			name: "route is created",
			routes: map[string]providerFakeRoute{
				providerZonesKey:  providerStatic(providerZoneReply("zone-1")),
				providerRoutesKey: providerStatic(providerCFOK([]any{})),
				providerRouteNew:  providerStatic(providerCFOK(map[string]any{"id": "r2", "pattern": "example.com/*"})),
			},
			wantCreate: true,
			wantErr:    "",
		},
		{
			name: "create failure",
			routes: map[string]providerFakeRoute{
				providerZonesKey:  providerStatic(providerZoneReply("zone-1")),
				providerRoutesKey: providerStatic(providerCFOK([]any{})),
			},
			wantCreate: true,
			wantErr:    "create route example.com/*",
		},
		{
			name: "list failure",
			routes: map[string]providerFakeRoute{
				providerZonesKey: providerStatic(providerZoneReply("zone-1")),
			},
			wantCreate: false,
			wantErr:    "list routes",
		},
		{
			name:       "zone missing",
			routes:     map[string]providerFakeRoute{providerZonesKey: providerStatic(providerZoneReply())},
			wantCreate: false,
			wantErr:    "no Cloudflare zone found for domain: example.com",
		},
		{
			name:       "zone lookup failure",
			routes:     nil,
			wantCreate: false,
			wantErr:    "list zones for example.com",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fake, srv := newProviderFakeCF(t, testCase.routes)
			provider, _ := newProviderTestProvider(t, srv)

			err := provider.ensureWorkerRouteForZone(t.Context(), providerTestWorker, "example.com/*", "")

			if fake.called(providerRouteNew) != testCase.wantCreate {
				t.Fatalf("create called = %v, want %v", fake.called(providerRouteNew), testCase.wantCreate)
			}

			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}
		})
	}
}

func TestProviderGetZoneIDSentinel(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerZonesKey: providerStatic(providerZoneReply())})
	provider, _ := newProviderTestProvider(t, srv)

	_, err := provider.getZoneID(t.Context(), "nowhere.dev")
	if !errors.Is(err, errCFZoneNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderCachePurgeConfigAndDomain(t *testing.T) {
	cfg := newProviderTestConfig("")
	if cachePurgeConfig(cfg) != nil || cachePurgeDomain(cfg) != "" {
		t.Fatal("empty config")
	}

	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.CachePurge = new(config.CFCachePurge)
	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "cdn.example.com", ZoneID: "", ZoneName: ""}}

	if cachePurgeConfig(cfg) != cfBlock.CachePurge || cachePurgeDomain(cfg) != "cdn.example.com" {
		t.Fatal("custom domain fallback")
	}

	cfg.App.Domain.Name = "example.com"
	if cachePurgeDomain(cfg) != "example.com" {
		t.Fatal("app domain wins")
	}
}

func providerPurge(strategy string, hosts, prefixes, tags []string) *config.CFCachePurge {
	purge := new(config.CFCachePurge)
	purge.Strategy = strategy
	purge.Hosts = hosts
	purge.Prefixes = prefixes
	purge.Tags = tags

	return purge
}

func TestProviderBuildCachePurgeBody(t *testing.T) {
	tests := []struct {
		name      string
		purge     *config.CFCachePurge
		domain    string
		wantLabel string
	}{
		{name: "nil config", purge: nil, domain: "example.com", wantLabel: cachePurgeModeEverything},
		{name: "hosts from domain", purge: providerPurge(" Hosts ", nil, nil, nil), domain: "example.com", wantLabel: cachePurgeModeHosts},
		{name: "hosts without domain", purge: providerPurge("hosts", nil, nil, nil), domain: "", wantLabel: cachePurgeModeEverything},
		{name: "prefixes", purge: providerPurge("prefixes", nil, []string{"example.com/blog"}, nil), domain: "", wantLabel: cachePurgeModePrefixes},
		{name: "empty prefixes", purge: providerPurge("prefixes", nil, nil, nil), domain: "", wantLabel: cachePurgeModeEverything},
		{name: "tags", purge: providerPurge("tags", nil, nil, []string{"blog"}), domain: "", wantLabel: cachePurgeModeTags},
		{name: "empty tags", purge: providerPurge("tags", nil, nil, nil), domain: "", wantLabel: cachePurgeModeEverything},
		{name: "unknown strategy", purge: providerPurge("bogus", nil, nil, nil), domain: "", wantLabel: cachePurgeModeEverything},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			body, label := buildCachePurgeBody(testCase.purge, testCase.domain)
			if label != testCase.wantLabel || body == nil {
				t.Fatalf("label = %q, want %q", label, testCase.wantLabel)
			}
		})
	}

	body, _ := buildCachePurgeBody(providerPurge("hosts", nil, nil, nil), "example.com")

	byHost, ok := body.(cache.CachePurgeParamsBodyCachePurgeFlexPurgeByHostnames)
	if !ok || !slices.Equal(byHost.Hosts.Value, []string{"example.com", "www.example.com"}) {
		t.Fatalf("hosts body = %#v", body)
	}

	explicit := cachePurgeHosts(providerPurge("hosts", []string{"a.example.com"}, nil, nil), "example.com")
	if !slices.Equal(explicit, []string{"a.example.com"}) {
		t.Fatalf("explicit hosts = %v", explicit)
	}
}

func TestProviderPurgeZoneCache(t *testing.T) {
	scopedRejected := providerCFError(http.StatusBadRequest, 1107, "not allowed on this plan")

	t.Run("scoped purge success", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerPurgeKey: providerStatic(providerCFOK(map[string]any{"id": "p1"})),
		})
		provider, _ := newProviderTestProvider(t, srv)

		label, err := provider.purgeZoneCache(t.Context(), "zone-1", providerPurge("tags", nil, nil, []string{"x"}), "")
		if err != nil || label != cachePurgeModeTags {
			t.Fatalf("label=%q err=%v", label, err)
		}
	})

	t.Run("plan-gated scoped purge falls back", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerPurgeKey: func(_ *http.Request, body []byte) providerFakeReply {
				if strings.Contains(string(body), "purge_everything") {
					return providerCFOK(map[string]any{"id": "p1"})
				}

				return scopedRejected
			},
		})
		provider, logs := newProviderTestProvider(t, srv)

		label, err := provider.purgeZoneCache(t.Context(), "zone-1", providerPurge("tags", nil, nil, []string{"x"}), "")
		if err != nil || label != cachePurgeModeFallback || !strings.Contains(logs.String(), "falling back") {
			t.Fatalf("label=%q err=%v logs:\n%s", label, err, logs.String())
		}
	})

	t.Run("fallback failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerPurgeKey: providerStatic(scopedRejected)})
		provider, _ := newProviderTestProvider(t, srv)

		_, err := provider.purgeZoneCache(t.Context(), "zone-1", providerPurge("tags", nil, nil, []string{"x"}), "")
		if err == nil || !strings.Contains(err.Error(), "purge everything (fallback)") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("everything failure does not retry", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerPurgeKey: providerStatic(scopedRejected)})
		provider, _ := newProviderTestProvider(t, srv)

		label, err := provider.purgeZoneCache(t.Context(), "zone-1", nil, "")
		if err == nil || label != cachePurgeModeEverything {
			t.Fatalf("label=%q err=%v", label, err)
		}
	})
}

func TestProviderInvalidateCache(t *testing.T) {
	t.Run("non-production never purges", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)
		provider.environment = "pr-1"

		cfg := newProviderTestConfig("pr-1")
		cfg.App.Domain.Name = "example.com"

		err := provider.InvalidateCache(t.Context(), cfg)
		if err != nil || len(fake.calls) != 0 {
			t.Fatalf("err=%v calls=%v", err, fake.calls)
		}
	})

	t.Run("strategy none", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)

		cfg := newProviderTestConfig("")
		cfg.App.Domain.Name = "example.com"
		newProviderTestCloudflareConfig(cfg).CachePurge = providerPurge(" NONE ", nil, nil, nil)

		err := provider.InvalidateCache(t.Context(), cfg)
		if err != nil || len(fake.calls) != 0 {
			t.Fatalf("err=%v calls=%v", err, fake.calls)
		}
	})

	t.Run("no domain", func(t *testing.T) {
		fake, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.InvalidateCache(t.Context(), newProviderTestConfig(""))
		if err != nil || len(fake.calls) != 0 {
			t.Fatalf("err=%v calls=%v", err, fake.calls)
		}
	})

	t.Run("purges the zone", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerZonesKey: providerStatic(providerZoneReply("zone-1")),
			providerPurgeKey: providerStatic(providerCFOK(map[string]any{"id": "p1"})),
		})
		provider, logs := newProviderTestProvider(t, srv)

		cfg := newProviderTestConfig("")
		cfg.App.Domain.Name = "www.example.com"

		err := provider.InvalidateCache(t.Context(), cfg)
		if err != nil || !strings.Contains(logs.String(), "cache purged for zone zone-1 (mode=everything)") {
			t.Fatalf("err=%v logs:\n%s", err, logs.String())
		}
	})

	// A token without Cache Purge gets the fix, not just "401 Unauthorized".
	t.Run("denied purge names the missing permission", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerZonesKey: providerStatic(providerZoneReply("zone-1")),
			providerPurgeKey: providerStatic(providerCFError(http.StatusUnauthorized, 10000, "Authentication error")),
		})
		provider, _ := newProviderTestProvider(t, srv)

		cfg := newProviderTestConfig("")
		cfg.App.Domain.Name = "www.example.com"

		err := provider.InvalidateCache(t.Context(), cfg)
		if !errors.Is(err, errCFPurgeDenied) ||
			!strings.Contains(err.Error(), "Cache Purge → Purge for example.com") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("zone lookup failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerZonesKey: providerStatic(providerZoneReply())})
		provider, _ := newProviderTestProvider(t, srv)

		cfg := newProviderTestConfig("")
		cfg.App.Domain.Name = "example.com"

		err := provider.InvalidateCache(t.Context(), cfg)
		if !errors.Is(err, errCFZoneNotFound) || !strings.Contains(err.Error(), "failed to find zone for example.com") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("purge failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerZonesKey: providerStatic(providerZoneReply("zone-1")),
		})
		provider, _ := newProviderTestProvider(t, srv)

		cfg := newProviderTestConfig("")
		cfg.App.Domain.Name = "example.com"

		err := provider.InvalidateCache(t.Context(), cfg)
		if err == nil || !strings.Contains(err.Error(), "cache purge failed") {
			t.Fatalf("err = %v", err)
		}
	})
}

var errTestPurgeNetwork = errors.New("network down")

func TestExplainPurgeDenied(t *testing.T) {
	got := explainPurgeDenied(errTestPurgeNetwork, "example.com")
	if !errors.Is(got, errTestPurgeNetwork) || errors.Is(got, errCFPurgeDenied) {
		t.Errorf("non-API error must pass through, got %v", got)
	}

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		apiErr := &cloudflare.Error{StatusCode: status}

		got = explainPurgeDenied(apiErr, "example.com")
		if !errors.Is(got, errCFPurgeDenied) || !errors.Is(got, apiErr) {
			t.Errorf("status %d: got %v", status, got)
		}
	}

	server := &cloudflare.Error{StatusCode: http.StatusInternalServerError}

	got = explainPurgeDenied(server, "example.com")
	if errors.Is(got, errCFPurgeDenied) {
		t.Errorf("a 500 is not a permission problem: %v", got)
	}
}
