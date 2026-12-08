// Package nextcompile transforms a Next.js standalone build into a
// runtime-native Worker/Lambda bundle by analyzing the compiled output
// and emitting a dispatch table + manifest that a minimal JS runtime
// consumes at request time.
//
// This is the build-time half of the nextcore adapter story. The JS
// runtime half lives in runtime_src/ and is embedded as pre-built
// bundles under runtime_assets/.
//
// Pipeline (see compiler.go):
//
//	NextCorePayload (from shared/nextcore) + .next/standalone
//	    │
//	    ▼
//	 DetectVersions ── pick runtime variant (v13 / v14 / v15)
//	    │
//	    ▼
//	 ScanCompiledServer ── walk .next/server/**, build ModuleRef graph
//	    │
//	    ▼
//	 DetectServerActions ── parse server-reference-manifest.json
//	    │
//	    ▼
//	 DeriveBindings ── static analysis → binding hints
//	    │
//	    ▼
//	 ElideDeadRoutes ── drop orphans
//	    │
//	    ▼
//	 Emit{Manifest,DispatchTable,ActionManifest} → <OutDir>/_nextdeploy/
//	    │
//	    ▼
//	 ExtractRuntimeForVersion + AssembleBundle → CompiledBundle
package nextcompile

import (
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/protection"
)

// Modes of everything the compiler writes under <outDir>/_nextdeploy. Worker
// bundles contain code that can reference secrets via bindings, so only the
// build user may read them.
const (
	compiledArtifactDirPerm  = 0o750
	compiledArtifactFilePerm = 0o600
)

// Target selects which deploy surface the bundle is compiled for.
// The same scan phase feeds every target; emit phases diverge.
type Target string

const (
	TargetCloudflareWorker Target = "cloudflare-worker"
	TargetAWSLambda        Target = "aws-lambda"
	TargetVPS              Target = "vps"
)

// Engine selects the Worker runtime compilation strategy.
type Engine string

const (
	// EngineAuto chooses EngineNextServer for Turbopack output and
	// EngineLegacy for Webpack output.
	EngineAuto Engine = "auto"
	// EngineLegacy uses nextcompile's lightweight hand-written RSC/SSR runtime.
	EngineLegacy Engine = "legacy"
	// EngineNextServer runs Next's own NextNodeServer inside the Worker with a
	// build-time Virtual FS + static chunk registry (supports both Turbopack
	// and Webpack builds with full Next.js App Router parity).
	EngineNextServer Engine = "nextserver"
)

// RouteKind categorizes a compiled module. Dispatch order in the runtime
// follows this roughly: Middleware → Static/SSG → ISR → SSR/Page → API/Action.
type RouteKind string

const (
	RouteKindPage       RouteKind = "page"
	RouteKindLayout     RouteKind = "layout"
	RouteKindAPI        RouteKind = "api"
	RouteKindAction     RouteKind = "action"
	RouteKindMiddleware RouteKind = "middleware"
	// RouteKindProxy is Next 15's proxy.ts — a Node-runtime middleware
	// complement. Same dispatch position as middleware but uses the Node
	// execution model (can call crypto, Node streams, etc.). If both
	// proxy and middleware exist, proxy wins (Next's documented order).
	RouteKindProxy   RouteKind = "proxy"
	RouteKindStatic  RouteKind = "static"
	RouteKindUnknown RouteKind = "unknown"
)

// NextVersion is the semver-ish breakdown of the detected Next.js version.
// Raw is preserved verbatim (e.g. "15.0.0-canary.42") for diagnostics.
type NextVersion struct {
	Major int
	Minor int
	Patch int
	Raw   string
}

// ReactVersion mirrors NextVersion. Tracked separately because the RSC
// runtime bundle is keyed on React version, not Next version — two Next
// minors can ship against the same React minor.
type ReactVersion struct {
	Major int
	Minor int
	Patch int
	Raw   string
}

