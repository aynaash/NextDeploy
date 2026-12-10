package nextcore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// errNextConfigNotFound is returned by ParseNextConfigFile when none of the
// candidate next.config files exist.
var errNextConfigNotFound = errors.New("could not find next.config file")

// ParseNextConfigFile reads next.config.mjs/js and returns a parsed NextConfig
// It uses a JS runtime (bun/node) to evaluate the config accurately.
func ParseNextConfigFile(configPath string) (*NextConfig, error) {
	usedPath := firstExistingNextConfigPath(nextConfigPathCandidates(configPath))
	if usedPath == "" {
		return nil, fmt.Errorf("%w at %s", errNextConfigNotFound, configPath)
	}

	NextCoreLogger.Info("Evaluating Next.js config via JS runtime: %s", usedPath)

	configObj, err := evaluateConfigViaRuntime(usedPath)
	if err != nil {
		NextCoreLogger.Error("Failed to evaluate config via runtime: %v", err)

		return nil, fmt.Errorf("failed to evaluate config object: %w", err)
	}

	return parseConfigObject(configObj)
}

// nextConfigPathCandidates lists the paths ParseNextConfigFile tries, in
// order: the given path, then its .js and .ts siblings when it ends in .mjs.
func nextConfigPathCandidates(configPath string) []string {
	return []string{
		configPath,
		strings.Replace(configPath, ".mjs", ".js", 1),
		strings.Replace(configPath, ".mjs", ".ts", 1),
	}
}

// firstExistingNextConfigPath returns the first path that os.Stat accepts,
// or "" when none exist.
func firstExistingNextConfigPath(paths []string) string {
	for _, candidate := range paths {
		_, statErr := os.Stat(candidate)
		if statErr == nil {
			return candidate
		}
	}

	return ""
}

// parseConfigObject projects the JSON-decoded next.config object onto
// NextConfig. Unknown keys and values of the wrong type are ignored.
func parseConfigObject(config map[string]any) (*NextConfig, error) {
	return &NextConfig{
		BasePath:                   getStringFromMap(config, "basePath"),
		Output:                     getStringFromMap(config, "output"),
		Images:                     parseImageConfig(config["images"]),
		ReactStrictMode:            getBoolFromMap(config, "reactStrictMode"),
		PoweredByHeader:            getBoolFromMap(config, "poweredByHeader"),
		TrailingSlash:              getBoolFromMap(config, "trailingSlash"),
		PageExtensions:             getStringSliceFromMap(config, "pageExtensions"),
		AssetPrefix:                getStringFromMap(config, "assetPrefix"),
		DeploymentID:               getStringFromMap(config, "deploymentId"),
		DistDir:                    getStringFromMap(config, "distDir"),
		CleanDistDir:               getBoolFromMap(config, "cleanDistDir"),
		GenerateBuildID:            config["generateBuildId"],
		OnDemandEntries:            toMap(config["onDemandEntries"]),
		CompileOptions:             toMap(config["compileOptions"]),
		Headers:                    toSlice(config["headers"]),
		Redirects:                  toSlice(config["redirects"]),
		Rewrites:                   toSlice(config["rewrites"]),
		SkipMiddlewareURLNormalize: getBoolFromMap(config, "skipMiddlewareUrlNormalize"),
		SkipTrailingSlashRedirect:  getBoolFromMap(config, "skipTrailingSlashRedirect"),
		Env:                        parseNextConfigEnv(config["env"]),
		PublicRuntimeConfig:        toMap(config["publicRuntimeConfig"]),
		ServerRuntimeConfig:        toMap(config["serverRuntimeConfig"]),
		Compiler:                   nil,
		Webpack:                    config["webpack"],
		Webpack5:                   getBoolFromMap(config, "webpack5"),
		Turbopack:                  config["turbopack"],
		Experimental:               parseExperimentalConfig(config["experimental"]),
		EdgeRegions:                nil,
		EdgeRuntime:                getStringFromMap(config, "edgeRuntime"),
		I18n:                       parseI18nConfig(config["i18n"]),
		AnalyticsID:                getStringFromMap(config, "analyticsId"),
		MdxRs:                      getBoolFromMap(config, "mdxRs"),
	}, nil
}

