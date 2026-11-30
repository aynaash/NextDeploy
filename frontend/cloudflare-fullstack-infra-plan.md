# NextDeploy Cloudflare Fullstack Infrastructure & Universal Resource Provisioning Plan

> **Goal:** Make NextDeploy a complete, production-grade, single-YAML Cloudflare fullstack platform where developers can **declare, provision, drift-check, bind, migrate, observe, roll back, and tear down any Cloudflare resource** alongside unmodified Next.js 14/15/16 (Turbopack or Webpack) apps — with zero manual Cloudflare Dashboard clicks and zero Wrangler/OpenNext workarounds.

---

## Architecture Overview: Target End State

```mermaid
flowchart TD
    YAML["nextdeploy.yml (+ environments + ${ENV} interpolation + strict schema)"] --> Loader["Config Loader & Validator"]
    Loader --> PlanEngine["Unified Plan / Apply / Destroy Engine (ResourceDriver Registry)"]
    PlanEngine <--> State["Encrypted Remote State (R2 CAS + Tombstones)"]
    PlanEngine --> CFData["Cloudflare Data & Edge Plane\nR2 • D1 • KV • Hyperdrive • Queues • Vectorize\nWorkflows • Secrets Store • AI Gateway • Dispatch NS • DNS"]
    Loader --> Compiler["nextcompile + esbuild (Go API)\nNextNodeServer + Extensions (DO/Workflows) + Wasm + Compat Report + Size Gate"]
    Compiler --> Upload["Cloudflare Workers Versions / Scripts API\nBindings • Migrations • Placement • Limits • Static Assets"]
    Upload --> Verify["Env-Aware SmokeVerify + Scoped Cache Purge + CF HTML Report"]
```

### Design Principles
0. **Purpose-Built, Next.js-Scoped Native Go IaC (Not Terraform):** NextDeploy intentionally builds and maintains its own native Go reconciliation engine specifically for the Cloudflare developer-platform primitives Next.js fullstack apps bind to (Workers, R2, D1, KV, Hyperdrive, Queues, Vectorize, Workflows, Durable Objects, AI/Gateway, Images, Secrets Store, Services, Custom Domains, basic DNS). This preserves the single-binary, single-token DX and deep `nextcompile` ↔ infra coupling (asset versioning, DO/Workflow export validation, D1 migrations, `getEnv()` typegen, atomic rollbacks). Out-of-scope org/networking infra (WAF suites, Zero Trust policies, Load Balancers) stays outside NextDeploy and integrates via explicit IDs / `${ENV_VAR}` refs.
1. **One Resource Driver Contract for Everything:** Every Cloudflare resource implements a single `ResourceDriver` interface (`Plan`, `Apply`, `Destroy`, `FindLiveID`) so adding any new Cloudflare product is mechanical, testable, and automatically participates in `plan`, `apply`, `ship`, `destroy`, orphan detection, and encrypted state tracking.
2. **Zero Silent Failures:** Strict YAML decoding (`KnownFields(true)`), `compatibility_date`/`nodejs_compat` validation, pre-upload gzipped bundle size checks, real `queue()` ack/retry/DLQ semantics, explicit `.node` addon rejection, and pre-flight validation of every binding reference.
3. **Safe by Default Across Environments:** Non-production environments (`staging`, `pr-42`) isolate stateful resources by default unless explicitly opted into `shared: true`, preventing preview branches from migrating or mutating production databases.
4. **Ergonomic Shorthand + Full Power:** Support both inline `binding:` on `resources.*` (zero boilerplate for 90% of apps) and explicit `bindings.*` with `ref:` / raw IDs (for existing or cross-account resources).
5. **Deterministic, Auditable Worker Compilation:** In-process Go esbuild (`api.Context` with cooperative cancellation), atomic staging & promotion (never clobbering a prior good build on failure), strict project-local dependency resolution, lexical JS scanning for dynamic `require()` patching, and a machine-readable `_nextdeploy/compat-report.json` emitted on every build.

---

## Completed Foundation — Worker Adapter, Compiler & Runtime Hardening (Shipped)

Before rolling out Phase 0–6 IaC and platform features, the core Cloudflare Worker compilation and runtime pipeline has been hardened and verified:

| Area | Implemented Changes | Files |
| :--- | :--- | :--- |
| **In-Process esbuild, Atomic Staging & Strict Resolution** | Cooperative cancellation via `api.Context` (`Cancel`/`Rebuild`/`Dispose`); normalized `filepath.Abs(standaloneDir)` before esbuild `AbsWorkingDir` & node-path resolution; atomic build staging (`.nextdeploy-cf-staging-*` → `promoteBuildDir`) preserving prior builds on failure; `collectNodePaths` bounded strictly to `standalone/node_modules` and project-local `node_modules` (no `os.Getwd()` ancestor walk); `nativeAddonRejectPlugin` (`OnLoad` `\.node$`) rejecting real native binaries without false-positives on `.node.js`; strict `reactConditionPlugin` refusing SSR → `react.react-server.js` fallback; explicit `MODULE_NOT_FOUND` in `__ndDynImport`; `"process"` added to `nativeNodeModules` + defense-in-depth fallback preventing `__require("node:process")` runtime crashes on Next.js 16 RSC prefetches; thread-safe warnings for unsupported non-framework Node built-ins; guarded hash slicing & malformed manifest warnings. | `cli/internal/serverless/cloudflare/adapter/adapter.go`, `adapter_test.go` |
| **Lexical Dynamic-`require` Scanner** | Replaced fragile regex rewriting with a zero-dependency JS lexical scanner returning `(string, error)`. Handles strings, comments, template literals + nested `${...}`, regex literals (including after control-flow parens `if`/`while`/`for`/`with` and block closes `}`), balanced multiline parens, `require?.(expr)`, `await dynamicImportEsmDefault(...)`, scope-aware `require` shadowing (`function`, arrow params, `catch`, `const`/`let`/`var`), and errors on unbalanced delimiters. Fuzz-verified (`FuzzPatchDynamicRequires`, 222k+ execs, idempotent). | `cli/internal/serverless/cloudflare/adapter/dynrequire.go`, `dynrequire_test.go` |
| **Compatibility Report & 7-Scenario Lab** | Emits `<outDir>/_nextdeploy/compat-report.json` on every build with engine, `min_compatibility_date`, `bundle_sha256`, `bundle_bytes`, `bundle_gzip_bytes`, native vs. partial (`net`, `tls`, `dns`, `dns/promises`, `module`) built-ins, stubbed app vs. framework modules, trimmed packages, feature capabilities, timings, and Free (3 MiB) / Paid (10 MiB) / compat-date warnings. Verified end-to-end by `TestWorkerCompatibilityLab` (SSR+cookies, 307 redirect, streaming, Next.js 16 `/_tree` RSC prefetch, ISR set/hit/`revalidateTag`/miss, edge guard 401/302, percent-encoded `file://` dynamic chunks). | `cli/internal/serverless/cloudflare/adapter/compat.go`, `compat_test.go`, `compat_lab_test.go` |
| **Bindings Compatibility Gate** | Added `validateWorkerCompatibility` enforcing `YYYY-MM-DD` `compatibility_date` format and requiring `nodejs_compat` or `nodejs_compat_v2` in `compatibility_flags`. | `cli/internal/serverless/cloudflare/bindings.go`, `bindings_test.go` |
| **`nextcompile` & `NextNodeServer` Runtime Shims** | Removed `os.Getwd()` fallbacks in `vendor.go`; percent-decoded `file://` keys in generated `chunks.mjs` (fixing `[...slug]` dynamic routes); completed `escapeRegexLiteral` & `jsStringLiteral` in `dispatch.go`; synced `builtin_registry.mjs` with `adapter.go`; fixed UTF-8 byte length in `vfs_fs_shim.mjs`; added bounded L1 LRU (`MAX_L1_ENTRIES=256`), `AsyncLocalStorage` `workerCtx` isolation, and safe `JSON.stringify` in `cf_cache_handler.mjs` + `nextserver_driver.mjs`; stopped leaking raw error details in `http_bridge.mjs` 500 responses (14/14 Node runtime tests passing). | `shared/nextcompile/compiler.go`, `vendor.go`, `nextserver.go`, `dispatch.go`, `runtime_src/nextserver/*` |

---