// CompileOpts is the input bag for Compile. StandaloneDir and Payload are
// required; everything else has a defensible zero value.
type CompileOpts struct {
	// StandaloneDir is the path to .next/standalone (or its extracted tarball).
	StandaloneDir string

	// Payload is the nextcore extraction. Routes, middleware, image config,
	// and ISR tag data all flow from here into the emitted manifest.
	Payload Payload

	// OutDir is where _nextdeploy/{manifest.json,dispatch.mjs,...} land.
	// Defaults to <StandaloneDir>/.nextdeploy-build when empty.
	OutDir string

	// Target picks the emit strategy. Defaults to TargetCloudflareWorker.
	Target Target

	// Engine selects the runtime compilation mode ("auto", "legacy", or
	// "nextserver"). Empty defaults to EngineAuto.
	Engine Engine

	// Protection is the normalized edge-guard policy (built by the adapter
	// from nextdeploy.yml `cloudflare.protection`). Nil means no guard: the
	// emitted protection.json becomes the literal `null` and the dispatcher
	// skips guarding.
	Protection *protection.Runtime

	// Extensions lists absolute paths to user TS/JS companion modules whose
	// named exports (Durable Object classes, WorkflowEntrypoints, RPC
	// WorkerEntrypoints) are re-exported from worker.mjs.
	Extensions []string

	// VFSInclude lists extra project-relative globs to inline into the VFS.
	VFSInclude []string

	// Verbose toggles per-step timing logs.
	Verbose bool

	// Log sinks diagnostics. Compile tolerates a nil logger (no output).
	Log Logger
}

// Payload is the subset of nextcore.NextCorePayload that the compiler
// actually reads. Declared as a minimal interface-ish struct so the
// compiler package can stay free of the nextcore import cycle risk
// while staying strongly typed at the adapter boundary.
//
// Callers populate this by translating from nextcore.NextCorePayload
// in the adapter (cli/internal/serverless/cloudflare_adapter.go).
type Payload struct {
	AppName    string
	DistDir    string
	OutputMode string
	BasePath   string
	// AssetPrefix is next.config's assetPrefix. The runtime prefixes client
	// asset + hydration bootstrap URLs with it when set.
	AssetPrefix string
	// TrailingSlash is next.config's trailingSlash: "/about/" is the
	// canonical spelling instead of "/about".
	TrailingSlash bool
	// SkipTrailingSlashRedirect is next.config's skipTrailingSlashRedirect:
	// the other spelling is routed, not redirected.
	SkipTrailingSlashRedirect bool
	// PreviewModeID is prerender-manifest.json's preview.previewModeId: the
	// per-build secret a __prerender_bypass cookie must equal for draft mode.
	PreviewModeID string
	HasAppRouter  bool
	Routes        RouteInfo
	Middleware    *MiddlewareConfig
	Proxy         *MiddlewareConfig
	ImageConfig   *ImageConfig
	I18n          *I18nConfig
	// ServerActions is next.config experimental.serverActions: the action
	// body limit in bytes (0: Next's 1 MB) and the allowed origin hosts.
	ServerActions *ServerActionsConfig
	BuildID       string
	AssetVersion  string
	GitCommit     string
	PublicFiles   []string
}

// ServerActionsConfig mirrors nextcore.ServerActionsConfig (see Payload doc).
type ServerActionsConfig struct {
	BodySizeLimit  int64
	AllowedOrigins []string
}

// RouteInfo mirrors nextcore.RouteInfo. Duplicated here so the compiler
// never imports nextcore directly (see Payload doc).
type RouteInfo struct {
	StaticRoutes     []string
	DynamicRoutes    []string
	SSGRoutes        map[string]string // route -> HTML path.
	SSRRoutes        []string
	ISRRoutes        map[string]string
	ISRDetail        []ISRRoute
	APIRoutes        []string
	FallbackRoutes   map[string]string
	MiddlewareRoutes []string
	// InitialStatus is the status a prerendered route's HTML is served with
	// when it is not 200 (prerender-manifest initialStatus; /_not-found: 404).
	InitialStatus map[string]int
	// InitialHeaders are the headers such a route's HTML is served with
	// (its .meta file: the Location of a build-time redirect()).
	InitialHeaders map[string]map[string]string
}

// ISRRoute mirrors nextcore.ISRRoute for the same duplication reason.
type ISRRoute struct {
	Path       string
	Tags       []string
	Revalidate int
}

// MiddlewareConfig mirrors the subset of nextcore.MiddlewareConfig the
// compiler forwards into the runtime manifest. The full matcher shape is
// opaque here — it gets emitted as JSON into manifest.json verbatim.
type MiddlewareConfig struct {
	Path     string
	Matchers []MiddlewareMatcher
	Runtime  string
}

type MiddlewareMatcher struct {
	Pathname string
	Pattern  string
	// Has/Missing are Next's matcher guards. A rule matches only when the
	// path matches AND every Has condition is present AND every Missing
	// condition is absent.
	Has     []MiddlewareCondition
	Missing []MiddlewareCondition
}

