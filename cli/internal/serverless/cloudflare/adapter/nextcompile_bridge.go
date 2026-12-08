package adapter

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcompile"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
	"github.com/aynaash/nextdeploy/v2/shared/protection"
)

// errNoProtection means cloudflare.protection is absent or disabled. The
// compiler then emits a `null` protection.json and the guard is a no-op.
var errNoProtection = errors.New("no edge protection configured")

// buildProtectionRuntime maps the YAML cloudflare.protection block onto the
// decoupled protection.Config and normalizes it. Returns errNoProtection when
// no protection is declared (or it's disabled).
func buildProtectionRuntime(cfg *config.NextDeployConfig) (*protection.Runtime, error) {
	cfCfg := cloudflareConfig(cfg)
	if cfCfg == nil || cfCfg.Protection == nil {
		return nil, errNoProtection
	}

	runtime, err := protection.BuildRuntime(toProtectionConfig(cfCfg.Protection))
	if err != nil {
		return nil, fmt.Errorf("protection config: %w", err)
	}

	if runtime == nil {
		return nil, errNoProtection
	}

	return runtime, nil
}

// GuardPublicPaths reports whether cloudflare.protection puts an edge guard
// in front of the app and, when it does, the paths the guard lets through
// untouched (its resolved publicPaths: the always-public ones, the user's and
// the login path). A deploy uses it to decide which files may be served by
// Cloudflare ahead of the Worker: only a file the guard would never judge.
func GuardPublicPaths(cfg *config.NextDeployConfig) (publicPaths []string, guarded bool, err error) {
	runtime, err := buildProtectionRuntime(cfg)
	if errors.Is(err, errNoProtection) {
		return nil, false, nil
	}

	if err != nil {
		return nil, true, err
	}

	return slices.Clone(runtime.PublicPaths), true, nil
}

// toProtectionConfig copies the YAML protection block into protection.Config.
func toProtectionConfig(prot *config.CFProtection) *protection.Config {
	out := &protection.Config{
		Enabled:           prot.Enabled,
		PublicPaths:       prot.PublicPaths,
		Auth:              nil,
		RateLimit:         nil,
		Allow:             prot.Allow,
		Deny:              prot.Deny,
		TrustForwardedFor: prot.TrustForwardedFor,
	}
	if prot.Auth != nil {
		out.Auth = &protection.Auth{
			SecretEnv:      prot.Auth.SecretEnv,
			CookieName:     prot.Auth.CookieName,
			ProtectedPaths: prot.Auth.ProtectedPaths,
			LoginPath:      prot.Auth.LoginPath,
		}
	}

	if prot.RateLimit != nil {
		out.RateLimit = &protection.RateLimit{
			KVBinding:         prot.RateLimit.KVBinding,
			Binding:           prot.RateLimit.Binding,
			RequestsPerMinute: prot.RateLimit.RequestsPerMinute,
			Paths:             prot.RateLimit.Paths,
		}
	}

	return out
}

// toCompilePayload translates nextcore.NextCorePayload (+ nextdeploy config)
// into the shape nextcompile.Compile expects. The duplication is deliberate:
// nextcompile lives under shared/ and must not import from cli/ or take a
// hard dependency on the full nextcore shape, so we carry a minimal mirror
// of the types and translate at the adapter boundary.
//
// Fields populated today:
//   - AppName, DistDir, OutputMode, HasAppRouter, BuildID, GitCommit
//   - Routes (1:1 field mapping — nextcore and nextcompile RouteInfo match)
//   - Middleware, including each matcher's has/missing conditions
//   - The next.config projection: BasePath, AssetPrefix, ImageConfig, I18n.
//     These are parsed once at build time by nextcore.ParseNextConfigFile and
//     carried on NextCorePayload — we never re-parse next.config here, because
//     the bridge runs on the deploy side and may be fed a payload serialized
//     during an earlier build on another machine.
func toCompilePayload(meta *nextcore.NextCorePayload, _ *config.NextDeployConfig) nextcompile.Payload {
	var payload nextcompile.Payload
	if meta == nil {
		return payload
	}

	payload = nextcompile.Payload{
		AppName:     meta.AppName,
		DistDir:     meta.DistDir,
		OutputMode:  string(meta.OutputMode),
		BasePath:    meta.BasePath,
		AssetPrefix: meta.AssetPrefix,
		// trailingSlash picks the canonical spelling of every path; the
		// preview id is what a draft-mode cookie must equal.
		TrailingSlash:             meta.TrailingSlash,
		SkipTrailingSlashRedirect: meta.SkipTrailingSlashRedirect,
		PreviewModeID:             previewModeID(meta.NextBuildMetadata.PrerenderManifest),
		HasAppRouter:              meta.NextBuildMetadata.HasAppRouter,
		Routes:                    convertRoutes(&meta.RouteInfo),
		Middleware:                convertMiddlewareConfig(meta.Middleware),
		Proxy:                     convertMiddlewareConfig(meta.Proxy),
		ImageConfig:               convertImageConfig(meta.ImageConfig),
		I18n:                      convertI18nConfig(meta.I18n),
		ServerActions:             convertServerActionsConfig(meta.ServerActions),
		BuildID:                   meta.NextBuildMetadata.BuildID,
		AssetVersion:              meta.AssetVersion,
		GitCommit:                 meta.GitCommit,
		PublicFiles:               publicFileKeys(meta.StaticAssets),
	}

	return payload
}

