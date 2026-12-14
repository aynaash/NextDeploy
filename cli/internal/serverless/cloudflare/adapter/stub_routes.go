package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A stub warning that names hashed Turbopack chunks doesn't tell anyone what
// to test. stubRouteIndex maps each chunk back to the routes that load it:
//
//	stubbed built-in → importer (a chunk, or a node_modules file the
//	esbuild metafile leads back to a chunk) → route entry → route
//
// A Turbopack route entry (.next/server/app/<route>/page.js or route.js)
// lists the chunks it loads, one `R.c("server/chunks/...")` per chunk, and
// app-paths-manifest.json / pages-manifest.json map each route to its entry.
// A chunk that only a dynamic import() loads is not listed by any entry, so
// its routes stay unknown; the report then lists the files only.

// turbopackChunkLoad matches one chunk an entry loads up front.
var turbopackChunkLoad = regexp.MustCompile(`R\.c\("([^"]+)"\)`)

const (
	appPathsManifestName  = "app-paths-manifest.json"
	pagesManifestName     = "pages-manifest.json"
	maxRouteEntryBytes    = 1 << 20
	maxRouteManifestBytes = 16 << 20
	maxMetafileBytes      = 512 << 20
	// maxStubRouteHops bounds the metafile walk from a stubbed importer up to
	// a chunk.
	maxStubRouteHops = 64
)

// stubRoute is one route that loads a stubbed module.
type stubRoute struct {
	path string
	// page is true for a page (a GET renders it), false for a route
	// handler or API route, whose methods and side effects are unknown.
	page bool
}

// stubRouteIndex finds the routes behind an importer path.
type stubRouteIndex struct {
	// byFile maps a shortened chunk or entry path to the routes loading it.
	byFile map[string][]stubRoute
	// importedBy maps a shortened metafile input to the inputs importing it.
	importedBy map[string][]string
}

// newStubRouteIndex reads the route manifests and entries under
// appDir/distDir/server and the esbuild metafile at metaPath. Anything
// missing or unreadable leaves the index emptier, never fails the build.
func newStubRouteIndex(appDir, distDir, metaPath string) *stubRouteIndex {
	if distDir == "" {
		distDir = defaultNextDistDir
	}

	index := &stubRouteIndex{byFile: map[string][]stubRoute{}, importedBy: map[string][]string{}}
	distRoot := filepath.Join(appDir, distDir)
	serverDir := filepath.Join(distRoot, "server")

	for routeKey, entry := range readRouteManifest(filepath.Join(serverDir, appPathsManifestName)) {
		if route, ok := appRoute(routeKey); ok {
			index.addEntry(distRoot, filepath.Join(serverDir, filepath.FromSlash(entry)), route)
		}
	}

	for routeKey, entry := range readRouteManifest(filepath.Join(serverDir, pagesManifestName)) {
		if route, ok := pagesRoute(routeKey, entry); ok {
			index.addEntry(distRoot, filepath.Join(serverDir, filepath.FromSlash(entry)), route)
		}
	}

	index.importedBy = reverseMetafileImports(metaPath)

	return index
}

// readRouteManifest reads a route → entry file manifest, or nil.
func readRouteManifest(path string) map[string]string {
	data, ok := readSmallFile(path, maxRouteManifestBytes)
	if !ok {
		return nil
	}

	var manifest map[string]string

	err := json.Unmarshal(data, &manifest)
	if err != nil {
		return nil
	}

	return manifest
}

// readSmallFile reads a regular file no larger than limit.
func readSmallFile(path string, limit int64) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false
	}

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, false
	}

	return data, true
}

// addEntry records route against its entry file and every chunk it loads.
func (index *stubRouteIndex) addEntry(distRoot, entryPath string, route stubRoute) {
	index.add(shortenImporter(entryPath), route)

	data, ok := readSmallFile(entryPath, maxRouteEntryBytes)
	if !ok {
		return
	}

	for _, match := range turbopackChunkLoad.FindAllStringSubmatch(string(data), -1) {
		index.add(shortenImporter(filepath.Join(distRoot, filepath.FromSlash(match[1]))), route)
	}
}

func (index *stubRouteIndex) add(file string, route stubRoute) {
	if !slices.Contains(index.byFile[file], route) {
		index.byFile[file] = append(index.byFile[file], route)
	}
}

