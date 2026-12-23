package config

//go:generate go run ../../tools/schemagen

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type NextDeployConfig struct {
	Version       string               `yaml:"version"`
	TargetType    string               `yaml:"target_type"`      // e.g., "vps", "serverless".
	Target        string               `yaml:"target,omitempty"` // alias for target_type.
	App           AppConfig            `yaml:"app"`
	GoSidecar     *GoSidecarConfig     `yaml:"gosidecar,omitempty"`
	Repository    Repository           `yaml:"repository"`
	Docker        *DockerConfig        `yaml:"docker,omitempty"`
	Serverless    *ServerlessConfig    `yaml:"serverless,omitempty"`
	Database      *Database            `yaml:"database,omitempty"`
	Monitoring    *Monitoring          `yaml:"monitoring,omitempty"`
	Secrets       SecretsConfig        `yaml:"secrets"`
	Logging       Logging              `yaml:"logging,omitempty"`
	Backup        *Backup              `yaml:"backup,omitempty"`
	SSL           *SSL                 `yaml:"ssl,omitempty"`
	Webhook       *WebhookConfig       `yaml:"webhook,omitempty"`
	Environment   []EnvVariable        `yaml:"environment,omitempty"`
	Servers       []ServerConfig       `yaml:"servers,omitempty"`
	Deployment    *DeploymentConfig    `yaml:"deployment,omitempty"`
	Ingress       *IngressConfig       `yaml:"ingress,omitempty"`
	SSLConfig     *SSLConfig           `yaml:"ssl_config,omitempty"`
	CloudProvider *CloudProviderStruct `yaml:"CloudProvider,omitempty"`
}

type SafeConfig struct {
	AppName     string `json:"app_name"`
	Domain      string `json:"domain"`
	Port        int    `json:"port"`
	Environment string `json:"environment"`
	TargetType  string `json:"target_type"`
	// HSTS and BehindCloudflare carry app.hsts and app.behind_cloudflare to
	// the daemon, which renders them into Caddy.
	HSTS             *HSTSConfig `json:"hsts,omitempty"`
	BehindCloudflare bool        `json:"behind_cloudflare,omitempty"`
	// WAF carries app.waf to the daemon, which renders it into Caddy. Nil
	// (an older CLI, or no app.waf) means detect.
	WAF *WAFConfig `json:"waf,omitempty"`
	// CSP carries app.csp to the daemon, which renders it into Caddy. Nil
	// (an older CLI, or no app.csp) means report-only with no extra sources.
	CSP *CSPConfig `json:"csp,omitempty"`
	// TrustedProxies and ProxyProtocol carry ingress.trusted_proxies and
	// ingress.proxy_protocol (ingress.type: external) to the daemon, which
	// renders them into Caddy's global options.
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
	ProxyProtocol  bool     `json:"proxy_protocol,omitempty"`
	// OriginCA is ingress.tls_challenge: origin_ca: Caddy serves the
	// certificate `nextdeploy ingress apply` installed on the server.
	OriginCA bool `json:"origin_ca,omitempty"`
	// DNSProvider is ssl_config.dns_provider. With a provider Caddy has a
	// module for, the daemon gets the certificate with a DNS-01 challenge,
	// using the app's NEXTDEPLOY_DNS_API_TOKEN secret.
	DNSProvider string `json:"dns_provider,omitempty"`
}

// HSTSConfig is app.hsts: the opt-in parts of the Strict-Transport-Security
// header Caddy adds on a VPS. max-age=31536000 is always sent.
type HSTSConfig struct {
	// IncludeSubdomains adds includeSubDomains, so browsers refuse plain HTTP
	// on every subdomain too.
	IncludeSubdomains bool `json:"include_subdomains,omitempty" yaml:"include_subdomains,omitempty"`
	// Preload adds preload (and includeSubDomains, which the preload list
	// requires). Submit the domain at hstspreload.org yourself; leaving the
	// list again takes months.
	Preload bool `json:"preload,omitempty" yaml:"preload,omitempty"`
}

type ServerlessConfig struct {
	Provider          string `yaml:"provider"` // "aws" or "cloudflare".
	Region            string `yaml:"region"`
	CloudFrontID      string `yaml:"cloudfront_id,omitempty"`
	IAMRole           string `yaml:"iam_role,omitempty"`           // IAM Role ARN for Lambda.
	Handler           string `yaml:"handler,omitempty"`            // Lambda handler (defaults to server.handler).
	Runtime           string `yaml:"runtime,omitempty"`            // Lambda runtime (defaults to LatestLambdaNodeRuntime).
	MemorySize        int32  `yaml:"memory_size,omitempty"`        // Lambda memory size in MB (defaults to 1024).
	Timeout           int32  `yaml:"timeout,omitempty"`            // Lambda timeout in seconds (defaults to 30).
	Profile           string `yaml:"profile,omitempty"`            // AWS CLI profile name.
	IsrRevalidation   bool   `yaml:"isr_revalidation,omitempty"`   // Deploy ISR Revalidation Lambda + SQS.
	ImageOptimization bool   `yaml:"image_optimization,omitempty"` // Deploy Image Optimizer Lambda + CF Behavior.
	Warmer            bool   `yaml:"warmer,omitempty"`             // Deploy EventBridge warmer cron.

	// AllowSecretsInEnv opts in to the insecure fallback that injects every
	// secret directly into the Lambda's environment variables when the IAM
	// principal lacks lambda:GetLayerVersion (and therefore cannot use the
	// Secrets Extension layer). Default false; deploys fail loudly with IAM
	// guidance instead. Only set this to true if you accept that secrets will
	// be visible in the Lambda console, CloudTrail, and persisted in every
	// published Lambda version.
	AllowSecretsInEnv bool `yaml:"allow_secrets_in_env,omitempty"`

	// KMSKeyID selects a customer-managed KMS key for Secrets Manager
	// encryption. Accepts a key ID, key ARN, or alias (e.g. "alias/prod-secrets").
	// Empty uses the AWS-managed `aws/secretsmanager` key. Required by many
	// multi-account and compliance setups where the default key can't be
	// shared across boundaries.
	KMSKeyID string `yaml:"kms_key_id,omitempty"`

	// AlarmSNSTopicARN is the SNS topic the Lambda error-rate alarm notifies
	// when it fires and when it clears. Empty: the alarm notifies no one.
	AlarmSNSTopicARN string `yaml:"alarm_sns_topic_arn,omitempty"`

	// Cloudflare-specific config. Ignored when Provider != "cloudflare".
	// Each field maps directly to a Cloudflare API call (or a chunk of one)
	// to keep translation from wrangler.toml mechanical.
	Cloudflare *CloudflareConfig `yaml:"cloudflare,omitempty"`
}

