package nextcompile

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
)

// Next's own build output, read from the VFS, says whether its router layer
// does anything for a request beyond picking the page. The nextserver
// driver's pure-SSG fast path serves prerendered HTML straight from R2 and
// never reaches that layer, so it is only safe when the layer has nothing to
// do: no middleware.ts / proxy.ts, no next.config headers / redirects /
// rewrites, no i18n. These are the files `next build` records them in.
const (
	routesManifestName          = "routes-manifest.json"
	prerenderManifestName       = "prerender-manifest.json"
	edgeMiddlewareManifestName  = "middleware-manifest.json"
	functionsConfigManifestName = "functions-config-manifest.json"
	// nodeMiddlewareFunction is how Next 16 lists a Node-runtime proxy.ts
	// (or middleware.ts) in functions-config-manifest.json.
	nodeMiddlewareFunction = "/_middleware"
)

// partiallyStatic is prerender-manifest's renderingMode for a PPR /
// cacheComponents route: its prerendered HTML is only the static shell.
const partiallyStatic = "PARTIALLY_STATIC"

// statusOK is the only initialStatus whose prerendered HTML is the answer.
const statusOK = 200

// isErrorPageRoute reports whether route is a prerendered error page. Its
// HTML answers other requests with an error status; a request for the route
// itself gets a 404 or 500 from Next, never the page with a 200.
func isErrorPageRoute(route string) bool {
	switch route {
	case "/_global-error", "/_not-found", "/_error", "/404", "/500":
		return true
	default:
		return false
	}
}

// prerenderRoute is the part of a prerender-manifest.json routes entry that
// says whether its HTML is the complete 200 answer.
type prerenderRoute struct {
	RenderingMode   string `json:"renderingMode"`
	ExperimentalPPR bool   `json:"experimentalPPR"`
	InitialStatus   *int   `json:"initialStatus"`
}

// servedWhole reports whether a prerendered route's HTML is the complete 200
// answer: not a PPR / cacheComponents shell, not a non-200 status.
func (entry prerenderRoute) servedWhole() bool {
	if entry.RenderingMode == partiallyStatic || entry.ExperimentalPPR {
		return false
	}

	return entry.InitialStatus == nil || *entry.InitialStatus == statusOK
}

// routesManifestRedirect is one redirects entry of routes-manifest.json.
type routesManifestRedirect struct {
	// Internal marks Next's own trailing-slash redirect. Without
	// trailingSlash it only strips a slash, so a request for a prerendered
	// route's exact path never matches it; with trailingSlash it adds one,
	// and ssgFastPathSafe turns the fast path off.
	Internal bool `json:"internal"`
}

// routesManifestRules is the part of routes-manifest.json that changes a
// request before or after the page is chosen.
type routesManifestRules struct {
	Headers   []json.RawMessage        `json:"headers"`
	Redirects []routesManifestRedirect `json:"redirects"`
	Rewrites  json.RawMessage          `json:"rewrites"`
	I18n      json.RawMessage          `json:"i18n"`
}

// ssgFastPathSafe reports whether the driver may serve pure SSG pages from R2
// without going through Next's router layer. Anything it cannot read counts
// as unsafe: the fast path is only an optimisation, the router is always
// correct. trailingSlash makes Next redirect "/about" to "/about/", which
// the fast path would answer with a 200.
func ssgFastPathSafe(files map[string]string, distDir string) bool {
	_, prerenderOK := prerenderRoutes(files, filepath.ToSlash(distDir))

	return prerenderOK && RouterLayerEmpty(files, distDir)
}

// RouterLayerEmpty reports, from Next's own build output, whether nothing in
// Next's router layer runs ahead of its filesystem phase: no middleware /
// proxy (Edge or Node runtime, whatever its file is called), no next.config
// headers / redirects / rewrites, no i18n, no trailingSlash. files maps
// slash-separated keys ("<distDir>/routes-manifest.json") to their content;
// a missing or unreadable routes manifest counts as rules present. Both the
// nextserver fast paths and the workers_assets edge upload decide by it.
func RouterLayerEmpty(files map[string]string, distDir string) bool {
	// VFS keys are slash-separated (collectVFSFiles).
	dist := filepath.ToSlash(distDir)

	if trailing, ok := extractNextConfigFromVFS(files, distDir)["trailingSlash"].(bool); ok && trailing {
		return false
	}

	return RoutesManifestRuleFree([]byte(files[path.Join(dist, routesManifestName)])) &&
		!edgeMiddlewarePresent(files, dist) &&
		!nodeMiddlewarePresent(files, dist)
}

// routerLayerFiles are the build files RouterLayerEmpty reads, relative to
// the dist dir.
func routerLayerFiles() []string {
	return []string{
		routesManifestName,
		"required-server-files.json",
		path.Join("server", edgeMiddlewareManifestName),
		path.Join("server", functionsConfigManifestName),
	}
}

// RouterLayerEmptyOnDisk is RouterLayerEmpty over a dist dir on disk (the
// `next build` output, e.g. "<project>/.next"). A file it cannot read is
// left out, so a missing routes manifest counts as rules present.
func RouterLayerEmptyOnDisk(distDir string) bool {
	names := routerLayerFiles()
	files := make(map[string]string, len(names))
	key := filepath.ToSlash(distDir)

	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(distDir, filepath.FromSlash(name))) // #nosec G304 -- the app's own build output
		if err == nil {
			files[path.Join(key, name)] = string(raw)
		}
	}

	return RouterLayerEmpty(files, key)
}

