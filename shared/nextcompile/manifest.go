package nextcompile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// manifestSchemaVersion bumps when the shape changes in a way the runtime
// needs to branch on. Runtime asserts compatibility on load.
const manifestSchemaVersion = "1"

// Manifest is the wire format emitted into _nextdeploy/manifest.json.
// Every field is shaped for direct consumption by the JS runtime with no
// client-side transformation — what you see here is what the dispatcher
// reads at request time.
//
// Field order is stable (json:"-" via explicit struct layout) so identical
// input produces identical bytes, which is the load-bearing property for
// content-addressable bundle hashing.
type Manifest struct {
	SchemaVersion string `json:"schemaVersion"`
	GeneratedAt   string `json:"generatedAt"`
	// PrerenderedAt is a time no prerendered page of the build predates
	// (PrerenderedAt()), RFC 3339 UTC; absent when the compile could not
	// prove one. The SSG fast path compares tag revalidations with it, never
	// with GeneratedAt: the compile runs after the pages were rendered.
	PrerenderedAt string `json:"prerenderedAt,omitempty"`
	AppName       string `json:"appName"`
	BasePath      string `json:"basePath,omitempty"`
	AssetPrefix   string `json:"assetPrefix,omitempty"`
	// TrailingSlash / SkipTrailingSlashRedirect are next.config's: which
	// spelling of a path is canonical, and whether the other one gets a 308.
	TrailingSlash             bool `json:"trailingSlash,omitempty"`
	SkipTrailingSlashRedirect bool `json:"skipTrailingSlashRedirect,omitempty"`
	// PreviewModeID is the build's draft-mode secret (prerender-manifest
	// preview.previewModeId). manifest.json is bundled into the Worker and
	// never uploaded to R2, so it stays server-side like Next keeps it.
	PreviewModeID string `json:"previewModeId,omitempty"`
	NextVersion   string `json:"nextVersion"`
	ReactVersion  string `json:"reactVersion,omitempty"`
	BuildID       string `json:"buildId,omitempty"`
	AssetVersion  string `json:"assetVersion,omitempty"`
	// CacheVersion scopes the runtime incremental cache
	// (_nextdeploy/cache/<CacheVersion>/) and its per-deploy revalidation
	// markers to this build's server code: AssetVersion fingerprints only
	// the mutable R2 assets, so a server-only change kept it and the new
	// code was served the old code's cached renders and fetches. It is
	// AssetVersion plus a hash of the BUILD_ID (a new one per `next build`
	// unless generateBuildId pins it), nested under AssetVersion so release
	// pruning still removes it.
	CacheVersion string          `json:"cacheVersion,omitempty"`
	GitCommit    string          `json:"gitCommit,omitempty"`
	Routes       ManifestRoutes  `json:"routes"`
	ISR          ManifestISR     `json:"isr"`
	Middleware   *ManifestMiddle `json:"middleware,omitempty"`
	Proxy        *ManifestMiddle `json:"proxy,omitempty"`
	Images       *ManifestImages `json:"images,omitempty"`
	I18n         *ManifestI18n   `json:"i18n,omitempty"`
	// ServerActions is next.config serverActions, which the runtime's action
	// handler enforces (actions.mjs actionBodyLimit, isCsrfOriginAllowed).
	ServerActions *ManifestServerActions `json:"serverActions,omitempty"`
	HasAppRouter  bool                   `json:"hasAppRouter"`
	OutputMode    string                 `json:"outputMode,omitempty"`
	// Features is the app's detected capability surface. Runtime consults
	// this to decide which handlers to wire; operators can eyeball it to
	// confirm the deployed bundle actually supports what they expect.
	Features ManifestFeatures `json:"features"`
	// PublicFiles are the R2 keys of the files under public/ (their paths
	// below public/), which the runtime serves at the site root.
	PublicFiles []string `json:"publicFiles,omitempty"`
}

// ManifestServerActions is next.config serverActions as the runtime reads it.
type ManifestServerActions struct {
	// BodySizeLimit is the action body limit in bytes; absent means Next's
	// default, 1 MB. The runtime caps it for the isolate.
	BodySizeLimit int64 `json:"bodySizeLimit,omitempty"`
	// AllowedOrigins are the extra origin hosts actions accept, with Next's
	// wildcard rules ("*.example.com", "**.example.com").
	AllowedOrigins []string `json:"allowedOrigins,omitempty"`
}