// CloudflareConfig holds everything that ends up in a Workers script upload
// (workers.ScriptUpdateParamsMetadata) plus post-upload calls (cron triggers,
// custom domains, routes). Standalone resource provisioning (Hyperdrive,
// Queues, Vectorize, AI Gateway, DNS, Zone settings) lives in
// CloudflareConfig.Resources and is consumed by the plan/apply pipeline.
type CloudflareConfig struct {
	// Worker runtime.
	CompatibilityDate  string   `yaml:"compatibility_date,omitempty"`  // default: LatestCFCompatDate
	CompatibilityFlags []string `yaml:"compatibility_flags,omitempty"` // default: see defaultCFCompatibilityFlags

	// Companion TS/JS modules whose named exports (Durable Objects, Workflows,
	// WorkerEntrypoints, custom queue/scheduled handlers) are re-exported from worker.mjs.
	Extensions []string        `yaml:"extensions,omitempty"`
	Bundle     *CFBundleConfig `yaml:"bundle,omitempty"`

	// Worker execution & routing controls.
	Placement     *CFPlacement     `yaml:"placement,omitempty"`
	Limits        *CFLimits        `yaml:"limits,omitempty"`
	WorkersDev    *bool            `yaml:"workers_dev,omitempty"`  // false disables public *.workers.dev.
	PreviewURLs   *bool            `yaml:"preview_urls,omitempty"` // Workers Version preview URLs.
	TailConsumers []CFTailConsumer `yaml:"tail_consumers,omitempty"`
	Logpush       *bool            `yaml:"logpush,omitempty"`
	StaticAssets  *CFStaticAssets  `yaml:"static_assets,omitempty"` // Native Workers Static Assets opt-in/mode.

	// Edge attachment.
	CustomDomains []CFCustomDomain `yaml:"custom_domains,omitempty"` // preferred over routes.
	Routes        []CFRoute        `yaml:"routes,omitempty"`         // legacy zone-routes.

	// Triggers (separate post-upload call: Workers.Scripts.Schedules.Update).
	Triggers *CFTriggers `yaml:"triggers,omitempty"`

	// Bindings — one entry per binding type; each translates 1:1 to a
	// workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKind* struct.
	Bindings *CFBindings `yaml:"bindings,omitempty"`

	// Durable Object class migrations. Required when adding/renaming/deleting
	// DO classes; otherwise the upload is rejected. Tags are applied in order.
	Migrations []CFMigration `yaml:"migrations,omitempty"`

	// Resources is the standalone IaC layer (R2, D1, KV, Hyperdrive, Queues,
	// Vectorize, AI Gateway, Secrets Store, Dispatch Namespaces, DNS, Zone settings).
	// Populated by the user; consumed by `nextdeploy plan` and `apply`.
	Resources *CFResources `yaml:"resources,omitempty"`

	// Protection drives the generated edge guard (proxy layer) that runs ahead
	// of the app: IP allow/deny, KV/native rate limiting, and stateless
	// session-cookie auth. Config-driven and regenerated on every deploy.
	Protection *CFProtection `yaml:"protection,omitempty"`

	// Observability controls Workers Logs for the deployed script. Logs are
	// enabled by default (NextDeploy sets up log infra out of the box); set
	// enabled:false to opt out, or tune the sampling rate.
	Observability *CFObservability `yaml:"observability,omitempty"`

	// CachePurge controls post-deploy CDN cache invalidation scope.
	CachePurge *CFCachePurge `yaml:"cache_purge,omitempty"`

	// DeleteStaleSecrets deletes, after the upload, every live Worker secret
	// this deploy does not push. An upload keeps the secrets it doesn't list
	// (NextDeploy sends keep_bindings: [secret_text, secret_key]), so without
	// it a secret dropped from Doppler, .env or secrets.files stays on the
	// Worker and each ship names it as stale. Set it for one deploy to clean
	// up, or run `nextdeploy secrets unset KEY` / `nextdeploy secrets prune
	// --apply`. Skipped, with a warning, during a canary rollout.
	DeleteStaleSecrets bool `yaml:"delete_stale_secrets,omitempty"`

	// AllowSecretWipe is the old name of DeleteStaleSecrets and does the same.
	AllowSecretWipe bool `yaml:"allow_secret_wipe,omitempty"`

	// Engine selects the Cloudflare Worker runtime architecture:
	//   - "auto" (default): uses "nextserver" for Turbopack builds and "legacy" for Webpack builds
	//   - "nextserver": runs Next's own NextNodeServer inside the Worker with a build-time
	//     Virtual FS + static chunk registry (full App Router / Turbopack / PPR parity)
	//   - "legacy": uses the lightweight hand-written nextcompile RSC/SSR runtime (Webpack only)
	Engine string `yaml:"engine,omitempty"`

	// Per-environment overrides (staging, dev, preview / pr-*, etc.).
	Environments map[string]*CFEnvironmentOverride `yaml:"environments,omitempty"`
}

type CFBundleConfig struct {
	External    []string `yaml:"external,omitempty"`     // Extra esbuild externals.
	VFSInclude  []string `yaml:"vfs_include,omitempty"`  // Extra globs to inline into VFS.
	WasmModules bool     `yaml:"wasm_modules,omitempty"` // Emit & upload .wasm as multipart Worker modules.
	MaxGzipMB   float64  `yaml:"max_gzip_mb,omitempty"`  // Override size gate (default: warn 3MB, fail 10MB).
}

type CFPlacement struct {
	Mode string `yaml:"mode"` // "smart" | "off".
}

type CFLimits struct {
	CPUMs int64 `yaml:"cpu_ms,omitempty"` // 10..300000 (Paid plan).
}

type CFTailConsumer struct {
	Service     string `yaml:"service"`
	Environment string `yaml:"environment,omitempty"`
	Namespace   string `yaml:"namespace,omitempty"`
}

type CFStaticAssets struct {
	Mode             string   `yaml:"mode,omitempty"`             // "r2" (legacy) | "workers_assets" (native CF).
	Binding          string   `yaml:"binding,omitempty"`          // default "STATIC_ASSETS".
	RunWorkerFirst   []string `yaml:"run_worker_first,omitempty"` // path globs hitting Worker before assets.
	NotFoundHandling string   `yaml:"not_found_handling,omitempty"`
}

type CFCachePurge struct {
	Strategy string   `yaml:"strategy,omitempty"` // "hosts" | "prefixes" | "tags" | "everything" | "none".
	Hosts    []string `yaml:"hosts,omitempty"`
	Prefixes []string `yaml:"prefixes,omitempty"`
	Tags     []string `yaml:"tags,omitempty"`
}

type CFEnvironmentOverride struct {
	Domain          string           `yaml:"domain,omitempty"`
	CustomDomains   []CFCustomDomain `yaml:"custom_domains,omitempty"`
	Routes          []CFRoute        `yaml:"routes,omitempty"`
	WorkersDev      *bool            `yaml:"workers_dev,omitempty"`
	PreviewURLs     *bool            `yaml:"preview_urls,omitempty"`
	ResourceScoping string           `yaml:"resource_scoping,omitempty"` // "suffix" (default for non-prod) | "none".
	Placement       *CFPlacement     `yaml:"placement,omitempty"`
	Limits          *CFLimits        `yaml:"limits,omitempty"`
}

