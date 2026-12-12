package main

import (
	"reflect"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// override adds constraints the Go types cannot carry (enums, patterns,
// bounds, defaults, required keys) to the keys at paths. Each one mirrors a
// check config.LoadFromPath runs, or a default the config package resolves;
// mirror names it. TestOverridesMatchGo loads a config with each value through
// LoadFromPath and checks the schema agrees.
//
// A path is the dotted yaml key path: "[]" is a list item and "*" a map value.
type override struct {
	paths []string
	// mirror is the Go code the constraint copies.
	mirror string
	// required makes the key required in its parent object.
	required bool
	// set holds the keywords merged into the key's schema.
	set node
}

// customForm describes a type whose UnmarshalYAML also accepts a scalar in
// place of its block form.
type customForm struct {
	goType reflect.Type
	// scalar is the JSON Schema type of the scalar form.
	scalar string
	// mirror is the Go code that accepts it.
	mirror string
}

// Keyword values shared by several overrides.
const (
	// nonBlank matches a string with at least one non-space character, the
	// rule strings.TrimSpace(x) != "" enforces.
	nonBlank = `\S`
	// healthPathPattern mirrors healthPathProblem: a single leading "/",
	// printable ASCII, no "#", valid %-escapes in the path (url.Parse), and
	// an optional query.
	healthPathPattern = `^/(?:(?:[!"$&-.0-9:->@-~]|%[0-9A-Fa-f]{2})(?:[!"$&->@-~]|%[0-9A-Fa-f]{2})*)?` +
		`(?:\?[!"$-~]*)?$`
	// maxHealthPathLen mirrors maxHealthPathLen in shared/config/deployment.go.
	maxHealthPathLen = 512
	// compatDatePattern mirrors cfCompatDateRe in shared/config/validate_cloudflare.go.
	compatDatePattern = `^\d{4}-\d{2}-\d{2}$`

	// Defaults the config package resolves (Batch, Drain, Workers).
	defaultBatchSize    = 1
	defaultDrainSeconds = 10
	maxDrainSeconds     = 600
	defaultImageWorkers = 4

	// Cloudflare values (validate_cloudflare.go).
	cfAuto      = "auto"
	cfNone      = "none"
	cfMinCPUMs  = 10
	cfMaxCPUMs  = 300000
	rlShort     = 10
	rlLong      = 60
	doClass     = "class"
	doClassName = "class_name"

	// Path prefixes.
	cfPath  = "serverless.cloudflare."
	resPath = cfPath + "resources."
	bndPath = cfPath + "bindings."
)

// overrides is the table of constraints copied from the Go validators. Keep
// it to what LoadFromPath enforces or the config package resolves: a schema
// stricter than the loader would flag configs that deploy fine.
func overrides() []override {
	var out []override

	for _, part := range [][]override{
		appOverrides(), cloudflareSettings(), cloudflareResources(), cloudflareBindings(), fleetOverrides(),
	} {
		out = append(out, part...)
	}

	return out
}

// requiredNonBlank is a required string key that must not be blank.
func requiredNonBlank(mirror string, paths ...string) override {
	return override{paths: paths, mirror: mirror, required: true, set: node{kwPattern: nonBlank}}
}

// enum is an optional key limited to values.
func enum(mirror string, values []any, paths ...string) override {
	return override{paths: paths, mirror: mirror, required: false, set: node{kwEnum: values}}
}

// requiredNonEmpty is a required string key that must not be "" (the Go
// check compares with "" without trimming).
func requiredNonEmpty(mirror string, paths ...string) override {
	return override{paths: paths, mirror: mirror, required: true, set: node{kwMinLength: 1}}
}

// oneNonEmpty requires at least one of keys to hold a non-empty string, on
// the object at path.
func oneNonEmpty(mirror, path string, keys ...string) override {
	alternatives := make([]any, len(keys))
	for idx, key := range keys {
		alternatives[idx] = node{kwRequired: []any{key}, kwProperties: node{key: node{kwMinLength: 1}}}
	}

	return override{paths: []string{path}, mirror: mirror, required: false, set: node{kwAnyOf: alternatives}}
}

// anyValues converts Go's allowed-value lists for an enum.
func anyValues(values []string) []any {
	out := make([]any, len(values))
	for idx, value := range values {
		out[idx] = value
	}

	return out
}

// appOverrides covers the targets, app: and gosidecar:.
func appOverrides() []override {
	return []override{
		enum("target.go ValidateTarget, TargetTypes", anyValues(config.TargetTypes()), "target_type", "target"),
		enum("target.go ValidateTarget, ServerlessProviders", anyValues(config.ServerlessProviders()),
			"serverless.provider"),
		{
			paths: []string{"app"}, mirror: "appname.go ValidateAppName: app.name is required",
			required: true, set: nil,
		},
		{
			paths: []string{"app.name"}, mirror: "appname.go ValidateAppName, AppNamePattern, AppNameMinLen/MaxLen",
			required: true,
			set: node{
				kwPattern: config.AppNamePattern, kwMinLength: config.AppNameMinLen, kwMaxLength: config.AppNameMaxLen,
			},
		},
		{
			paths: []string{"app.waf.mode"}, mirror: "waf.go ValidateWAFConfig, WAFConfig.ResolvedMode",
			required: false,
			set: node{
				kwEnum:    []any{config.WAFModeDetect, config.WAFModeBlock, config.WAFModeOff},
				kwDefault: config.WAFModeDetect,
			},
		},
		{
			paths:  []string{"gosidecar.max_image_workers", "app.gosidecar.max_image_workers"},
			mirror: "types.go GoSidecarConfig.Workers", required: false, set: node{kwDefault: defaultImageWorkers},
		},
		{
			paths: []string{
				"gosidecar.image_optimization", "app.gosidecar.image_optimization",
				"gosidecar.isr_cache", "app.gosidecar.isr_cache",
			},
			mirror: "types.go GoSidecarConfig.ImageOptEnabled, ISRCacheEnabled", required: false,
			set: node{kwDefault: true},
		},
	}
}

// cloudflareSettings covers the scalar Worker settings (validateCFSettings).
func cloudflareSettings() []override {
	return []override{
		{
			paths: []string{cfPath + "engine"}, mirror: "validateCFSettings engine check, CloudflareConfig.ResolveEngine",
			required: false, set: node{kwEnum: []any{cfAuto, "nextserver", "legacy"}, kwDefault: cfAuto},
		},
		{
			paths: []string{cfPath + "compatibility_date"}, mirror: "validateCompatDate; versions.go LatestCFCompatDate",
			required: false, set: node{kwPattern: compatDatePattern, kwDefault: config.LatestCFCompatDate},
		},
		enum("validateCFSettings placement.mode check", []any{"smart", "off"}, cfPath+"placement.mode"),
		{
			paths: []string{cfPath + "limits.cpu_ms"}, mirror: "validateCPULimit (0 means unset)",
			required: false, set: node{kwMinimum: cfMinCPUMs, kwMaximum: cfMaxCPUMs},
		},
		enum("validateCFSettings static_assets.mode check", []any{"r2", "workers_assets"}, cfPath+"static_assets.mode"),
		enum("validateStaticAssets not_found_handling", []any{cfNone}, cfPath+"static_assets.not_found_handling"),
		{
			paths: []string{cfPath + "static_assets.run_worker_first[]"}, mirror: "validateRunWorkerFirst: / or !/",
			required: false, set: node{kwPattern: "^!?/"},
		},
		{
			paths:    []string{cfPath + "static_assets.run_worker_first"},
			mirror:   "validateRunWorkerFirst: one rule not negated",
			required: false,
			set:      node{kwAnyOf: []any{node{"maxItems": 0}, node{"contains": node{kwPattern: "^/"}}}},
		},
		enum("validateCFSettings cache_purge.strategy check",
			[]any{"hosts", "prefixes", "tags", "everything", cfNone}, cfPath+"cache_purge.strategy"),
	}
}

// cloudflareResources covers serverless.cloudflare.resources (validateCFResources).
func cloudflareResources() []override {
	return []override{
		enum("validateCFResources d1 read_replication", []any{cfAuto, "disabled"}, resPath+"d1[].read_replication"),
		{
			paths: []string{resPath + "dns[].type"}, mirror: "validateCFResources isDNSRecordType", required: true,
			set: node{kwEnum: []any{"A", "AAAA", "CNAME", "TXT", "MX", "CAA", "NS", "SRV"}},
		},
		{
			paths: []string{resPath + "vectorize[].name"}, mirror: `validateVectorizeResource name != ""`,
			required: true, set: node{kwMinLength: 1},
		},
		{
			paths: []string{resPath + "vectorize[].dimensions"}, mirror: "validateVectorizeResource dimensions > 0",
			required: true, set: node{kwMinimum: 1},
		},
		{
			paths: []string{resPath + "vectorize[].metric"}, mirror: "validateVectorizeResource metric", required: true,
			set: node{kwEnum: []any{"cosine", "euclidean", "dot-product"}},
		},
		{
			paths:  []string{resPath + "vectorize[].metadata_indexes[].type"},
			mirror: "validateVectorizeResource index type", required: true,
			set: node{kwEnum: []any{typeString, typeNumber, typeBoolean}},
		},
		requiredNonEmpty("validateResourceNames",
			resPath+"r2[].name", resPath+"d1[].name", resPath+"kv[].name",
			resPath+"secrets_store[].name", resPath+"dispatch_namespaces[].name", resPath+"ai_gateway[].slug"),
		requiredNonEmpty("validateDNSRecord", resPath+"dns[].zone", resPath+"dns[].name", resPath+"dns[].content"),
		requiredNonEmpty("validateZoneSettings zone", resPath+"zone_settings.zone"),
		{
			paths: []string{resPath + "zone_settings.min_ttl"}, mirror: "validateZoneSettings: 1 (auto) is no floor",
			required: false, set: node{"not": node{"const": 1}},
		},
	}
}

// cloudflareBindings covers serverless.cloudflare.bindings (validateCFBindings).
func cloudflareBindings() []override {
	return []override{
		requiredNonBlank("validate_cloudflare_bindings.go bindingNames.claim", bindingNamePaths()...),
		requiredNonBlank("checkWorkflow", bndPath+"workflows[].name", bndPath+"workflows[].class_name"),
		requiredNonBlank("checkService", bndPath+"services[].service"),
		requiredNonBlank("checkAnalyticsEngine", bndPath+"analytics_engine[].dataset"),
		oneNonEmpty("checkD1Binding", bndPath+"d1[]", "id", "ref"),
		oneNonEmpty("checkKVBinding (id is folded into namespace_id)", bndPath+"kv[]", "namespace_id", "id", "ref"),
		oneNonEmpty("checkHyperdriveBinding", bndPath+"hyperdrive[]", "id", "ref"),
		oneNonEmpty("checkSecretStoreBinding", bndPath+"secrets_store[]", "store_id", "ref"),
		oneNonEmpty("checkDispatchNamespace", bndPath+"dispatch_namespaces[]", "namespace", "ref"),
		requiredNonEmpty("checkSecretStoreBinding secret_name; checkMTLS; checkRateLimiter namespace_id",
			bndPath+"secrets_store[].secret_name", bndPath+"mtls_certificates[].certificate_id",
			bndPath+"ratelimit[].namespace_id"),
		{
			paths: []string{bndPath + "ratelimit[].limit"}, mirror: "checkRateLimiter limit >= 1", required: true,
			set: node{kwMinimum: 1},
		},
		{
			paths: []string{bndPath + "ratelimit[].period"}, mirror: "checkRateLimiter", required: true,
			set: node{kwEnum: []any{rlShort, rlLong}},
		},
		{
			paths:    []string{bndPath + "durable_objects[]"},
			mirror:   "checkDurableObject after foldAlias(class, class_name)",
			required: false,
			set: node{kwAnyOf: []any{
				node{kwRequired: []any{doClass}, kwProperties: node{doClass: node{kwPattern: nonBlank}}},
				node{kwRequired: []any{doClassName}, kwProperties: node{
					doClass: node{kwMaxLength: 0}, doClassName: node{kwPattern: nonBlank},
				}},
			}},
		},
	}
}

// bindingNamePaths are the Worker binding kinds whose name claim() requires
// (validateCFBindings). A workflow's binding name is its binding key.
func bindingNamePaths() []string {
	kinds := []string{
		"r2[].name", "d1[].name", "kv[].name", "hyperdrive[].name", "queues.producers[].name",
		"vectorize[].name", "ai[].name", "durable_objects[].name", "workflows[].binding",
		"secrets_store[].name", "images[].name", "services[].name", "browser[].name",
		"analytics_engine[].name", "dispatch_namespaces[].name", "mtls_certificates[].name",
		"ratelimit[].name", "plain_text[].name", "version_metadata.name",
	}

	out := make([]string, len(kinds))
	for idx, kind := range kinds {
		out[idx] = bndPath + kind
	}

	return out
}

// fleetOverrides covers deployment: and ingress: (deployment.go, ingress.go).
func fleetOverrides() []override {
	return []override{
		{
			paths: []string{"deployment.batch_size"}, mirror: "ValidateDeployment batch_size >= 0; Batch",
			required: false, set: node{kwMinimum: 0, kwDefault: defaultBatchSize},
		},
		{
			paths: []string{"deployment.on_failure"}, mirror: "ValidateDeployment on_failure; Failure",
			required: false, set: node{
				kwEnum:    []any{config.OnFailureRollbackFleet, config.OnFailureHalt},
				kwDefault: config.OnFailureRollbackFleet,
			},
		},
		enum("ValidateDeployment shared_cache", []any{config.SharedCacheRedis, config.SharedCacheNone},
			"deployment.shared_cache"),
		{
			paths: []string{"deployment.health_path"}, mirror: "validateHealthPath, healthPathProblem",
			required: false, set: node{kwPattern: healthPathPattern, kwMaxLength: maxHealthPathLen},
		},
		{
			paths: []string{"ingress.health_path"}, mirror: "validateIngressHealthPath; IngressConfig.Health",
			required: false, set: node{kwPattern: healthPathPattern, kwMaxLength: maxHealthPathLen, kwDefault: "/"},
		},
		enum("ValidateIngress type", []any{config.IngressCaddy, config.IngressCloudflareLB, config.IngressExternal},
			"ingress.type"),
		{
			paths: []string{"ingress.session_affinity"}, mirror: "validateLBSettings session_affinity; Affinity",
			required: false, set: node{
				kwEnum:    []any{config.IngressAffinityNone, config.IngressAffinityCookie},
				kwDefault: config.IngressAffinityNone,
			},
		},
		{
			paths: []string{"ingress.drain_seconds"}, mirror: "validateLBSettings drain_seconds; Drain",
			required: false, set: node{kwMinimum: 0, kwMaximum: maxDrainSeconds, kwDefault: defaultDrainSeconds},
		},
		enum("validateLBSettings tls_challenge", []any{config.IngressTLSHTTP, config.IngressTLSOriginCA},
			"ingress.tls_challenge"),
	}
}

// customForms lists the config types with their own UnmarshalYAML.
func customForms() []customForm {
	return []customForm{{
		goType: reflect.TypeFor[config.DomainConfig](),
		scalar: typeString,
		mirror: "types.go DomainConfig.UnmarshalYAML accepts `domain: example.com`; load.go checkDomainKeys",
	}}
}
