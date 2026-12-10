package nextcore

import (
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

type OutputMode string

const (
	OutputModeDefault    OutputMode = "default"
	OutputModeStandalone OutputMode = "standalone"
	OutputModeExport     OutputMode = "export"
)

type NextCorePayload struct {
	AppName           string            `json:"app_name"`
	NextBuildMetadata NextBuildMetadata `json:"nextbuildmetadata"`
	CDNEnabled        bool              `json:"cdn_enabled"`
	Domain            string            `json:"domain"`
	Middleware        *MiddlewareConfig `json:"middleware"`
	Proxy             *MiddlewareConfig `json:"proxy,omitempty"`
	StaticAssets      *StaticAssets     `json:"static_assets"`
	GitCommit         string            `json:"git_commit,omitempty"`
	AssetVersion      string            `json:"asset_version,omitempty"`
	GitDirty          bool              `json:"git_dirty,omitempty"`
	GeneratedAt       string            `json:"generated_at,omitempty"`
	Config            config.SafeConfig `json:"config"`
	ImageAssets       ImageAssets       `json:"image_assets"`
	RouteInfo         RouteInfo         `json:"route_info"`
	ImageConfig       *ImageConfig      `json:"image_config,omitempty"`
	DetectedFeatures  *DetectedFeatures `json:"detected_features,omitempty"`
	DistDir           string            `json:"dist_dir"`
	ExportDir         string            `json:"export_dir"`
	OutputMode        OutputMode        `json:"output_mode"`
	PackageManager    string            `json:"package_manager"`

	// --- next.config projection -------------------------------------------
	// Parsed from next.config by ParseNextConfigFile and carried through to
	// the compiler so routing + asset URLs honor them. Populated in
	// GenerateMetadata; zero when next.config is absent or unparsable (the
	// parse is non-fatal). ImageConfig above is part of the same projection.
	BasePath    string      `json:"base_path,omitempty"`
	AssetPrefix string      `json:"asset_prefix,omitempty"`
	I18n        *I18nConfig `json:"i18n,omitempty"`
	// TrailingSlash and SkipTrailingSlashRedirect decide which spelling of a
	// path ("/about" or "/about/") is canonical and whether the other one
	// is redirected to it.
	TrailingSlash             bool `json:"trailing_slash,omitempty"`
	SkipTrailingSlashRedirect bool `json:"skip_trailing_slash_redirect,omitempty"`
	// ServerActions is experimental.serverActions' bodySizeLimit (bytes) and
	// allowedOrigins, which a runtime serving actions itself must enforce.
	ServerActions *ServerActionsConfig `json:"server_actions,omitempty"`
	// Resources carries the opt-in cgroup limits from nextdeploy.yml through to
	// the daemon's systemd unit generator. Nil means "no limits" (the default).
	Resources *config.ResourceLimits  `json:"resources,omitempty"`
	GoSidecar *config.GoSidecarConfig `json:"go_sidecar,omitempty"`
	// HealthPath is the HTTP path the daemon probes before cutting over to a new
	// release. Empty means "/". A release that binds its port but returns >=500
	// on this path fails activation, so the old release stays live.
	HealthPath string `json:"health_path,omitempty"`
}

type BuildLock struct {
	GitCommit   string `json:"git_commit"`
	GitDirty    bool   `json:"git_dirty"`
	GeneratedAt string `json:"generated_at"`
	Metadata    string `json:"metadata_file"`
	// ConfigHash fingerprints the nextdeploy.yml fields that end up baked into
	// the artifact's metadata.json. The git commit alone is only a PROXY for
	// the build inputs: an uncommitted config edit changes the output without
	// changing the commit, so the build was skipped and a stale tarball
	// shipped. Empty on locks written before this field existed, which is
	// treated as "unknown" → rebuild.
	ConfigHash string `json:"config_hash,omitempty"`
	// DirtyHash fingerprints the uncommitted changes (tracked diff and
	// untracked files) the build was made from; "" for a clean tree. The
	// commit and the dirty flag alone let a second edit on an already dirty
	// tree reuse the first edit's build.
	DirtyHash string `json:"dirty_hash,omitempty"`
}

type StaticAsset struct {
	Path         string `json:"path"`
	AbsolutePath string `json:"absolute_path"`
	PublicPath   string `json:"public_path"`
	Type         string `json:"type"`
	Extension    string `json:"extension"`
	Size         int64  `json:"size"`
}

type StaticAssets struct {
	PublicDir    []StaticAsset `json:"public_dir"`
	StaticFolder []StaticAsset `json:"static_folder"`
	NextStatic   []StaticAsset `json:"next_static"`
	OtherAssets  []StaticAsset `json:"other_assets"`
}

type MiddlewareConfig struct {
	Path         string            `json:"path"`
	Matchers     []MiddlewareRoute `json:"matchers"`
	Runtime      string            `json:"runtime,omitempty"`
	UnstableFlag string            `json:"unstable_flag,omitempty"`
}

type MiddlewareRoute struct {
	Pathname string                `json:"pathname,omitempty"`
	Pattern  string                `json:"pattern,omitempty"`
	Has      []MiddlewareCondition `json:"has,omitempty"`
	Missing  []MiddlewareCondition `json:"missing,omitempty"`
	Type     string                `json:"type,omitempty"`
	Key      string                `json:"key,omitempty"`
	Value    string                `json:"value,omitempty"`
}

type MiddlewareCondition struct {
	Type  string `json:"type"`
	Key   string `json:"key,omitempty"`
	Value string `json:"value,omitempty"`
}

type NextConfig struct {
	BasePath        string       `json:"basePath,omitempty"`
	Output          string       `json:"output,omitempty"`
	Images          *ImageConfig `json:"images,omitempty"`
	ReactStrictMode bool         `json:"reactStrictMode,omitempty"`
	PoweredByHeader bool         `json:"poweredByHeader,omitempty"`
	TrailingSlash   bool         `json:"trailingSlash,omitempty"`
	PageExtensions  []string     `json:"pageExtensions,omitempty"`
	AssetPrefix     string       `json:"assetPrefix,omitempty"`
	// DeploymentID is next.config `deploymentId`, a top-level key since Next
	// 14.2 (config-shared.ts NextConfig.deploymentId).
	DeploymentID               string              `json:"deploymentId,omitempty"`
	DistDir                    string              `json:"distDir,omitempty"`
	CleanDistDir               bool                `json:"cleanDistDir,omitempty"`
	GenerateBuildID            any                 `json:"generateBuildId,omitempty"`
	OnDemandEntries            map[string]any      `json:"onDemandEntries,omitempty"`
	CompileOptions             map[string]any      `json:"compileOptions,omitempty"`
	Headers                    []any               `json:"headers,omitempty"`
	Redirects                  []any               `json:"redirects,omitempty"`
	Rewrites                   []any               `json:"rewrites,omitempty"`
	SkipMiddlewareURLNormalize bool                `json:"skipMiddlewareUrlNormalize,omitempty"`
	SkipTrailingSlashRedirect  bool                `json:"skipTrailingSlashRedirect,omitempty"`
	Env                        map[string]string   `json:"env,omitempty"`
	PublicRuntimeConfig        map[string]any      `json:"publicRuntimeConfig,omitempty"`
	ServerRuntimeConfig        map[string]any      `json:"serverRuntimeConfig,omitempty"`
	Compiler                   *CompilerConfig     `json:"compiler,omitempty"`
	Webpack                    any                 `json:"webpack,omitempty"`
	Webpack5                   bool                `json:"webpack5,omitempty"`
	Turbopack                  any                 `json:"turbopack,omitempty"`
	Experimental               *ExperimentalConfig `json:"experimental,omitempty"`
	EdgeRegions                []string            `json:"edgeRegions,omitempty"`
	EdgeRuntime                string              `json:"edgeRuntime,omitempty"`
	I18n                       *I18nConfig         `json:"i18n,omitempty"`
	AnalyticsID                string              `json:"analyticsId,omitempty"`
	MdxRs                      bool                `json:"mdxRs,omitempty"`
}

type CompilerConfig struct {
	Emotion               any `json:"emotion,omitempty"`
	ReactRemoveProperties any `json:"reactRemoveProperties,omitempty"`
	RemoveConsole         any `json:"removeConsole,omitempty"`
	StyledComponents      any `json:"styledComponents,omitempty"`
	Relay                 any `json:"relay,omitempty"`
}

type ExperimentalConfig struct {
	AppDir                       bool `json:"appDir,omitempty"`
	CaseSensitiveRoutes          bool `json:"caseSensitiveRoutes,omitempty"`
	UseDeploymentID              bool `json:"useDeploymentId,omitempty"`
	UseDeploymentIDServerActions bool `json:"useDeploymentIdServerActions,omitempty"`
	// DeploymentID is experimental.deploymentId, which only Next 13.4 to
	// 14.1 read; Next 14.2 moved it to the top level (NextConfig.DeploymentID).
	DeploymentID                      string         `json:"deploymentId,omitempty"`
	ServerComponents                  bool           `json:"serverComponents,omitempty"`
	ServerActions                     bool           `json:"serverActions,omitempty"`
	ServerActionsBodySizeLimit        int            `json:"serverActionsBodySizeLimit,omitempty"`
	OptimizeCSS                       bool           `json:"optimizeCss,omitempty"`
	OptimisticClientCache             bool           `json:"optimisticClientCache,omitempty"`
	ClientRouterFilter                bool           `json:"clientRouterFilter,omitempty"`
	ClientRouterFilterRedirects       bool           `json:"clientRouterFilterRedirects,omitempty"`
	ClientRouterFilterAllowedRate     float64        `json:"clientRouterFilterAllowedRate,omitempty"`
	ExternalDir                       string         `json:"externalDir,omitempty"`
	ExternalMiddlewareRewritesResolve bool           `json:"externalMiddlewareRewritesResolve,omitempty"`
	FallbackNodePolyfills             bool           `json:"fallbackNodePolyfills,omitempty"`
	ForceSwcTransforms                bool           `json:"forceSwcTransforms,omitempty"`
	FullySpecified                    bool           `json:"fullySpecified,omitempty"`
	SwcFileReading                    bool           `json:"swcFileReading,omitempty"`
	SwcMinify                         bool           `json:"swcMinify,omitempty"`
	SwcPlugins                        []any          `json:"swcPlugins,omitempty"`
	SwcTraceProfiling                 bool           `json:"swcTraceProfiling,omitempty"`
	Turbo                             map[string]any `json:"turbo,omitempty"`
	Turbotrace                        map[string]any `json:"turbotrace,omitempty"`
	ScrollRestoration                 bool           `json:"scrollRestoration,omitempty"`
	NewNextLinkBehavior               bool           `json:"newNextLinkBehavior,omitempty"`
	ManualClientBasePath              bool           `json:"manualClientBasePath,omitempty"`
	LegacyBrowsers                    bool           `json:"legacyBrowsers,omitempty"`
	DisableOptimizedLoading           bool           `json:"disableOptimizedLoading,omitempty"`
	GzipSize                          bool           `json:"gzipSize,omitempty"`
	SharedPool                        bool           `json:"sharedPool,omitempty"`
	WebVitalsAttribution              []string       `json:"webVitalsAttribution,omitempty"`
	// InstrumentationHook is the boolean experimental.instrumentationHook of
	// Next 13.2 to 14; Next 15 made instrumentation.js stable and ignores it.
	InstrumentationHook bool `json:"instrumentationHook,omitempty"`

	// ServerActionsOptions is the object form of experimental.serverActions
	// (Next 14+): bodySizeLimit and allowedOrigins.
	ServerActionsOptions *ServerActionsConfig `json:"serverActionsOptions,omitempty"`
}

type ImageConfig struct {
	Domains                []string             `json:"domains,omitempty"`
	Formats                []string             `json:"formats,omitempty"`
	DeviceSizes            []int                `json:"deviceSizes,omitempty"`
	ImageSizes             []int                `json:"imageSizes,omitempty"`
	Qualities              []int                `json:"qualities,omitempty"`
	Path                   string               `json:"path,omitempty"`
	Loader                 string               `json:"loader,omitempty"`
	LoaderFile             string               `json:"loaderFile,omitempty"`
	MinimumCacheTTL        int                  `json:"minimumCacheTTL,omitempty"`
	Unoptimized            bool                 `json:"unoptimized,omitempty"`
	DangerouslyAllowSVG    bool                 `json:"dangerouslyAllowSVG,omitempty"`
	ContentSecurityPolicy  string               `json:"contentSecurityPolicy,omitempty"`
	ContentDispositionType string               `json:"contentDispositionType,omitempty"`
	RemotePatterns         []ImageRemotePattern `json:"remotePatterns,omitempty"`
	// LocalPatterns is images.localPatterns. LocalPatternsConfigured tells
	// an absent list (Next's version default applies) from a declared one.
	LocalPatterns           []ImageLocalPattern `json:"localPatterns,omitempty"`
	LocalPatternsConfigured bool                `json:"local_patterns_configured,omitempty"`
}

// ImageLocalPattern is one images.localPatterns entry. SearchConfigured
// records whether `search` was present: an absent search allows any query
// string, "" allows none.
type ImageLocalPattern struct {
	Pathname         string `json:"pathname,omitempty"`
	Search           string `json:"search,omitempty"`
	SearchConfigured bool   `json:"search_configured,omitempty"`
}

type ImageRemotePattern struct {
	Protocol string `json:"protocol,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Port     string `json:"port,omitempty"`
	// PortConfigured records whether `port` was present: "" allows the
	// default port only, an absent port allows any.
	PortConfigured   bool   `json:"port_configured,omitempty"`
	Pathname         string `json:"pathname,omitempty"`
	Search           string `json:"search,omitempty"`
	SearchConfigured bool   `json:"search_configured,omitempty"`
}

type I18nConfig struct {
	Locales         []string `json:"locales"`
	DefaultLocale   string   `json:"defaultLocale"`
	Domains         []Domain `json:"domains,omitempty"`
	LocaleDetection bool     `json:"localeDetection,omitempty"`
}

type Domain struct {
	Domain        string   `json:"domain"`
	Locales       []string `json:"locales,omitempty"`
	DefaultLocale string   `json:"defaultLocale,omitempty"`
}

type ImageAsset struct {
	Path           string `json:"path"`
	AbsolutePath   string `json:"absolute_path"`
	PublicPath     string `json:"public_path"`
	Format         string `json:"format"`
	IsOptimized    bool   `json:"is_optimized"`
	IsStaticImport bool   `json:"is_static_import"`
	Width          int    `json:"width,omitempty"`
	Height         int    `json:"height,omitempty"`
}

type ImageAssets struct {
	PublicImages    []ImageAsset `json:"public_images"`
	OptimizedImages []ImageAsset `json:"optimized_images"`
	StaticImports   []ImageAsset `json:"static_imports"`
}

type RouteInfo struct {
	StaticRoutes     []string          `json:"static_routes"`
	DynamicRoutes    []string          `json:"dynamic_routes"`
	SSGRoutes        map[string]string `json:"ssg_routes"`
	SSRRoutes        []string          `json:"ssr_routes"`
	ISRRoutes        map[string]string `json:"isr_routes"` // Route -> HTML File Path.
	ISRDetail        []ISRRoute        `json:"isr_detail"` // Extended tagging info for ISR.
	APIRoutes        []string          `json:"api_routes"`
	FallbackRoutes   map[string]string `json:"fallback_routes"`
	MiddlewareRoutes []string          `json:"middleware_routes"`
	// InitialStatus is prerender-manifest's initialStatus for prerendered
	// routes whose HTML is not a 200 answer (/_not-found: 404).
	InitialStatus map[string]int `json:"initial_status,omitempty"`
	// InitialHeaders holds, for the routes in InitialStatus, the headers
	// `next build` stored with the HTML in the route's .meta file (the
	// Location of a page that called redirect() while it was prerendered).
	InitialHeaders map[string]map[string]string `json:"initial_headers,omitempty"`
}

type NextBuildMetadata struct {
	BuildID               string   `json:"buildId"`
	BuildManifest         any      `json:"buildManifest"`
	AppBuildManifest      any      `json:"appBuildManifest"`
	PrerenderManifest     any      `json:"prerenderManifest"`
	RoutesManifest        any      `json:"routesManifest"`
	ImagesManifest        any      `json:"imagesManifest"`
	AppPathRoutesManifest any      `json:"appPathRoutesManifest"`
	ReactLoadableManifest any      `json:"reactLoadableManifest"`
	Diagnostics           []string `json:"diagnostics"`
	HasAppRouter          bool     `json:"hasAppRouter"`
}
