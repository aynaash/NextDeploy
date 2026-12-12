package cloudflare

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/ingress"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// subzoneAccountZones answers GET /zones like an account that holds
// example.com and the delegated subzone shop.example.com: the name filter
// is an exact match, so each lookup returns that zone or nothing.
func subzoneAccountZones(req *http.Request, _ []byte) providerFakeReply {
	ids := map[string]string{"example.com": "zone-apex", "shop.example.com": "zone-shop"}

	result := []any{}
	if id, ok := ids[req.URL.Query().Get("name")]; ok {
		result = append(result, map[string]any{"id": id, "name": req.URL.Query().Get("name")})
	}

	return providerCFOK(result)
}

func TestZoneForHostPrefersDelegatedSubzone(t *testing.T) {
	cases := map[string]string{
		"shop.example.com":       "zone-shop",
		"api.shop.example.com":   "zone-shop",
		"*.shop.example.com":     "zone-shop",
		"SHOP.example.com.":      "zone-shop",
		"blog.example.com":       "zone-apex",
		"example.com":            "zone-apex",
		"deep.blog.example.com.": "zone-apex",
	}

	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerZonesKey: subzoneAccountZones})
	provider, _ := newProviderTestProvider(t, srv)

	for host, want := range cases {
		zone, err := provider.zoneForHost(t.Context(), host)
		if err != nil || zone.ID != want {
			t.Errorf("zoneForHost(%q) = %+v, %v; want %s", host, zone, err, want)
		}
	}
}

func TestZoneForHostErrors(t *testing.T) {
	t.Run("no zone covers the host", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerZonesKey: subzoneAccountZones})
		provider, _ := newProviderTestProvider(t, srv)

		_, err := provider.zoneForHost(t.Context(), "app.other.dev")
		if !errors.Is(err, errCFZoneNotFound) || !strings.Contains(err.Error(), "app.other.dev") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("lookup failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerZonesKey: providerStatic(providerCFError(http.StatusForbidden, 10000, "denied")),
		})
		provider, _ := newProviderTestProvider(t, srv)

		_, err := provider.zoneForHost(t.Context(), "shop.example.com")
		if err == nil || errors.Is(err, errCFZoneNotFound) || !strings.Contains(err.Error(), "list zones for shop.example.com") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProviderZonesGetZone(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		"GET /zones/zone-shop": providerStatic(providerCFOK(map[string]any{"id": "zone-shop", "name": "shop.example.com"})),
	})
	provider, _ := newProviderTestProvider(t, srv)

	zone, err := providerZones{p: provider}.GetZone(t.Context(), "zone-shop")
	if err != nil || zone.Name != "shop.example.com" {
		t.Fatalf("GetZone = %+v, %v", zone, err)
	}

	_, err = providerZones{p: provider}.GetZone(t.Context(), "zone-missing")
	if err == nil || !strings.Contains(err.Error(), "get zone zone-missing") {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderZonesFindZoneNotFound(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerZonesKey: subzoneAccountZones})
	provider, _ := newProviderTestProvider(t, srv)

	_, err := providerZones{p: provider}.FindZone(t.Context(), "other.dev")
	if !errors.Is(err, ingress.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureWorkerRouteUsesDelegatedSubzone(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerZonesKey:                      subzoneAccountZones,
		"GET /zones/zone-shop/workers/routes": providerStatic(providerCFOK([]any{})),
		"POST /zones/zone-shop/workers/routes": providerStatic(providerCFOK(map[string]any{
			"id": "r1", "pattern": "shop.example.com/*",
		})),
	})
	provider, _ := newProviderTestProvider(t, srv)

	err := provider.ensureWorkerRouteForZone(t.Context(), providerTestWorker, "shop.example.com/*", "")
	if err != nil || !fake.called("POST /zones/zone-shop/workers/routes") {
		t.Fatalf("err=%v calls=%v", err, fake.calls)
	}
}