// DeletesStaleSecrets reports whether this deploy deletes the live Worker
// secrets it does not push: delete_stale_secrets, or its old name
// allow_secret_wipe. A nil block deletes nothing.
func (c *CloudflareConfig) DeletesStaleSecrets() bool {
	return c != nil && (c.DeleteStaleSecrets || c.AllowSecretWipe)
}

// ResolveEngine returns the effective Cloudflare runtime engine ("auto",
// "nextserver", or "legacy"), honoring the NEXTDEPLOY_CF_ENGINE env override.
func (c *CloudflareConfig) ResolveEngine() string {
	if env := normalizeEngine(os.Getenv("NEXTDEPLOY_CF_ENGINE")); env != "" {
		return env
	}

	if c != nil {
		if engine := normalizeEngine(c.Engine); engine != "" {
			return engine
		}
	}

	return cfAuto
}

// normalizeEngine returns raw trimmed and lowercased when it names a known
// engine, or "" otherwise.
func normalizeEngine(raw string) string {
	engine := strings.ToLower(strings.TrimSpace(raw))
	if isOneOf(engine, cfAuto, engineNextServer, engineLegacy) {
		return engine
	}

	return ""
}

// CFObservability mirrors the Workers observability metadata. Enabled is a
// pointer so "unset" can default to true while still allowing explicit false.
type CFObservability struct {
	Enabled          *bool   `yaml:"enabled,omitempty"`            // default true.
	HeadSamplingRate float64 `yaml:"head_sampling_rate,omitempty"` // 0..1, default 1.
}

// CFProtection is the request-protection spec compiled into the Worker's edge
// guard. Empty/absent (or Enabled=false) means no guard is emitted.
type CFProtection struct {
	Enabled bool `yaml:"enabled,omitempty"`
	// PublicPaths are never guarded (globs, e.g. "/", "/docs/*", "/api/webhooks/*").
	PublicPaths []string     `yaml:"public_paths,omitempty"`
	Auth        *CFAuth      `yaml:"auth,omitempty"`
	RateLimit   *CFRateLimit `yaml:"rate_limit,omitempty"`
	Allow       []string     `yaml:"allow,omitempty"` // IP allowlist (exact IP or CIDR); if set, only these pass.
	Deny        []string     `yaml:"deny,omitempty"`  // IP denylist (exact IP or CIDR).

	// TrustForwardedFor lets the guard fall back to x-forwarded-for /
	// x-real-ip when cf-connecting-ip is absent. Those headers are
	// CLIENT-CONTROLLED unless a proxy you operate sets them and strips
	// inbound copies — trusting them off-Cloudflare lets an attacker forge an
	// allowlisted IP or rotate out of their rate-limit bucket. Default false:
	// only cf-connecting-ip is believed. Set true only when the app is fronted
	// by a proxy you control.
	TrustForwardedFor bool `yaml:"trust_forwarded_for,omitempty"`
}

// CFAuth configures stateless session-cookie protection. The cookie is verified
// by HMAC against a secret read from SecretEnv at runtime — no DB round-trip, so
// it works the same whether the app uses D1 or a bring-your-own Postgres/MySQL.
type CFAuth struct {
	// SecretEnv names the secret/env holding the signing key (default "AUTH_SECRET").
	SecretEnv      string   `yaml:"secret_env,omitempty"`
	CookieName     string   `yaml:"cookie_name,omitempty"`     // session cookie name (default "session").
	ProtectedPaths []string `yaml:"protected_paths,omitempty"` // require auth (globs); default = everything not public.
	LoginPath      string   `yaml:"login_path,omitempty"`      // unauthenticated redirect target (default "/login").
}

// CFRateLimit configures KV-backed or native Cloudflare ratelimit binding per-IP rate limiting.
type CFRateLimit struct {
	KVBinding string `yaml:"kv_binding,omitempty"` // KV binding name (default "RATE_LIMIT").
	// Binding is an optional native CF ratelimit binding name (env.<Binding>.limit({ key })).
	Binding           string   `yaml:"binding,omitempty"`
	RequestsPerMinute int      `yaml:"requests_per_minute,omitempty"` // window allowance (default 60).
	Paths             []string `yaml:"paths,omitempty"`               // limited paths (globs); default = all.
}

type CFCustomDomain struct {
	Hostname string `yaml:"hostname"`
	ZoneID   string `yaml:"zone_id,omitempty"`   // optional; resolved from hostname if blank.
	ZoneName string `yaml:"zone_name,omitempty"` // optional zone domain name.
}

type CFRoute struct {
	Pattern string `yaml:"pattern"`        // e.g. "*.example.com/*".
	Zone    string `yaml:"zone,omitempty"` // domain name; resolved to zone ID.
}

type CFTriggers struct {
	Crons []string `yaml:"crons,omitempty"` // standard cron expressions.
}

type CFBindings struct {
	R2                 []CFR2Binding                `yaml:"r2,omitempty"`
	D1                 []CFD1Binding                `yaml:"d1,omitempty"`
	Hyperdrive         []CFHyperdriveBinding        `yaml:"hyperdrive,omitempty"`
	Queues             *CFQueueBindings             `yaml:"queues,omitempty"`
	Vectorize          []CFVectorizeBinding         `yaml:"vectorize,omitempty"`
	AI                 []CFAIBinding                `yaml:"ai,omitempty"`
	DurableObjects     []CFDOBinding                `yaml:"durable_objects,omitempty"`
	Workflows          []CFWorkflowBinding          `yaml:"workflows,omitempty"`
	KV                 []CFKVBinding                `yaml:"kv,omitempty"`
	PlainText          []CFPlainTextBinding         `yaml:"plain_text,omitempty"`
	SecretsStore       []CFSecretStoreBinding       `yaml:"secrets_store,omitempty"`
	Images             []CFImagesBinding            `yaml:"images,omitempty"`
	Services           []CFServiceBinding           `yaml:"services,omitempty"`
	Browser            []CFBrowserBinding           `yaml:"browser,omitempty"`
	AnalyticsEngine    []CFAnalyticsEngineBinding   `yaml:"analytics_engine,omitempty"`
	DispatchNamespaces []CFDispatchNamespaceBinding `yaml:"dispatch_namespaces,omitempty"`
	MTLSCertificates   []CFMTLSBinding              `yaml:"mtls_certificates,omitempty"`
	RateLimiters       []CFRateLimiterBinding       `yaml:"ratelimit,omitempty"`
	VersionMetadata    *CFVersionMetadataBinding    `yaml:"version_metadata,omitempty"`
}