## Phase 0 — Critical P0 Fixes (CLI, Config Loader, API Retries)

### Why This Comes First
Before adding new Cloudflare resources, several P0 bugs break CI pipelines today, swallow real error messages, drop transient API calls, and silently ignore invalid YAML fields copied from NextDeploy's own documentation.

### 0.1 Register `--no-provision` & Fix Shadowed Error Logging
* **Files:**
  * `cli/cmd/ship.go` (lines 30–369)
  * `cli/cmd/apply.go` (lines 61–66)
  * `cli/internal/serverless/cloudflare/provider.go` (lines 1029–1036)

**Logical explanation:** Generated CI workflows (`cli/internal/cicd/workflow.go:138`) run `nextdeploy ship --no-provision --verify`, and `ship.go` declares `var shipNoProvision bool`, yet never calls `shipCmd.Flags().BoolVar(&shipNoProvision, "no-provision", ...)`. Separately, two shadowed `er` checks log outer `nil` `err`.

```go
// cli/cmd/ship.go — inside init()
shipCmd.Flags().BoolVar(&shipNoProvision, "no-provision", false,
    "Skip provisioning declared Cloudflare resources (assumes `nextdeploy apply` already ran)")

// cli/cmd/apply.go:63 — fix shadowed error
if err := provider.Initialize(ctx, cfg); err != nil {
    log.Error("Cloudflare initialize failed: %v", err)
    os.Exit(1)
}

// cli/internal/serverless/cloudflare/provider.go:1030 — fix shadowed error
live, listErr := p.GetSecrets(ctx, cfg.App.Name)
if listErr != nil {
    p.log.Warn("Could not list live Worker secrets to check for an accidental wipe (%v) — proceeding without the guard", listErr)
}
```

### 0.2 Resolve Real `*.workers.dev` Subdomain URL
* **Files:** `cli/internal/serverless/cloudflare/provider.go`, `cli/cmd/ship.go` (lines 150–154)

**Logical explanation:** `https://<workerName>.workers.dev` is never a valid Cloudflare Worker URL; Cloudflare always scopes it to `https://<workerName>.<accountSubdomain>.workers.dev`. Query `GET /accounts/:id/workers/subdomain` once during `Initialize()` (cached on `p.workersSubdomain`), populate `ServerlessResourceMap.WorkerURL`, and print `NEXTDEPLOY_PREVIEW_URL` in `ship`.

```go
func (p *CloudflareProvider) resolveWorkersSubdomain(ctx context.Context) string {
    var resp struct {
        Success bool `json:"success"`
        Result  struct {
            Subdomain string `json:"subdomain"`
        } `json:"result"`
    }
    path := fmt.Sprintf("/accounts/%s/workers/subdomain", p.accountID)
    if err := p.cf.Get(ctx, path, nil, &resp); err == nil && resp.Success {
        return resp.Result.Subdomain
    }
    return ""
}

func (p *CloudflareProvider) WorkersDevURL(workerName string) string {
    if p.workersSubdomain == "" {
        return ""
    }
    return fmt.Sprintf("https://%s.%s.workers.dev", workerName, p.workersSubdomain)
}
```

### 0.3 Separate Management Client vs. Upload Client Retries
* **File:** `cli/internal/serverless/cloudflare/provider.go` (lines 266–270)

**Logical explanation:** Disabling retries globally (`option.WithMaxRetries(0)`) to avoid re-uploading multi-MB bundles penalizes every small idempotent API call (KV/D1/Queues/DNS/Zones/Token verify), causing flaky CI runs on transient 429/502/503 responses. Split into two clients:

```go
type CloudflareProvider struct {
    cf       *cloudflare.Client // Management plane: 30s timeout, MaxRetries(3)
    cfUpload *cloudflare.Client // Script/Version multipart uploads: 15m timeout, MaxRetries(0)
    // ...
}

// In Initialize():
p.cf = cloudflare.NewClient(
    option.WithAPIToken(creds.apiToken),
    option.WithRequestTimeout(30*time.Second),
    option.WithMaxRetries(3),
)
p.cfUpload = cloudflare.NewClient(
    option.WithAPIToken(creds.apiToken),
    option.WithRequestTimeout(15*time.Minute),
    option.WithMaxRetries(0),
)
```

### 0.4 Config Loader: `${ENV_VAR}` Interpolation + Strict Schema Decoding + Pre-Flight Validation
* **Files:** `shared/config/load.go`, new `shared/config/validate_cloudflare.go`

**Logical explanation:** Currently `yaml.Unmarshal` silently drops unknown keys (like `class_name`, `index_name`, `r2_buckets`, `account_id`) and does not expand `${VAR}` placeholders despite docs claiming both. Adding env interpolation + `dec.KnownFields(true)` + helpful typo diagnostics eliminates an entire class of silent misconfigurations.

```go
// shared/config/load.go
var envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-(.*?))?\}`)

func expandConfigEnv(raw []byte) []byte {
    return envPlaceholderRe.ReplaceAllFunc(raw, func(match []byte) []byte {
        sub := envPlaceholderRe.FindSubmatch(match)
        name := string(sub[1])
        if val, ok := os.LookupEnv(name); ok && val != "" {
            return []byte(val)
        }
        return sub[2] // default value (empty if none specified)
    })
}

func LoadFromPath(path string) (*NextDeployConfig, error) {
    raw, err := os.ReadFile(path)
    if err != nil {
        return nil, fmt.Errorf("%s Config file not found: %w", EmojiWarning, err)
    }
    expanded := expandConfigEnv(raw)

    var cfg NextDeployConfig
    dec := yaml.NewDecoder(bytes.NewReader(expanded))
    dec.KnownFields(true)
    if err := dec.Decode(&cfg); err != nil {
        return nil, fmt.Errorf("%s Invalid config format in %s: %w\nHint: run `nextdeploy config validate` to inspect schema errors", EmojiWarning, path, err)
    }
    if err := ValidateAppName(cfg.App.Name); err != nil {
        return nil, err
    }
    normalizeCloudflareShortcuts(&cfg)
    if err := ValidateCloudflareConfig(&cfg); err != nil {
        return nil, err
    }
    resolveServers(&cfg)
    return &cfg, nil
}
```

> **Note:** `normalizeCloudflareShortcuts(&cfg)` lets users declare `binding: DB` directly under `resources.d1` (or `resources.r2`, `resources.kv`, `resources.queues`, `resources.hyperdrive`, `resources.vectorize`, `resources.secrets_store`) and automatically synthesizes the corresponding `bindings.*` `ref:` entry — eliminating duplicate YAML declarations while remaining 100% backward-compatible with explicit `resources:` + `bindings:` blocks.

---

## Phase 1 — Universal Cloudflare Resource Provisioning Engine ("Provision Any CF Resource")

### Why Refactor to a Pluggable `ResourceDriver` Registry?
Right now, adding a single Cloudflare resource requires touching 6 separate files (`types.go`, `resources.go`, `plan.go`, `bindings.go`, `teardown.go`, `provider.go`), and several resources are missing completely (custom R2 buckets, Workflows, Secrets Store, Vectorize metadata indexes, Dispatch Namespaces, Images, Services, Browser Rendering, Analytics Engine, mTLS, Rate Limiting).

Refactoring to a declarative `ResourceDriver` registry + unified `CFResources` / `CFBindings` schema makes **every Cloudflare Developer Platform resource** first-class across `plan`, `apply`, `ship`, `status`, and `destroy`.

### 1.1 Complete `CloudflareConfig`, `CFResources`, and `CFBindings` Schema
* **File:** `shared/config/types.go` (lines 83–396)

```go
type CloudflareConfig struct {
    // Runtime
    Engine             string   `yaml:"engine,omitempty"`              // auto | nextserver | legacy
    CompatibilityDate  string   `yaml:"compatibility_date,omitempty"`  // default: "2026-05-01"
    CompatibilityFlags []string `yaml:"compatibility_flags,omitempty"` // default: ["nodejs_compat"]

    // Companion TS/JS modules whose named exports (Durable Objects, Workflows,
    // WorkerEntrypoints, custom queue/scheduled handlers) are re-exported from worker.mjs.
    Extensions []string        `yaml:"extensions,omitempty"`
    Bundle     *CFBundleConfig `yaml:"bundle,omitempty"`

    // Worker Execution & Routing Controls
    Placement     *CFPlacement     `yaml:"placement,omitempty"`
    Limits        *CFLimits        `yaml:"limits,omitempty"`
    WorkersDev    *bool            `yaml:"workers_dev,omitempty"`    // false disables public *.workers.dev
    PreviewURLs   *bool            `yaml:"preview_urls,omitempty"`   // Workers Version preview URLs
    TailConsumers []CFTailConsumer `yaml:"tail_consumers,omitempty"`
    Logpush       *bool            `yaml:"logpush,omitempty"`
    StaticAssets  *CFStaticAssets  `yaml:"static_assets,omitempty"`  // Native Workers Static Assets opt-in/mode

    // Edge Attachment
    CustomDomains []CFCustomDomain `yaml:"custom_domains,omitempty"`
    Routes        []CFRoute        `yaml:"routes,omitempty"`

    // Triggers, Bindings, Migrations, Standalone IaC Resources
    Triggers   *CFTriggers   `yaml:"triggers,omitempty"`
    Bindings   *CFBindings   `yaml:"bindings,omitempty"`
    Migrations []CFMigration `yaml:"migrations,omitempty"`
    Resources  *CFResources  `yaml:"resources,omitempty"`

    // Security, Observability, Cache Purge
    Protection      *CFProtection    `yaml:"protection,omitempty"`
    Observability   *CFObservability `yaml:"observability,omitempty"`
    CachePurge      *CFCachePurge    `yaml:"cache_purge,omitempty"`
    AllowSecretWipe bool             `yaml:"allow_secret_wipe,omitempty"`

    // Per-environment overrides (staging, dev, pr-*, etc.)
    Environments map[string]*CFEnvironmentOverride `yaml:"environments,omitempty"`
}

