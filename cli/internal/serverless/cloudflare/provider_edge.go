package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/cache"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/workers"
	"github.com/cloudflare/cloudflare-go/v6/zones"
	"golang.org/x/net/publicsuffix"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// Cache purge modes accepted in serverless.cloudflare.cache_purge.strategy and
// reported in the purge log line.
const (
	cachePurgeModeEverything = "everything"
	cachePurgeModeHosts      = "hosts"
	cachePurgeModePrefixes   = "prefixes"
	cachePurgeModeTags       = "tags"
	cachePurgeModeNone       = "none"
	cachePurgeModeFallback   = "everything (fallback)"

	// zoneApexLabelCount is the label count of a naive apex (example.com).
	zoneApexLabelCount = 2
)

var errCFZoneNotFound = errors.New("no Cloudflare zone found for domain")

// errCFPurgeDenied marks a cache purge Cloudflare refused for the token.
var errCFPurgeDenied = errors.New("the Cloudflare API token may not purge this zone's cache")

// providerCloudflareBlock returns the serverless.cloudflare block, or nil.
func providerCloudflareBlock(cfg *config.NextDeployConfig) *config.CloudflareConfig {
	if cfg.Serverless == nil {
		return nil
	}

	return cfg.Serverless.Cloudflare
}

// firstCustomDomainHostname returns the first declared custom domain, or "".
func firstCustomDomainHostname(cfBlock *config.CloudflareConfig) string {
	if cfBlock == nil || len(cfBlock.CustomDomains) == 0 {
		return ""
	}

	return cfBlock.CustomDomains[0].Hostname
}

// attachEdgeRoutes wires custom domains + explicit routes. Each attempt is
// independent and non-fatal so one bad hostname doesn't sink the deploy.
//
// When the user has not declared an explicit cloudflare.custom_domains or
// cloudflare.routes block, we auto-promote cfg.App.Domain.Name to a Custom
// Domain attachment (Workers.Domains.Update). Custom Domains provision
// DNS + worker route + SSL atomically — the user does not need to create
// any DNS records by hand. This replaces an older fallback that only set up
// the route pattern and left the user wondering why their domain didn't
// resolve.
//
// Failure is logged but non-fatal: the Worker still serves on its
// *.workers.dev URL, and the deployment report includes the manual DNS
// instructions as a fallback for permission-denied or rate-limited
// cases (commonly: API token missing Workers Routes:Edit / DNS:Edit).
//
// It reports whether at least one custom domain is attached. A route is not
// counted: the smoke check of a routes-only app still probes workers.dev.
func (p *CloudflareProvider) attachEdgeRoutes(
	ctx context.Context,
	workerName string,
	cfg *config.NextDeployConfig,
	cfBlock *config.CloudflareConfig,
) bool {
	// Non-production environments (pr-42, staging, …) never auto-attach
	// production app.domain.name, and only attach custom_domains / routes when
	// explicitly configured on the environment override (which survives
	// applyEnvironmentOverride). Otherwise the preview stays on *.workers.dev.
	if !p.isProductionEnv() {
		if hasNoExplicitEdge(cfBlock) {
			p.log.Info("Skipping edge routes/domains — non-production environment %q", p.environment)

			return false
		}

		return p.attachDeclaredEdge(ctx, workerName, cfBlock, "env ")
	}

	attached := cfBlock != nil && p.attachDeclaredEdge(ctx, workerName, cfBlock, "")
	// Auto-attach: when the user gave us cfg.App.Domain.Name but no explicit
	// edge block, treat it as a Custom Domain. We attach the apex + the
	// www subdomain so a typical "https://example.com" / "https://www.example.com"
	// pair works out of the box. Each call is idempotent.
	if cfg.App.Domain.Name != "" && hasNoExplicitEdge(cfBlock) {
		attached = p.autoAttachAppDomain(ctx, workerName, cfg.App.Domain.Name)
	}

	return attached
}

// attachDeclaredEdge attaches the explicitly declared custom domains and
// routes. scope prefixes the failure logs ("env " for preview environments).
func (p *CloudflareProvider) attachDeclaredEdge(
	ctx context.Context,
	workerName string,
	cfBlock *config.CloudflareConfig,
	scope string,
) bool {
	attached := false

	for _, domain := range cfBlock.CustomDomains {
		err := p.ensureCustomDomain(ctx, workerName, domain, true)
		if err != nil {
			p.log.Warn("Failed to attach %scustom domain %s (non-fatal): %v", scope, domain.Hostname, err)

			continue
		}

		attached = true
	}

	for _, route := range cfBlock.Routes {
		err := p.ensureWorkerRouteForZone(ctx, workerName, route.Pattern, route.Zone)
		if err != nil {
			p.log.Warn("Failed to set %sworker route %s (non-fatal): %v", scope, route.Pattern, err)
		}
	}

	return attached
}