// ssgFastPathExclude lists, sorted, the prerendered routes the fast path must
// leave to Next even when it is on: PPR / cacheComponents shells, error
// pages, and routes Next answers with a status other than 200 (in
// prerender-manifest.json or the route's .meta file). Their HTML in R2 is not
// the complete 200 response for a request to the route.
func ssgFastPathExclude(files map[string]string, distDir string) []string {
	dist := filepath.ToSlash(distDir)
	routes, _ := prerenderRoutes(files, dist)

	excluded := []string{}

	for route, entry := range routes {
		if !entry.servedWhole() || isErrorPageRoute(route) || !metaStatusOK(files, dist, route) {
			excluded = append(excluded, route)
		}
	}

	slices.Sort(excluded)

	return excluded
}

// metaStatusOK reports whether a prerendered route's .meta file (server/app/
// <route>.meta, in the VFS) records no status other than 200. A page that
// called redirect() while it was prerendered is a 307 with a location there
// and nowhere in prerender-manifest.json. An unreadable file counts as not
// OK: the fast path is only an optimisation.
func metaStatusOK(files map[string]string, dist, route string) bool {
	rel := route
	if rel == "/" {
		rel = "/index"
	}

	raw, present := files[path.Join(dist, "server", "app", rel+".meta")]
	if !present {
		return true
	}

	var meta struct {
		Status *int `json:"status"`
	}

	err := json.Unmarshal([]byte(raw), &meta)
	if err != nil {
		return false
	}

	return meta.Status == nil || *meta.Status == statusOK
}

// prerenderRoutes reads prerender-manifest.json's routes. ok is false when
// the manifest is missing or malformed: `next build` always writes one, and
// without it the routes the fast path must leave to Next are unknown.
func prerenderRoutes(files map[string]string, dist string) (map[string]prerenderRoute, bool) {
	raw, present := files[path.Join(dist, prerenderManifestName)]
	if !present {
		return nil, false
	}

	var manifest struct {
		Routes map[string]prerenderRoute `json:"routes"`
	}

	err := json.Unmarshal([]byte(raw), &manifest)
	if err != nil {
		return nil, false
	}

	return manifest.Routes, true
}

// RoutesManifestRuleFree reports whether a routes-manifest.json declares no
// headers, no redirects of the app's own (Next marks its trailing-slash one
// internal), no rewrites in either shape and no i18n. Empty or malformed
// input counts as rules present. It is the one routes-manifest verdict:
// RouterLayerEmpty, the Caddy public/ check (shared/caddy) and the
// workers_assets edge upload (cli/internal/serverless/cloudflare) all use it.
func RoutesManifestRuleFree(raw []byte) bool {
	if len(raw) == 0 {
		return false
	}

	var rules routesManifestRules

	err := json.Unmarshal(raw, &rules)
	if err != nil {
		return false
	}

	if len(rules.Headers) > 0 || !isJSONNull(rules.I18n) {
		return false
	}

	for _, redirect := range rules.Redirects {
		if !redirect.Internal {
			return false
		}
	}

	return rewritesEmpty(rules.Rewrites)
}

// rewritesEmpty reports whether routes-manifest.json's rewrites hold no
// rules, in either shape Next writes: a flat array, or the
// beforeFiles / afterFiles / fallback phases.
func rewritesEmpty(raw json.RawMessage) bool {
	if isJSONNull(raw) {
		return true
	}

	var flat []json.RawMessage

	err := json.Unmarshal(raw, &flat)
	if err == nil {
		return len(flat) == 0
	}

	var phased map[string][]json.RawMessage

	err = json.Unmarshal(raw, &phased)
	if err != nil {
		return false
	}

	for _, phase := range phased {
		if len(phase) > 0 {
			return false
		}
	}

	return true
}

// isJSONNull reports whether a raw JSON field is absent or null.
func isJSONNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// edgeMiddlewarePresent reports whether server/middleware-manifest.json lists
// an Edge-runtime middleware. An unreadable manifest counts as present.
func edgeMiddlewarePresent(files map[string]string, distDir string) bool {
	raw, ok := files[path.Join(distDir, "server", edgeMiddlewareManifestName)]
	if !ok {
		return false
	}

	var manifest struct {
		Middleware map[string]json.RawMessage `json:"middleware"`
	}

	err := json.Unmarshal([]byte(raw), &manifest)
	if err != nil {
		return true
	}

	return len(manifest.Middleware) > 0
}

// nodeMiddlewarePresent reports whether server/functions-config-manifest.json
// lists a Node-runtime proxy / middleware. An unreadable manifest counts as
// present.
func nodeMiddlewarePresent(files map[string]string, distDir string) bool {
	raw, ok := files[path.Join(distDir, "server", functionsConfigManifestName)]
	if !ok {
		return false
	}

	var manifest struct {
		Functions map[string]json.RawMessage `json:"functions"`
	}

	err := json.Unmarshal([]byte(raw), &manifest)
	if err != nil {
		return true
	}

	_, present := manifest.Functions[nodeMiddlewareFunction]

	return present
}