// ManifestFeatures is the detected capability summary. True = the app
// uses the feature. The runtime bundle serves what it can; features
// whose runtime is not yet wired return a clear 501 rather than fail
// silently.
type ManifestFeatures struct {
	RSC           bool `json:"rsc"`               // any page or layout uses Server Components.
	ServerActions bool `json:"serverActions"`     // any module carries action markers.
	Middleware    bool `json:"middleware"`        // Edge-runtime middleware.ts present.
	Proxy         bool `json:"proxy"`             // Node-runtime proxy.ts present (Next 15+).
	ISR           bool `json:"isr"`               // any route has ISR revalidation.
	ImageOptimize bool `json:"imageOptimization"` // /_next/image is expected to work.
	I18n          bool `json:"i18n"`              // locales declared.
	PPR           bool `json:"ppr"`               // any page opts into Partial Prerendering.
	After         bool `json:"after"`             // any module uses the after() API.
}

// ManifestRoutes is the dispatch classification the runtime consults in
// priority order: middleware → static → ssg → isr → dynamic (ssr/page) → api.
type ManifestRoutes struct {
	Static     []string          `json:"static"`
	SSG        map[string]string `json:"ssg"` // route -> HTML path.
	SSR        []string          `json:"ssr"`
	ISR        map[string]string `json:"isr"`
	API        []string          `json:"api"`
	Dynamic    []string          `json:"dynamic"`
	Fallback   map[string]string `json:"fallback"`
	Middleware []string          `json:"middleware"`
	// InitialStatus maps a prerendered route to the status its HTML is served
	// with, for the routes where that is not 200 (/_not-found: 404).
	InitialStatus map[string]int `json:"initialStatus,omitempty"`
	// InitialHeaders maps such a route to the headers its HTML is served
	// with (the Location of a page that called redirect() at build time).
	InitialHeaders map[string]map[string]string `json:"initialHeaders,omitempty"`
}

type ManifestISR struct {
	Tags      map[string][]string `json:"tags"`
	Intervals map[string]int      `json:"intervals"`
}

type ManifestMiddle struct {
	Path     string              `json:"path"`
	Matchers []ManifestMiddleMat `json:"matchers"`
	Runtime  string              `json:"runtime,omitempty"`
}

type ManifestMiddleMat struct {
	Pathname string               `json:"pathname,omitempty"`
	Pattern  string               `json:"pattern,omitempty"`
	Has      []ManifestMiddleCond `json:"has,omitempty"`
	Missing  []ManifestMiddleCond `json:"missing,omitempty"`
}

type ManifestMiddleCond struct {
	Type  string `json:"type"`
	Key   string `json:"key,omitempty"`
	Value string `json:"value,omitempty"`
}

type ManifestImages struct {
	RemotePatterns []ManifestImagePat `json:"remotePatterns"`
	Domains        []string           `json:"domains,omitempty"`
	Formats        []string           `json:"formats,omitempty"`
	DeviceSizes    []int              `json:"deviceSizes,omitempty"`
	ImageSizes     []int              `json:"imageSizes,omitempty"`
	Qualities      []int              `json:"qualities,omitempty"`
	Unoptimized    bool               `json:"unoptimized,omitempty"`
	// LocalPatterns is nil (absent from the JSON) when next.config declares
	// none, so the runtime applies Next's default for the app's version; a
	// declared list, even empty, is emitted as is.
	LocalPatterns *[]ManifestLocalPat `json:"localPatterns,omitempty"`
	// Absent fields get Next's default in the runtime (image.mjs).
	DangerouslyAllowSVG    bool   `json:"dangerouslyAllowSVG,omitempty"`
	ContentSecurityPolicy  string `json:"contentSecurityPolicy,omitempty"`
	ContentDispositionType string `json:"contentDispositionType,omitempty"`
	MinimumCacheTTL        *int   `json:"minimumCacheTTL,omitempty"`
	MaximumRedirects       *int   `json:"maximumRedirects,omitempty"`
	MaximumResponseBody    *int64 `json:"maximumResponseBody,omitempty"`
}

