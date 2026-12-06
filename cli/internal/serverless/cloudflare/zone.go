package cloudflare

import (
	"context"
	"errors"
	"fmt"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/dns"
)

var (
	errZoneSettingsZoneRequired = errors.New("zone_settings: zone is required")
	errZoneSettingsAutoMinTTL   = errors.New(
		"zone_settings: min_ttl=1 (auto) is not a valid floor; pick an explicit seconds value")
)

// ensureZoneSettings applies zone-level overrides for cutover scenarios.
// Currently supports MinTTL: lowers the TTL of every DNS record in the zone
// whose current TTL exceeds MinTTL.
//
// CF does NOT expose a zone-level TTL knob — this is implemented by listing
// all records in the zone and editing each one over its current threshold.
// Records with TTL=1 (CF "automatic") are left alone since the user has
// explicitly opted into CF's adaptive caching.
//
// Because this affects records NOT declared in resources.dns, it's a blunt
// instrument; reserve for cutover prep where you want every record in the
// zone to drop to the same low TTL.
func (p *CloudflareProvider) ensureZoneSettings(ctx context.Context, settings config.CFZoneSettings) error {
	if settings.Zone == "" {
		return errZoneSettingsZoneRequired
	}

	if settings.MinTTL <= 0 {
		// nothing to do — settings block exists but no overrides set.
		return nil
	}

	if settings.MinTTL == dnsAutoTTL {
		return errZoneSettingsAutoMinTTL
	}

	zoneID, err := p.getZoneID(ctx, settings.Zone)
	if err != nil {
		return fmt.Errorf("zone_settings %q: resolve zone: %w", settings.Zone, err)
	}

	lowered, err := p.lowerZoneRecordTTLs(ctx, zoneID, &settings)
	if err != nil {
		return err
	}

	p.log.Info("Zone TTL pass complete: %s lowered %d record(s) to %ds", settings.Zone, lowered, settings.MinTTL)

	return nil
}

// lowerZoneRecordTTLs walks every record in the zone and lowers the TTL of
// those above settings.MinTTL (skipping CF-automatic TTLs). Returns how many
// records were edited.
func (p *CloudflareProvider) lowerZoneRecordTTLs(
	ctx context.Context, zoneID string, settings *config.CFZoneSettings,
) (int, error) {
	target := dns.TTL(settings.MinTTL)
	lowered := 0

	iter := p.cf.DNS.Records.ListAutoPaging(ctx, dns.RecordListParams{
		ZoneID: cloudflare.F(zoneID),
	})
	for iter.Next() {
		record := iter.Current()
		if record.TTL <= target || record.TTL == dnsAutoTTL {
			continue
		}

		edited, err := p.lowerZoneRecordTTL(ctx, zoneID, &record, settings)
		if err != nil {
			return lowered, err
		}

		if edited {
			lowered++
		}
	}

	err := iter.Err()
	if err != nil {
		return lowered, fmt.Errorf("zone_settings %q: list records: %w", settings.Zone, err)
	}

	return lowered, nil
}

// lowerZoneRecordTTL edits one record down to settings.MinTTL. Returns false
// (and no error) for record types the TTL override cannot round-trip.
func (p *CloudflareProvider) lowerZoneRecordTTL(
	ctx context.Context, zoneID string, record *dns.RecordResponse, settings *config.CFZoneSettings,
) (bool, error) {
	editBody, ok := zoneTTLEditBody(record, settings.MinTTL)
	if !ok {
		p.log.Info("zone_settings: skipping %s %s (type not supported by TTL override)", record.Type, record.Name)

		return false, nil
	}

	_, err := p.cf.DNS.Records.Edit(ctx, record.ID, dns.RecordEditParams{
		ZoneID: cloudflare.F(zoneID),
		Body:   editBody,
	})
	if err != nil {
		return false, fmt.Errorf("zone_settings %q: lower TTL for %s %s: %w",
			settings.Zone, record.Type, record.Name, err)
	}

	p.log.Info("Zone TTL lowered: %s %s %d → %d", record.Type, record.Name, int(record.TTL), settings.MinTTL)

	return true, nil
}

// zoneTTLEditBody builds the edit body that lowers one existing record's TTL
// while keeping everything else about it. Returns ok=false for types whose
// full data we can't faithfully round-trip (SRV, CAA, …): those are skipped.
//
// MX must carry the record's own priority: the shared body builder defaults
// MX priority to 10, so the TTL pass used to reset every MX record in the zone
// to priority 10 and destroy the mail failover order.
//
//nolint:ireturn // returns the SDK's sealed edit-body union; the concrete type depends on the record type.
func zoneTTLEditBody(record *dns.RecordResponse, ttl int) (dns.RecordEditParamsBodyUnion, bool) {
	var priority *int

	switch string(record.Type) {
	case dnsRecTypeA, dnsRecTypeAAAA, dnsRecTypeCNAME, dnsRecTypeTXT, dnsRecTypeNS:
	case dnsRecTypeMX:
		prio := int(record.Priority)
		priority = &prio
	default:
		return nil, false
	}

	_, editBody, err := buildDNSRecordBodyWithPriority(record.Name, string(record.Type), record.Content, ttl,
		record.Proxied, priority)
	if err != nil {
		return nil, false
	}

	return editBody, true
}