type CFBundleConfig struct {
    External    []string `yaml:"external,omitempty"`     // Extra esbuild externals
    VFSInclude  []string `yaml:"vfs_include,omitempty"`  // Extra globs to inline into VFS (MDX, SQL, templates)
    WasmModules bool     `yaml:"wasm_modules,omitempty"` // Emit & upload .wasm as multipart Worker modules
    MaxGzipMB   float64  `yaml:"max_gzip_mb,omitempty"`  // Override size gate (default: warn 3MB, fail 10MB)
}

type CFPlacement struct {
    Mode string `yaml:"mode"` // "smart" | "off"
}

type CFLimits struct {
    CPUMs int64 `yaml:"cpu_ms,omitempty"` // 10..300000 (Paid plan)
}

type CFTailConsumer struct {
    Service     string `yaml:"service"`
    Environment string `yaml:"environment,omitempty"`
    Namespace   string `yaml:"namespace,omitempty"`
}

type CFStaticAssets struct {
    Mode             string   `yaml:"mode,omitempty"`              // "r2" (legacy) | "workers_assets" (native CF)
    Binding          string   `yaml:"binding,omitempty"`           // default "STATIC_ASSETS"
    RunWorkerFirst   []string `yaml:"run_worker_first,omitempty"`  // path globs hitting Worker before assets
    NotFoundHandling string   `yaml:"not_found_handling,omitempty"`
}

type CFCachePurge struct {
    Strategy string   `yaml:"strategy,omitempty"` // "hosts" | "prefixes" | "tags" | "everything" | "none"
    Hosts    []string `yaml:"hosts,omitempty"`
    Prefixes []string `yaml:"prefixes,omitempty"`
    Tags     []string `yaml:"tags,omitempty"`
}
```

#### Full `CFBindings` (All Cloudflare Worker Binding Types)
```go
type CFBindings struct {
    R2                 []CFR2Binding                 `yaml:"r2,omitempty"`
    D1                 []CFD1Binding                 `yaml:"d1,omitempty"`
    KV                 []CFKVBinding                 `yaml:"kv,omitempty"`
    Hyperdrive         []CFHyperdriveBinding         `yaml:"hyperdrive,omitempty"`
    Queues             *CFQueueBindings              `yaml:"queues,omitempty"`
    Vectorize          []CFVectorizeBinding          `yaml:"vectorize,omitempty"`
    AI                 []CFAIBinding                 `yaml:"ai,omitempty"`
    DurableObjects     []CFDOBinding                 `yaml:"durable_objects,omitempty"`
    Workflows          []CFWorkflowBinding           `yaml:"workflows,omitempty"`
    SecretsStore       []CFSecretStoreBinding        `yaml:"secrets_store,omitempty"`
    Images             []CFImagesBinding             `yaml:"images,omitempty"`
    Services           []CFServiceBinding            `yaml:"services,omitempty"`
    Browser            []CFBrowserBinding            `yaml:"browser,omitempty"`
    AnalyticsEngine    []CFAnalyticsEngineBinding    `yaml:"analytics_engine,omitempty"`
    DispatchNamespaces []CFDispatchNamespaceBinding  `yaml:"dispatch_namespaces,omitempty"`
    MTLSCertificates   []CFMTLSBinding               `yaml:"mtls_certificates,omitempty"`
    RateLimiters       []CFRateLimiterBinding        `yaml:"ratelimit,omitempty"`
    PlainText          []CFPlainTextBinding          `yaml:"plain_text,omitempty"`
    VersionMetadata    *CFVersionMetadataBinding     `yaml:"version_metadata,omitempty"`
}

type CFWorkflowBinding struct {
    Name       string `yaml:"name"`                  // CF workflow name (e.g. "ingest-workflow")
    Binding    string `yaml:"binding"`               // JS env var (e.g. "INGEST_WORKFLOW")
    ClassName  string `yaml:"class_name"`            // Exported WorkflowEntrypoint class
    ScriptName string `yaml:"script_name,omitempty"` // Defaults to current Worker
}

type CFImagesBinding struct {
    Name string `yaml:"name"` // e.g. "IMAGES"
}

type CFServiceBinding struct {
    Name        string `yaml:"name"`                  // JS env var (e.g. "AUTH_SVC")
    Service     string `yaml:"service"`               // Target Worker script name
    Environment string `yaml:"environment,omitempty"`
    Entrypoint  string `yaml:"entrypoint,omitempty"`  // Named WorkerEntrypoint RPC class
}

type CFBrowserBinding struct {
    Name string `yaml:"name"` // e.g. "BROWSER"
}

type CFAnalyticsEngineBinding struct {
    Name    string `yaml:"name"`    // JS env var (e.g. "METRICS")
    Dataset string `yaml:"dataset"` // Analytics Engine dataset name
}

type CFDispatchNamespaceBinding struct {
    Name      string `yaml:"name"`                // JS env var (e.g. "TENANTS")
    Namespace string `yaml:"namespace,omitempty"` // Explicit namespace name
    Ref       string `yaml:"ref,omitempty"`       // Or ref to resources.dispatch_namespaces
}

type CFMTLSBinding struct {
    Name          string `yaml:"name"`
    CertificateID string `yaml:"certificate_id"`
}

type CFRateLimiterBinding struct {
    Name        string `yaml:"name"`        // JS env var (e.g. "API_LIMITER")
    NamespaceID string `yaml:"namespace_id"`
    Limit       int    `yaml:"limit"`       // requests per period
    Period      int    `yaml:"period"`      // 10 or 60 seconds
}

type CFVersionMetadataBinding struct {
    Name string `yaml:"name"` // e.g. "CF_VERSION_METADATA"
}
```

> **Backward Compatibility Note:** Update `CFDOBinding` to accept both `class:` and `class_name:`, `CFKVBinding` to accept `namespace_id:` and `id:`, `CFVectorizeBinding` to accept `index:` and `index_name:`, and `CFCustomDomain` to accept `zone_id:` and `zone_name:`.

#### Full `CFResources` (All Provisionable Cloudflare Resources)
```go
type CFResources struct {
    R2                 []CFR2Resource                 `yaml:"r2,omitempty"`
    D1                 []CFD1Resource                 `yaml:"d1,omitempty"`
    KV                 []CFKVResource                 `yaml:"kv,omitempty"`
    Hyperdrive         []CFHyperdriveResource         `yaml:"hyperdrive,omitempty"`
    Queues             []CFQueueResource              `yaml:"queues,omitempty"`
    Vectorize          []CFVectorizeResource          `yaml:"vectorize,omitempty"`
    AIGateway          []CFAIGatewayResource          `yaml:"ai_gateway,omitempty"`
    SecretsStore       []CFSecretsStoreResource       `yaml:"secrets_store,omitempty"`
    DispatchNamespaces []CFDispatchNamespaceResource  `yaml:"dispatch_namespaces,omitempty"`
    DNS                []CFDNSRecord                  `yaml:"dns,omitempty"`
    ZoneSettings       *CFZoneSettings                `yaml:"zone_settings,omitempty"`
}