// autoAttachAppDomain attaches the hostnames derived from app.domain.name.
//
// These hostnames were derived, not declared, so they never take over an
// existing DNS record or a hostname bound to another Worker: the user may
// have a www CNAME to another host, or the apex on a different Worker.
// On conflict we warn and point at custom_domains, which opts in to taking
// the hostname over.
func (p *CloudflareProvider) autoAttachAppDomain(ctx context.Context, workerName, appDomain string) bool {
	attached := false

	for _, hostname := range autoCustomDomainHostnames(appDomain) {
		derived := config.CFCustomDomain{Hostname: hostname, ZoneID: "", ZoneName: ""}

		err := p.ensureCustomDomain(ctx, workerName, derived, false)
		if err == nil {
			attached = true

			continue
		}

		if isCFConflict(err) {
			p.log.Warn(
				"Auto-attach custom domain %s skipped: the hostname already has a DNS record "+
					"or is bound to another Worker. "+
					"NextDeploy won't replace it automatically. To point it at this app, list it under "+
					"serverless.cloudflare.custom_domains and re-run `nextdeploy ship`.",
				hostname,
			)

			continue
		}

		p.log.Warn(
			"Auto-attach custom domain %s failed (non-fatal): %v — "+
				"check that the API token has Zone:DNS:Edit + Account:Workers Scripts:Edit, "+
				"then re-run `nextdeploy ship`. The deployment report has manual DNS steps as a fallback.",
			hostname, err,
		)
	}

	return attached
}

// autoCustomDomainHostnames returns the set of hostnames to auto-attach
// when only cfg.App.Domain.Name is set. For an apex (example.com) we attach
// both apex and www. For a subdomain (app.example.com) we attach only
// the subdomain — adding `www.app.example.com` is rarely what users
// want.
func autoCustomDomainHostnames(domain string) []string {
	domain = strings.TrimSpace(strings.TrimSuffix(domain, "."))
	if domain == "" {
		return nil
	}

	apex := zoneNameFromHostname(domain)
	if strings.EqualFold(domain, apex) {
		return []string{domain, "www." + domain}
	}

	return []string{domain}
}

func hasNoExplicitEdge(cfBlock *config.CloudflareConfig) bool {
	if cfBlock == nil {
		return true
	}

	return len(cfBlock.CustomDomains) == 0 && len(cfBlock.Routes) == 0
}

// ensureCustomDomain attaches a hostname to the worker via Workers.Domains.Update.
// The endpoint is upsert-style — calling repeatedly with the same hostname is
// safe and idempotent. Zone is domain.ZoneID or domain.ZoneName if set, else
// the account zone that serves the hostname (setCustomDomainZone). takeOver
// replaces an existing DNS record or another Worker's binding for the
// hostname; only pass true for hostnames the user explicitly declared.
func (p *CloudflareProvider) ensureCustomDomain(
	ctx context.Context,
	workerName string,
	domain config.CFCustomDomain,
	takeOver bool,
) error {
	params := workers.DomainUpdateParams{
		AccountID: cloudflare.F(p.accountID),
		Hostname:  cloudflare.F(domain.Hostname),
		Service:   cloudflare.F(workerName),
	}
	switch {
	case domain.ZoneID != "":
		params.ZoneID = cloudflare.F(domain.ZoneID)
	case domain.ZoneName != "":
		params.ZoneName = cloudflare.F(domain.ZoneName)
	default:
		p.setCustomDomainZone(ctx, &params, domain.Hostname)
	}
	// Re-point the hostname to THIS worker even if it's already bound to another
	// one (e.g. a prior deploy under a different worker name). Without these, the
	// API returns 409 "already in use by other custom domain" and the domain
	// keeps serving the stale worker — the "my domain won't update" trap. The
	// SDK's typed params don't expose these yet, so set them on the request body.
	overrides := []option.RequestOption{
		option.WithJSONSet("override_existing_origin", takeOver),
		option.WithJSONSet("override_existing_dns_record", takeOver),
	}

	_, err := p.cf.Workers.Domains.Update(ctx, params, overrides...)
	if err != nil {
		return fmt.Errorf("attach custom domain %s: %w", domain.Hostname, err)
	}

	p.log.Info("Custom domain attached: %s → %s", domain.Hostname, workerName)

	return nil
}

