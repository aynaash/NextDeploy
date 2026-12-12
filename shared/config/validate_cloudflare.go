package config

import (
	"regexp"
	"slices"
	"strings"
)

var cfCompatDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// Cloudflare Worker runtime engines (serverless.cloudflare.engine). cfAuto is
// also the "let Cloudflare decide" value of d1 read_replication.
const (
	cfAuto           = "auto"
	engineNextServer = "nextserver"
	engineLegacy     = "legacy"
)

// Paid-plan CPU limit range for serverless.cloudflare.limits.cpu_ms.
const (
	cfMinCPUMs = 10
	cfMaxCPUMs = 300000
)

// The only rate-limit periods (seconds) Cloudflare's ratelimit binding accepts.
const (
	rateLimitPeriodShort = 10
	rateLimitPeriodLong  = 60
)

// ValidateCloudflareConfig runs fast pre-flight checks on serverless.cloudflare
// so typos, duplicate binding names, invalid compatibility settings, and
// malformed resource declarations fail immediately at config load time.
// Every error wraps ErrInvalidCloudflareConfig.
func ValidateCloudflareConfig(cfg *NextDeployConfig) error {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return nil
	}

	cloudflare := cfg.Serverless.Cloudflare

	err := validateCFSettings(cloudflare)
	if err != nil {
		return err
	}

	if cloudflare.Resources != nil {
		err = validateCFResources(cloudflare.Resources)
		if err != nil {
			return err
		}
	}

	if cloudflare.Bindings != nil {
		return validateCFBindings(cloudflare.Bindings)
	}

	return nil
}

// firstError runs checks in order and returns the first failure, so the
// error a user sees does not depend on how validation is split into helpers.
func firstError(checks ...func() error) error {
	for _, check := range checks {
		err := check()
		if err != nil {
			return err
		}
	}

	return nil
}

func cfInvalid(format string, args ...any) error {
	return newConfigError(ErrInvalidCloudflareConfig, format, args...)
}

// isOneOf reports whether value, trimmed and lowercased, is in allowed.
func isOneOf(value string, allowed ...string) bool {
	return slices.Contains(allowed, strings.ToLower(strings.TrimSpace(value)))
}

// checkOptionalEnum accepts an empty value or one of allowed; anything else
// yields an error formatted with the raw value.
func checkOptionalEnum(value, format string, allowed ...string) error {
	if value == "" || isOneOf(value, allowed...) {
		return nil
	}

	return cfInvalid(format, value)
}

// validateCFSettings checks the scalar Worker settings.
func validateCFSettings(cloudflare *CloudflareConfig) error {
	return firstError(
		func() error {
			return checkOptionalEnum(cloudflare.Engine,
				"serverless.cloudflare.engine %q is invalid (must be auto, nextserver, or legacy)",
				cfAuto, engineNextServer, engineLegacy)
		},
		func() error { return validateCompatDate(cloudflare.CompatibilityDate) },
		func() error {
			return checkOptionalEnum(cloudflare.Placement.mode(),
				"serverless.cloudflare.placement.mode %q is invalid (must be smart or off)",
				"smart", "off")
		},
		func() error { return validateCPULimit(cloudflare.Limits) },
		func() error {
			return checkOptionalEnum(cloudflare.StaticAssets.mode(),
				"serverless.cloudflare.static_assets.mode %q is invalid (must be r2 or workers_assets)",
				"r2", "workers_assets")
		},
		func() error { return validateStaticAssets(cloudflare.StaticAssets) },
		func() error {
			return checkOptionalEnum(cloudflare.CachePurge.strategy(),
				"serverless.cloudflare.cache_purge.strategy %q is invalid "+
					"(must be hosts, prefixes, tags, everything, or none)",
				"hosts", "prefixes", "tags", "everything", "none")
		},
	)
}

func validateCompatDate(date string) error {
	if date == "" || cfCompatDateRe.MatchString(strings.TrimSpace(date)) {
		return nil
	}

	return cfInvalid("serverless.cloudflare.compatibility_date %q must use YYYY-MM-DD format", date)
}

