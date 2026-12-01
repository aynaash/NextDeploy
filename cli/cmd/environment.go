package cmd

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/aynaash/nextdeploy/shared/config"
)

// environmentPattern constrains --environment to what Cloudflare resource
// names tolerate. The value is concatenated into worker/bucket names, so an
// unconstrained string would either be silently mangled by sanitizeCFName —
// making `ship -e Foo/Bar` and `ship -e foo-bar` collide on the same stack —
// or produce a name the API rejects deep into the deploy.
var environmentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}[a-z0-9]$|^[a-z0-9]$`)

// applyEnvironmentOverride points cfg at a named environment (e.g. "pr-42",
// "staging"). Empty leaves the config's own value untouched, which the
// Cloudflare provider defaults to "production".
//
// For Cloudflare configs, non-production environments also:
//  1. Merge any matching block from `serverless.cloudflare.environments[<env>]`
//     (falling back to `environments["preview"]` for `pr-*` environments).
//  2. Strip production-only `custom_domains`, `routes`, `dns`, and
//     `zone_settings` unless explicitly overridden by the environment block.
//  3. Auto-suffix every non-`shared` resource under `resources.*` with
//     `-<env>` (unless `resource_scoping: "none"`), rewriting matching
//     references in `bindings.*` so preview/staging stacks never collide with
//     or mutate production data.
func applyEnvironmentOverride(cfg *config.NextDeployConfig, environment string) error {
	if environment == "" {
		return nil
	}
	env := strings.TrimSpace(environment)
	if !environmentPattern.MatchString(env) {
		return fmt.Errorf(
			"invalid --environment %q: use lowercase letters, digits and hyphens (1-32 chars, "+
				"not starting or ending with a hyphen), e.g. pr-42 or staging", environment)
	}
	cfg.App.Environment = env

	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return nil
	}
	applyCloudflareEnvironmentOverride(cfg, cfg.Serverless.Cloudflare, env)
	return nil
}

func applyCloudflareEnvironmentOverride(cfg *config.NextDeployConfig, cf *config.CloudflareConfig, env string) {
	isProd := env == "" || env == "production"

	var ov *config.CFEnvironmentOverride
	if cf.Environments != nil {
		ov = cf.Environments[env]
		if ov == nil && strings.HasPrefix(env, "pr-") {
			ov = cf.Environments["preview"]
		}
	}

	if !isProd {
		// Never inherit production custom domains or routes into preview/staging
		// unless the environment override explicitly declares them.
		cf.CustomDomains = nil
		cf.Routes = nil
		if cf.Resources != nil {
			cf.Resources.DNS = nil
			cf.Resources.ZoneSettings = nil
		}
	}

	if ov != nil {
		if ov.Domain != "" {
			cfg.App.Domain.Name = ov.Domain
		}
		if len(ov.CustomDomains) > 0 {
			cf.CustomDomains = append([]config.CFCustomDomain(nil), ov.CustomDomains...)
		}
		if len(ov.Routes) > 0 {
			cf.Routes = append([]config.CFRoute(nil), ov.Routes...)
		}
		if ov.WorkersDev != nil {
			v := *ov.WorkersDev
			cf.WorkersDev = &v
		}
		if ov.PreviewURLs != nil {
			v := *ov.PreviewURLs
			cf.PreviewURLs = &v
		}
		if ov.Placement != nil {
			p := *ov.Placement
			cf.Placement = &p
		}
		if ov.Limits != nil {
			l := *ov.Limits
			cf.Limits = &l
		}
	}

	if isProd {
		return
	}
	if ov != nil && strings.EqualFold(strings.TrimSpace(ov.ResourceScoping), "none") {
		return
	}

	// Workflows are bindings, not resources, so they're scoped even when no
	// resources block is declared.
	scopeCloudflareWorkflows(cf, env)
	if cf.Resources == nil {
		return
	}
	scopeCloudflareResources(cf, env)
}

// scopeCloudflareWorkflows suffixes self-hosted workflow names per environment.
// Workflows are account-scoped by name and `reconcileWorkflows` PUTs
// {class_name, script_name}: without a suffix, `ship -e pr-42` re-points the
// production workflow at the preview Worker, and destroying the preview leaves
// production bound to a deleted script. Workflows hosted by an explicitly named
// other Worker (script_name set) are left alone: that Worker isn't env-scoped.
func scopeCloudflareWorkflows(cf *config.CloudflareConfig, env string) {
	if cf.Bindings == nil {
		return
	}
	for i := range cf.Bindings.Workflows {
		if cf.Bindings.Workflows[i].ScriptName == "" {
			cf.Bindings.Workflows[i].Name = suffixEnv(cf.Bindings.Workflows[i].Name, env)
		}
	}
}

func suffixEnv(name, env string) string {
	suffix := "-" + env
	if name == "" || strings.HasSuffix(name, suffix) {
		return name
	}
	return name + suffix
}

func scopeCloudflareResources(cf *config.CloudflareConfig, env string) {
	res := cf.Resources
	renamed := map[string]string{}
	record := func(kind, oldName, newName string) {
		if oldName != "" && newName != oldName {
			renamed[kind+":"+oldName] = newName
		}
	}

	for i := range res.R2 {
		if !res.R2[i].Shared {
			old := res.R2[i].Name
			res.R2[i].Name = suffixEnv(old, env)
			record("r2", old, res.R2[i].Name)
		}
	}
	for i := range res.D1 {
		if !res.D1[i].Shared {
			old := res.D1[i].Name
			res.D1[i].Name = suffixEnv(old, env)
			record("d1", old, res.D1[i].Name)
		}
	}
	for i := range res.KV {
		if !res.KV[i].Shared {
			old := res.KV[i].Name
			res.KV[i].Name = suffixEnv(old, env)
			record("kv", old, res.KV[i].Name)
		}
	}
	for i := range res.Hyperdrive {
		if !res.Hyperdrive[i].Shared {
			old := res.Hyperdrive[i].Name
			res.Hyperdrive[i].Name = suffixEnv(old, env)
			record("hyperdrive", old, res.Hyperdrive[i].Name)
		}
	}
	for i := range res.Queues {
		if !res.Queues[i].Shared {
			old := res.Queues[i].Name
			res.Queues[i].Name = suffixEnv(old, env)
			record("queue", old, res.Queues[i].Name)
		}
	}
	for i := range res.Vectorize {
		if !res.Vectorize[i].Shared {
			old := res.Vectorize[i].Name
			res.Vectorize[i].Name = suffixEnv(old, env)
			record("vectorize", old, res.Vectorize[i].Name)
		}
	}
	for i := range res.AIGateway {
		if !res.AIGateway[i].Shared {
			old := res.AIGateway[i].Slug
			res.AIGateway[i].Slug = suffixEnv(old, env)
			record("ai_gateway", old, res.AIGateway[i].Slug)
		}
	}
	for i := range res.SecretsStore {
		if !res.SecretsStore[i].Shared {
			old := res.SecretsStore[i].Name
			res.SecretsStore[i].Name = suffixEnv(old, env)
			record("secrets_store", old, res.SecretsStore[i].Name)
		}
	}
	for i := range res.DispatchNamespaces {
		if !res.DispatchNamespaces[i].Shared {
			old := res.DispatchNamespaces[i].Name
			res.DispatchNamespaces[i].Name = suffixEnv(old, env)
			record("dispatch_namespace", old, res.DispatchNamespaces[i].Name)
		}
	}

	if cf.Bindings == nil || len(renamed) == 0 {
		return
	}
	b := cf.Bindings
	for i := range b.R2 {
		if nw, ok := renamed["r2:"+b.R2[i].Ref]; ok {
			b.R2[i].Ref = nw
		}
		if nw, ok := renamed["r2:"+b.R2[i].Bucket]; ok {
			b.R2[i].Bucket = nw
		}
	}
	for i := range b.D1 {
		if nw, ok := renamed["d1:"+b.D1[i].Ref]; ok {
			b.D1[i].Ref = nw
		}
	}
	for i := range b.KV {
		if nw, ok := renamed["kv:"+b.KV[i].Ref]; ok {
			b.KV[i].Ref = nw
		}
	}
	for i := range b.Hyperdrive {
		if nw, ok := renamed["hyperdrive:"+b.Hyperdrive[i].Ref]; ok {
			b.Hyperdrive[i].Ref = nw
		}
	}
	if b.Queues != nil {
		for i := range b.Queues.Producers {
			if nw, ok := renamed["queue:"+b.Queues.Producers[i].Queue]; ok {
				b.Queues.Producers[i].Queue = nw
			}
		}
		for i := range b.Queues.Consumers {
			if nw, ok := renamed["queue:"+b.Queues.Consumers[i].Queue]; ok {
				b.Queues.Consumers[i].Queue = nw
			}
			if nw, ok := renamed["queue:"+b.Queues.Consumers[i].DeadLetterQueue]; ok {
				b.Queues.Consumers[i].DeadLetterQueue = nw
			}
		}
	}
	for i := range b.Vectorize {
		if nw, ok := renamed["vectorize:"+b.Vectorize[i].Index]; ok {
			b.Vectorize[i].Index = nw
		}
	}
	for i := range b.AI {
		if b.AI[i].Gateway != nil {
			if nw, ok := renamed["ai_gateway:"+b.AI[i].Gateway.ID]; ok {
				b.AI[i].Gateway.ID = nw
			}
		}
	}
	for i := range b.SecretsStore {
		if nw, ok := renamed["secrets_store:"+b.SecretsStore[i].Ref]; ok {
			b.SecretsStore[i].Ref = nw
		}
	}
	for i := range b.DispatchNamespaces {
		if nw, ok := renamed["dispatch_namespace:"+b.DispatchNamespaces[i].Ref]; ok {
			b.DispatchNamespaces[i].Ref = nw
		}
		if nw, ok := renamed["dispatch_namespace:"+b.DispatchNamespaces[i].Namespace]; ok {
			b.DispatchNamespaces[i].Namespace = nw
		}
	}
}