// zoneNameFromHostname returns the apex zone for a hostname via the public
// suffix list (so example.co.uk resolves correctly). When the PSL can't
// answer, it falls back to the last two DNS labels. Users with unusual
// setups should set zone_id explicitly.
func zoneNameFromHostname(host string) string {
	host = strings.TrimSpace(strings.TrimSuffix(host, "."))
	if host == "" {
		return ""
	}

	apex, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err == nil {
		return apex
	}

	parts := strings.Split(host, ".")
	if len(parts) <= zoneApexLabelCount {
		return host
	}

	return strings.Join(parts[len(parts)-zoneApexLabelCount:], ".")
}

// ensureWorkerRouteForZone creates the given route pattern for the worker in
// the named zone. Skips creation if an identical route already exists.
// The zone is zoneName when set, else the account zone that serves the
// pattern's host (routeZoneID).
func (p *CloudflareProvider) ensureWorkerRouteForZone(ctx context.Context, workerName, pattern, zoneName string) error {
	zoneID, err := p.routeZoneID(ctx, pattern, zoneName)
	if err != nil {
		return err
	}

	iter := p.cf.Workers.Routes.ListAutoPaging(ctx, workers.RouteListParams{
		ZoneID: cloudflare.F(zoneID),
	})
	for iter.Next() {
		route := iter.Current()
		if route.Pattern == pattern && route.Script == workerName {
			return nil
		}
	}

	err = iter.Err()
	if err != nil {
		return fmt.Errorf("list routes: %w", err)
	}

	_, err = p.cf.Workers.Routes.New(ctx, workers.RouteNewParams{
		ZoneID:  cloudflare.F(zoneID),
		Pattern: cloudflare.F(pattern),
		Script:  cloudflare.F(workerName),
	})
	if err != nil {
		return fmt.Errorf("create route %s: %w", pattern, err)
	}

	p.log.Info("Worker route attached: %s → %s", pattern, workerName)

	return nil
}

// routeZoneID is the zone id a route goes in: the explicit zoneName when
// set, else the account zone that serves the pattern's host (see
// zoneForHost).
func (p *CloudflareProvider) routeZoneID(ctx context.Context, pattern, zoneName string) (string, error) {
	if zoneName != "" {
		return p.getZoneID(ctx, zoneName)
	}

	zone, err := p.zoneForHost(ctx, routePatternHost(pattern))
	if err != nil {
		return "", err
	}

	return zone.ID, nil
}

// setCustomDomainZone points a custom-domain attach at the account zone that
// serves hostname. When the lookup fails (a token without Zone:Read, say),
// it falls back to the public-suffix guess and lets Cloudflare resolve the
// name, which is right for every host that is not in a delegated subzone.
func (p *CloudflareProvider) setCustomDomainZone(
	ctx context.Context,
	params *workers.DomainUpdateParams,
	hostname string,
) {
	zone, err := p.zoneForHost(ctx, hostname)
	if err != nil {
		guess := zoneNameFromHostname(hostname)
		p.log.Warn("Could not look up the zone for %s (%v); guessing %s. Set zone_id to be explicit.",
			hostname, err, guess)
		params.ZoneName = cloudflare.F(guess)

		return
	}

	params.ZoneID = cloudflare.F(zone.ID)
}

func (p *CloudflareProvider) getZoneID(ctx context.Context, domain string) (string, error) {
	page, err := p.cf.Zones.List(ctx, zones.ZoneListParams{
		Name: cloudflare.F(domain),
	})
	if err != nil {
		return "", fmt.Errorf("list zones for %s: %w", domain, err)
	}

	if len(page.Result) == 0 {
		return "", fmt.Errorf("%w: %s", errCFZoneNotFound, domain)
	}

	return page.Result[0].ID, nil
}

// cachePurgeConfig returns serverless.cloudflare.cache_purge, or nil.
func cachePurgeConfig(cfg *config.NextDeployConfig) *config.CFCachePurge {
	cfBlock := providerCloudflareBlock(cfg)
	if cfBlock == nil {
		return nil
	}

	return cfBlock.CachePurge
}

// cachePurgeDomain picks the hostname whose zone is purged: app.domain.name,
// else the first declared custom domain.
func cachePurgeDomain(cfg *config.NextDeployConfig) string {
	if cfg.App.Domain.Name != "" {
		return cfg.App.Domain.Name
	}

	return firstCustomDomainHostname(providerCloudflareBlock(cfg))
}