func validateCPULimit(limits *CFLimits) error {
	if limits == nil || limits.CPUMs == 0 || (limits.CPUMs >= cfMinCPUMs && limits.CPUMs <= cfMaxCPUMs) {
		return nil
	}

	return cfInvalid("serverless.cloudflare.limits.cpu_ms=%d out of range (10..300000)", limits.CPUMs)
}

func (p *CFPlacement) mode() string {
	if p == nil {
		return ""
	}

	return p.Mode
}

// staticAssetsR2Binding is the R2 bucket binding the Worker runtime reads
// every asset from; a static_assets.binding may not take its name.
const staticAssetsR2Binding = "ASSETS"

// validateStaticAssets checks the Workers Static Assets settings.
//
// not_found_handling may only be "none" (Cloudflare's default). Cloudflare
// applies it BEFORE the Worker: "single-page-application" answers every
// navigation that matches no uploaded file with /index.html, so a dynamic
// route, middleware redirect or guarded page would get the wrong document
// with a 200, and "404-page" would put a static 404.html in place of the one
// Next renders. The Worker already renders Next's not-found page.
func validateStaticAssets(assets *CFStaticAssets) error {
	if assets == nil {
		return nil
	}

	notFound := strings.ToLower(strings.TrimSpace(assets.NotFoundHandling))
	switch notFound {
	case "", "none":
	case "single-page-application", "404-page":
		return cfInvalid("serverless.cloudflare.static_assets.not_found_handling %q is not supported: "+
			"Cloudflare applies it before the Worker runs, so it would answer Next.js routes "+
			"(dynamic pages, middleware, protected paths) with a static file. Next.js renders "+
			"its own not-found page in the Worker; remove the setting or use \"none\"", assets.NotFoundHandling)
	default:
		return cfInvalid("serverless.cloudflare.static_assets.not_found_handling %q is invalid (must be none)",
			assets.NotFoundHandling)
	}

	if strings.EqualFold(strings.TrimSpace(assets.Binding), staticAssetsR2Binding) {
		return cfInvalid("serverless.cloudflare.static_assets.binding %q is reserved for the R2 asset bucket "+
			"the Worker reads; pick another name (default STATIC_ASSETS)", assets.Binding)
	}

	return validateRunWorkerFirst(assets.RunWorkerFirst)
}

// validateRunWorkerFirst checks Cloudflare's run_worker_first rule syntax:
// every rule starts with "/" or "!/", and at least one is not negated.
func validateRunWorkerFirst(rules []string) error {
	if len(rules) == 0 {
		return nil
	}

	positive := false

	for _, rule := range rules {
		switch {
		case strings.HasPrefix(rule, "!/"):
		case strings.HasPrefix(rule, "/"):
			positive = true
		default:
			return cfInvalid("serverless.cloudflare.static_assets.run_worker_first rule %q must start with / or !/", rule)
		}
	}

	if !positive {
		return cfInvalid("serverless.cloudflare.static_assets.run_worker_first %q "+
			"needs at least one rule that is not negated", strings.Join(rules, ", "))
	}

	return nil
}

func (s *CFStaticAssets) mode() string {
	if s == nil {
		return ""
	}

	return s.Mode
}

func (c *CFCachePurge) strategy() string {
	if c == nil {
		return ""
	}

	return c.Strategy
}

// validateCFResources checks resource declarations: Vectorize, D1, the names
// the plan/apply pipeline needs, DNS records and zone settings.
func validateCFResources(res *CFResources) error {
	for i := range res.Vectorize {
		err := validateVectorizeResource(&res.Vectorize[i])
		if err != nil {
			return err
		}
	}

	for i := range res.D1 {
		db := &res.D1[i]
		if db.ReadReplication != "" && !isOneOf(db.ReadReplication, cfAuto, "disabled") {
			return cfInvalid("serverless.cloudflare.resources.d1[%s]: read_replication %q must be auto or disabled",
				db.Name, db.ReadReplication)
		}
	}

	err := validateResourceNames(res)
	if err != nil {
		return err
	}

	for i := range res.DNS {
		err = validateDNSRecord(&res.DNS[i])
		if err != nil {
			return err
		}
	}

	return validateZoneSettings(res.ZoneSettings)
}