// MiddlewareCondition mirrors Next's matcher has/missing entry.
// Type ∈ {"header","cookie","query","host"}. Value is optional — empty means
// "key present with any value"; when set it is a regex anchored as
// ^value$, as Next's matchHas does.
type MiddlewareCondition struct {
	Type  string
	Key   string
	Value string
}

// ImageConfig mirrors the minimal shape the /_next/image runtime handler
// needs: the remote-pattern whitelist. Everything else (device sizes,
// format preference, etc.) is included raw in the emitted manifest.
type ImageConfig struct {
	RemotePatterns []ImageRemotePattern
	Domains        []string
	Formats        []string
	// DeviceSizes, ImageSizes and Qualities are the ?w= / ?q= allowlists the
	// /_next/image handler enforces. Empty means Next's defaults.
	DeviceSizes []int
	ImageSizes  []int
	Qualities   []int
	Unoptimized bool
	// LocalPatterns is images.localPatterns; LocalPatternsConfigured is false
	// when next.config declares none, so the runtime applies Next's default
	// for the app's version.
	LocalPatterns           []ImageLocalPattern
	LocalPatternsConfigured bool
	// The rest only come from the build's resolved config
	// (ResolvedImageConfig), which carries Next's defaults for the installed
	// version. Nil means "not known": the runtime applies Next's default.
	DangerouslyAllowSVG    bool
	ContentSecurityPolicy  string
	ContentDispositionType string
	MinimumCacheTTL        *int
	MaximumRedirects       *int
	MaximumResponseBody    *int64
}

type ImageRemotePattern struct {
	Protocol string
	Hostname string
	// Port is the exact port the pattern requires, when PortConfigured ("":
	// the scheme's default port only); otherwise any port matches.
	Port           string
	PortConfigured bool
	Pathname       string
	// Search is the exact query string the pattern requires, when
	// SearchConfigured; otherwise any query string matches.
	Search           string
	SearchConfigured bool
}

// ImageLocalPattern is one images.localPatterns entry: a pathname glob and,
// when SearchConfigured, the exact query string it requires.
type ImageLocalPattern struct {
	Pathname         string
	Search           string
	SearchConfigured bool
}

// searchJSON is the pattern's search for the manifest: nil (absent, any
// query string) unless declared; "" stays "" (no query string).
func (pattern *ImageRemotePattern) searchJSON() *string {
	if !pattern.SearchConfigured {
		return nil
	}

	return &pattern.Search
}

// portJSON is the pattern's port for the manifest: nil (absent, any port)
// unless declared; "" stays "" (the default port only).
func (pattern *ImageRemotePattern) portJSON() *string {
	if !pattern.PortConfigured {
		return nil
	}

	return &pattern.Port
}

// searchJSON is the pattern's search for the manifest, as for remote ones.
func (pattern *ImageLocalPattern) searchJSON() *string {
	if !pattern.SearchConfigured {
		return nil
	}

	return &pattern.Search
}

// I18nConfig mirrors nextcore.I18nConfig for locale-aware dispatch.
type I18nConfig struct {
	Locales         []string
	DefaultLocale   string
	LocaleDetection bool
	// Domains is per-domain locale routing. Its locales are path prefixes
	// too: the edge guard strips them to judge the page a path renders.
	Domains []I18nDomain
}

// I18nDomain mirrors nextcore.Domain: one i18n.domains entry.
type I18nDomain struct {
	Domain        string
	Locales       []string
	DefaultLocale string
}