// purgeZoneCache issues the configured purge and, when a plan-gated scoped
// purge is rejected, falls back to purge_everything. Returns the mode used.
func (p *CloudflareProvider) purgeZoneCache(
	ctx context.Context,
	zoneID string,
	purgeCfg *config.CFCachePurge,
	domain string,
) (string, error) {
	body, modeLabel := buildCachePurgeBody(purgeCfg, domain)

	_, err := p.cf.Cache.Purge(ctx, cache.CachePurgeParams{
		ZoneID: cloudflare.F(zoneID),
		Body:   body,
	})
	if err == nil {
		return modeLabel, nil
	}

	if modeLabel == cachePurgeModeEverything || !isScopedPurgeUnsupported(err) {
		return modeLabel, fmt.Errorf("purge %s: %w", modeLabel, err)
	}

	p.log.Warn("Scoped cache purge (%s) not permitted on this Cloudflare plan (%v) — "+
		"falling back to purge_everything", modeLabel, err)

	_, err = p.cf.Cache.Purge(ctx, cache.CachePurgeParams{
		ZoneID: cloudflare.F(zoneID),
		Body: cache.CachePurgeParamsBodyCachePurgeEverything{
			PurgeEverything: cloudflare.F(true),
		},
	})
	if err != nil {
		return cachePurgeModeFallback, fmt.Errorf("purge everything (fallback): %w", err)
	}

	return cachePurgeModeFallback, nil
}

// buildCachePurgeBody maps cache_purge to the SDK request body and a mode
// label. A scoped mode with nothing to scope to falls back to everything.
//
//nolint:ireturn // the SDK's CachePurgeParams.Body field is this union interface.
func buildCachePurgeBody(
	purgeCfg *config.CFCachePurge,
	domain string,
) (body cache.CachePurgeParamsBodyUnion, modeLabel string) {
	everything := cache.CachePurgeParamsBodyCachePurgeEverything{
		PurgeEverything: cloudflare.F(true),
	}

	if purgeCfg == nil {
		return everything, cachePurgeModeEverything
	}

	mode := strings.ToLower(strings.TrimSpace(purgeCfg.Strategy))
	switch mode {
	case cachePurgeModeHosts:
		hosts := cachePurgeHosts(purgeCfg, domain)
		if len(hosts) > 0 {
			return cache.CachePurgeParamsBodyCachePurgeFlexPurgeByHostnames{
				Hosts: cloudflare.F(hosts),
			}, cachePurgeModeHosts
		}
	case cachePurgeModePrefixes:
		if len(purgeCfg.Prefixes) > 0 {
			return cache.CachePurgeParamsBodyCachePurgeFlexPurgeByPrefixes{
				Prefixes: cloudflare.F(purgeCfg.Prefixes),
			}, cachePurgeModePrefixes
		}
	case cachePurgeModeTags:
		if len(purgeCfg.Tags) > 0 {
			return cache.CachePurgeParamsBodyCachePurgeFlexPurgeByTags{
				Tags: cloudflare.F(purgeCfg.Tags),
			}, cachePurgeModeTags
		}
	default:
		// "everything", "" and unknown strategies purge the whole zone.
	}

	return everything, cachePurgeModeEverything
}

// cachePurgeHosts returns the configured purge hosts, defaulting to the
// auto-attached hostnames of domain when none are listed.
func cachePurgeHosts(purgeCfg *config.CFCachePurge, domain string) []string {
	if len(purgeCfg.Hosts) == 0 && domain != "" {
		return autoCustomDomainHostnames(domain)
	}

	return purgeCfg.Hosts
}

// explainPurgeDenied turns a 401/403 from the purge API into the fix: the
// token needs Zone → Cache Purge → Purge on the zone. Other errors pass
// through unchanged.
func explainPurgeDenied(err error, zone string) error {
	var apiErr *cloudflare.Error
	if !errors.As(err, &apiErr) ||
		apiErr.StatusCode != http.StatusUnauthorized && apiErr.StatusCode != http.StatusForbidden {
		return err
	}

	return fmt.Errorf("%w (HTTP %d). The deploy went out, but visitors may get cached old pages until the "+
		"cache expires. Fix: give the token Zone → Cache Purge → Purge for %s (a User API Token; an Account "+
		"token can't purge), or purge once in the Cloudflare dashboard under Caching → Configuration: %w",
		errCFPurgeDenied, apiErr.StatusCode, zone, err)
}

func isScopedPurgeUnsupported(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "1107") || strings.Contains(msg, "enterprise") || strings.Contains(msg, "not allowed")
}