// convertServerActionsConfig mirrors next.config serverActions; nil stays nil.
func convertServerActionsConfig(serverActions *nextcore.ServerActionsConfig) *nextcompile.ServerActionsConfig {
	if serverActions == nil {
		return nil
	}

	return &nextcompile.ServerActionsConfig{
		BodySizeLimit:  serverActions.BodySizeLimit,
		AllowedOrigins: slices.Clone(serverActions.AllowedOrigins),
	}
}

// previewModeID is prerender-manifest.json's preview.previewModeId, the
// build's draft-mode secret; "" when the manifest has none.
func previewModeID(prerenderManifest any) string {
	manifest, isMap := prerenderManifest.(map[string]any)
	if !isMap {
		return ""
	}

	preview, isMap := manifest["preview"].(map[string]any)
	if !isMap {
		return ""
	}

	id, isString := preview["previewModeId"].(string)
	if !isString {
		return ""
	}

	return id
}

// convertMiddlewareConfig mirrors a middleware (or proxy) config; nil stays nil.
func convertMiddlewareConfig(middleware *nextcore.MiddlewareConfig) *nextcompile.MiddlewareConfig {
	if middleware == nil {
		return nil
	}

	return &nextcompile.MiddlewareConfig{
		Path:     middleware.Path,
		Runtime:  middleware.Runtime,
		Matchers: convertMiddlewareMatchers(middleware.Matchers),
	}
}

func convertImageConfig(images *nextcore.ImageConfig) *nextcompile.ImageConfig {
	if images == nil {
		return nil
	}

	out := &nextcompile.ImageConfig{
		RemotePatterns: convertImageRemotePatterns(images.RemotePatterns),
		Domains:        append([]string(nil), images.Domains...),
		Formats:        append([]string(nil), images.Formats...),
		DeviceSizes:    append([]int(nil), images.DeviceSizes...),
		ImageSizes:     append([]int(nil), images.ImageSizes...),
		Qualities:      append([]int(nil), images.Qualities...),
		Unoptimized:    images.Unoptimized,
		// localPatterns must keep "absent" apart from "declared": only an
		// absent list gets Next's version default at runtime.
		LocalPatterns:           convertImageLocalPatterns(images.LocalPatterns),
		LocalPatternsConfigured: images.LocalPatternsConfigured,
		// The limits below come from the build's resolved config, which
		// carries Next's defaults (nextcompile.ResolvedImageConfig); the
		// evaluated next.config is only the fallback for the patterns.
		DangerouslyAllowSVG:    false,
		ContentSecurityPolicy:  "",
		ContentDispositionType: "",
		MinimumCacheTTL:        nil,
		MaximumRedirects:       nil,
		MaximumResponseBody:    nil,
	}

	return out
}

func convertImageLocalPatterns(patterns []nextcore.ImageLocalPattern) []nextcompile.ImageLocalPattern {
	if len(patterns) == 0 {
		return nil
	}

	out := make([]nextcompile.ImageLocalPattern, len(patterns))
	for i := range patterns {
		out[i] = nextcompile.ImageLocalPattern{
			Pathname:         patterns[i].Pathname,
			Search:           patterns[i].Search,
			SearchConfigured: patterns[i].SearchConfigured,
		}
	}

	return out
}

