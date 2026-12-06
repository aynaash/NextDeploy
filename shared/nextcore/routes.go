package nextcore

import (
	"os"
	"path/filepath"
	"strings"
)

func getRoutesFromManifests(buildMeta *NextBuildMetadata, distDir string) *RouteInfo {
	if distDir == "" {
		distDir = nextcoreDefaultDistDir
	}

	info := &RouteInfo{
		StaticRoutes:     routesManifestPages(buildMeta.RoutesManifest, "staticRoutes"),
		DynamicRoutes:    routesManifestPages(buildMeta.RoutesManifest, "dynamicRoutes"),
		SSGRoutes:        make(map[string]string),
		SSRRoutes:        nil,
		ISRRoutes:        make(map[string]string),
		ISRDetail:        nil,
		APIRoutes:        nil,
		FallbackRoutes:   make(map[string]string),
		MiddlewareRoutes: nil,
	}

	if prerenderManifest, isMap := buildMeta.PrerenderManifest.(map[string]any); isMap {
		if routes, hasRoutes := prerenderManifest["routes"].(map[string]any); hasRoutes {
			addPrerenderedRoutes(info, routes, distDir)
		}

		if dynamicRoutes, hasDynamic := prerenderManifest["dynamicRoutes"].(map[string]any); hasDynamic {
			addFallbackRoutes(info, dynamicRoutes)
		}
	}

	info.MiddlewareRoutes = buildManifestMiddlewareRoutes(buildMeta.BuildManifest)

	return info
}

// routesManifestPages returns the "page" of every entry in
// routesManifest[key] (staticRoutes or dynamicRoutes), skipping malformed entries.
func routesManifestPages(routesManifest any, key string) []string {
	var pages []string

	manifest, isMap := routesManifest.(map[string]any)
	if !isMap {
		return pages
	}

	entries, isList := manifest[key].([]any)
	if !isList {
		return pages
	}

	for _, entry := range entries {
		routeMap, isRouteMap := entry.(map[string]any)
		if !isRouteMap {
			continue
		}

		if page, isString := routeMap["page"].(string); isString {
			pages = append(pages, page)
		}
	}

	return pages
}

// addPrerenderedRoutes sorts every prerender-manifest route that has
// prerendered HTML on disk into info.SSGRoutes or info.ISRRoutes.
func addPrerenderedRoutes(info *RouteInfo, routes map[string]any, distDir string) {
	for route, details := range routes {
		detailMap, isMap := details.(map[string]any)
		if !isMap {
			continue
		}

		// Both branches (SSG and ISR) store the R2 key for the
		// prerendered HTML — the runtime's serveSSGFromR2 needs
		// the same shape regardless of bucket. Earlier code
		// stored a local .rsc path in ISRRoutes, which made the
		// runtime serve nothing for ISR routes (the value
		// wasn't an R2 key). The ISRDetail slice still carries
		// the revalidation metadata for tag-based invalidation.
		r2Key := resolveSSGR2Key(distDir, route)
		if r2Key == "" {
			// No prerendered HTML on disk — skip; runtime falls
			// through to the live dispatcher.
			continue
		}

		revalSecs, isISR := isrRevalidateSeconds(detailMap)
		if !isISR {
			// Pure SSG (initialRevalidateSeconds is false / 0 / nil).
			info.SSGRoutes[route] = r2Key

			continue
		}

		info.ISRRoutes[route] = r2Key
		info.ISRDetail = append(info.ISRDetail, ISRRoute{
			Path:       route,
			Tags:       isrRouteTags(route, detailMap),
			Revalidate: int(revalSecs),
		})
	}
}

// isrRevalidateSeconds reports whether a prerender-manifest route is ISR and
// with what revalidate window.
//
// initialRevalidateSeconds shape varies across Next versions:
//
//	number > 0 → ISR with that revalidate window
//	number 0   → SSG (no revalidation)
//	false      → SSG (Next 16 App Router default for pure static pages)
//	nil        → SSG (older Next versions)
//
// The previous code only handled the float64 case, so Next 16
// App Router routes with `false` were silently dropped. The
// runtime then had nothing to serve from R2 and fell through to
// the compiled-module dispatch path, which can't invoke an
// App Router page module.
func isrRevalidateSeconds(detailMap map[string]any) (float64, bool) {
	revalSecs, isNumber := detailMap["initialRevalidateSeconds"].(float64)
	if !isNumber || revalSecs <= 0 {
		return 0, false
	}

	return revalSecs, true
}

// isrRouteTags returns the cache tags of an ISR route: the route itself
// followed by any string tags from the prerender manifest.
func isrRouteTags(route string, detailMap map[string]any) []string {
	tags := []string{route}

	manifestTags, hasTags := detailMap["tags"].([]any)
	if !hasTags {
		return tags
	}

	for _, tag := range manifestTags {
		if tagStr, isStr := tag.(string); isStr {
			tags = append(tags, tagStr)
		}
	}

	return tags
}

// addFallbackRoutes records the non-empty string fallback of each dynamic
// prerender route in info.FallbackRoutes.
func addFallbackRoutes(info *RouteInfo, dynamicRoutes map[string]any) {
	for route, details := range dynamicRoutes {
		detailMap, isMap := details.(map[string]any)
		if !isMap {
			continue
		}

		if fallback, isString := detailMap["fallback"].(string); isString && fallback != "" {
			info.FallbackRoutes[route] = fallback
		}
	}
}

// buildManifestMiddlewareRoutes lists the keys of buildManifest["middleware"].
func buildManifestMiddlewareRoutes(buildManifest any) []string {
	var routes []string

	manifest, isMap := buildManifest.(map[string]any)
	if !isMap {
		return routes
	}

	middleware, hasMiddleware := manifest["middleware"].(map[string]any)
	if !hasMiddleware {
		return routes
	}

	for route := range middleware {
		routes = append(routes, route)
	}

	return routes
}

// resolveSSGR2Key returns the R2 object key the runtime should look up
// to serve the prerendered HTML for `route`. Returns "" when no
// prerendered HTML actually exists on disk for this route — callers
// treat that as "no SSG to ship for this route".
//
// The R2 key convention is set by the serverless packager's
// addPrerenderedAsset: route-stripped-of-leading-slash + ".html",
// with the special case "/" → "index.html". This function must stay in
// lock-step with the packager — they're two halves of the same wire
// format, and a divergence shows up as 404s from R2 with no obvious
// log line.
//
// To check existence, we probe both App Router (.next/server/app) and
// Pages Router (.next/server/pages); whichever has the file determines
// nothing about the R2 key (which is route-derived) — we only need
// confirmation that the file exists somewhere so the packager will
// upload it.
func resolveSSGR2Key(distDir, route string) string {
	if !prerenderedHTMLExists(distDir, route) {
		return ""
	}

	if route == "/" || route == "" {
		return "index.html"
	}

	return strings.TrimPrefix(route, "/") + ".html"
}

// prerenderedHTMLExists reports whether `next build` wrote prerendered HTML
// for route under the App Router or Pages Router server output.
func prerenderedHTMLExists(distDir, route string) bool {
	rel := route
	if rel == "/" || rel == "" {
		rel = "/index"
	}

	probes := []string{
		filepath.Join(distDir, "server", "app", rel+".html"),
		filepath.Join(distDir, "server", "pages", rel+".html"),
	}

	for _, probe := range probes {
		_, err := os.Stat(probe)
		if err == nil {
			return true
		}
	}

	return false
}