func TestEnsureCustomDomainUsesDelegatedSubzone(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerZonesKey:   subzoneAccountZones,
		providerDomainsKey: providerDomainOK(),
	})
	provider, _ := newProviderTestProvider(t, srv)

	domain := config.CFCustomDomain{Hostname: "api.shop.example.com", ZoneID: "", ZoneName: ""}

	err := provider.ensureCustomDomain(t.Context(), providerTestWorker, domain, true)
	if err != nil {
		t.Fatal(err)
	}

	body := string(fake.bodyOf(providerDomainsKey))
	if !strings.Contains(body, `"zone_id":"zone-shop"`) || strings.Contains(body, `"zone_name"`) {
		t.Fatalf("body = %s", body)
	}
}

func TestEnsureCustomDomainFallsBackToPSLGuess(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerZonesKey:   providerStatic(providerCFError(http.StatusForbidden, 10000, "denied")),
		providerDomainsKey: providerDomainOK(),
	})
	provider, logs := newProviderTestProvider(t, srv)

	domain := config.CFCustomDomain{Hostname: "api.shop.example.com", ZoneID: "", ZoneName: ""}

	err := provider.ensureCustomDomain(t.Context(), providerTestWorker, domain, false)
	if err != nil {
		t.Fatal(err)
	}

	body := string(fake.bodyOf(providerDomainsKey))
	if !strings.Contains(body, `"zone_name":"example.com"`) ||
		!strings.Contains(logs.String(), "guessing example.com") {
		t.Fatalf("body = %s\nlogs:\n%s", body, logs.String())
	}
}

func TestInvalidateCacheUsesDelegatedSubzone(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerZonesKey:                    subzoneAccountZones,
		"POST /zones/zone-shop/purge_cache": providerStatic(providerCFOK(map[string]any{"id": "p1"})),
	})
	provider, _ := newProviderTestProvider(t, srv)

	cfg := newProviderTestConfig("")
	cfg.App.Domain.Name = "shop.example.com"

	err := provider.InvalidateCache(t.Context(), cfg)
	if err != nil || !fake.called("POST /zones/zone-shop/purge_cache") {
		t.Fatalf("err=%v calls=%v", err, fake.calls)
	}
}

func TestR2CustomDomainZoneID(t *testing.T) {
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerZonesKey: subzoneAccountZones})
	provider, _ := newProviderTestProvider(t, srv)

	decl := reviewFixesR2Resource("assets", "", nil)
	decl.PublicDomain = "cdn.shop.example.com"

	zoneID, err := provider.r2CustomDomainZoneID(t.Context(), &decl)
	if err != nil || zoneID != "zone-shop" {
		t.Fatalf("derived = %q, %v", zoneID, err)
	}

	decl.Zone = "example.com"

	zoneID, err = provider.r2CustomDomainZoneID(t.Context(), &decl)
	if err != nil || zoneID != "zone-apex" {
		t.Fatalf("explicit = %q, %v", zoneID, err)
	}

	decl.Zone = "nowhere.dev"

	_, err = provider.r2CustomDomainZoneID(t.Context(), &decl)
	if !errors.Is(err, errCFZoneNotFound) || !strings.Contains(err.Error(), `resolve zone "nowhere.dev"`) {
		t.Fatalf("missing = %v", err)
	}
}

func TestEnsureCustomDomainHonorsExplicitZoneName(t *testing.T) {
	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{providerDomainsKey: providerDomainOK()})
	provider, _ := newProviderTestProvider(t, srv)

	domain := config.CFCustomDomain{Hostname: "api.shop.example.com", ZoneID: "", ZoneName: "shop.example.com"}

	err := provider.ensureCustomDomain(t.Context(), providerTestWorker, domain, true)
	if err != nil {
		t.Fatal(err)
	}

	body := string(fake.bodyOf(providerDomainsKey))
	if !strings.Contains(body, `"zone_name":"shop.example.com"`) || fake.called(providerZonesKey) {
		t.Fatalf("body = %s calls = %v", body, fake.calls)
	}
}