type CFR2Resource struct {
    Name         string          `yaml:"name"`                     // Bucket name
    Binding      string          `yaml:"binding,omitempty"`        // Optional shorthand: auto-binds env.<Binding>
    LocationHint string          `yaml:"location_hint,omitempty"`  // wnam | enam | weur | eeur | apac | oc
    Jurisdiction string          `yaml:"jurisdiction,omitempty"`   // default | eu | fedramp
    StorageClass string          `yaml:"storage_class,omitempty"`  // Standard | InfrequentAccess
    PublicDomain string          `yaml:"public_domain,omitempty"`  // Custom R2 public domain (e.g. media.example.com)
    Zone         string          `yaml:"zone,omitempty"`           // Zone for public_domain
    CORS         []CFR2CORSRule  `yaml:"cors,omitempty"`
    Lifecycle    []CFR2Lifecycle `yaml:"lifecycle,omitempty"`
    Shared       bool            `yaml:"shared,omitempty"`         // Opt-in sharing across environments
    Protect      bool            `yaml:"protect,omitempty"`        // Never delete on `nextdeploy destroy`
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

type CFD1Resource struct {
    Name            string `yaml:"name"`
    Binding         string `yaml:"binding,omitempty"`          // Shorthand auto-binding
    MigrationsDir   string `yaml:"migrations_dir,omitempty"`
    LocationHint    string `yaml:"location_hint,omitempty"`
    ReadReplication string `yaml:"read_replication,omitempty"` // "auto" | "disabled"
    Shared          bool   `yaml:"shared,omitempty"`
    Protect         bool   `yaml:"protect,omitempty"`
}

type CFKVResource struct {
    Name    string `yaml:"name"`
    Binding string `yaml:"binding,omitempty"`
    Shared  bool   `yaml:"shared,omitempty"`
    Protect bool   `yaml:"protect,omitempty"`
}

type CFHyperdriveResource struct {
    Name                  string               `yaml:"name"`
    Binding               string               `yaml:"binding,omitempty"`
    Origin                string               `yaml:"origin,omitempty"`
    OriginEnv             string               `yaml:"origin_env,omitempty"`
    AccessClientIDEnv     string               `yaml:"access_client_id_env,omitempty"`     // Private Tunnel/Access origin
    AccessClientSecretEnv string               `yaml:"access_client_secret_env,omitempty"`
    Caching               *CFHyperdriveCaching `yaml:"caching,omitempty"`
    Shared                bool                 `yaml:"shared,omitempty"`
}

type CFHyperdriveCaching struct {
    Disabled             bool `yaml:"disabled,omitempty"`
    MaxAge               int  `yaml:"max_age,omitempty"`                // seconds (default 60)
    StaleWhileRevalidate int  `yaml:"stale_while_revalidate,omitempty"` // seconds (default 15)
}

type CFQueueResource struct {
    Name          string `yaml:"name"`
    Binding       string `yaml:"binding,omitempty"`        // Producer binding shorthand
    DeliveryDelay int    `yaml:"delivery_delay,omitempty"` // default seconds
    Shared        bool   `yaml:"shared,omitempty"`
}

type CFVectorizeResource struct {
    Name            string                 `yaml:"name"`
    Binding         string                 `yaml:"binding,omitempty"`
    Dimensions      int                    `yaml:"dimensions"`
    Metric          string                 `yaml:"metric"` // cosine | euclidean | dot-product
    Description     string                 `yaml:"description,omitempty"`
    MetadataIndexes []CFVectorizeMetaIndex `yaml:"metadata_indexes,omitempty"`
    Shared          bool                   `yaml:"shared,omitempty"`
}

type CFVectorizeMetaIndex struct {
    PropertyName string `yaml:"property_name"`
    Type         string `yaml:"type"` // string | number | boolean
}

type CFAIGatewayResource struct {
    Slug                  string `yaml:"slug"`
    CacheTTL              int64  `yaml:"cache_ttl,omitempty"`
    CollectLogs           *bool  `yaml:"collect_logs,omitempty"`
    RateLimitingInterval  int64  `yaml:"rate_limiting_interval,omitempty"`
    RateLimitingLimit     int64  `yaml:"rate_limiting_limit,omitempty"`
    RateLimitingTechnique string `yaml:"rate_limiting_technique,omitempty"` // fixed | sliding
    Authentication        bool   `yaml:"authentication,omitempty"`
    Shared                bool   `yaml:"shared,omitempty"`
}

type CFSecretsStoreResource struct {
    Name    string            `yaml:"name"`
    Secrets map[string]string `yaml:"secrets,omitempty"` // secret_name -> env_var_name to sync from
    Shared  bool              `yaml:"shared,omitempty"`
}

type CFDispatchNamespaceResource struct {
    Name    string `yaml:"name"`
    Binding string `yaml:"binding,omitempty"`
    Shared  bool   `yaml:"shared,omitempty"`
}

// Expand CFDNSRecord to support MX, SRV, CAA, NS
type CFDNSRecord struct {
    Zone     string `yaml:"zone"`
    Name     string `yaml:"name"`
    Type     string `yaml:"type"` // A | AAAA | CNAME | TXT | MX | CAA | NS | SRV
    Content  string `yaml:"content"`
    TTL      int    `yaml:"ttl,omitempty"`
    Proxied  bool   `yaml:"proxied,omitempty"`
    Priority *int   `yaml:"priority,omitempty"` // MX / SRV
}
```

### 1.2 Pluggable `ResourceDriver` Engine & State Tombstones
* **New files:**
  * `cli/internal/serverless/cloudflare/driver.go`
  * `cli/internal/serverless/cloudflare/r2_resources.go`
  * `cli/internal/serverless/cloudflare/secrets_store.go`
  * `cli/internal/serverless/cloudflare/dispatch_ns.go`
  * `cli/internal/serverless/cloudflare/workflows.go`
* **Updated files:** `cfstate/cfstate.go`, `state_sync.go`, `resources.go`, `plan.go`, `teardown.go`, `d1.go`, `hyperdrive.go`, `queues.go`, `vectorize.go`, `aigateway.go`, `dns.go`, `bindings.go`

```go
// cli/internal/serverless/cloudflare/driver.go
type ResourceDriver interface {
    Kind() string
    Plan(ctx context.Context, cfg *config.NextDeployConfig) ([]PlanItem, error)
    Apply(ctx context.Context, cfg *config.NextDeployConfig, provisioned *resourceMap) error
    Destroy(ctx context.Context, rec cfstate.Record) error
    FindLiveID(ctx context.Context, name string) (string, error)
}
```

#### Key Provisioning Fixes Per Resource
1. **R2 Custom Buckets (`r2_resources.go`):**
   * Create bucket via `p.cf.R2.Buckets.New` with `LocationHint`, `StorageClass`, and `Jurisdiction` header (`cf-r2-jurisdiction`).
   * Reconcile CORS (`PUT /accounts/:id/r2/buckets/:name/cors`), Lifecycle (`PUT /accounts/:id/r2/buckets/:name/lifecycle`), and Custom Domain (`POST /accounts/:id/r2/buckets/:name/domains/custom`) idempotently.
   * Record `r2:<bucket>` in `cfstate` with `Protected: decl.Protect` so `Destroy` sweeps and deletes unmanaged/non-protected custom buckets cleanly.
2. **D1 Migrations & Plan (`d1.go`, `plan.go`):**
   * **Fix trailing-semicolon bug:** Trim whitespace and append `;` only if the SQL body does not end with `;`, OR execute migration SQL and then record in `_nextdeploy_migrations` inside a single `DatabaseQueryParamsBodyD1MultipleQueries` batch with SHA-256 content checksum stored in `_nextdeploy_migrations(name, checksum, applied_at)`.
   * **Real pending migration diff in `planD1`:** If the DB exists, query `_nextdeploy_migrations` (read-only) and return `PlanUpdate` with `"2 pending migration(s): 0002_posts.sql, 0003_idx.sql"` when unapplied files exist, or `PlanNoOp` when up to date.
   * **Read Replication:** Apply `ReadReplication: { Mode: "auto" | "disabled" }` via `p.cf.D1.Database.Edit`.
3. **Hyperdrive Idempotent `plan` & Caching (`hyperdrive.go`, `plan.go`):**
   * Compute a SHA-256 fingerprint of `(scheme, host, port, user, password, database, accessClientID, caching)` and store it in `cfstate.Record.ConfigHash`.
   * In `planHyperdrive`: if the Hyperdrive config exists AND `rec.ConfigHash == desiredHash`, return `PlanNoOp` instead of `PlanUpdate` — **fixing `nextdeploy plan --detailed-exitcode` in CI**.
   * Populate `HyperdriveCachingCommonParam` (`Disabled`, `MaxAge`, `StaleWhileRevalidate`) and `HyperdriveOriginAccessProtectedDatabaseParam` when `access_client_id_env` is set.
4. **Vectorize Metadata Indexes (`vectorize.go`, `plan.go`):**
   * List existing metadata indexes via `p.cf.Vectorize.Indexes.MetadataIndex.List`, diff against `decl.MetadataIndexes`, report creates/drifts in `planVectorize`, and create missing indexes via `p.cf.Vectorize.Indexes.MetadataIndex.New`.
5. **Queue Consumers Full Lifecycle (`queues.go`, `plan.go`, `provider.go`):**
   * Add `MaxConcurrency` and `RetryDelay` to `CFQueueConsumer` and pass them into `ConsumerNewParams` / `ConsumerUpdateParams`.
   * Validate `DeadLetterQueue` exists before creating/updating the consumer (clear actionable error if missing).
   * Track attached consumer IDs in `cfstate` (`queue_consumer:<queue>:<worker>`) and **delete removed consumers** when dropped from `nextdeploy.yml`.
   * Surface queue consumers, cron triggers, custom domains, Worker bindings, and DO migrations in a new **"Worker & Edge Plan"** section of `nextdeploy plan`.
6. **Workflows (`workflows.go`, `bindings.go`):**
   * Emit `type: "workflow"` binding in `buildBindings()`:
     ```go
     // cli/internal/serverless/cloudflare/bindings.go
     for _, wf := range b.Workflows {
         out = append(out, workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindWorkflow{
             Name:         cloudflare.F(wf.Binding),
             WorkflowName: cloudflare.F(wf.Name),
             ClassName:    cloudflare.F(wf.ClassName),
             ScriptName:   optionalField(wf.ScriptName),
             Type:         cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindWorkflowTypeWorkflow),
         })
     }
     ```
   * Post-upload, reconcile/verify Workflow registration via `PUT /accounts/:id/workflows/:workflow_name` with `{ class_name, script_name }` and record `workflow:<name>` in `cfstate` for clean `Destroy` (`DELETE /accounts/:id/workflows/:name`).
7. **Secrets Store (`secrets_store.go`, `bindings.go`):**
   * Provision stores via `/accounts/:id/secrets_store/stores`, sync named secrets from local env / Doppler via `/accounts/:id/secrets_store/stores/:store_id/secrets`, and support `ref:` on `bindings.secrets_store`.
8. **State Tombstones (`cfstate/cfstate.go`, `state_sync.go`):**
   * Add `DeletedAt string`, `ConfigHash string`, and `Protected bool` to `cfstate.Record`.
   * Update `mergeResourceManifests` in `state_sync.go` so a newer tombstone (`DeletedAt > UpdatedAt`) wins over a stale local/remote record — preventing destroyed resources from resurrecting during R2 state sync!

---

## Phase 2 — Worker Extensions, Runtime Correctness & Next.js 16 Parity

### 2.1 Worker Class Extensions (`extensions: []string`) for Durable Objects, Workflows & RPC Entrypoints
* **Files:**
  * `shared/nextcompile/types.go` (lines 107–137)
  * `shared/nextcompile/nextserver.go` (lines 335–453)
  * `shared/nextcompile/entry.go` (lines 21–125)
  * `cli/internal/serverless/cloudflare/adapter/adapter.go` (lines 40–104)

**Logical explanation:** Cloudflare inspects the top-level ESM exports of `worker.mjs` at upload time to bind Durable Object classes (`export class CourseAuthoringDO extends DurableObject`), Workflow classes (`export class IngestWorkflow extends WorkflowEntrypoint`), and named RPC `WorkerEntrypoint`s.

Because `standaloneDir` may be a temporary extracted tarball directory (`resolveStandaloneDir`), extension paths declared in `nextdeploy.yml` (relative to project root, e.g., `cf-worker/index.ts` or `src/durable-objects/chat.ts`) must be resolved to **absolute paths** before passing into `CompileOpts.Extensions`, and esbuild must allow TypeScript/ESM imports from them (including `cloudflare:workers` marked external).

```go
// shared/nextcompile/types.go
type CompileOpts struct {
    // ...
    Extensions []string // Absolute paths to TS/JS files whose named exports are re-exported from worker.mjs
    VFSInclude []string // Extra project-relative globs to include in VFS
}

