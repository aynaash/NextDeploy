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
	SchemaVersion string          `json:"schemaVersion"`
	GeneratedAt   string          `json:"generatedAt"`
	AppName       string          `json:"appName"`
	BasePath      string          `json:"basePath,omitempty"`
	AssetPrefix   string          `json:"assetPrefix,omitempty"`
	NextVersion   string          `json:"nextVersion"`
	ReactVersion  string          `json:"reactVersion,omitempty"`
	BuildID       string          `json:"buildId,omitempty"`
	AssetVersion  string          `json:"assetVersion,omitempty"`
	GitCommit     string          `json:"gitCommit,omitempty"`
	Routes        ManifestRoutes  `json:"routes"`
	ISR           ManifestISR     `json:"isr"`
	Middleware    *ManifestMiddle `json:"middleware,omitempty"`
	Proxy         *ManifestMiddle `json:"proxy,omitempty"`
	Images        *ManifestImages `json:"images,omitempty"`
	I18n          *ManifestI18n   `json:"i18n,omitempty"`
	HasAppRouter  bool            `json:"hasAppRouter"`
	OutputMode    string          `json:"outputMode,omitempty"`
	// Features is the app's detected capability surface. Runtime consults
	// this to decide which handlers to wire; operators can eyeball it to
	// confirm the deployed bundle actually supports what they expect.
	Features    ManifestFeatures `json:"features"`
	PublicFiles []string         `json:"publicFiles,omitempty"`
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
	Unoptimized    bool               `json:"unoptimized,omitempty"`
}

type ManifestImagePat struct {
	Protocol string `json:"protocol,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Port     string `json:"port,omitempty"`
	Pathname string `json:"pathname,omitempty"`
}

type ManifestI18n struct {
	Locales         []string `json:"locales"`
	DefaultLocale   string   `json:"defaultLocale"`
	LocaleDetection bool     `json:"localeDetection"`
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
		SchemaVersion: manifestSchemaVersion,
		GeneratedAt:   generatedAt.UTC().Format(time.RFC3339),
		AppName:       payload.AppName,
		BasePath:      payload.BasePath,
		AssetPrefix:   payload.AssetPrefix,
		NextVersion:   next.Raw,
		ReactVersion:  react.Raw,
		BuildID:       payload.BuildID,
		AssetVersion:  assetVersion,
		GitCommit:     payload.GitCommit,
		Routes:        buildManifestRoutes(&payload.Routes),
		ISR:           buildManifestISR(payload.Routes.ISRDetail),
		Middleware:    convertMiddlewareConfig(payload.Middleware),
		Proxy:         convertMiddlewareConfig(payload.Proxy),
		Images:        convertImageConfig(payload.ImageConfig),
		I18n:          convertI18nConfig(payload.I18n),
		HasAppRouter:  payload.HasAppRouter,
		OutputMode:    payload.OutputMode,
		Features:      buildFeatures(payload, refs),
		PublicFiles:   sortedCopy(payload.PublicFiles),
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
		Unoptimized:    config.Unoptimized,
	}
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
	}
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
	for i, pattern := range patterns {
		out[i] = ManifestImagePat(pattern)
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