// convertI18nConfig projects nextcore's i18n block onto the compiler mirror,
// per-domain locale routing included: the edge guard strips domain locales
// from a path as Next does. The explicit field-by-field copy is the boundary
// contract, and it stops compiling if either side's shape drifts.
func convertI18nConfig(i18n *nextcore.I18nConfig) *nextcompile.I18nConfig {
	if i18n == nil {
		return nil
	}

	return &nextcompile.I18nConfig{
		Locales:         append([]string(nil), i18n.Locales...),
		DefaultLocale:   i18n.DefaultLocale,
		LocaleDetection: i18n.LocaleDetection,
		Domains:         convertI18nDomains(i18n.Domains),
	}
}

// convertI18nDomains copies i18n.domains onto the compiler mirror.
func convertI18nDomains(domains []nextcore.Domain) []nextcompile.I18nDomain {
	if len(domains) == 0 {
		return nil
	}

	out := make([]nextcompile.I18nDomain, 0, len(domains))
	for _, domain := range domains {
		out = append(out, nextcompile.I18nDomain{
			Domain:        domain.Domain,
			Locales:       append([]string(nil), domain.Locales...),
			DefaultLocale: domain.DefaultLocale,
		})
	}

	return out
}

func convertImageRemotePatterns(patterns []nextcore.ImageRemotePattern) []nextcompile.ImageRemotePattern {
	if len(patterns) == 0 {
		return nil
	}

	out := make([]nextcompile.ImageRemotePattern, len(patterns))
	for i := range patterns {
		pattern := &patterns[i]
		out[i] = nextcompile.ImageRemotePattern{
			Protocol:         pattern.Protocol,
			Hostname:         pattern.Hostname,
			Port:             pattern.Port,
			PortConfigured:   pattern.PortConfigured,
			Pathname:         pattern.Pathname,
			Search:           pattern.Search,
			SearchConfigured: pattern.SearchConfigured,
		}
	}

	return out
}

func convertRoutes(routes *nextcore.RouteInfo) nextcompile.RouteInfo {
	return nextcompile.RouteInfo{
		StaticRoutes:     routes.StaticRoutes,
		DynamicRoutes:    routes.DynamicRoutes,
		SSGRoutes:        routes.SSGRoutes,
		SSRRoutes:        routes.SSRRoutes,
		ISRRoutes:        routes.ISRRoutes,
		ISRDetail:        convertISRDetail(routes.ISRDetail),
		APIRoutes:        routes.APIRoutes,
		FallbackRoutes:   routes.FallbackRoutes,
		MiddlewareRoutes: routes.MiddlewareRoutes,
		InitialStatus:    routes.InitialStatus,
		InitialHeaders:   routes.InitialHeaders,
	}
}

func convertISRDetail(isrRoutes []nextcore.ISRRoute) []nextcompile.ISRRoute {
	if len(isrRoutes) == 0 {
		return nil
	}

	out := make([]nextcompile.ISRRoute, len(isrRoutes))
	for i, route := range isrRoutes {
		out[i] = nextcompile.ISRRoute{
			Path:       route.Path,
			Tags:       route.Tags,
			Revalidate: route.Revalidate,
		}
	}

	return out
}

func convertMiddlewareMatchers(matchers []nextcore.MiddlewareRoute) []nextcompile.MiddlewareMatcher {
	if len(matchers) == 0 {
		return nil
	}

	out := make([]nextcompile.MiddlewareMatcher, len(matchers))
	for i := range matchers {
		matcher := &matchers[i]
		out[i] = nextcompile.MiddlewareMatcher{
			Pathname: matcher.Pathname,
			Pattern:  matcher.Pattern,
			Has:      convertMiddlewareConditions(matcher.Has),
			Missing:  convertMiddlewareConditions(matcher.Missing),
		}
	}

	return out
}

func convertMiddlewareConditions(conditions []nextcore.MiddlewareCondition) []nextcompile.MiddlewareCondition {
	if len(conditions) == 0 {
		return nil
	}

	out := make([]nextcompile.MiddlewareCondition, len(conditions))
	for i, cond := range conditions {
		out[i] = nextcompile.MiddlewareCondition{Type: cond.Type, Key: cond.Key, Value: cond.Value}
	}

	return out
}

func publicFileKeys(assets *nextcore.StaticAssets) []string {
	if assets == nil || len(assets.PublicDir) == 0 {
		return nil
	}

	out := make([]string, 0, len(assets.PublicDir))
	for i := range assets.PublicDir {
		// The R2 key: the file's path below public/, which is also the
		// request path it is served at without the leading slash.
		out = append(out, strings.TrimPrefix(assets.PublicDir[i].PublicPath, "/"))
	}

	return out
}