// parseNextConfigEnv keeps the string-valued entries of next.config `env`.
// The result is never nil.
func parseNextConfigEnv(raw any) map[string]string {
	env := make(map[string]string)

	rawEnv, isMap := raw.(map[string]any)
	if !isMap {
		return env
	}

	for key, value := range rawEnv {
		if str, isString := value.(string); isString {
			env[key] = str
		}
	}

	return env
}

// maxRequiredServerFilesBytes bounds the resolved-config read.
const maxRequiredServerFilesBytes = 16 << 20

// ResolvedImageConfig reads the images block of distDir's
// required-server-files.json, which next build writes with Next's defaults
// for the installed version applied (Next 16: qualities [75], localPatterns
// [{pathname:"**",search:""}], imageSizes without 16): the exact config Next's own image optimizer
// enforces, so it beats the evaluated next.config (which lacks the version
// defaults). Nil when the file, or its images block, is missing or invalid.
func ResolvedImageConfig(distDir string) *ImageConfig {
	path := filepath.Join(distDir, requiredServerFilesName)

	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxRequiredServerFilesBytes {
		return nil
	}

	data, err := os.ReadFile(path) // #nosec G304 -- the build's own output under distDir
	if err != nil {
		return nil
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	var doc struct {
		Config map[string]any `json:"config"`
	}

	err = decoder.Decode(&doc)
	if err != nil || doc.Config == nil {
		return nil
	}

	return parseImageConfig(doc.Config["images"])
}

// parseImageConfig projects next.config `images`; nil when it is not an object.
func parseImageConfig(raw any) *ImageConfig {
	images, isMap := raw.(map[string]any)
	if !isMap {
		return nil
	}

	localPatterns, localConfigured := parseImageLocalPatterns(images["localPatterns"])

	return &ImageConfig{
		Domains:                 getStringSliceFromMap(images, "domains"),
		Formats:                 getStringSliceFromMap(images, "formats"),
		DeviceSizes:             getIntSliceFromMap(images, "deviceSizes"),
		ImageSizes:              getIntSliceFromMap(images, "imageSizes"),
		Qualities:               getIntSliceFromMap(images, "qualities"),
		Path:                    getStringFromMap(images, "path"),
		Loader:                  getStringFromMap(images, "loader"),
		LoaderFile:              getStringFromMap(images, "loaderFile"),
		MinimumCacheTTL:         getIntFromMap(images, "minimumCacheTTL"),
		Unoptimized:             getBoolFromMap(images, "unoptimized"),
		DangerouslyAllowSVG:     getBoolFromMap(images, "dangerouslyAllowSVG"),
		ContentSecurityPolicy:   getStringFromMap(images, "contentSecurityPolicy"),
		ContentDispositionType:  getStringFromMap(images, "contentDispositionType"),
		RemotePatterns:          parseImageRemotePatterns(images["remotePatterns"]),
		LocalPatterns:           localPatterns,
		LocalPatternsConfigured: localConfigured,
	}
}

// parseImageLocalPatterns projects `images.localPatterns`, skipping entries
// that are not objects. configured is true when the key holds an array, even
// an empty one: only an absent list gets Next's version default.
func parseImageLocalPatterns(raw any) (patterns []ImageLocalPattern, configured bool) {
	rawPatterns, isSlice := raw.([]any)
	if !isSlice {
		return nil, false
	}

	patterns = make([]ImageLocalPattern, 0, len(rawPatterns))

	for _, rawPattern := range rawPatterns {
		pattern, isMap := rawPattern.(map[string]any)
		if !isMap {
			continue
		}

		_, searchConfigured := pattern["search"]
		patterns = append(patterns, ImageLocalPattern{
			Pathname:         getStringFromMap(pattern, "pathname"),
			Search:           getStringFromMap(pattern, "search"),
			SearchConfigured: searchConfigured,
		})
	}

	return patterns, true
}

// parseImageRemotePatterns projects `images.remotePatterns`, skipping entries
// that are not objects. SearchConfigured and PortConfigured record whether
// `search` and `port` were present at all, so an explicit "" (no query
// string, default port only) can be told apart from an omitted one (any).
func parseImageRemotePatterns(raw any) []ImageRemotePattern {
	rawPatterns, isSlice := raw.([]any)
	if !isSlice {
		return nil
	}

	var patterns []ImageRemotePattern

	for _, rawPattern := range rawPatterns {
		pattern, isMap := rawPattern.(map[string]any)
		if !isMap {
			continue
		}

		_, searchConfigured := pattern["search"]
		_, portConfigured := pattern["port"]
		patterns = append(patterns, ImageRemotePattern{
			Protocol:         getStringFromMap(pattern, "protocol"),
			Hostname:         getStringFromMap(pattern, "hostname"),
			Port:             getStringFromMap(pattern, "port"),
			PortConfigured:   portConfigured,
			Pathname:         getStringFromMap(pattern, "pathname"),
			Search:           getStringFromMap(pattern, "search"),
			SearchConfigured: searchConfigured,
		})
	}

	return patterns
}

// parseExperimentalConfig projects next.config `experimental`; nil when it is
// not an object.
func parseExperimentalConfig(raw any) *ExperimentalConfig {
	exp, isMap := raw.(map[string]any)
	if !isMap {
		return nil
	}

	return &ExperimentalConfig{
		AppDir:                            getBoolFromMap(exp, "appDir"),
		CaseSensitiveRoutes:               getBoolFromMap(exp, "caseSensitiveRoutes"),
		UseDeploymentID:                   getBoolFromMap(exp, "useDeploymentId"),
		UseDeploymentIDServerActions:      getBoolFromMap(exp, "useDeploymentIdServerActions"),
		DeploymentID:                      getStringFromMap(exp, "deploymentId"),
		ServerComponents:                  getBoolFromMap(exp, "serverComponents"),
		ServerActions:                     getBoolFromMap(exp, "serverActions"),
		ServerActionsBodySizeLimit:        getIntFromMap(exp, "serverActionsBodySizeLimit"),
		ServerActionsOptions:              parseServerActionsConfig(exp["serverActions"]),
		OptimizeCSS:                       getBoolFromMap(exp, "optimizeCss"),
		OptimisticClientCache:             getBoolFromMap(exp, "optimisticClientCache"),
		ClientRouterFilter:                getBoolFromMap(exp, "clientRouterFilter"),
		ClientRouterFilterRedirects:       getBoolFromMap(exp, "clientRouterFilterRedirects"),
		ClientRouterFilterAllowedRate:     getFloat64FromMap(exp, "clientRouterFilterAllowedRate"),
		ExternalDir:                       getStringFromMap(exp, "externalDir"),
		ExternalMiddlewareRewritesResolve: getBoolFromMap(exp, "externalMiddlewareRewritesResolve"),
		FallbackNodePolyfills:             getBoolFromMap(exp, "fallbackNodePolyfills"),
		ForceSwcTransforms:                getBoolFromMap(exp, "forceSwcTransforms"),
		FullySpecified:                    getBoolFromMap(exp, "fullySpecified"),
		SwcFileReading:                    getBoolFromMap(exp, "swcFileReading"),
		SwcMinify:                         getBoolFromMap(exp, "swcMinify"),
		SwcPlugins:                        toSlice(exp["swcPlugins"]),
		SwcTraceProfiling:                 getBoolFromMap(exp, "swcTraceProfiling"),
		Turbo:                             toMap(exp["turbo"]),
		Turbotrace:                        toMap(exp["turbotrace"]),
		ScrollRestoration:                 getBoolFromMap(exp, "scrollRestoration"),
		NewNextLinkBehavior:               getBoolFromMap(exp, "newNextLinkBehavior"),
		ManualClientBasePath:              getBoolFromMap(exp, "manualClientBasePath"),
		LegacyBrowsers:                    getBoolFromMap(exp, "legacyBrowsers"),
		DisableOptimizedLoading:           getBoolFromMap(exp, "disableOptimizedLoading"),
		GzipSize:                          getBoolFromMap(exp, "gzipSize"),
		SharedPool:                        getBoolFromMap(exp, "sharedPool"),
		WebVitalsAttribution:              getStringSliceFromMap(exp, "webVitalsAttribution"),
		InstrumentationHook:               getBoolFromMap(exp, "instrumentationHook"),
	}
}

// parseI18nConfig projects next.config `i18n`; nil when it is not an object.
func parseI18nConfig(raw any) *I18nConfig {
	i18n, isMap := raw.(map[string]any)
	if !isMap {
		return nil
	}

	return &I18nConfig{
		Locales:         getStringSliceFromMap(i18n, "locales"),
		DefaultLocale:   getStringFromMap(i18n, "defaultLocale"),
		Domains:         parseI18nDomains(i18n["domains"]),
		LocaleDetection: getBoolFromMap(i18n, "localeDetection"),
	}
}

// parseI18nDomains projects `i18n.domains`, skipping entries that are not
// objects.
func parseI18nDomains(raw any) []Domain {
	rawDomains, isSlice := raw.([]any)
	if !isSlice {
		return nil
	}

	var domains []Domain

	for _, rawDomain := range rawDomains {
		domain, isMap := rawDomain.(map[string]any)
		if !isMap {
			continue
		}

		domains = append(domains, Domain{
			Domain:        getStringFromMap(domain, "domain"),
			Locales:       getStringSliceFromMap(domain, "locales"),
			DefaultLocale: getStringFromMap(domain, "defaultLocale"),
		})
	}

	return domains
}

func getStringFromMap(values map[string]any, key string) string {
	if val, ok := values[key].(string); ok {
		return val
	}

	return ""
}

func getBoolFromMap(values map[string]any, key string) bool {
	if val, ok := values[key].(bool); ok {
		return val
	}

	return false
}

// getIntFromMap reads an integer that may arrive as json.Number, float64
// (truncated) or int. A json.Number that is not an integer yields 0.
func getIntFromMap(values map[string]any, key string) int {
	switch val := values[key].(type) {
	case json.Number:
		parsed, err := val.Int64()
		if err != nil {
			return 0
		}

		return int(parsed)
	case float64:
		return int(val)
	case int:
		return val
	default:
		return 0
	}
}

// getFloat64FromMap reads a number that may arrive as json.Number or float64.
func getFloat64FromMap(values map[string]any, key string) float64 {
	switch val := values[key].(type) {
	case json.Number:
		parsed, err := val.Float64()
		if err != nil {
			return 0
		}

		return parsed
	case float64:
		return val
	default:
		return 0
	}
}

func getStringSliceFromMap(values map[string]any, key string) []string {
	arr, isSlice := values[key].([]any)
	if !isSlice {
		return nil
	}

	var result []string

	for _, item := range arr {
		if str, isString := item.(string); isString {
			result = append(result, str)
		}
	}

	return result
}

// getIntSliceFromMap reads an array of integers, skipping elements that are
// not json.Number integers, ints or float64s (which are truncated).
func getIntSliceFromMap(values map[string]any, key string) []int {
	arr, isSlice := values[key].([]any)
	if !isSlice {
		return nil
	}

	var result []int

	for _, item := range arr {
		switch num := item.(type) {
		case json.Number:
			parsed, err := num.Int64()
			if err == nil {
				result = append(result, int(parsed))
			}
		case int:
			result = append(result, num)
		case float64:
			result = append(result, int(num))
		default:
			// Not a number: skip it.
		}
	}

	return result
}

func toMap(value any) map[string]any {
	if converted, ok := value.(map[string]any); ok {
		return converted
	}

	return make(map[string]any)
}

func toSlice(value any) []any {
	if converted, ok := value.([]any); ok {
		return converted
	}

	return nil
}