// validateResourceNames requires the key each resource kind is created and
// looked up by; the plan/apply pipeline (cli/internal/serverless/cloudflare)
// refuses an empty one.
func validateResourceNames(res *CFResources) error {
	checks := []struct {
		kind  string
		names []string
	}{
		{"r2", resourceNames(res.R2, func(r *CFR2Resource) string { return r.Name })},
		{"d1", resourceNames(res.D1, func(r *CFD1Resource) string { return r.Name })},
		{"kv", resourceNames(res.KV, func(r *CFKVResource) string { return r.Name })},
		{"secrets_store", resourceNames(res.SecretsStore, func(r *CFSecretsStoreResource) string { return r.Name })},
		{"dispatch_namespaces", resourceNames(res.DispatchNamespaces,
			func(r *CFDispatchNamespaceResource) string { return r.Name })},
	}

	for _, check := range checks {
		if slices.Contains(check.names, "") {
			return cfInvalid("serverless.cloudflare.resources.%s entry requires name", check.kind)
		}
	}

	for i := range res.AIGateway {
		if res.AIGateway[i].Slug == "" {
			return cfInvalid("serverless.cloudflare.resources.ai_gateway entry requires slug")
		}
	}

	return nil
}

// resourceNames returns the names of list.
func resourceNames[T any](list []T, nameOf func(*T) string) []string {
	out := make([]string, len(list))
	for i := range list {
		out[i] = nameOf(&list[i])
	}

	return out
}

// validateDNSRecord requires a supported type and the zone, name and content
// the record is created from.
func validateDNSRecord(rec *CFDNSRecord) error {
	if !isDNSRecordType(rec.Type) {
		return cfInvalid("serverless.cloudflare.resources.dns[%s]: unsupported record type %q", rec.Name, rec.Type)
	}

	if rec.Zone == "" || rec.Name == "" || rec.Content == "" {
		return cfInvalid("serverless.cloudflare.resources.dns[%s]: zone, name and content are required", rec.Name)
	}

	return nil
}

// dnsAutoTTL is Cloudflare's "automatic" TTL, which is no floor at all.
const dnsAutoTTL = 1

// validateZoneSettings requires the zone, and refuses min_ttl 1 (automatic),
// which cannot serve as a floor.
func validateZoneSettings(settings *CFZoneSettings) error {
	if settings == nil {
		return nil
	}

	if settings.Zone == "" {
		return cfInvalid("serverless.cloudflare.resources.zone_settings: zone is required")
	}

	if settings.MinTTL == dnsAutoTTL {
		return cfInvalid("serverless.cloudflare.resources.zone_settings.min_ttl=1 (auto) is not a valid floor; " +
			"pick an explicit number of seconds")
	}

	return nil
}

// isDNSRecordType reports whether recordType (any case) is a supported DNS
// record type.
func isDNSRecordType(recordType string) bool {
	supported := []string{"A", "AAAA", "CNAME", "TXT", "MX", "CAA", "NS", "SRV"}

	return slices.Contains(supported, strings.ToUpper(strings.TrimSpace(recordType)))
}

func validateVectorizeResource(vec *CFVectorizeResource) error {
	if vec.Name == "" {
		return cfInvalid("serverless.cloudflare.resources.vectorize entry requires name")
	}

	if vec.Dimensions <= 0 {
		return cfInvalid("serverless.cloudflare.resources.vectorize[%s]: dimensions must be > 0", vec.Name)
	}

	if !isOneOf(vec.Metric, "cosine", "euclidean", "dot-product") {
		return cfInvalid("serverless.cloudflare.resources.vectorize[%s]: metric %q must be cosine, euclidean, or dot-product",
			vec.Name, vec.Metric)
	}

	for _, idx := range vec.MetadataIndexes {
		if !isOneOf(idx.Type, "string", "number", "boolean") {
			return cfInvalid("serverless.cloudflare.resources.vectorize[%s].metadata_indexes[%s]: "+
				"type %q must be string, number, or boolean", vec.Name, idx.PropertyName, idx.Type)
		}
	}

	return nil
}