// CFSecretStoreBinding binds env.<Name> to a secret stored in Cloudflare Secret
// Store. The value is resolved at the edge from the store, never embedded here.
type CFSecretStoreBinding struct {
	Name       string `yaml:"name"`               // JS variable name.
	StoreID    string `yaml:"store_id,omitempty"` // Secret Store ID.
	Ref        string `yaml:"ref,omitempty"`      // OR: name of a store in resources.secrets_store.
	SecretName string `yaml:"secret_name"`        // name of the secret within the store.
}

type CFWorkflowBinding struct {
	Name       string `yaml:"name"`                  // CF workflow name (e.g. "ingest-workflow").
	Binding    string `yaml:"binding"`               // JS env var (e.g. "INGEST_WORKFLOW").
	ClassName  string `yaml:"class_name"`            // Exported WorkflowEntrypoint class.
	ScriptName string `yaml:"script_name,omitempty"` // Defaults to current Worker.
}

type CFImagesBinding struct {
	Name string `yaml:"name"` // e.g. "IMAGES".
}

type CFServiceBinding struct {
	Name        string `yaml:"name"`                  // JS env var (e.g. "AUTH_SVC").
	Service     string `yaml:"service"`               // Target Worker script name.
	Environment string `yaml:"environment,omitempty"` // Optional service environment.
	Entrypoint  string `yaml:"entrypoint,omitempty"`  // Optional named WorkerEntrypoint RPC class.
}

type CFBrowserBinding struct {
	Name string `yaml:"name"` // e.g. "BROWSER".
}

type CFAnalyticsEngineBinding struct {
	Name    string `yaml:"name"`    // JS env var (e.g. "METRICS").
	Dataset string `yaml:"dataset"` // Analytics Engine dataset name.
}

type CFDispatchNamespaceBinding struct {
	Name      string `yaml:"name"`                // JS env var (e.g. "TENANTS").
	Namespace string `yaml:"namespace,omitempty"` // Explicit namespace name.
	Ref       string `yaml:"ref,omitempty"`       // OR: name of a resource in resources.dispatch_namespaces.
}

type CFMTLSBinding struct {
	Name          string `yaml:"name"`
	CertificateID string `yaml:"certificate_id"`
}

type CFRateLimiterBinding struct {
	Name        string `yaml:"name"`         // JS env var (e.g. "API_LIMITER").
	NamespaceID string `yaml:"namespace_id"` // Numeric rate limiter namespace ID.
	Limit       int    `yaml:"limit"`        // Requests per period.
	Period      int    `yaml:"period"`       // 10 or 60 seconds.
}

type CFVersionMetadataBinding struct {
	Name string `yaml:"name"` // e.g. "CF_VERSION_METADATA".
}

// CFD1Binding wires a D1 (serverless SQLite) database to env.<Name>. Mirrors
// the Hyperdrive pattern: supply an explicit ID, or a Ref pointing at an entry
// in resources.d1 that the provisioner creates and resolves to a UUID.
type CFD1Binding struct {
	Name string `yaml:"name"`          // JS variable name (e.g. "DB").
	ID   string `yaml:"id,omitempty"`  // CF D1 database UUID.
	Ref  string `yaml:"ref,omitempty"` // OR: name of a resource in resources.d1.
}

type CFR2Binding struct {
	Name   string `yaml:"name"`             // JS variable name (e.g. "ASSETS").
	Bucket string `yaml:"bucket,omitempty"` // R2 bucket name; auto-derived if blank.
	Ref    string `yaml:"ref,omitempty"`    // OR: name of a resource in resources.r2.
}

type CFHyperdriveBinding struct {
	Name string `yaml:"name"`          // JS variable name (e.g. "HYPERDRIVE_DB").
	ID   string `yaml:"id,omitempty"`  // CF Hyperdrive config UUID.
	Ref  string `yaml:"ref,omitempty"` // OR: name of a resource in resources.hyperdrive.
}

type CFQueueBindings struct {
	Producers []CFQueueProducer `yaml:"producers,omitempty"`
	Consumers []CFQueueConsumer `yaml:"consumers,omitempty"`
}

type CFQueueProducer struct {
	Name          string `yaml:"name"`                     // JS variable name.
	Queue         string `yaml:"queue"`                    // queue name.
	DeliveryDelay int    `yaml:"delivery_delay,omitempty"` // default delivery delay in seconds.
}

// CFQueueConsumer is the consumer-side wiring; lives inside the Worker upload
// metadata, not in standalone resources. The dead_letter_queue field is the
// name of another queue, NOT a separate binding.
type CFQueueConsumer struct {
	Queue           string `yaml:"queue"`
	MaxRetries      int    `yaml:"max_retries,omitempty"`
	MaxBatchSize    int    `yaml:"max_batch_size,omitempty"`
	MaxBatchTimeout int    `yaml:"max_batch_timeout,omitempty"` // seconds.
	MaxConcurrency  int    `yaml:"max_concurrency,omitempty"`   // max concurrent invocations.
	RetryDelay      int    `yaml:"retry_delay,omitempty"`       // seconds before retry.
	DeadLetterQueue string `yaml:"dead_letter_queue,omitempty"`
}

type CFVectorizeBinding struct {
	Name           string `yaml:"name"`                 // JS variable name.
	Index          string `yaml:"index,omitempty"`      // Vectorize index name.
	IndexNameAlias string `yaml:"index_name,omitempty"` // Backward-compat alias normalized into Index.
}

type CFAIBinding struct {
	Name    string         `yaml:"name"`              // JS variable name (typically "AI").
	Gateway *CFAIGatewayID `yaml:"gateway,omitempty"` // optional AI Gateway routing.
}

type CFAIGatewayID struct {
	ID string `yaml:"id"` // AI Gateway slug.
}

type CFDOBinding struct {
	Name           string `yaml:"name"`                  // JS variable name.
	ClassName      string `yaml:"class,omitempty"`       // exported DO class.
	ClassNameAlias string `yaml:"class_name,omitempty"`  // Backward-compat alias normalized into ClassName.
	Script         string `yaml:"script,omitempty"`      // script name; defaults to self.
	ScriptAlias    string `yaml:"script_name,omitempty"` // Backward-compat alias normalized into Script.
}

type CFKVBinding struct {
	Name        string `yaml:"name"`
	NamespaceID string `yaml:"namespace_id,omitempty"` // explicit KV namespace UUID.
	IDAlias     string `yaml:"id,omitempty"`           // Backward-compat alias normalized into NamespaceID.
	Ref         string `yaml:"ref,omitempty"`          // OR: name of a resource in resources.kv.
}

