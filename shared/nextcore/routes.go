package nextcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// nextImplicitTagPrefix marks Next's implicit tags ("_N_T_/blog/layout"):
// the ones revalidatePath(path, type) targets. They are derived from the
// route, so they are not listed as the page's tags.
const nextImplicitTagPrefix = "_N_T_"

// indexRouteRel is the file name (without extension) `next build` gives the
// "/" route's prerendered files.
const indexRouteRel = "/index"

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
		InitialStatus:    make(map[string]int),
		InitialHeaders:   make(map[string]map[string]string),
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

		tags := pageCacheTags(distDir, route, detailMap)
		addInitialResponse(info, distDir, route, detailMap)

		revalSecs, isISR := isrRevalidateSeconds(detailMap)
		if !isISR {
			// Pure SSG (initialRevalidateSeconds is false / 0 / nil). One
			// with cache tags is listed in ISRDetail too (no interval), so
			// revalidateTag reaches it.
			info.SSGRoutes[route] = r2Key
			if len(tags) > 0 {
				info.ISRDetail = append(info.ISRDetail, ISRRoute{Path: route, Tags: tags, Revalidate: 0})
			}

			continue
		}

		info.ISRRoutes[route] = r2Key
		info.ISRDetail = append(info.ISRDetail, ISRRoute{
			Path:       route,
			Tags:       tags,
			Revalidate: int(revalSecs),
		})
	}
}

// statusOK is the status prerendered HTML is served with unless the
// prerender manifest says otherwise.
const statusOK = 200

// addInitialResponse records the status a prerendered route's HTML is served
// with when it is not 200, and the headers to serve it with. A page that
// called redirect() while it was prerendered has no initialStatus in
// prerender-manifest.json: `next build` records the 307 and its location
// only in the route's .meta file, so that is read too. Without it the
// legacy runtime served the page as a 200 with no Location.
func addInitialResponse(info *RouteInfo, distDir, route string, detailMap map[string]any) {
	initial := metaInitialResponse(distDir, route)
	if manifestStatus, ok := prerenderInitialStatus(detailMap); ok {
		initial.status = manifestStatus
	}

	if initial.status == 0 {
		return
	}

	info.InitialStatus[route] = initial.status

	if len(initial.headers) > 0 {
		info.InitialHeaders[route] = initial.headers
	}
}

// initialResponse is how a prerendered route's HTML is served when that is
// not a plain 200: its status, and the headers stored with it.
type initialResponse struct {
	status  int
	headers map[string]string
}

// metaInitialResponse returns the status a route's .meta file records when
// it is not 200, with the string headers stored beside it, minus
// x-next-cache-tags (Next strips it from responses outside minimal mode).
// Zero for a 200 route, a missing or unreadable file, or no status.
func metaInitialResponse(distDir, route string) initialResponse {
	meta, found := readRouteMeta(distDir, route)
	if !found || meta.Status == 0 || meta.Status == statusOK {
		return initialResponse{status: 0, headers: nil}
	}

	var headers map[string]string

	for name, value := range meta.Headers {
		text, isString := value.(string)
		if !isString || name == nextCacheTagsHeader {
			continue
		}

		if headers == nil {
			headers = make(map[string]string)
		}

		headers[name] = text
	}

	return initialResponse{status: meta.Status, headers: headers}
}

// prerenderInitialStatus returns a prerender-manifest route's initialStatus
// when it is not 200: Next serves that route's HTML with it (/_not-found is
// prerendered with initialStatus 404).
func prerenderInitialStatus(detailMap map[string]any) (int, bool) {
	status, isNumber := detailMap["initialStatus"].(float64)
	if !isNumber || int(status) == statusOK {
		return 0, false
	}

	return int(status), true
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

// pageCacheTags returns the cache tags the app gave a prerendered route
// (fetch next.tags, cacheTag, unstable_cache tags). Next writes no "tags"
// key in prerender-manifest.json: the tags are the x-next-cache-tags header
// `next build` stores in the route's .meta file beside its HTML
// (server/app/<route>.meta). A route handler's tags are also in the
// manifest's initialHeaders, read when there is no .meta header.
func pageCacheTags(distDir, route string, detailMap map[string]any) []string {
	header, found := metaCacheTagHeader(distDir, route)
	if !found {
		initialHeaders, isMap := detailMap["initialHeaders"].(map[string]any)
		if !isMap {
			return nil
		}

		header, found = initialHeaders["x-next-cache-tags"].(string)
		if !found {
			return nil
		}
	}

	return explicitCacheTags(header)
}

// nextCacheTagsHeader is the header Next stores a prerendered route's cache
// tags in.
const nextCacheTagsHeader = "x-next-cache-tags"

// routeMeta is the part of the .meta file `next build` writes beside a
// prerendered route's HTML (server/app/<route>.meta) that NextDeploy reads.
type routeMeta struct {
	// Status is the status the route's HTML is served with; absent (0) for 200.
	Status  int            `json:"status"`
	Headers map[string]any `json:"headers"`
}

// readRouteMeta reads the .meta file `next build` wrote for route, and
// whether there was a readable one.
func readRouteMeta(distDir, route string) (routeMeta, bool) {
	rel := route
	if rel == "/" || rel == "" {
		rel = indexRouteRel
	}

	path := filepath.Join(distDir, "server", "app", filepath.FromSlash(rel)+".meta")

	var meta routeMeta

	raw, err := os.ReadFile(path) // #nosec G304 -- a route's .meta file under the build output.
	if err != nil {
		return meta, false
	}

	err = json.Unmarshal(raw, &meta)
	if err != nil {
		return routeMeta{Status: 0, Headers: nil}, false
	}

	return meta, true
}

// metaCacheTagHeader reads the x-next-cache-tags header from the .meta file
// `next build` wrote for route, and whether there was one.
func metaCacheTagHeader(distDir, route string) (string, bool) {
	meta, found := readRouteMeta(distDir, route)
	if !found {
		return "", false
	}

	header, isString := meta.Headers[nextCacheTagsHeader].(string)

	return header, isString
}

// explicitCacheTags splits an x-next-cache-tags header value and keeps the
// app's own tags, in order and once each, dropping Next's implicit ones.
func explicitCacheTags(header string) []string {
	var tags []string

	for tag := range strings.SplitSeq(header, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "" || strings.HasPrefix(tag, nextImplicitTagPrefix) || slices.Contains(tags, tag) {
			continue
		}

		tags = append(tags, tag)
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
		rel = indexRouteRel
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