// ModuleRef is one compiled server module — a page, layout, route handler,
// or middleware — plus the static-analysis facts the compiler derived.
type ModuleRef struct {
	// RoutePath is the user-facing URL (e.g. "/api/users" or "/dashboard/[id]").
	RoutePath string

	// Kind is what the dispatcher should do with this module.
	Kind RouteKind

	// CompiledPath is relative to StandaloneDir (e.g. "server/app/api/users/route.js").
	CompiledPath string

	// HasActions is true when Next's server-reference-manifest lists an
	// action ID rooted in this module.
	HasActions bool

	// UsesRSC is true when the compiled source contains Server Component
	// markers ("use client" boundaries or Flight-payload imports).
	UsesRSC bool

	// UsesAfter is true when the compiled source references next/server's
	// after() / unstable_after() post-response API. See afterPattern.
	UsesAfter bool

	// ClientManifestPath points at the Next-emitted
	// page_client-reference-manifest.json sibling, when present.
	// Relative to StandaloneDir. Used by rsc.mjs as Flight bundlerConfig.
	ClientManifestPath string

	// LayoutChain is the ordered list of compiled layout.js paths that
	// wrap this page, from root to nearest. Empty for non-page kinds.
	//
	// Note: a production `next build` inlines layouts into the page bundle
	// and emits no server/app/**/layout.js, so this is routinely empty even
	// for pages that do have layouts. Don't treat it as the ancestor list.
	LayoutChain []string

	// BootstrapChunks is the ordered, deduped list of client JS chunks the
	// browser must load to hydrate this page — its ancestor layouts' chunks
	// followed by the page's own, read from app-build-manifest.json. Paths
	// are relative to <distDir> (e.g. "static/chunks/webpack-….js"), so the
	// runtime prefixes them with "/_next/" (or assetPrefix) to form URLs.
	// Empty when the manifest is absent or the route has no entry.
	BootstrapChunks []string

	// StylesheetChunks is the ordered, deduped list of CSS files this route
	// needs, read from the client-reference-manifest's entryCSSFiles (root →
	// layout → page, i.e. cascade order). Dist-relative like BootstrapChunks,
	// so the runtime forms "/_next/<path>" URLs the same way.
	//
	// Our renderer composes layouts by hand rather than going through Next's
	// app-render, so Next's own <link> injection never runs — without this the
	// page hydrates correctly but renders completely unstyled.
	StylesheetChunks []string

	// EnvRefs are the unique process.env.X identifiers the compiler
	// found via lexical scan. Used by DeriveBindings to suggest secrets.
	EnvRefs []string

	// FetchTargets are literal fetch() URL prefixes extracted from the
	// module. Used to suggest KV/R2/D1/service bindings.
	FetchTargets []string

	// ByteSize is the raw size of the compiled source on disk.
	ByteSize int64

	// PPREnabled is true when Next compiled this page with Partial
	// Prerendering. The runtime dispatcher returns a clear 501 for now
	// since our renderer doesn't implement the static-shell / dynamic-
	// holes protocol yet.
	PPREnabled bool
}

// BindingHint is a compiler-derived suggestion for the deployment config.
// Emitted as warnings rather than errors — the user has final say.
type BindingHint struct {
	Kind    string   // "secret" | "kv" | "r2" | "d1" | "service" | "queue".
	Name    string   // env var name or logical binding name.
	Reason  string   // human-readable justification.
	Sources []string // ModuleRef.CompiledPath list where the hint was derived.
}

// CompileStats is the post-run summary. Logged in full at info, content-hashed
// for reproducible-build verification.
type CompileStats struct {
	RouteCount       int
	ActionCount      int
	DeadRoutesElided int
	BundleBytes      int64
	Duration         time.Duration
	ContentHash      string
}

// CompiledBundle is the output of Compile. Everything in BundleDir is
// ready for the downstream esbuild step; the adapter doesn't need to
// know the subtree layout beyond EntryPath.
type CompiledBundle struct {
	BundleDir         string
	EntryPath         string
	ManifestPath      string
	DispatchPath      string
	ActionManifest    string
	VFSPath           string
	ChunksPath        string
	ResolvedEngine    Engine
	DetectedVersion   NextVersion
	DetectedReact     ReactVersion
	SuggestedBindings []BindingHint
	// VendoredRSC is populated when the target requires vendoring and the
	// react-server-dom-webpack package was located in node_modules. Nil
	// when the app does not use RSC, or when vendoring was not applicable
	// for the target. Checked by adapter logs and bundle reports.
	VendoredRSC *VendoredPackage
	Stats       CompileStats
	// SecurityWarnings are VULNERABLE banners for published denial of service
	// or source exposure advisories against the React Server Components
	// decoder the Worker runs (see checkRSCAdvisories). The deploy prints them
	// every time; a remote code execution advisory fails Compile instead.
	SecurityWarnings []string
}

// Logger is the minimal sink the compiler writes to. Matches the subset
// of shared.Logger the package actually uses; kept as an interface so
// tests can pass a no-op sink without pulling in the full shared package.
type Logger interface {
	Info(format string, args ...any)
	Warn(format string, args ...any)
	Debug(format string, args ...any)
}

// nopLogger is the zero-value sink used when CompileOpts.Log is nil.
// Tests + callers that don't care about output get a coherent Logger
// without having to import shared/. The three methods are intentionally
// empty — this is a discard sink, not a stub.
type nopLogger struct{}

func (nopLogger) Info(string, ...any)  { /* intentional no-op: discard sink. */ }
func (nopLogger) Warn(string, ...any)  { /* intentional no-op: discard sink. */ }
func (nopLogger) Debug(string, ...any) { /* intentional no-op: discard sink. */ }
