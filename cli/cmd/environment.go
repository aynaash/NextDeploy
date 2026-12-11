package cmd

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	cfprovider "github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// environmentPattern constrains --environment to what Cloudflare resource
// names tolerate. The value is concatenated into worker/bucket names, so an
// unconstrained string would either be silently mangled by sanitizeCFName —
// making `ship -e Foo/Bar` and `ship -e foo-bar` collide on the same stack —
// or produce a name the API rejects deep into the deploy.
var environmentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}[a-z0-9]$|^[a-z0-9]$`)

var errEnvInvalid = errors.New("invalid --environment")

// errEnvNameTooLong means a name derived from the environment does not fit
// Cloudflare's 63-character limit.
var errEnvNameTooLong = errors.New("name too long for Cloudflare with this --environment")

// cfNameMaxLen is Cloudflare's limit for Worker script and R2 bucket names.
const cfNameMaxLen = 63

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
			"%w %q: use lowercase letters, digits and hyphens (1-32 chars, "+
				"not starting or ending with a hyphen), e.g. pr-42 or staging", errEnvInvalid, environment)
	}

	cfg.App.Environment = env

	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return nil
	}

	applyCloudflareEnvironmentOverride(cfg, cfg.Serverless.Cloudflare, env)

	if env == envProduction {
		return nil
	}

	return checkEnvNameLengths(cfg, env)
}

// checkEnvNameLengths fails when the environment suffix pushes a derived name
// past Cloudflare's limit. The Worker and asset bucket names are cut to 63
// characters, which could drop the suffix and point pr-42 and pr-43 at one
// Worker; a long R2 bucket name is rejected by the API deep into the deploy.
// Production names carry no new suffix and are left as they are.
func checkEnvNameLengths(cfg *config.NextDeployConfig, env string) error {
	derived := []struct{ what, name, suffix string }{
		{"Worker", cfprovider.CloudflareWorkerName(cfg.App.Name, env), "-" + env},
		{"asset bucket", cfprovider.CloudflareAssetBucketName(cfg.App.Name, env), "-" + env + "-assets"},
	}
	for _, item := range derived {
		if !strings.HasSuffix(item.name, item.suffix) {
			return fmt.Errorf("%w: the %s name for app %q in %q is over %d characters; "+
				"use a shorter app.name or environment", errEnvNameTooLong, item.what, cfg.App.Name, env, cfNameMaxLen)
		}
	}

	resources := cfg.Serverless.Cloudflare.Resources
	if resources == nil {
		return nil
	}

	for i := range resources.R2 {
		name := resources.R2[i].Name
		if len(name) > cfNameMaxLen {
			return fmt.Errorf("%w: R2 bucket %q is %d characters (limit %d); "+
				"use a shorter bucket name or environment", errEnvNameTooLong, name, len(name), cfNameMaxLen)
		}
	}

	return nil
}

func applyCloudflareEnvironmentOverride(cfg *config.NextDeployConfig, cloudflare *config.CloudflareConfig, env string) {
	isProd := env == "" || env == envProduction
	override := envOverrideFor(cloudflare, env)

	if !isProd {
		envStripProductionRouting(cloudflare)
	}

	if override != nil {
		envApplyOverride(cfg, cloudflare, override)
	}

	if isProd {
		return
	}

	if override != nil && strings.EqualFold(strings.TrimSpace(override.ResourceScoping), "none") {
		return
	}

	// Workflows are bindings, not resources, so they're scoped even when no
	// resources block is declared.
	scopeCloudflareWorkflows(cloudflare, env)

	if cloudflare.Resources == nil {
		return
	}

	scopeCloudflareResources(cloudflare, env)
}

// envOverrideFor returns the `environments[<env>]` block, falling back to
// `environments["preview"]` for `pr-*` environments. Nil if neither exists.
func envOverrideFor(cloudflare *config.CloudflareConfig, env string) *config.CFEnvironmentOverride {
	if cloudflare.Environments == nil {
		return nil
	}

	override := cloudflare.Environments[env]
	if override == nil && strings.HasPrefix(env, "pr-") {
		override = cloudflare.Environments["preview"]
	}

	return override
}

// envStripProductionRouting drops production custom domains, routes, DNS and
// zone settings. Never inherit them into preview/staging unless the
// environment override explicitly declares them.
func envStripProductionRouting(cloudflare *config.CloudflareConfig) {
	cloudflare.CustomDomains = nil

	cloudflare.Routes = nil
	if cloudflare.Resources != nil {
		cloudflare.Resources.DNS = nil
		cloudflare.Resources.ZoneSettings = nil
	}
}

// envApplyOverride copies every field the override sets onto the config.
// Pointer fields are copied by value so the override block stays untouched.
func envApplyOverride(
	cfg *config.NextDeployConfig, cloudflare *config.CloudflareConfig, override *config.CFEnvironmentOverride,
) {
	if override.Domain != "" {
		cfg.App.Domain.Name = override.Domain
	}

	if len(override.CustomDomains) > 0 {
		cloudflare.CustomDomains = append([]config.CFCustomDomain(nil), override.CustomDomains...)
	}

	if len(override.Routes) > 0 {
		cloudflare.Routes = append([]config.CFRoute(nil), override.Routes...)
	}

	if override.WorkersDev != nil {
		workersDev := *override.WorkersDev
		cloudflare.WorkersDev = &workersDev
	}

	if override.PreviewURLs != nil {
		previewURLs := *override.PreviewURLs
		cloudflare.PreviewURLs = &previewURLs
	}

	if override.Placement != nil {
		placement := *override.Placement
		cloudflare.Placement = &placement
	}

	if override.Limits != nil {
		limits := *override.Limits
		cloudflare.Limits = &limits
	}
}

// scopeCloudflareWorkflows suffixes self-hosted workflow names per environment.
// Workflows are account-scoped by name and `reconcileWorkflows` PUTs
// {class_name, script_name}: without a suffix, `ship -e pr-42` re-points the
// production workflow at the preview Worker, and destroying the preview leaves
// production bound to a deleted script. Workflows hosted by an explicitly named
// other Worker (script_name set) are left alone: that Worker isn't env-scoped.
func scopeCloudflareWorkflows(cloudflare *config.CloudflareConfig, env string) {
	if cloudflare.Bindings == nil {
		return
	}

	for i := range cloudflare.Bindings.Workflows {
		if cloudflare.Bindings.Workflows[i].ScriptName == "" {
			cloudflare.Bindings.Workflows[i].Name = suffixEnv(cloudflare.Bindings.Workflows[i].Name, env)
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

// Resource kinds, as used in envRenames keys ("<kind>:<old name>").
const (
	envKindR2                = "r2"
	envKindD1                = "d1"
	envKindKV                = "kv"
	envKindHyperdrive        = "hyperdrive"
	envKindQueue             = "queue"
	envKindVectorize         = "vectorize"
	envKindAIGateway         = "ai_gateway"
	envKindSecretsStore      = "secrets_store"
	envKindDispatchNamespace = "dispatch_namespace"
)

// envRenames maps "<kind>:<old name>" to the env-suffixed name, so bindings
// that referenced the old resource name can be pointed at the new one.
type envRenames map[string]string

// scope suffixes *name with -<env> and records the rename. Callers skip
// shared resources.
func (r envRenames) scope(kind string, name *string, env string) {
	oldName := *name
	*name = suffixEnv(oldName, env)

	if oldName != "" && *name != oldName {
		r[kind+":"+oldName] = *name
	}
}

// rewrite points *ref at the renamed resource, if that resource was renamed.
func (r envRenames) rewrite(kind string, ref *string) {
	if newName, ok := r[kind+":"+*ref]; ok {
		*ref = newName
	}
}

func scopeCloudflareResources(cloudflare *config.CloudflareConfig, env string) {
	renamed := envScopeResources(cloudflare.Resources, env)

	if cloudflare.Bindings == nil || len(renamed) == 0 {
		return
	}

	envRewriteBindings(cloudflare.Bindings, renamed)
}

// envScopeResources suffixes every non-shared resource name and returns the
// renames it made.
func envScopeResources(res *config.CFResources, env string) envRenames {
	renamed := envRenames{}

	envScopeStorage(res, env, renamed)
	envScopeData(res, env, renamed)
	envScopePlatform(res, env, renamed)

	return renamed
}

// envScopeStorage scopes R2 buckets, D1 databases and KV namespaces.
func envScopeStorage(res *config.CFResources, env string, renamed envRenames) {
	for i := range res.R2 {
		if !res.R2[i].Shared {
			renamed.scope(envKindR2, &res.R2[i].Name, env)
		}
	}

	for i := range res.D1 {
		if !res.D1[i].Shared {
			renamed.scope(envKindD1, &res.D1[i].Name, env)
		}
	}

	for i := range res.KV {
		if !res.KV[i].Shared {
			renamed.scope(envKindKV, &res.KV[i].Name, env)
		}
	}
}

// envScopeData scopes Hyperdrive configs, queues and Vectorize indexes.
func envScopeData(res *config.CFResources, env string, renamed envRenames) {
	for i := range res.Hyperdrive {
		if !res.Hyperdrive[i].Shared {
			renamed.scope(envKindHyperdrive, &res.Hyperdrive[i].Name, env)
		}
	}

	for i := range res.Queues {
		if !res.Queues[i].Shared {
			renamed.scope(envKindQueue, &res.Queues[i].Name, env)
		}
	}

	for i := range res.Vectorize {
		if !res.Vectorize[i].Shared {
			renamed.scope(envKindVectorize, &res.Vectorize[i].Name, env)
		}
	}
}

// envScopePlatform scopes AI gateways, secrets stores and dispatch namespaces.
func envScopePlatform(res *config.CFResources, env string, renamed envRenames) {
	for i := range res.AIGateway {
		if !res.AIGateway[i].Shared {
			renamed.scope(envKindAIGateway, &res.AIGateway[i].Slug, env)
		}
	}

	for i := range res.SecretsStore {
		if !res.SecretsStore[i].Shared {
			renamed.scope(envKindSecretsStore, &res.SecretsStore[i].Name, env)
		}
	}

	for i := range res.DispatchNamespaces {
		if !res.DispatchNamespaces[i].Shared {
			renamed.scope(envKindDispatchNamespace, &res.DispatchNamespaces[i].Name, env)
		}
	}
}

// envRewriteBindings points every binding that referenced a renamed resource
// at its new name.
func envRewriteBindings(bindings *config.CFBindings, renamed envRenames) {
	for i := range bindings.R2 {
		renamed.rewrite(envKindR2, &bindings.R2[i].Ref)
		renamed.rewrite(envKindR2, &bindings.R2[i].Bucket)
	}

	for i := range bindings.D1 {
		renamed.rewrite(envKindD1, &bindings.D1[i].Ref)
	}

	for i := range bindings.KV {
		renamed.rewrite(envKindKV, &bindings.KV[i].Ref)
	}

	for i := range bindings.Hyperdrive {
		renamed.rewrite(envKindHyperdrive, &bindings.Hyperdrive[i].Ref)
	}

	envRewriteQueues(bindings.Queues, renamed)

	for i := range bindings.Vectorize {
		renamed.rewrite(envKindVectorize, &bindings.Vectorize[i].Index)
	}

	for i := range bindings.AI {
		if bindings.AI[i].Gateway != nil {
			renamed.rewrite(envKindAIGateway, &bindings.AI[i].Gateway.ID)
		}
	}

	for i := range bindings.SecretsStore {
		renamed.rewrite(envKindSecretsStore, &bindings.SecretsStore[i].Ref)
	}

	for i := range bindings.DispatchNamespaces {
		renamed.rewrite(envKindDispatchNamespace, &bindings.DispatchNamespaces[i].Ref)
		renamed.rewrite(envKindDispatchNamespace, &bindings.DispatchNamespaces[i].Namespace)
	}
}

func envRewriteQueues(queues *config.CFQueueBindings, renamed envRenames) {
	if queues == nil {
		return
	}

	for i := range queues.Producers {
		renamed.rewrite(envKindQueue, &queues.Producers[i].Queue)
	}

	for i := range queues.Consumers {
		renamed.rewrite(envKindQueue, &queues.Consumers[i].Queue)
		renamed.rewrite(envKindQueue, &queues.Consumers[i].DeadLetterQueue)
	}
}