type CFPlainTextBinding struct {
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

type CFMigration struct {
	Tag                string            `yaml:"tag"`
	NewSQLiteClasses   []string          `yaml:"new_sqlite_classes,omitempty"`
	NewClasses         []string          `yaml:"new_classes,omitempty"`
	DeletedClasses     []string          `yaml:"deleted_classes,omitempty"`
	RenamedClasses     []CFRenamedDO     `yaml:"renamed_classes,omitempty"`
	TransferredClasses []CFTransferredDO `yaml:"transferred_classes,omitempty"`
}

type CFRenamedDO struct {
	From string `yaml:"from"`
	To   string `yaml:"to"`
}

type CFTransferredDO struct {
	From       string `yaml:"from"`
	FromScript string `yaml:"from_script"`
	To         string `yaml:"to"`
}

// CFResources is the IaC standalone layer. Each entry is a desired-state
// declaration. The plan/apply pipeline lists existing CF resources by name,
// creates missing ones, updates drifted ones (mutable fields only), and
// errors on immutable drift (e.g. Vectorize dims).
type CFResources struct {
	R2                 []CFR2Resource                `yaml:"r2,omitempty"`
	D1                 []CFD1Resource                `yaml:"d1,omitempty"`
	KV                 []CFKVResource                `yaml:"kv,omitempty"`
	Hyperdrive         []CFHyperdriveResource        `yaml:"hyperdrive,omitempty"`
	Queues             []CFQueueResource             `yaml:"queues,omitempty"`
	Vectorize          []CFVectorizeResource         `yaml:"vectorize,omitempty"`
	AIGateway          []CFAIGatewayResource         `yaml:"ai_gateway,omitempty"`
	SecretsStore       []CFSecretsStoreResource      `yaml:"secrets_store,omitempty"`
	DispatchNamespaces []CFDispatchNamespaceResource `yaml:"dispatch_namespaces,omitempty"`
	DNS                []CFDNSRecord                 `yaml:"dns,omitempty"`
	ZoneSettings       *CFZoneSettings               `yaml:"zone_settings,omitempty"`
}

type CFR2Resource struct {
	Name         string          `yaml:"name"`                    // Bucket name.
	Binding      string          `yaml:"binding,omitempty"`       // Shorthand: auto-binds env.<Binding>.
	LocationHint string          `yaml:"location_hint,omitempty"` // wnam | enam | weur | eeur | apac | oc.
	Jurisdiction string          `yaml:"jurisdiction,omitempty"`  // default | eu | fedramp.
	StorageClass string          `yaml:"storage_class,omitempty"` // Standard | InfrequentAccess.
	PublicDomain string          `yaml:"public_domain,omitempty"` // Custom R2 public domain.
	Zone         string          `yaml:"zone,omitempty"`          // Zone for public_domain.
	CORS         []CFR2CORSRule  `yaml:"cors,omitempty"`
	Lifecycle    []CFR2Lifecycle `yaml:"lifecycle,omitempty"`
	Shared       bool            `yaml:"shared,omitempty"`  // Opt-in sharing across environments.
	Protect      bool            `yaml:"protect,omitempty"` // Never delete on `nextdeploy destroy`.
}

type CFR2CORSRule struct {
	ID             string   `yaml:"id,omitempty"`
	AllowedOrigins []string `yaml:"allowed_origins"`
	AllowedMethods []string `yaml:"allowed_methods"`
	AllowedHeaders []string `yaml:"allowed_headers,omitempty"`
	ExposeHeaders  []string `yaml:"expose_headers,omitempty"`
	MaxAgeSeconds  int      `yaml:"max_age_seconds,omitempty"`
}

type CFR2Lifecycle struct {
	ID                 string `yaml:"id"`
	Prefix             string `yaml:"prefix,omitempty"`
	ExpireAfterDays    int    `yaml:"expire_after_days,omitempty"`
	AbortMultipartDays int    `yaml:"abort_multipart_days,omitempty"`
	TransitionIAToDays int    `yaml:"transition_ia_days,omitempty"`
}

// CFD1Resource is a desired-state D1 database. The provisioner creates it if
// missing (name is the unique key) and, when MigrationsDir is set, applies any
// *.sql files not yet recorded in the _nextdeploy_migrations tracking table.
// Forward-only, lexical order — compatible with drizzle-kit's numbered output.
type CFD1Resource struct {
	Name            string `yaml:"name"`                       // D1 database name.
	Binding         string `yaml:"binding,omitempty"`          // Shorthand: auto-binds env.<Binding>.
	MigrationsDir   string `yaml:"migrations_dir,omitempty"`   // dir of *.sql migrations to apply.
	LocationHint    string `yaml:"location_hint,omitempty"`    // optional primary region (e.g. "weur").
	ReadReplication string `yaml:"read_replication,omitempty"` // "auto" | "disabled".
	Shared          bool   `yaml:"shared,omitempty"`
	Protect         bool   `yaml:"protect,omitempty"`
}

type CFHyperdriveResource struct {
	Name    string `yaml:"name"`              // e.g. pesastream-db.
	Binding string `yaml:"binding,omitempty"` // Shorthand: auto-binds env.<Binding>.
	Origin  string `yaml:"origin,omitempty"`  // postgres://… (prefer origin_env)
	// OriginEnv is the env var name to read origin from.
	OriginEnv string `yaml:"origin_env,omitempty"`
	// AccessClientIDEnv names the env var with the Private Tunnel/Access client ID.
	AccessClientIDEnv string `yaml:"access_client_id_env,omitempty"`
	// AccessClientSecretEnv names the env var with the Private Tunnel/Access secret.
	AccessClientSecretEnv string               `yaml:"access_client_secret_env,omitempty"`
	Caching               *CFHyperdriveCaching `yaml:"caching,omitempty"`
	Shared                bool                 `yaml:"shared,omitempty"`
}

type CFHyperdriveCaching struct {
	Disabled             bool `yaml:"disabled,omitempty"`
	MaxAge               int  `yaml:"max_age,omitempty"`                // seconds (default 60).
	StaleWhileRevalidate int  `yaml:"stale_while_revalidate,omitempty"` // seconds (default 15).
}

type CFQueueResource struct {
	Name          string `yaml:"name"`                     // whatsapp-inbound, whatsapp-inbound-dlq.
	Binding       string `yaml:"binding,omitempty"`        // Producer binding shorthand.
	DeliveryDelay int    `yaml:"delivery_delay,omitempty"` // default seconds.
	Shared        bool   `yaml:"shared,omitempty"`
}

// CFKVResource is a desired-state KV namespace. The provisioner creates it by
// title if missing (titles are unique per account) and resolves a binding's
// ref: to the resulting namespace UUID.
type CFKVResource struct {
	Name    string `yaml:"name"`              // KV namespace title (e.g. "app-rate-limit").
	Binding string `yaml:"binding,omitempty"` // Shorthand: auto-binds env.<Binding>.
	Shared  bool   `yaml:"shared,omitempty"`
	Protect bool   `yaml:"protect,omitempty"`
}

type CFVectorizeResource struct {
	Name            string                 `yaml:"name"`              // openclaw-memory.
	Binding         string                 `yaml:"binding,omitempty"` // Shorthand: auto-binds env.<Binding>.
	Dimensions      int                    `yaml:"dimensions"`        // immutable after create.
	Metric          string                 `yaml:"metric"`            // cosine|euclidean|dot-product; immutable.
	Description     string                 `yaml:"description,omitempty"`
	MetadataIndexes []CFVectorizeMetaIndex `yaml:"metadata_indexes,omitempty"`
	Shared          bool                   `yaml:"shared,omitempty"`
}

type CFVectorizeMetaIndex struct {
	PropertyName string `yaml:"property_name"`
	Type         string `yaml:"type"` // string | number | boolean.
}

type CFAIGatewayResource struct {
	Slug                  string `yaml:"slug"` // pesastream.
	CacheTTL              int64  `yaml:"cache_ttl,omitempty"`
	CollectLogs           *bool  `yaml:"collect_logs,omitempty"`
	RateLimitingInterval  int64  `yaml:"rate_limiting_interval,omitempty"`
	RateLimitingLimit     int64  `yaml:"rate_limiting_limit,omitempty"`
	RateLimitingTechnique string `yaml:"rate_limiting_technique,omitempty"` // fixed | sliding.
	Authentication        bool   `yaml:"authentication,omitempty"`
	Shared                bool   `yaml:"shared,omitempty"`
}

type CFSecretsStoreResource struct {
	Name    string            `yaml:"name"`
	Secrets map[string]string `yaml:"secrets,omitempty"` // secret_name -> env_var_name to sync from.
	Shared  bool              `yaml:"shared,omitempty"`
}

type CFDispatchNamespaceResource struct {
	Name    string `yaml:"name"`
	Binding string `yaml:"binding,omitempty"` // Shorthand: auto-binds env.<Binding>.
	Shared  bool   `yaml:"shared,omitempty"`
}

type CFDNSRecord struct {
	Zone     string `yaml:"zone"`               // zone name (e.g. "example.com").
	Name     string `yaml:"name"`               // "@" for apex, "*" for wildcard, or full FQDN.
	Type     string `yaml:"type"`               // A | AAAA | CNAME | TXT | MX | CAA | NS | SRV.
	Content  string `yaml:"content"`            // value.
	TTL      int    `yaml:"ttl,omitempty"`      // seconds; 1 = auto.
	Proxied  bool   `yaml:"proxied,omitempty"`  // CF orange-cloud.
	Priority *int   `yaml:"priority,omitempty"` // MX / SRV priority.
}

type CFZoneSettings struct {
	Zone string `yaml:"zone"` // zone name (e.g. "example.com").
	// MinTTL lowers the TTL of every existing DNS record in the zone whose
	// current TTL is higher than this value. Used during cutovers to reduce
	// DNS propagation time. Records with TTL=1 (CF "automatic") are skipped.
	// CF has no zone-level TTL setting, so this is implemented by iterating
	// records — affects records NOT managed by NextDeploy too.
	MinTTL int `yaml:"min_ttl,omitempty"`
}

type WebServer struct {
	Type        string `yaml:"type"`
	ConfigPath  string `yaml:"config_path,omitempty"`
	SSLEnabled  bool   `yaml:"ssl_enabled,omitempty"`
	SSLCertPath string `yaml:"ssl_cert_path,omitempty"`
	SSLKeyPath  string `yaml:"ssl_key_path,omitempty"`
}

type SSLConfig struct {
	Domain      string      `yaml:"domain"`
	Email       string      `yaml:"email"`
	Staging     bool        `yaml:"staging"`
	Wildcard    bool        `yaml:"wildcard"`
	DNSProvider string      `yaml:"dns_provider"`
	Force       bool        `yaml:"force"`
	SSL         SSLSettings `yaml:"ssl"`
}

// SSLSettings is the ssl_config.ssl block.
type SSLSettings struct {
	Enabled   bool   `yaml:"enabled"`
	Provider  string `yaml:"provider"`
	Email     string `yaml:"email"`
	AutoRenew bool   `yaml:"auto_renew"`
}

type CloudProviderStruct struct {
	Name   string `yaml:"name"`
	Region string `yaml:"region"`
	// #nosec G117
	AccessKey string `yaml:"access_key,omitempty"`
	SecretKey string `yaml:"secret_key,omitempty"`
	Profile   string `yaml:"profile,omitempty"`    // AWS CLI profile name.
	AccountID string `yaml:"account_id,omitempty"` // Cloudflare Account ID.
}
type ServerConfig struct {
	WebServer *WebServer `yaml:"web_server,omitempty"`
	Name      string     `yaml:"name"`
	Host      string     `yaml:"host"`
	Port      int        `yaml:"port"`
	Username  string     `yaml:"username"`
	// #nosec G117
	Password      string `yaml:"password"`
	KeyPath       string `yaml:"key_path"`
	SSHKey        string `yaml:"ssh_key,omitempty"`
	KeyPassphrase string `yaml:"key_passphrase,omitempty"`
}

type AppConfig struct {
	// Name is the app IDENTIFIER used for the systemd unit, the app directory,
	// and the Caddy fragment filename. MUST satisfy ValidateAppName: lowercase
	// letters, digits and hyphens only, no leading or trailing hyphen
	// (^[a-z0-9]([a-z0-9-]*[a-z0-9])?$), 3–63 chars. This is a
	// SLUG, not a domain — the domain belongs in Domain.Name.
	Name        string           `yaml:"name"`
	Port        int              `yaml:"port"`
	Environment string           `yaml:"environment"`
	Domain      DomainConfig     `yaml:"domain,omitempty"`
	CDNEnabled  bool             `yaml:"cdn_enabled,omitempty"`
	Secrets     *SecretsConfig   `yaml:"secrets,omitempty"`
	Resources   *ResourceLimits  `yaml:"resources,omitempty"`
	GoSidecar   *GoSidecarConfig `yaml:"gosidecar,omitempty"`
	// DeletionProtection refuses `nextdeploy destroy` (which can drop the R2
	// bucket / app data) unless explicitly overridden with --force. Off by
	// default; set true for production apps.
	DeletionProtection bool `yaml:"deletion_protection,omitempty"`
	// HSTS opts into includeSubDomains / preload on a VPS (Caddy).
	HSTS *HSTSConfig `yaml:"hsts,omitempty"`
	// BehindCloudflare says the domain is proxied by Cloudflare (orange
	// cloud). Caddy then trusts CF-Connecting-IP from Cloudflare's ranges as
	// the visitor IP; otherwise no proxy header is trusted.
	BehindCloudflare bool `yaml:"behind_cloudflare,omitempty"`
	// WAF sets how the Coraza WAF in front of a VPS app treats the OWASP CRS
	// rules: detect (the default), block or off.
	WAF *WAFConfig `yaml:"waf,omitempty"`
	// CSP sets how the Content-Security-Policy Caddy adds on a VPS is sent
	// (report-only, the default, or enforce) and which extra sources each
	// directive allows.
	CSP *CSPConfig `yaml:"csp,omitempty"`
}

type GoSidecarConfig struct {
	Enabled           bool  `json:"enabled"                      yaml:"enabled"`
	ImageOptimization *bool `json:"image_optimization,omitempty" yaml:"image_optimization,omitempty"`
	MaxImageWorkers   int   `json:"max_image_workers,omitempty"  yaml:"max_image_workers,omitempty"`
	ISRCache          *bool `json:"isr_cache,omitempty"          yaml:"isr_cache,omitempty"`
}

func (g *GoSidecarConfig) ISRCacheEnabled() bool {
	if g == nil || !g.Enabled {
		return false
	}

	return g.ISRCache == nil || *g.ISRCache
}

func (g *GoSidecarConfig) ImageOptEnabled() bool {
	if g == nil || !g.Enabled {
		return false
	}

	return g.ImageOptimization == nil || *g.ImageOptimization
}

// Image-optimizer worker pool bounds for GoSidecarConfig.Workers.
const (
	defaultImageWorkers = 4
	maxImageWorkers     = 64
)

// Workers returns the image-optimizer pool size: MaxImageWorkers clamped to
// maxImageWorkers, or defaultImageWorkers when unset.
func (g *GoSidecarConfig) Workers() int {
	if g == nil || g.MaxImageWorkers <= 0 {
		return defaultImageWorkers
	}

	return min(g.MaxImageWorkers, maxImageWorkers)
}

func (cfg *NextDeployConfig) ResolveGoSidecar() *GoSidecarConfig {
	if cfg == nil {
		return nil
	}

	if cfg.App.GoSidecar != nil {
		return cfg.App.GoSidecar
	}

	return cfg.GoSidecar
}

// DomainConfig describes the app's custom domain and where its DNS lives. In
// nextdeploy.yml it accepts either a bare hostname or a block, so existing
// `domain: example.com` configs keep working unchanged:
//
//	domain: example.com
//
//	domain:
//	  name: example.com
//	  provider: cloudflare   # namecheap | cloudflare | other
//	  dns: auto              # auto (provider API) | manual (print records)
//	  zone: example.com
//
// Provider/DNS drive how `init`/`ship` guide DNS setup: a Cloudflare-owned zone
// with dns:auto can be configured via the API, while namecheap/other or
// dns:manual print the exact records to add at the registrar.
type DomainConfig struct {
	Name     string `yaml:"name"`
	Provider string `yaml:"provider,omitempty"`
	DNS      string `yaml:"dns,omitempty"`
	Zone     string `yaml:"zone,omitempty"`
}

// UnmarshalYAML accepts both the scalar form (`domain: example.com`) and the
// block form, keeping older configs valid.
func (d *DomainConfig) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		return decodeNode(value, &d.Name)
	}

	type rawDomain DomainConfig // alias avoids recursing into this method.

	var raw rawDomain

	err := decodeNode(value, &raw)
	if err != nil {
		return err
	}

	*d = DomainConfig(raw)

	return nil
}

