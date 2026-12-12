package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/zones"

	"github.com/aynaash/nextdeploy/v2/cli/internal/ingress"
)

// providerZones adapts the provider's SDK client to ingress.ZoneAPI, so the
// serverless provider and `nextdeploy ingress` pick a hostname's zone the
// same way: by asking the account, not by guessing from the public suffix
// list. The PSL guess (zoneNameFromHostname) always answers example.com for
// shop.example.com, which is wrong when shop.example.com is a delegated
// subzone of its own.
type providerZones struct {
	p *CloudflareProvider
}

// FindZone finds the account's zone of exactly this name, or returns
// ingress.ErrNotFound. The API's name filter is an exact match, so one page
// holds the zone if the account has it (auto-paging would only add requests).
func (z providerZones) FindZone(ctx context.Context, name string) (*ingress.Zone, error) {
	params := zones.ZoneListParams{Name: cloudflare.F(name)}
	if z.p.accountID != "" {
		params.Account = cloudflare.F(zones.ZoneListParamsAccount{ID: cloudflare.F(z.p.accountID)})
	}

	page, err := z.p.cf.Zones.List(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("list zones for %s: %w", name, err)
	}

	for idx := range page.Result {
		zone := &page.Result[idx]
		if strings.EqualFold(zone.Name, name) {
			return &ingress.Zone{ID: zone.ID, Name: zone.Name}, nil
		}
	}

	return nil, ingress.ErrNotFound
}

// GetZone reads one zone by id.
func (z providerZones) GetZone(ctx context.Context, id string) (*ingress.Zone, error) {
	zone, err := z.p.cf.Zones.Get(ctx, zones.ZoneGetParams{ZoneID: cloudflare.F(id)})
	if err != nil {
		return nil, fmt.Errorf("get zone %s: %w", id, err)
	}

	return &ingress.Zone{ID: zone.ID, Name: zone.Name}, nil
}

// zoneForHost is the account zone that serves host: host itself, else the
// closest parent the account holds (shop.example.com before example.com).
// A leading "*." (route patterns) and a trailing dot are ignored.
func (p *CloudflareProvider) zoneForHost(ctx context.Context, host string) (*ingress.Zone, error) {
	host = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(host), "."), "*.")

	zone, err := ingress.ResolveZone(ctx, providerZones{p: p}, host, "")
	if errors.Is(err, ingress.ErrNoZone) {
		return nil, fmt.Errorf("%w: %s (no zone in this account covers it; add the domain to Cloudflare or set zone/zone_id)",
			errCFZoneNotFound, host)
	}

	if err != nil {
		return nil, fmt.Errorf("resolve zone for %s: %w", host, err)
	}

	return zone, nil
}

// routePatternHost is the hostname of a Workers route pattern:
// "*.example.com/api/*" → "example.com".
func routePatternHost(pattern string) string {
	host, _, _ := strings.Cut(pattern, "/")

	return strings.TrimPrefix(host, "*.")
}
