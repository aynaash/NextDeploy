package adapter

import (
	"errors"
	"fmt"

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
		AppName:      meta.AppName,
		DistDir:      meta.DistDir,
		OutputMode:   string(meta.OutputMode),
		BasePath:     meta.BasePath,
		AssetPrefix:  meta.AssetPrefix,
		HasAppRouter: meta.NextBuildMetadata.HasAppRouter,
		Routes:       convertRoutes(&meta.RouteInfo),
		Middleware:   convertMiddlewareConfig(meta.Middleware),
		Proxy:        convertMiddlewareConfig(meta.Proxy),
		ImageConfig:  convertImageConfig(meta.ImageConfig),
		I18n:         convertI18nConfig(meta.I18n),
		BuildID:      meta.NextBuildMetadata.BuildID,
		AssetVersion: meta.AssetVersion,
		GitCommit:    meta.GitCommit,
		PublicFiles:  publicFileKeys(meta.StaticAssets),
	}

	return payload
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
		Unoptimized:    images.Unoptimized,
	}

	return out
}

// convertI18nConfig projects nextcore's i18n block onto the compiler mirror.
// nextcore.I18nConfig also carries per-domain locale routing (Domains), which
// the compiler has no consumer for — the explicit field-by-field copy is the
// boundary contract, and it stops compiling if either side's shape drifts.
func convertI18nConfig(i18n *nextcore.I18nConfig) *nextcompile.I18nConfig {
	if i18n == nil {
		return nil
	}

	return &nextcompile.I18nConfig{
		Locales:         append([]string(nil), i18n.Locales...),
		DefaultLocale:   i18n.DefaultLocale,
		LocaleDetection: i18n.LocaleDetection,
	}
}

func convertImageRemotePatterns(patterns []nextcore.ImageRemotePattern) []nextcompile.ImageRemotePattern {
	if len(patterns) == 0 {
		return nil
	}

	out := make([]nextcompile.ImageRemotePattern, len(patterns))
	for i := range patterns {
		pattern := &patterns[i]
		out[i] = nextcompile.ImageRemotePattern{
			Protocol: pattern.Protocol,
			Hostname: pattern.Hostname,
			Port:     pattern.Port,
			Pathname: pattern.Pathname,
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
		out = append(out, assets.PublicDir[i].Path)
	}

	return out
}