type ManifestImagePat struct {
	Protocol string `json:"protocol,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	// Port is nil when the pattern allows any port; "" allows only the
	// scheme's default port.
	Port     *string `json:"port,omitempty"`
	Pathname string  `json:"pathname,omitempty"`
	// Search is nil when the pattern allows any query string.
	Search *string `json:"search,omitempty"`
}

// ManifestLocalPat is one images.localPatterns entry. A nil Search allows
// any query string; "" allows none.
type ManifestLocalPat struct {
	Pathname string  `json:"pathname,omitempty"`
	Search   *string `json:"search,omitempty"`
}

type ManifestI18n struct {
	Locales         []string `json:"locales"`
	DefaultLocale   string   `json:"defaultLocale"`
	LocaleDetection bool     `json:"localeDetection"`
	// Domains are next.config i18n.domains. The edge guard strips their
	// locales from a path too: Next serves "/nl-be/admin" as page "/admin".
	Domains []ManifestI18nDomain `json:"domains,omitempty"`
}

// ManifestI18nDomain is one i18n.domains entry.
type ManifestI18nDomain struct {
	Domain        string   `json:"domain"`
	Locales       []string `json:"locales,omitempty"`
	DefaultLocale string   `json:"defaultLocale,omitempty"`
}

// BuildManifest constructs the Manifest from Payload + version info + the
// scanned refs (for feature detection). Pure — no I/O — so tests can call
// it without a filesystem.
func BuildManifest(
	payload *Payload,
	next NextVersion,
	react ReactVersion,
	refs []ModuleRef,
	generatedAt time.Time,
) Manifest {
	assetVersion := payload.AssetVersion
	if assetVersion == "" {
		assetVersion = AssetVersionForBuild(payload.BuildID)
	}

	return Manifest{
		SchemaVersion:             manifestSchemaVersion,
		GeneratedAt:               generatedAt.UTC().Format(time.RFC3339),
		PrerenderedAt:             "", // Set by the compile, which has the build dir.
		AppName:                   payload.AppName,
		BasePath:                  payload.BasePath,
		AssetPrefix:               payload.AssetPrefix,
		TrailingSlash:             payload.TrailingSlash,
		SkipTrailingSlashRedirect: payload.SkipTrailingSlashRedirect,
		PreviewModeID:             payload.PreviewModeID,
		NextVersion:               next.Raw,
		ReactVersion:              react.Raw,
		BuildID:                   payload.BuildID,
		AssetVersion:              assetVersion,
		CacheVersion:              CacheVersionForBuild(assetVersion, payload.BuildID),
		GitCommit:                 payload.GitCommit,
		Routes:                    buildManifestRoutes(&payload.Routes),
		ISR:                       buildManifestISR(payload.Routes.ISRDetail),
		Middleware:                convertMiddlewareConfig(payload.Middleware),
		Proxy:                     convertMiddlewareConfig(payload.Proxy),
		Images:                    convertImageConfig(payload.ImageConfig),
		I18n:                      convertI18nConfig(payload.I18n),
		ServerActions:             convertServerActionsConfig(payload.ServerActions),
		HasAppRouter:              payload.HasAppRouter,
		OutputMode:                payload.OutputMode,
		Features:                  buildFeatures(payload, refs),
		PublicFiles:               sortedCopy(payload.PublicFiles),
	}
}

// convertServerActionsConfig projects next.config serverActions into its
// manifest shape; nil, or a config with nothing set, omits the key.
func convertServerActionsConfig(config *ServerActionsConfig) *ManifestServerActions {
	if config == nil || (config.BodySizeLimit <= 0 && len(config.AllowedOrigins) == 0) {
		return nil
	}

	return &ManifestServerActions{
		BodySizeLimit:  config.BodySizeLimit,
		AllowedOrigins: slices.Clone(config.AllowedOrigins),
	}
}

// convertMiddlewareConfig projects a middleware.ts / proxy.ts config into
// its manifest shape. A nil config stays nil so the JSON key is omitted.
func convertMiddlewareConfig(config *MiddlewareConfig) *ManifestMiddle {
	if config == nil {
		return nil
	}

	return &ManifestMiddle{
		Path:     config.Path,
		Matchers: convertMatchers(config.Matchers),
		Runtime:  config.Runtime,
	}
}

// convertImageConfig projects next.config images into the manifest, with
// list fields sorted for byte-identical output. Nil stays nil.
func convertImageConfig(config *ImageConfig) *ManifestImages {
	if config == nil {
		return nil
	}

	return &ManifestImages{
		RemotePatterns: convertRemotePatterns(config.RemotePatterns),
		Domains:        sortedCopy(config.Domains),
		Formats:        sortedCopy(config.Formats),
		DeviceSizes:    slices.Clone(config.DeviceSizes),
		ImageSizes:     slices.Clone(config.ImageSizes),
		Qualities:      slices.Clone(config.Qualities),
		Unoptimized:    config.Unoptimized,
		LocalPatterns:  convertLocalPatterns(config),

		DangerouslyAllowSVG:    config.DangerouslyAllowSVG,
		ContentSecurityPolicy:  config.ContentSecurityPolicy,
		ContentDispositionType: config.ContentDispositionType,
		MinimumCacheTTL:        clonePtr(config.MinimumCacheTTL),
		MaximumRedirects:       clonePtr(config.MaximumRedirects),
		MaximumResponseBody:    clonePtr(config.MaximumResponseBody),
	}
}

// clonePtr copies *p into a new pointer, so the manifest never aliases the
// config it was built from. Nil stays nil.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}

	v := *p

	return &v
}

// convertLocalPatterns projects images.localPatterns: nil when undeclared,
// otherwise the declared list (possibly empty) in next.config order.
func convertLocalPatterns(config *ImageConfig) *[]ManifestLocalPat {
	if !config.LocalPatternsConfigured {
		return nil
	}

	out := make([]ManifestLocalPat, len(config.LocalPatterns))
	for i := range config.LocalPatterns {
		pattern := &config.LocalPatterns[i]
		out[i] = ManifestLocalPat{Pathname: pattern.Pathname, Search: pattern.searchJSON()}
	}

	return &out
}

// convertI18nConfig projects next.config i18n into the manifest, with the
// locale list sorted. Nil stays nil.
func convertI18nConfig(config *I18nConfig) *ManifestI18n {
	if config == nil {
		return nil
	}

	return &ManifestI18n{
		Locales:         sortedCopy(config.Locales),
		DefaultLocale:   config.DefaultLocale,
		LocaleDetection: config.LocaleDetection,
		Domains:         convertI18nDomains(config.Domains),
	}
}

// convertI18nDomains projects i18n.domains, keeping their order (Next
// matches a host against them in order). Nil and empty stay nil.
func convertI18nDomains(domains []I18nDomain) []ManifestI18nDomain {
	if len(domains) == 0 {
		return nil
	}

	out := make([]ManifestI18nDomain, 0, len(domains))
	for _, domain := range domains {
		out = append(out, ManifestI18nDomain{
			Domain:        domain.Domain,
			Locales:       sortedCopy(domain.Locales),
			DefaultLocale: domain.DefaultLocale,
		})
	}

	return out
}

// AssetVersionForBuild returns a path-safe fallback identifier when a
// deployment has no asset-content fingerprint.
func AssetVersionForBuild(buildID string) string {
	if buildID == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(buildID))

	return hex.EncodeToString(sum[:])
}

// cacheVersionBuildHashLen is how many hex digits of the BUILD_ID hash
// CacheVersion carries: 64 bits, plenty to tell one app's builds apart.
const cacheVersionBuildHashLen = 16

// CacheVersionForBuild is the runtime cache scope of a build: assetVersion
// "/" a hash of buildID. Either part may be absent: a build with no BUILD_ID
// is scoped by its assets alone, as before.
func CacheVersionForBuild(assetVersion, buildID string) string {
	if buildID == "" {
		return assetVersion
	}

	sum := sha256.Sum256([]byte(buildID))
	build := hex.EncodeToString(sum[:])[:cacheVersionBuildHashLen]

	if assetVersion == "" {
		return build
	}

	return assetVersion + "/" + build
}

func buildManifestRoutes(routes *RouteInfo) ManifestRoutes {
	return ManifestRoutes{
		Static:     sortedCopy(routes.StaticRoutes),
		SSG:        copyMap(routes.SSGRoutes),
		SSR:        sortedCopy(routes.SSRRoutes),
		ISR:        copyMap(routes.ISRRoutes),
		API:        sortedCopy(routes.APIRoutes),
		Dynamic:    sortedCopy(routes.DynamicRoutes),
		Fallback:   copyMap(routes.FallbackRoutes),
		Middleware: sortedCopy(routes.MiddlewareRoutes),
		// Go maps marshal with sorted keys, so this stays byte-identical.
		InitialStatus:  maps.Clone(routes.InitialStatus),
		InitialHeaders: maps.Clone(routes.InitialHeaders),
	}
}

// buildFeatures derives the capability summary from the Payload + scanned
// refs. Intentionally conservative: a feature is true only when there's
// concrete evidence the app uses it. "True but runtime not wired" is the
// operator's signal to check the runtime version or wait for the next
// nextcompile release.
func buildFeatures(payload *Payload, refs []ModuleRef) ManifestFeatures {
	features := ManifestFeatures{
		RSC:           false,
		ServerActions: false,
		Middleware:    false,
		Proxy:         false,
		ISR:           len(payload.Routes.ISRRoutes) > 0 || len(payload.Routes.ISRDetail) > 0,
		ImageOptimize: payload.ImageConfig != nil && !payload.ImageConfig.Unoptimized,
		I18n:          payload.I18n != nil && len(payload.I18n.Locales) > 0,
		PPR:           false,
		After:         false,
	}

	for i := range refs {
		mergeModuleRefFeatures(&features, &refs[i])
	}

	return features
}

// mergeModuleRefFeatures ORs one scanned module's evidence into features.
// Flags only ever flip false -> true, so ref order does not matter.
func mergeModuleRefFeatures(features *ManifestFeatures, ref *ModuleRef) {
	features.Middleware = features.Middleware || ref.Kind == RouteKindMiddleware
	features.Proxy = features.Proxy || ref.Kind == RouteKindProxy
	features.RSC = features.RSC || ref.UsesRSC
	features.ServerActions = features.ServerActions || ref.HasActions
	features.PPR = features.PPR || ref.PPREnabled
	features.After = features.After || ref.UsesAfter
}

// buildManifestISR reshapes ISRDetail into the tag-indexed form the runtime
// uses for revalidateTag fan-out. Tag lists are deterministically sorted so
// the manifest stays reproducible.
func buildManifestISR(details []ISRRoute) ManifestISR {
	out := ManifestISR{
		Tags:      map[string][]string{},
		Intervals: map[string]int{},
	}

	for _, detail := range details {
		if detail.Revalidate > 0 {
			out.Intervals[detail.Path] = detail.Revalidate
		}

		for _, tag := range detail.Tags {
			out.Tags[tag] = append(out.Tags[tag], detail.Path)
		}
	}

	for tag := range out.Tags {
		slices.Sort(out.Tags[tag])
	}

	return out
}

func convertMatchers(matchers []MiddlewareMatcher) []ManifestMiddleMat {
	if len(matchers) == 0 {
		return nil
	}

	out := make([]ManifestMiddleMat, len(matchers))
	for i := range matchers {
		matcher := &matchers[i]
		// Not a struct conversion: Has/Missing are distinct named types on
		// each side, so the fields must be copied explicitly.
		out[i] = ManifestMiddleMat{
			Pathname: matcher.Pathname,
			Pattern:  matcher.Pattern,
			Has:      convertConds(matcher.Has),
			Missing:  convertConds(matcher.Missing),
		}
	}

	return out
}

func convertConds(conds []MiddlewareCondition) []ManifestMiddleCond {
	if len(conds) == 0 {
		return nil
	}

	out := make([]ManifestMiddleCond, len(conds))
	for i, cond := range conds {
		out[i] = ManifestMiddleCond(cond)
	}

	return out
}

func convertRemotePatterns(patterns []ImageRemotePattern) []ManifestImagePat {
	if len(patterns) == 0 {
		return nil
	}

	out := make([]ManifestImagePat, len(patterns))
	for i := range patterns {
		pattern := &patterns[i]
		out[i] = ManifestImagePat{
			Protocol: pattern.Protocol,
			Hostname: pattern.Hostname,
			Port:     pattern.portJSON(),
			Pathname: pattern.Pathname,
			Search:   pattern.searchJSON(),
		}
	}

	return out
}

// sortedCopy returns a defensively-copied + sorted slice. Sorting is load-
// bearing for byte-identical output across runs.
func sortedCopy(values []string) []string {
	if len(values) == 0 {
		return nil
	}

	out := make([]string, len(values))
	copy(out, values)
	slices.Sort(out)

	return out
}

func copyMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return map[string]string{}
	}

	out := make(map[string]string, len(source))
	maps.Copy(out, source)

	return out
}

// EmitManifest writes the manifest JSON to <outDir>/_nextdeploy/manifest.json.
// Returns the final path. Uses 2-space indent + trailing newline for human-
// friendly diffs; encoding/json's sorted map key emission is what gives us
// byte-identical output across runs. The file is written owner-only
// (compilerOutputFilePerm), like every other compiler artifact.
func EmitManifest(manifest *Manifest, outDir string) (string, error) {
	dir := filepath.Join(outDir, "_nextdeploy")

	err := os.MkdirAll(dir, compilerOutputDirPerm)
	if err != nil {
		return "", fmt.Errorf("mkdir _nextdeploy: %w", err)
	}

	path := filepath.Join(dir, "manifest.json")

	buf, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal manifest: %w", err)
	}

	buf = append(buf, '\n')

	err = os.WriteFile(path, buf, compilerOutputFilePerm)
	if err != nil {
		return "", fmt.Errorf("write manifest: %w", err)
	}

	return path, nil
}