// decodeNode decodes value into out, returning yaml's error unchanged.
func decodeNode(value *yaml.Node, out any) error {
	// yaml.v3 type-asserts an unmarshaler's error to *yaml.TypeError (not
	// errors.As) to merge it with sibling field errors; wrapping it would turn
	// a collected type error into a hard abort.
	return value.Decode(out) //nolint:wrapcheck // yaml.v3 needs the bare *yaml.TypeError, see above.
}

// Compile-time checks that DomainConfig keeps its custom YAML form.
var (
	_ yaml.Marshaler   = (*DomainConfig)(nil)
	_ yaml.Unmarshaler = (*DomainConfig)(nil)
)

// MarshalYAML emits the compact scalar form when only the name is set, so
// simple configs round-trip cleanly instead of expanding into a block.
func (d DomainConfig) MarshalYAML() (any, error) {
	if d.Provider == "" && d.DNS == "" && d.Zone == "" {
		return d.Name, nil
	}

	type rawDomain DomainConfig

	return rawDomain(d), nil
}

// ResourceLimits is the opt-in cgroup throttling layer for VPS deploys. Each
// field maps to a systemd directive in the generated unit; an empty field is
// omitted entirely so a partial config never produces a malformed unit. Values
// use systemd's own syntax (validated before they reach the unit file):
//   - CPUQuota:   percentage, e.g. "80%" (may exceed 100% on multi-core)
//   - MemoryMax:  hard cap, e.g. "1G" / "512M" (OOM-killed past this)
//   - MemoryHigh: soft throttle, e.g. "800M" (reclaim pressure, not a kill)
type ResourceLimits struct {
	CPUQuota   string `json:"CPUQuota"   yaml:"cpu_quota,omitempty"`
	MemoryMax  string `json:"MemoryMax"  yaml:"memory_max,omitempty"`
	MemoryHigh string `json:"MemoryHigh" yaml:"memory_high,omitempty"`
}