// appRoute turns an app-paths-manifest key ("/blog/[slug]/page",
// "/(shop)/cart/page", "/api/auth/[...all]/route") into its URL path.
// Next's own /_not-found and /_global-error are skipped.
func appRoute(key string) (stubRoute, bool) {
	trimmed, page := strings.CutSuffix(key, "/page")
	if !page {
		var handler bool

		trimmed, handler = strings.CutSuffix(key, "/route")
		if !handler {
			return stubRoute{path: "", page: false}, false
		}
	}

	segments := make([]string, 0, strings.Count(trimmed, "/"))

	for segment := range strings.SplitSeq(trimmed, "/") {
		// Route groups and parallel-route slots are not part of the URL.
		if segment == "" || strings.HasPrefix(segment, "(") && strings.HasSuffix(segment, ")") ||
			strings.HasPrefix(segment, "@") {
			continue
		}

		segments = append(segments, segment)
	}

	path := "/" + strings.Join(segments, "/")
	if strings.HasPrefix(path, "/_") {
		return stubRoute{path: "", page: false}, false
	}

	return stubRoute{path: path, page: page}, true
}

// pagesRoute turns a pages-manifest entry into its route. Prerendered HTML
// pages (no server code), Next's own /_app, /_document, /_error and the
// 404 / 500 pages are skipped.
func pagesRoute(key, entry string) (stubRoute, bool) {
	if strings.HasSuffix(entry, ".html") || strings.HasPrefix(key, "/_") || key == "/404" || key == "/500" {
		return stubRoute{path: "", page: false}, false
	}

	isAPI := key == "/api" || strings.HasPrefix(key, "/api/")

	return stubRoute{path: key, page: !isAPI}, true
}

// reverseMetafileImports maps each shortened esbuild metafile input to the
// inputs that import it.
func reverseMetafileImports(metaPath string) map[string][]string {
	importedBy := map[string][]string{}

	data, ok := readSmallFile(metaPath, maxMetafileBytes)
	if !ok {
		return importedBy
	}

	var meta metafileInputs

	err := json.Unmarshal(data, &meta)
	if err != nil {
		return importedBy
	}

	for input, info := range meta.Inputs {
		from := shortenMetafileInput(input)

		for _, imp := range info.Imports {
			if imp.External {
				continue
			}

			to := shortenMetafileInput(imp.Path)
			if !slices.Contains(importedBy[to], from) {
				importedBy[to] = append(importedBy[to], from)
			}
		}
	}

	return importedBy
}

// shortenMetafileInput puts a metafile path (relative to the standalone dir)
// in the form the compatibility tracker records importers in.
func shortenMetafileInput(path string) string {
	return shortenImporter("/" + filepath.ToSlash(path))
}

// routes returns the routes that load any of importers, walking the
// metafile up from files no entry lists (node_modules code) to the chunks
// that pull them in.
func (index *stubRouteIndex) routes(importers []string) []stubRoute {
	if index == nil {
		return nil
	}

	var found []stubRoute

	seen := map[string]bool{}
	queue := slices.Clone(importers)

	for hops := 0; len(queue) > 0 && hops < maxStubRouteHops; hops++ {
		var next []string

		for _, file := range queue {
			if seen[file] {
				continue
			}

			seen[file] = true

			if routes, ok := index.byFile[file]; ok {
				found = append(found, routes...)

				continue
			}

			next = append(next, index.importedBy[file]...)
		}

		queue = next
	}

	slices.SortFunc(found, func(a, b stubRoute) int { return strings.Compare(a.path, b.path) })

	return slices.CompactFunc(found, func(a, b stubRoute) bool { return a.path == b.path })
}

// withStubRoutes fills in Routes on each stubbed module and returns the
// page routes among them that have no dynamic segment: the ones a plain GET
// can test, which ship's post-deploy smoke check requests.
func (index *stubRouteIndex) withStubRoutes(stubApp []ModuleClassification) (smoke []string) {
	if index == nil {
		return nil
	}

	for i := range stubApp {
		module := &stubApp[i]

		for _, route := range index.routes(module.Importers) {
			module.Routes = append(module.Routes, route.path)

			if route.page && !strings.Contains(route.path, "[") && !slices.Contains(smoke, route.path) {
				smoke = append(smoke, route.path)
			}
		}
	}

	slices.Sort(smoke)

	return smoke
}

// StubRouteSmokePaths returns the stub_route_smoke_paths of the
// compat-report.json written beside bundlePath (worker.mjs): the pages to GET
// after the deploy. A missing or unreadable report yields none.
func StubRouteSmokePaths(bundlePath string) []string {
	data, ok := readSmallFile(
		filepath.Join(filepath.Dir(bundlePath), internalDirName, compatReportName), maxRouteManifestBytes)
	if !ok {
		return nil
	}

	var report CompatibilityReport

	err := json.Unmarshal(data, &report)
	if err != nil {
		return nil
	}

	return report.StubRouteSmokePaths
}