// shared/nextcompile/nextserver.go — EmitNextServerEntry(outDir string, extensions []string)
var extLines strings.Builder
for _, extAbs := range extensions {
    fmt.Fprintf(&extLines, "export * from %s;\n", jsStringLiteral(filepath.ToSlash(extAbs)))
}
// Append extLines before `export default { ... }` in worker_entry.mjs.
// Also detect optional `onQueue` / `onScheduled` named exports from extensions so
// devs can write native CF queue/cron handlers directly in TS without HTTP hop overhead!
```

* **Validation:** In `adapter.go`, after esbuild runs with `Metafile: true`, inspect `meta.Outputs["worker.mjs"].Exports`. Every `class_name` declared in `bindings.durable_objects` (where `script` is self) and `bindings.workflows` MUST appear in `Exports` — if not, **fail fast locally** with:
  `error: Durable Object class "CourseAuthoringDO" is not exported by worker.mjs — add its source file to serverless.cloudflare.extensions`.

### 2.2 Fix `queue()` & `scheduled()` Execution Semantics & Edge Guard Bypass
* **Files:**
  * `shared/nextcompile/nextserver.go` (lines 383–439)
  * `shared/nextcompile/entry.go` (lines 55–110)
  * `shared/nextcompile/runtime_src/nextserver/nextserver_driver.mjs` (lines 235–298)

**Logical explanation:**
1. Internal triggers (`scheduled`, `queue`) MUST bypass external `runGuard` (`internalTrigger: true`) so IP allowlists, rate limits, and session cookies don't block the Worker's own background jobs.
2. External `fetch()` requests to `/api/cron` or `/api/queue/*` MUST be rejected (`403 Forbidden`) unless bearing a matching internal token — closing the public spoofing hole.
3. `queue(batch, env, ctx)` MUST `await` completion and translate the handler result into real `ack()` / `retry()` calls (supporting per-message JSON `{ ack: string[], retry: Array<{ id, delaySeconds? }> }` as well as status-code fallback: `2xx` → `batch.ackAll()`, non-`2xx`/throw → `batch.retryAll()` + rethrow) so `max_retries` and `dead_letter_queue` actually work.
4. `scheduled(event, env, ctx)` MUST `await` completion and rethrow on non-2xx/exception so Cloudflare's Cron Trigger logs show real failures instead of false green checkmarks.

```javascript
// Generated inside worker_entry.mjs
const INTERNAL_TRIGGER_TOKEN = crypto.randomUUID();

export default {
  async fetch(request, env, ctx) {
    const url = new URL(request.url);
    if (
      (url.pathname === "/api/cron" || url.pathname.startsWith("/api/queue/")) &&
      request.headers.get("x-nextdeploy-internal") !== INTERNAL_TRIGGER_TOKEN
    ) {
      return new Response("Forbidden", { status: 403 });
    }
    return dispatchNextServer(request, env, ctx, driverOpts);
  },

  async scheduled(event, env, ctx) {
    const req = new Request(new URL("/api/cron", "http://localhost"), {
      method: "POST",
      headers: {
        "x-cron-trigger": event.cron || "",
        "x-nextdeploy-internal": INTERNAL_TRIGGER_TOKEN,
        "content-type": "application/json",
      },
      body: JSON.stringify({ cron: event.cron, scheduledTime: event.scheduledTime }),
    });
    const res = await dispatchNextServer(req, env, ctx, { ...driverOpts, internalTrigger: true });
    if (!res.ok) {
      const body = await res.text().catch(() => "");
      throw new Error(`Cron handler /api/cron failed (${res.status}): ${body.slice(0, 200)}`);
    }
  },

  async queue(batch, env, ctx) {
    const req = new Request(
      new URL("/api/queue/" + encodeURIComponent(batch.queue || ""), "http://localhost"),
      {
        method: "POST",
        headers: {
          "x-queue-name": batch.queue || "",
          "x-nextdeploy-internal": INTERNAL_TRIGGER_TOKEN,
          "content-type": "application/json",
        },
        body: JSON.stringify({
          queue: batch.queue,
          messages: (batch.messages || []).map((m) => ({
            id: m.id,
            timestamp: m.timestamp,
            attempts: m.attempts,
            body: m.body,
          })),
        }),
      },
    );
    const res = await dispatchNextServer(req, env, ctx, { ...driverOpts, internalTrigger: true });
    if (!res.ok) {
      batch.retryAll();
      const body = await res.text().catch(() => "");
      throw new Error(`Queue handler /api/queue/${batch.queue} failed (${res.status}): ${body.slice(0, 200)}`);
    }
    // Optional granular ack/retry response contract
    const ct = res.headers.get("content-type") || "";
    if (ct.includes("application/json")) {
      const result = await res.json().catch(() => null);
      if (result && (Array.isArray(result.ack) || Array.isArray(result.retry))) {
        const byId = new Map((batch.messages || []).map((m) => [m.id, m]));
        for (const id of result.ack || []) byId.get(id)?.ack();
        for (const item of result.retry || []) {
          const id = typeof item === "string" ? item : item.id;
          const opts = typeof item === "object" && item.delaySeconds ? { delaySeconds: item.delaySeconds } : undefined;
          byId.get(id)?.retry(opts);
        }
        return;
      }
    }
    batch.ackAll();
  },
};
```

### 2.3 Fix ISR / On-Demand Revalidation Fast-Path Bypass & Bounded L1 Cache
* **Files:**
  * `shared/nextcompile/runtime_src/nextserver/nextserver_driver.mjs` (lines 264–281)
  * `shared/nextcompile/runtime_src/nextserver/cf_cache_handler.mjs`

**Logical explanation:**
* Only **pure static** routes (`manifest.routes.ssg`, where `revalidate === false` and no tags exist) should take the zero-overhead R2 release fast path (`serveSSGFromR2`).
* Any **ISR / tagged** route (`manifest.routes.isr` or tagged SSG) MUST go through `NextNodeServer` → `CloudflareCacheHandler`, which checks L1 → R2 `_nextdeploy/cache/<ver>/<key>.json` → KV `tag:<name>` timestamps → release fallback, and performs proper stale-while-revalidate regeneration.
* **[Partially Shipped]** `cf_cache_handler.mjs` now uses a bounded L1 LRU (`MAX_L1_ENTRIES = 256`), `AsyncLocalStorage`-isolated `workerCtx` for per-request `ctx.waitUntil`, and guarded `JSON.stringify`. **Remaining:** add a byte-budget ceiling (`MAX_L1_BYTES = 16 * 1024 * 1024`) alongside entry count, enforce the ISR fast-path bypass rule, and register `CloudflareCacheHandler` for Next.js 16 `"use cache"` remote cache handlers (`Symbol.for("@next/cache-handlers")` `Default` + `Remote` + `FetchCache`).

### 2.4 Modern `workerd` Defaults, `node:http(s)`, Wasm Modules, & IPv6 CIDR Guard
* **Files:**
  * `cli/internal/serverless/cloudflare/bindings.go`
  * `cli/internal/serverless/cloudflare/adapter/adapter.go`
  * `shared/nextcompile/runtime_src/guard.mjs`
  * `shared/nextcompile/runtime_src/nextserver/http_bridge.mjs`

**Status & remaining concrete code changes:**
1. **[Partially Shipped]** `validateWorkerCompatibility` in `bindings.go` now enforces `YYYY-MM-DD` `compatibility_date` and requires `nodejs_compat` / `nodejs_compat_v2`, and `nativeNodeModules` + `builtin_registry.mjs` now cover `process`, `stream/promises`, `stream/consumers`, `timers/promises`, `dns`, `dns/promises`, `net`, `tls`, `module`, `constants`, `sys`, and `perf_hooks`. **Remaining:** bump defaults in `bindings.go` to `defaultCFCompatibilityDate = "2026-05-01"` and `defaultCFCompatibilityFlags = []string{"nodejs_compat"}`.
2. Move `http` and `https` from `stubNodeModules` to `nativeNodeModules` when `compatibility_date >= "2025-08-15"` (so SDKs using `node:http`/`node:https` work out of the box on modern `workerd`).
3. Pass `cfCfg.Bundle.External` into esbuild `External`, and when `cfCfg.Bundle.WasmModules` is enabled (or `.wasm` files are imported), use `api.LoaderFile` + upload emitted `.wasm` files alongside `worker.mjs` in `params.Files` with content-type `application/wasm`.
4. Add 128-bit `BigInt` IPv6 CIDR matching in `guard.mjs` (`ipv6ToBigInt` + prefix mask) so IPv6 allow/deny rules work as documented, and support native Cloudflare `ratelimit` binding (`env[binding].limit({ key })`) as a zero-KV-write alternative to KV rate limiting.
5. **[Partially Shipped]** `http_bridge.mjs` no longer leaks raw error messages in HTTP 500 responses on `res.destroy(err)`. **Remaining:** handle `setHeader("set-cookie", ...)` safely and enforce stream backpressure (`controller.desiredSize`).

---

## Phase 3 — Production Worker Controls, Static Assets, Bundle Gate, R2 GC & Canary Rollouts

### 3.1 Worker Metadata & Production Controls (`placement`, `limits`, `tail_consumers`, `workers_dev`)
* **Files:** `cli/internal/serverless/cloudflare/bindings.go` (lines 89–103), `cli/internal/serverless/cloudflare/provider.go` (lines 1070–1100)

```go
// In buildScriptMetadata():
if cf != nil && cf.Placement != nil && cf.Placement.Mode != "" {
    meta.Placement = cloudflare.F(workers.ScriptUpdateParamsMetadataPlacement{
        Mode: cloudflare.F(workers.ScriptUpdateParamsMetadataPlacementMode(cf.Placement.Mode)),
    })
}
if cf != nil && cf.Limits != nil && cf.Limits.CPUMs > 0 {
    meta.Limits = cloudflare.F(workers.ScriptUpdateParamsMetadataLimits{
        CPUMs: cloudflare.F(cf.Limits.CPUMs),
    })
}
if cf != nil && len(cf.TailConsumers) > 0 {
    consumers := make([]workers.ConsumerScriptParam, 0, len(cf.TailConsumers))
    for _, tc := range cf.TailConsumers {
        consumers = append(consumers, workers.ConsumerScriptParam{
            Service:     cloudflare.F(tc.Service),
            Environment: optionalField(tc.Environment),
            Namespace:   optionalField(tc.Namespace),
        })
    }
    meta.TailConsumers = cloudflare.F(consumers)
}
if cf != nil && cf.Logpush != nil {
    meta.Logpush = cloudflare.F(*cf.Logpush)
}

// Post-upload in DeployCompute(): reconcile workers.dev subdomain enable/disable
if cfBlock != nil && cfBlock.WorkersDev != nil {
    _, err := p.cf.Workers.Scripts.Subdomain.New(ctx, workerName, workers.ScriptSubdomainNewParams{
        AccountID:       cloudflare.F(p.accountID),
        Enabled:         cloudflare.F(*cfBlock.WorkersDev),
        PreviewsEnabled: optionalBoolField(cfBlock.PreviewURLs),
    })
    if err != nil {
        p.log.Warn("Failed to update workers.dev subdomain toggle (non-fatal): %v", err)
    }
}
```

### 3.2 Pre-Upload Gzipped Bundle Size Gate
* **Files:** `cli/internal/serverless/cloudflare/adapter/adapter.go`, `cli/internal/serverless/cloudflare/adapter/compat.go`

**Logical explanation:** Cloudflare measures script size **after gzip compression** (3 MiB Free / 10 MiB Paid). `compat.go` already computes `bundle_bytes`, `bundle_gzip_bytes`, and `bundle_sha256` on every build and emits Free/Paid tier warnings into `_nextdeploy/compat-report.json`. **Remaining:** upgrade the Paid-tier / configurable `bundle.max_gzip_mb` threshold into a hard pre-upload failure gate and print top bundle contributors from the esbuild metafile so developers fail fast locally instead of waiting for a doomed upload.

```go
gzipBytes, err := gzippedSizeOfFile(esbuildOut)
if err == nil {
    gzipMB := float64(gzipBytes) / (1024 * 1024)
    log.Info("Worker bundle ready: %.1f KB raw / %.2f MB gzipped", float64(info.Size())/1024, gzipMB)
    maxMB := 10.0
    if cfCfg != nil && cfCfg.Bundle != nil && cfCfg.Bundle.MaxGzipMB > 0 {
        maxMB = cfCfg.Bundle.MaxGzipMB
    }
    if gzipMB > maxMB {
        logBundleTopContributors(log, metaPath, esbuildOut)
        return "", fmt.Errorf("worker bundle %.2f MB gzipped exceeds limit %.1f MB — externalize heavy packages via serverless.cloudflare.bundle.external", gzipMB, maxMB)
    }
    if gzipMB > 3.0 {
        log.Warn("Worker bundle is %.2f MB gzipped (exceeds Cloudflare Free tier 3 MB limit; requires Workers Paid plan 10 MB limit)", gzipMB)
    }
}
```

### 3.3 Native Cloudflare Workers Static Assets + R2 Release Garbage Collection
* **New file:** `cli/internal/serverless/cloudflare/static_assets.go`
* **Updated file:** `cli/internal/serverless/cloudflare/provider.go` (lines 542–589)

**Logical explanation:**
* **Native Workers Static Assets (`static_assets.mode: workers_assets`):** Uses Cloudflare's `/accounts/:id/workers/scripts/:name/assets-upload-session` (hash manifest → upload only missing buckets → receive completion `jwt` → attach `metadata.Assets = { JWT, Config }`). Static files (`/_next/static/*`, `public/*`) are served directly by Cloudflare's edge with **0 Worker invocations and 0 R2 read fees**. Keep `mode: r2` as fallback for compatibility.
* **R2 Release GC (`pruneOldR2Releases`):** After a successful `DeployCompute`, list `_nextdeploy/releases/` prefixes in the asset bucket, cross-reference against the latest 5 active Worker deployment versions (so `nextdeploy rollback --steps 5` always works), and batch-delete older `_nextdeploy/releases/<old>/` and `_nextdeploy/cache/<old>/` prefixes.

### 3.4 Scoped Cache Purge & Gradual Canary Rollouts (`--canary`, `--promote`)
* **Files:** `cli/internal/serverless/cloudflare/provider.go` (lines 1398–1427), `cli/cmd/ship.go`

**Logical explanation:**
* Replace unconditional `PurgeEverything: true` with `cfBlock.CachePurge`:
  * Default when configured or on supported zones: purge only the app's `Hosts` (e.g., `["app.example.com"]`) or `Prefixes`/`Tags` so sibling apps on the same Cloudflare zone aren't cold-purged on every deploy.
  * Graceful fallback to `PurgeEverything: true` only when the zone plan rejects host/prefix purge (CF error code 1107) or `strategy: everything` is chosen.
* Add `--canary <pct>` to `nextdeploy ship`: upload via `Workers.Scripts.Versions.New` (creates an immutable version without shifting 100% traffic), run `SmokeVerify` against the version preview URL, then shift traffic via `Workers.Scripts.Deployments.New` (`[{ version: newID, percentage: pct }, { version: oldID, percentage: 100-pct }]`). Add `nextdeploy promote` to cut over 100%.

---

## Phase 4 — True Multi-Environment Isolation (`environments:`)

### Why This Is Critical
Today, `nextdeploy apply -e pr-42` runs PR D1 migrations against the production database, `attachEdgeRoutes` blocks staging custom domains, `SmokeVerify` probes production during PR previews, and `plan`/`status`/`logs`/`rollback`/`secrets` don't even accept `--environment`.

### 4.1 Environment Overrides & Auto-Scoping Rules
* **Files:** `shared/config/types.go`, `cli/cmd/environment.go`

```yaml
# Target developer experience in nextdeploy.yml
app:
  name: masomolab-web
  domain: masomolab.com

serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "2026-05-01"
    compatibility_flags: [nodejs_compat]
    placement: { mode: smart }
    extensions: ["cf-worker/index.ts"]

    resources:
      d1:
        - { name: masomolab-db, binding: DB, migrations_dir: ./migrations }
      r2:
        - { name: masomolab-media, binding: MEDIA_BUCKET, public_domain: media.masomolab.com }
      kv:
        - { name: masomolab-rl, binding: RATE_LIMITS_KV }
      queues:
        - { name: masomolab-processing, binding: INGEST_Q }
        - { name: masomolab-processing-dlq }
      vectorize:
        - name: masomolab-rag
          binding: VECTORIZE
          dimensions: 768
          metric: cosine
          metadata_indexes:
            - { property_name: course_id, type: string }

    bindings:
      ai: [{ name: AI }]
      images: [{ name: IMAGES }]
      durable_objects: [{ name: COURSE_AUTHORING, class: CourseAuthoringDO }]
      workflows: [{ name: ingest-workflow, binding: INGEST_WORKFLOW, class_name: IngestWorkflow }]
      queues:
        consumers:
          - queue: masomolab-processing
            max_batch_size: 10
            max_batch_timeout: 30
            max_retries: 3
            dead_letter_queue: masomolab-processing-dlq

    migrations:
      - tag: v1
        new_sqlite_classes: [CourseAuthoringDO]

    environments:
      staging:
        domain: staging.masomolab.com
        workers_dev: true
        resource_scoping: suffix # auto-suffixes non-shared resources with "-staging"
      preview:                   # wildcard template for pr-* environments
        workers_dev: true
        resource_scoping: suffix # auto-suffixes non-shared resources with "-pr-42"
```

### 4.2 Environment Scoping Implementation
* **Env-aware resource naming:** In `applyEnvironmentOverride(cfg, envName)`:
  1. Merge `cfg.Serverless.Cloudflare.Environments[envName]` (or fallback to `Environments["preview"]` for `pr-*`).
  2. When `!isProductionEnv(envName)` and `resource_scoping != "none"`, automatically append `-<envName>` to every resource in `resources.*` whose `Shared == false` AND rewrite matching `ref:` / `queue` / `index` / `bucket` references in `bindings.*`.
  3. Allow `attachEdgeRoutes` on non-prod **only** when the environment override explicitly declares `domain`, `custom_domains`, or `routes` (still never touching prod domains).
  4. Allow `Destroy` on non-prod to delete every env-scoped resource created for that preview (`Shared == false`), while strictly protecting `Shared == true` and `Protect == true` resources.
* **Fix `SmokeVerify` (`cli/internal/serverless/smoke.go:115-141`):** Accept the resolved live URL from the provider (env custom domain if configured, otherwise `p.WorkersDevURL(workerName)`), never falling back to the production domain during a preview deploy.
* **Add `--environment` flag consistently across CLI:**
  * `cli/cmd/plan.go` (`--environment`, `-e`)
  * `cli/cmd/status.go` (`--environment`, `-e`)
  * `cli/cmd/rollback.go` (`--environment`, `-e`)
  * `cli/cmd/logs.go` (`--environment` — keep `-e` for `--errors` to avoid breaking existing flag)
  * `cli/cmd/secrets.go` (`--environment`, `-e` persistent flag on `secretsCmd`)

---

## Phase 5 — Developer Experience: Local Dev, Typed Env Codegen, & Native CF Reports

### 5.1 Typed Cloudflare Env Generator (`nextdeploy types`)
* **New files:** `cli/cmd/types.go`, `cli/internal/serverless/cloudflare/typegen.go`

**Logical explanation:** Developers shouldn't hand-maintain `lib/env.ts` with `DB: any` and `AI: any`. Running `nextdeploy types` (and auto-running during `nextdeploy init` / `apply`) reads `nextdeploy.yml` and generates `nextdeploy-env.d.ts` using `@cloudflare/workers-types`:

```typescript
// Auto-generated by `nextdeploy types` from nextdeploy.yml — DO NOT EDIT.
export interface NextDeployCloudflareEnv {
  ASSETS: R2Bucket;
  MEDIA_BUCKET: R2Bucket;
  DB: D1Database;
  RATE_LIMITS_KV: KVNamespace;
  INGEST_Q: Queue;
  VECTORIZE: VectorizeIndex;
  AI: Ai;
  IMAGES: ImagesBinding;
  COURSE_AUTHORING: DurableObjectNamespace;
  INGEST_WORKFLOW: Workflow;
  [key: string]: unknown;
}
declare global {
  var __nextdeployEnv: NextDeployCloudflareEnv | undefined;
}
```

### 5.2 Local Development Bridge (`nextdeploy dev`)
* **New file:** `cli/cmd/dev.go`

**Logical explanation:** Currently `getEnv()` throws during `next dev` because `globalThis.__nextdeployEnv` only exists inside the deployed Worker. `nextdeploy dev` will:
1. Generate a temporary `.nextdeploy/dev-wrangler.json` from `nextdeploy.yml` (mapping local D1 SQLite with migrations applied, local R2, KV, Queues, DOs, Workflows).
2. Either launch a `workerd`/Miniflare proxy sidecar OR inject a local preload hook (`NODE_OPTIONS=--require .nextdeploy/dev-env-bridge.cjs`) backed by Miniflare's `getPlatformProxy()` so `getEnv()` works identically in `next dev` with zero code changes.

### 5.3 Dedicated Cloudflare Deployment Report & Complete `status` Output
* **Files:**
  * `cli/internal/serverless/resource_view.go`
  * `cli/internal/serverless/core/provider.go` (lines 67–86)
  * `cli/cmd/status.go` (lines 223–246)

**Logical explanation:** Stop feeding Cloudflare deploys into the AWS CloudFront/Lambda/S3/ACM HTML template.
* Add `Provider string`, `WorkerURL string`, `BundleSizeKB int64`, `BundleGzipKB int64`, `Bindings []BindingSummary`, and `ProvisionedResources []ResourceSummary` to `ServerlessResourceMap`.
* Branch `GenerateResourceView` on `resMap.Provider == "cloudflare"` to render Cloudflare-native cards: **Cloudflare Worker** (script name, version ID, `workers.dev` URL, bundle size, placement), **Custom Domains & Routes**, **R2 Storage** (assets + custom buckets), and a full **Provisioned Resources & Bindings Table** (D1, KV, Hyperdrive, Queues, Vectorize, Workflows, Durable Objects, AI, Images, Services, Secrets Store).
* Update `status.go` to print all binding types instead of only D1/R2/KV/Hyperdrive/Queues.

---

## Phase 6 — Documentation, JSON Schema & CI Workflow Alignment

### Why This Matters
Currently, nearly every page in `frontend/content/docs/cloudflare/` teaches YAML syntax and runtime code (`process.env.DB`) that fails at parse time or runtime.

### Concrete Deliverables
1. **Generate `nextdeploy.schema.json` from Go structs** (checked into repo and published at `https://nextdeploy.org/schemas/nextdeploy.schema.json`) so VS Code / Cursor / Antigravity IDE provide live YAML autocomplete & validation.
2. **Audit & rewrite all Cloudflare docs** in `frontend/content/docs/cloudflare/`, `config/reference.md`, `config/examples.md`, `advanced/auto-provisioning.md`, `secrets/doppler.md`, and `reference/troubleshooting.md` so every YAML snippet passes `config.LoadFromPath` with `KnownFields(true)` and every TypeScript snippet uses `getEnv()` (not `process.env.DB`).
3. **Add a Go doc-validation unit test** (`shared/config/docs_examples_test.go`) that extracts every `yaml` code fence under `frontend/content/docs/` containing `serverless:` and parses it through `config.Load` with `KnownFields(true)` so docs can **never drift from the Go schema again**.
4. **Update `frontend/.github/workflows/*.yml`** from `v0.20.1` to the current CLI release pin.

---

## Verification & Test Strategy

| Layer | Automated Tests to Add / Run |
| :--- | :--- |
| **Config & Validation** | Unit tests for `${ENV_VAR}` expansion, `KnownFields(true)` rejection, shorthand `binding:` normalization, per-env scoping (`staging`, `pr-42`, `shared: true`), and doc YAML fence validation (`go test ./shared/config/...`). |
| **CF Resource Drivers** | Mock HTTP Cloudflare API tests per driver (`r2_resources_test.go`, `d1_test.go`, `hyperdrive_test.go`, `queues_test.go`, `vectorize_test.go`, `workflows_test.go`, `secrets_store_test.go`, `dispatch_ns_test.go`) covering create, idempotent no-op, drift detection, `plan --detailed-exitcode`, and teardown with tombstones (`go test ./cli/internal/serverless/cloudflare/...`). |
| **Compiler & Adapter** | **Shipped:** `TestWorkerCompatibilityLab` (7 end-to-end Worker scenarios), `FuzzPatchDynamicRequires` + `dynrequire_test.go`, `compat_test.go` (`compat-report.json`), `bindings_test.go` (compat date/flags), `.node` addon rejection, cancellation, atomic build preservation, and `TestBuildWorkerBundle_RealStandaloneSmoke`. **To add:** extension export verification (`CourseAuthoringDO`, `IngestWorkflow`), hard gzipped size gate test, Wasm multipart bundling test (`go test ./shared/nextcompile/... ./cli/internal/serverless/cloudflare/adapter/...`). |
| **JS Runtime (`workerd` shims)** | **Shipped:** 14/14 passing tests in `node --test shared/nextcompile/runtime_src/nextserver/nextserver.test.mjs` (bounded L1 LRU eviction, `AsyncLocalStorage` `workerCtx`, UTF-8 `vfs_fs_shim`, sanitized 500s, `builtin_registry` parity). **To add:** `queue()` ack/retry/DLQ, `scheduled()` failure propagation, internal-trigger guard bypass + external `/api/cron` 403 block, ISR `revalidateTag` non-RSC GET freshness, and IPv6 CIDR matching. |
| **End-to-End Dogfood** | Deploy both `frontend/` (`nextdeploy.org`) and a fullstack fixture app (D1 + R2 custom bucket + KV + DO SQLite + Workflow + Queue w/ DLQ + Vectorize + AI + Images + Cron) to a Cloudflare account using `plan`, `apply`, `ship --verify`, `status`, `logs`, `rollback`, and `destroy -e pr-999`. |

---

## Proposed Execution Sequence

1. **PR 1 (Phase 0):** P0 CLI bugs (`--no-provision`, shadowed errors, `workers.dev` subdomain), split retry HTTP clients, `${ENV}` expansion + `KnownFields(true)` loader.
2. **PR 2 (Phase 2):** Worker `extensions` class exports (DO + Workflows), `queue()`/`scheduled()` correctness & security, ISR fast-path fix + bounded L1 cache, IPv6 CIDR, modern compat defaults + `node:http(s)`.
3. **PR 3 (Phase 1A):** `ResourceDriver` registry + `cfstate` tombstones + custom R2 buckets (CORS/lifecycle/public domain) + D1 plan/migrations/read-replication + Hyperdrive caching & idempotent plan + Vectorize metadata indexes.
4. **PR 4 (Phase 1B):** Cloudflare Workflows, Secrets Store, Images, Services, Browser Rendering, Analytics Engine, Dispatch Namespaces, mTLS, Rate Limiter bindings, full Queue consumer lifecycle & DNS record types.
5. **PR 5 (Phase 3 + 4):** `placement`/`limits`/`workers_dev`/`tail_consumers`, gzipped bundle size gate, native Workers Static Assets + R2 GC, scoped cache purge, canary versions, and full multi-environment isolation (`environments:` + `--environment` across all CLI commands).
6. **PR 6 (Phase 5 + 6):** `nextdeploy types`, `nextdeploy dev` local bindings bridge, Cloudflare-native HTML report & `status`, JSON Schema, and docs alignment + CI doc-snippet test.