// These values are written verbatim into a systemd unit, so the grammar is
// intentionally strict — anything outside it (newlines, extra directives) is
// rejected before it can reach the unit file.
var (
	cpuQuotaPattern = regexp.MustCompile(`^[1-9]\d*%$`)
	memoryPattern   = regexp.MustCompile(`^\d+(\.\d+)?([KMGT])?$`)
)

// Validate rejects values that don't match systemd's resource-control grammar.
// This is what stops a hostile or fat-fingered nextdeploy.yml from injecting
// arbitrary unit directives via a crafted value.
func (r *ResourceLimits) Validate() error {
	if r == nil {
		return nil
	}

	if r.CPUQuota != "" && !cpuQuotaPattern.MatchString(r.CPUQuota) {
		return newConfigError(ErrInvalidResourceLimits,
			"resources.cpu_quota %q invalid: want a percentage like \"80%%\"", r.CPUQuota)
	}

	if r.MemoryMax != "" && !memoryPattern.MatchString(r.MemoryMax) {
		return newConfigError(ErrInvalidResourceLimits,
			"resources.memory_max %q invalid: want a size like \"1G\" or \"512M\"", r.MemoryMax)
	}

	if r.MemoryHigh != "" && !memoryPattern.MatchString(r.MemoryHigh) {
		return newConfigError(ErrInvalidResourceLimits,
			"resources.memory_high %q invalid: want a size like \"800M\"", r.MemoryHigh)
	}

	return nil
}

type Repository struct {
	URL           string `yaml:"url"`
	Branch        string `yaml:"branch"`
	AutoDeploy    bool   `yaml:"autoDeploy"`
	WebhookSecret string `yaml:"webhookSecret,omitempty"`
}
type DockerConfig struct {
	Image          string      `yaml:"image"`
	Registry       string      `yaml:"registry,omitempty"`
	RegistryRegion string      `yaml:"registryregion,omitempty"`
	Build          DockerBuild `yaml:"build"`
	Push           bool        `yaml:"push"`
	Username       string      `yaml:"username,omitempty"`
	// #nosec G117
	Password     string `yaml:"password,omitempty"`
	AlwaysPull   bool   `yaml:"alwaysPull,omitempty"`
	Strategy     string `yaml:"strategy,omitempty"`
	AutoPush     bool   `yaml:"autoPush,omitempty"`
	Platform     string `yaml:"platform,omitempty"`
	NoCache      bool   `yaml:"noCache,omitempty"`
	BuildContext string `yaml:"buildContext,omitempty"`
	Target       string `yaml:"target,omitempty"`
}

