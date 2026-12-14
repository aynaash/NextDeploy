package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cloudflare/cloudflare-go/v6"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// cachePurgePermissionGroup is the name Cloudflare gives the Zone → Cache
// Purge permission in a token's policies.
const cachePurgePermissionGroup = "Cache Purge"

// errCFTokenMissingPermissions is returned by CheckPermissions when the token
// can't do something this config needs.
var errCFTokenMissingPermissions = errors.New("the Cloudflare token is missing permissions this config needs")

// tokenNeed is one thing the deploy will do with the token, and a cheap read
// that fails with 401/403 when the token can't do it.
type tokenNeed struct {
	permission string // what to add to the token, as the dashboard names it.
	reason     string // the config that needs it.
	path       string // GET path probed; Cloudflare's Edit permissions include Read.
}

// tokenPolicyPermissionGroup is one permission group of a token policy.
type tokenPolicyPermissionGroup struct {
	Name string `json:"name"`
}

// tokenPolicy is one policy of GET /user/tokens/{id}.
type tokenPolicy struct {
	Effect           string                       `json:"effect"`
	PermissionGroups []tokenPolicyPermissionGroup `json:"permission_groups"`
}

// tokenDetails is the result of GET /user/tokens/{id}.
type tokenDetails struct {
	Policies []tokenPolicy `json:"policies"`
}

// tokenDetailsResponse is the envelope of GET /user/tokens/{id}.
type tokenDetailsResponse struct {
	Result tokenDetails `json:"result"`
}

// CheckPermissions checks, right after login and before the build, that the
// token can do what this config needs: one cheap read per account resource
// (Workers, R2, D1, KV), the zone lookup for the domain, and, when the token
// can read its own policies, Zone → Cache Purge. Missing permissions fail in
// one error that names each one and the config that needs it. A probe that
// fails for another reason (5xx, network) is only a warning: the deploy will
// find out for itself, and a flaky API must not block it here.
func (p *CloudflareProvider) CheckPermissions(ctx context.Context, cfg *config.NextDeployConfig) error {
	var missing []string

	for _, need := range p.tokenNeeds(cfg) {
		var out struct{}

		err := p.cf.Get(ctx, need.path, nil, &out)
		if err == nil {
			continue
		}

		if isCFAuthDenied(err) {
			missing = append(missing, fmt.Sprintf("%s (%s)", need.permission, need.reason))

			continue
		}

		p.log.Warn("Could not check the token's %s permission (%v); the deploy will try anyway.",
			need.permission, err)
	}

	missing = append(missing, p.missingZonePermissions(ctx, cfg)...)

	if len(missing) > 0 {
		return fmt.Errorf("%w:\n  - %s\nAdd them to the token at https://dash.cloudflare.com/profile/api-tokens "+
			"(Edit → Permissions), then ship again", errCFTokenMissingPermissions, strings.Join(missing, "\n  - "))
	}

	p.log.Info("Token permissions checked for this config")

	return nil
}

// tokenNeeds lists the account-level permissions this config uses. Workers
// Scripts and R2 are always needed: every deploy uploads a Worker and syncs
// its assets bucket.
func (p *CloudflareProvider) tokenNeeds(cfg *config.NextDeployConfig) []tokenNeed {
	account := "/accounts/" + p.accountID

	needs := []tokenNeed{
		{
			permission: "Account → Workers Scripts → Edit", reason: "every deploy uploads the Worker",
			path: account + "/workers/scripts",
		},
		{
			permission: "Account → Workers R2 Storage → Edit", reason: "the assets bucket",
			path: account + "/r2/buckets?per_page=1",
		},
	}

	cfBlock := providerCloudflareBlock(cfg)
	if cfBlock == nil {
		return needs
	}

	bindings, resources := cfBlock.Bindings, cfBlock.Resources

	if (bindings != nil && len(bindings.D1) > 0) || (resources != nil && len(resources.D1) > 0) {
		needs = append(needs, tokenNeed{
			permission: "Account → D1 → Edit", reason: "bindings.d1 / resources.d1",
			path: account + "/d1/database?per_page=1",
		})
	}

	if (bindings != nil && len(bindings.KV) > 0) || (resources != nil && len(resources.KV) > 0) {
		needs = append(needs, tokenNeed{
			permission: "Account → Workers KV Storage → Edit",
			reason:     "bindings.kv / resources.kv", path: account + "/storage/kv/namespaces?per_page=1",
		})
	}

	return needs
}

// missingZonePermissions checks the zone-level permissions a production
// deploy with a domain uses: finding the zone (routes, custom domains, cache
// purge) and, when cache purge will run, Zone → Cache Purge. Preview
// environments never touch the zone.
func (p *CloudflareProvider) missingZonePermissions(ctx context.Context, cfg *config.NextDeployConfig) []string {
	domain := cachePurgeDomain(cfg)
	if !p.isProductionEnv() || domain == "" {
		return nil
	}

	_, err := p.zoneForHost(ctx, domain)
	if errors.Is(err, errCFZoneNotFound) || isCFAuthDenied(err) {
		return []string{fmt.Sprintf("Zone → Zone → Read and Zone → Workers Routes → Edit for %s "+
			"(app.domain and custom domains; or add %s to this Cloudflare account)", domain, domain)}
	}

	if err != nil {
		p.log.Warn("Could not check the token's access to the zone of %s (%v); the deploy will try anyway.",
			domain, err)

		return nil
	}

	purgeCfg := cachePurgeConfig(cfg)
	if purgeCfg != nil && strings.EqualFold(strings.TrimSpace(purgeCfg.Strategy), cachePurgeModeNone) {
		return nil
	}

	canPurge, known := p.tokenHasPermissionGroup(ctx, cachePurgePermissionGroup)
	if !known {
		p.log.Info("The token can't read its own permissions, so Zone → Cache Purge is checked only "+
			"when the cache is purged after the deploy (zone of %s).", domain)

		return nil
	}

	if !canPurge {
		return []string{fmt.Sprintf("Zone → Cache Purge → Purge for %s (the cache purge after the deploy; "+
			"or set serverless.cloudflare.cache_purge.strategy: none)", domain)}
	}

	return nil
}

// tokenHasPermissionGroup reports whether an allow policy of this token
// grants the named permission group. known is false when the token can't
// read its own details (GET /user/tokens/{id} needs API Tokens Read).
func (p *CloudflareProvider) tokenHasPermissionGroup(ctx context.Context, group string) (has, known bool) {
	if p.apiTokenID == "" {
		return false, false
	}

	var details tokenDetailsResponse

	err := p.cf.Get(ctx, "/user/tokens/"+p.apiTokenID, nil, &details)
	if err != nil {
		return false, false
	}

	for _, policy := range details.Result.Policies {
		if policy.Effect != "allow" {
			continue
		}

		if slices.ContainsFunc(policy.PermissionGroups, func(g tokenPolicyPermissionGroup) bool {
			return g.Name == group
		}) {
			return true, true
		}
	}

	return false, true
}

// isCFAuthDenied reports a 401 or 403 from the Cloudflare API.
func isCFAuthDenied(err error) bool {
	var apiErr *cloudflare.Error

	return errors.As(err, &apiErr) &&
		(apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden)
}