type DockerBuild struct {
	Context    string            `yaml:"context"`
	Dockerfile string            `yaml:"dockerfile"`
	NoCache    bool              `yaml:"noCache"`
	Args       map[string]string `yaml:"args,omitempty"`
}

type Database struct {
	Type     string `yaml:"type"`
	Host     string `yaml:"host"`
	Port     string `yaml:"port"`
	Username string `yaml:"username"`
	// #nosec G117
	Password        string `yaml:"password"`
	Name            string `yaml:"name"`
	MigrateOnDeploy bool   `yaml:"migrate_on_deploy,omitempty"`
}

type Monitoring struct {
	Enabled         bool   `yaml:"enabled"`
	Type            string `yaml:"type"`
	Endpoint        string `yaml:"endpoint"`
	CPUThreshold    int    `yaml:"cpu_threshold,omitempty"`
	MemoryThreshold int    `yaml:"memory_threshold,omitempty"`
	DiskThreshold   int    `yaml:"disk_threshold,omitempty"`
	Alert           *Alert `yaml:"alert,omitempty"`
}

type Alert struct {
	Email        string   `yaml:"email,omitempty"`
	SlackWebhook string   `yaml:"slack_webhook,omitempty"`
	NotifyOn     []string `yaml:"notify_on,omitempty"`
}

type SecretsConfig struct {
	Provider string         `yaml:"provider"`
	Doppler  *DopplerConfig `yaml:"doppler,omitempty"`
	Vault    *VaultConfig   `yaml:"vault,omitempty"`
	Files    []SecretFile   `yaml:"files,omitempty"`
	Project  string         `yaml:"project,omitempty"`
	Config   string         `yaml:"config,omitempty"`
}

type DopplerConfig struct {
	Project string `yaml:"project"`
	Config  string `yaml:"config"`
	Token   string `yaml:"token,omitempty"`
	// InjectEnv turns Doppler harvesting on without `doppler run`: the keys
	// the active Doppler config lists (`doppler secrets --json`) are read
	// from the process environment and pushed as runtime secrets, minus
	// DOPPLER_* and the default deploy-credential excludes, adjusted by
	// Include/Exclude/Only. Auto-enabled when `doppler run -- nextdeploy ship` is
	// detected (DOPPLER_PROJECT/CONFIG/ENVIRONMENT/TOKEN in env). Set it
	// explicitly to harvest from a CI step that populated env via, e.g.,
	// `doppler secrets download --no-file --format=env`.
	InjectEnv bool `yaml:"inject_env,omitempty"`
	// Include adds keys to the default set: each exact name (no `*`) pushes
	// that key even though the built-in deploy-credential excludes would drop
	// it. Every other Doppler key is pushed already, so include never narrows.
	Include []string `yaml:"include,omitempty"`
	// Exclude drops harvested Doppler keys matching one of these globs, on
	// top of the built-in deploy-credential excludes. It beats Include.
	Exclude []string `yaml:"exclude,omitempty"`
	// Only, when set, makes an allowlist: Doppler keys matching none of these
	// globs (case-sensitive, `*` is the only wildcard) are not pushed.
	// Include and Exclude still apply to the keys it lets through.
	Only []string `yaml:"only,omitempty"`
	// Runtime (VPS only) also stores the Doppler service token from
	// DOPPLER_TOKEN (or token) on each server at ship time, so the app runs
	// under `doppler run` and reads Doppler when it starts. Only a service
	// token (dp.st.) is accepted. Without it the values are synced and no
	// token is left on the server.
	Runtime bool `yaml:"runtime,omitempty"`
}

type VaultConfig struct {
	Address string `yaml:"address"`
	Token   string `yaml:"token"`
	Path    string `yaml:"path"`
}

type SecretFile struct {
	Path string `yaml:"path"`
	// #nosec G117
	Secret string `yaml:"secret"`
}

type Logging struct {
	Enabled    bool   `yaml:"enabled"`
	Provider   string `yaml:"provider"`
	StreamLogs bool   `yaml:"stream_logs"`
	LogPath    string `yaml:"log_path"`
}

type Backup struct {
	Enabled       bool    `yaml:"enabled"`
	Frequency     string  `yaml:"frequency,omitempty"`
	RetentionDays int     `yaml:"retention_days,omitempty"`
	Storage       Storage `yaml:"storage"`
}

type Storage struct {
	Type     string `yaml:"type"`
	Endpoint string `yaml:"endpoint,omitempty"`
	Bucket   string `yaml:"bucket"`
	// #nosec G117
	AccessKey string `yaml:"accessKey,omitempty"`
	SecretKey string `yaml:"secretKey,omitempty"`
}

type SSL struct {
	Enabled     bool     `yaml:"enabled"`
	Provider    string   `yaml:"provider"`
	Domains     []string `yaml:"domains"`
	Email       string   `yaml:"email"`
	Wildcard    bool     `yaml:"wildcard"`
	DNSProvider string   `yaml:"dns_provider"`
	Staging     bool     `yaml:"staging"`
	Force       bool     `yaml:"force"`
	AutoRenew   bool     `yaml:"auto_renew"`
	Domain      string   `yaml:"domain,omitempty"`
}

type WebhookConfig struct {
	OnSuccess []string `yaml:"on_success,omitempty"`
	OnFailure []string `yaml:"on_failure,omitempty"`
}

type EnvVariable struct {
	Name   string `yaml:"name"`
	Value  string `yaml:"value"`
	Secret bool   `yaml:"secret,omitempty"`
}

func SaveConfig(path string, cfg *NextDeployConfig) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	err = os.WriteFile(path, data, configFileMode)
	if err != nil {
		return fmt.Errorf("failed to write config file: %w", err)
	}

	return nil
}

// DNSProviderName is ssl_config.dns_provider, or the older ssl.dns_provider.
func (cfg *NextDeployConfig) DNSProviderName() string {
	switch {
	case cfg.SSLConfig != nil:
		return cfg.SSLConfig.DNSProvider
	case cfg.SSL != nil:
		return cfg.SSL.DNSProvider
	default:
		return ""
	}
}

// ResolveTargetType returns the effective target type (vps or serverless)
// by checking the explicit field, the serverless config block, and an optional metadata fallback.
func (cfg *NextDeployConfig) ResolveTargetType(metaTarget string) string {
	if cfg.TargetType != "" {
		return cfg.TargetType
	}

	if cfg.Target != "" {
		return cfg.Target
	}
	// If serverless block is present, assume serverless.
	if cfg.Serverless != nil {
		return TargetServerless
	}
	// Fallback to metadata if provided.
	if metaTarget != "" {
		return metaTarget
	}
	// Default to VPS.
	return TargetVPS
}
