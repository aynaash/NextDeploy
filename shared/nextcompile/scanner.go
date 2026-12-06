package nextcompile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"
)

// scanConcurrency caps parallel file reads. Standalone trees for large apps
// can contain 50k+ files; uncapped errgroup Go routines thrash open-file
// limits on macOS (default 256). 32 is empirically a sweet spot across
// common dev hardware.
const scanConcurrency = 32

// Compiled-path prefixes that classify where a module lives in Next's
// standalone output. `app/` for App Router, `pages/` for Pages Router.
const (
	appRouterPrefix   = "app/"
	pagesRouterPrefix = "pages/"
)

// ScanCompiledServer walks the server subtree of a Next standalone build
// in parallel and returns a ModuleRef per compiled route/handler/middleware.
// Non-server assets (client chunks, static files) are skipped — those flow
// to the CDN via packaging.S3Assets, not into the Worker bundle.
//
// The caller's Payload supplies route classification; the scanner's job is
// to attach compiled file paths to each classified route and extract the
// static-analysis facts (env refs, fetch targets, RSC markers) that later
// phases consume.
//
//nolint:gocritic // hugeParam: exported signature is called from compiler.go and cli/cmd/ship_explain.go.
func ScanCompiledServer(ctx context.Context, standaloneDir string, payload Payload) ([]ModuleRef, error) {
	serverDir := filepath.Join(standaloneDir, payloadDistDir(payload), "server")

	_, statErr := os.Stat(serverDir)
	if statErr != nil {
		return nil, fmt.Errorf("server dir not found at %s: %w", serverDir, statErr)
	}

	paths, err := collectCompiledFiles(serverDir)
	if err != nil {
		return nil, err
	}

	// classifyRoot is the parent of `server/` — i.e. the .next directory.
	// Paths relative to classifyRoot start with "server/..." which is what
	// routePathFromCompiled / kindFromCompiled expect.
	classifyRoot := filepath.Dir(serverDir)

	refs, err := analyzeModulesConcurrently(ctx, standaloneDir, classifyRoot, paths)
	if err != nil {
		return nil, err
	}

	// Tag each ref against the route classification. This is the bit that
	// distinguishes an /api/users handler from a /dashboard page — the
	// compiled path alone is ambiguous (both land under server/app/...).
	refs = classifyRefs(refs, &payload)

	// Second pass: attach client reference manifests + layout chains to
	// page refs. Cheap — each is a stat(). Done after classification so we
	// only walk up the tree for confirmed page kinds.
	refs = attachClientManifests(refs, standaloneDir)
	refs = attachLayoutChains(refs, standaloneDir, classifyRoot)
	refs = attachBootstrapChunks(refs, classifyRoot, standaloneDir)
	refs = attachStylesheets(refs, standaloneDir)

	sortModuleRefsByRoute(refs)

	return refs, nil
}

// sortModuleRefsByRoute orders refs by RoutePath so emitted tables are
// reproducible regardless of the goroutine completion order.
func sortModuleRefsByRoute(refs []ModuleRef) {
	slices.SortFunc(refs, func(left, right ModuleRef) int {
		return strings.Compare(left.RoutePath, right.RoutePath)
	})
}

// analyzeModulesConcurrently runs analyzeModule over every path with at most
// scanConcurrency reads in flight. The result is index-aligned with paths.
func analyzeModulesConcurrently(
	ctx context.Context, standaloneDir, classifyRoot string, paths []string,
) ([]ModuleRef, error) {
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(scanConcurrency)

	refs := make([]ModuleRef, len(paths))
	for idx, absPath := range paths {
		group.Go(func() error {
			ctxErr := groupCtx.Err()
			if ctxErr != nil {
				return fmt.Errorf("scan canceled before %s: %w", absPath, ctxErr)
			}

			ref, analyzeErr := analyzeModule(standaloneDir, classifyRoot, absPath)
			if analyzeErr != nil {
				return fmt.Errorf("analyze %s: %w", absPath, analyzeErr)
			}

			refs[idx] = ref

			return nil
		})
	}

	waitErr := group.Wait()
	if waitErr != nil {
		return nil, fmt.Errorf("scan compiled modules: %w", waitErr)
	}

	return refs, nil
}

// clientManifestSuffix is the file-name tail Next gives the per-page client
// reference manifest, e.g. page_client-reference-manifest.json.
const clientManifestSuffix = "_client-reference-manifest"

// clientManifestFilePerm is the mode of the .json manifest we materialize
// from Next 15's .js form. Only the build user needs to read it.
const clientManifestFilePerm = 0o600

// clientManifestBase returns the directory and "<stem>_client-reference-manifest"
// prefix for the page at compiledPath (relative to standaloneDir). Callers
// append ".json" or ".js".
func clientManifestBase(standaloneDir, compiledPath string) string {
	abs := filepath.Join(standaloneDir, compiledPath)
	base := filepath.Base(abs)
	stem := strings.TrimSuffix(base, filepath.Ext(base))

	return filepath.Join(filepath.Dir(abs), stem+clientManifestSuffix)
}

// attachClientManifests looks for the Next-emitted
// `page_client-reference-manifest.json` sibling next to each page.js and
// attaches its relative path to the ModuleRef. Next 14+ emits one per RSC
// page; its contents are the bundlerConfig the Flight encoder needs to
// serialize "use client" boundaries.
func attachClientManifests(refs []ModuleRef, standaloneDir string) []ModuleRef {
	for idx := range refs {
		ref := &refs[idx]
		if ref.Kind != RouteKindPage {
			continue
		}
		// Sibling convention: for .../<route>/page.js, look for
		// .../<route>/page_client-reference-manifest.{json,js}.
		manifestBase := clientManifestBase(standaloneDir, ref.CompiledPath)
		jsonPath := manifestBase + ".json"

		if !ensureClientManifestJSON(jsonPath, manifestBase+compiledJSExtension) {
			continue
		}

		rel, err := filepath.Rel(standaloneDir, jsonPath)
		if err != nil {
			continue
		}

		ref.ClientManifestPath = filepath.ToSlash(rel)
	}

	return refs
}

// ensureClientManifestJSON reports whether jsonPath exists, creating it from
// the .js sibling at jsPath when only that one is present.
//
// Older Next emits a .json we can import as data directly. Next 15 instead
// emits a side-effecting .js module that assigns the manifest to a global:
//
//	globalThis.__RSC_MANIFEST["<key>"]={...json...}
//
// When only the .js exists, extract its JSON payload into the .json
// sibling so the runtime's `import(..., {type:"json"})` keeps working.
// Without this the manifest is never wired (loadClientManifest: null) and
// "use client" boundaries fail to hydrate — a client-side exception on
// every page that ships interactive components.
func ensureClientManifestJSON(jsonPath, jsPath string) bool {
	_, statErr := os.Stat(jsonPath)
	if statErr == nil {
		return true
	}

	data, readErr := os.ReadFile(filepath.Clean(jsPath))
	if readErr != nil {
		return false
	}

	payload, ok := extractRSCManifestJSON(data)
	if !ok {
		return false
	}

	target := filepath.Clean(jsonPath)
	writeErr := os.WriteFile(target, payload, clientManifestFilePerm) //nolint:gosec // G703: our own build output

	return writeErr == nil
}

// attachStylesheets fills ModuleRef.StylesheetChunks from the per-route
// client-reference-manifest's entryCSSFiles map.
//
// Runs after attachClientManifests, which is what guarantees
// ClientManifestPath points at a readable .json (it materializes one from
// Next 15's .js form when needed).
//
// Non-fatal throughout, like its sibling passes: a page with no resolvable
// stylesheet list renders unstyled, which beats failing the compile.
func attachStylesheets(refs []ModuleRef, standaloneDir string) []ModuleRef {
	for idx := range refs {
		ref := &refs[idx]
		if ref.Kind != RouteKindPage || ref.ClientManifestPath == "" {
			continue
		}

		data, err := os.ReadFile(filepath.Clean(filepath.Join(standaloneDir, ref.ClientManifestPath)))
		if err != nil {
			continue
		}

		css, err := parseEntryCSSFiles(data)
		if err != nil {
			continue
		}

		ref.StylesheetChunks = css
	}

	return refs
}

// errEntryCSSFilesNotObject reports an entryCSSFiles value that is not a JSON
// object (Next always emits an object keyed by source path).
var errEntryCSSFilesNotObject = errors.New("entryCSSFiles: want object")

// entryCSSManifest is the sliver of the client-reference-manifest we read for
// stylesheets. RawMessage because entryCSSFiles' key ORDER is load-bearing
// (CSS cascade) and unmarshaling into a map would discard it.
type entryCSSManifest struct {
	EntryCSSFiles json.RawMessage `json:"entryCSSFiles"`
}

// parseEntryCSSFiles flattens entryCSSFiles into one ordered, deduped list of
// dist-relative CSS paths.
//
// Shape (Next 15):
//
//	"entryCSSFiles": {
//	  "<appRoot>/":            [],
//	  "<appRoot>/app/layout":  ["static/css/root.css"],
//	  "<appRoot>/app/page":    [{"inlined":false,"path":"static/css/page.css"}]
//	}
//
// Two things make this fiddly and are handled deliberately:
//
//   - Keys are ABSOLUTE source paths on the build machine, so they can't be
//     matched against our compiled paths. We don't try: the manifest is
//     emitted per route and already contains exactly that route's chain
//     (root → layout → page), so flattening every value in key order is both
//     simpler and more robust than path matching.
//   - Values are strings on some Next 15 minors and {inlined, path} objects on
//     others (the latter arrived with inline-CSS support). cssEntry accepts
//     both rather than betting on one.
func parseEntryCSSFiles(manifestJSON []byte) ([]string, error) {
	var manifest entryCSSManifest

	err := json.Unmarshal(manifestJSON, &manifest)
	if err != nil {
		return nil, fmt.Errorf("decode client reference manifest: %w", err)
	}

	if len(manifest.EntryCSSFiles) == 0 {
		return nil, nil
	}

	dec := json.NewDecoder(bytes.NewReader(manifest.EntryCSSFiles))

	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("read entryCSSFiles: %w", err)
	}

	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("%w, got %v", errEntryCSSFilesNotObject, tok)
	}

	return collectEntryCSSPaths(dec)
}

// collectEntryCSSPaths reads the key/value pairs of an already-opened
// entryCSSFiles object in document order and returns the unique CSS paths.
func collectEntryCSSPaths(dec *json.Decoder) ([]string, error) {
	seen := map[string]struct{}{}

	var out []string

	for dec.More() {
		// The key; its position matters, its value doesn't.
		_, keyErr := dec.Token()
		if keyErr != nil {
			return nil, fmt.Errorf("read entryCSSFiles key: %w", keyErr)
		}

		var entries []cssEntry

		decodeErr := dec.Decode(&entries)
		if decodeErr != nil {
			return nil, fmt.Errorf("decode entryCSSFiles value: %w", decodeErr)
		}

		for _, entry := range entries {
			if entry.Path != "" {
				out = appendUnseenString(out, seen, entry.Path)
			}
		}
	}

	return out, nil
}

// appendUnseenString appends value to out unless it is already in seen,
// recording it there. Keeps first-seen order for load-order-sensitive lists.
func appendUnseenString(out []string, seen map[string]struct{}, value string) []string {
	if _, dup := seen[value]; dup {
		return out
	}

	seen[value] = struct{}{}

	return append(out, value)
}

// cssEntry decodes either "static/css/a.css" or {"inlined":false,"path":"…"}.
type cssEntry struct {
	Path string
}

func (c *cssEntry) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		err := json.Unmarshal(trimmed, &c.Path)
		if err != nil {
			return fmt.Errorf("decode css entry string: %w", err)
		}

		return nil
	}

	var obj struct {
		Path string `json:"path"`
	}

	err := json.Unmarshal(trimmed, &obj)
	if err != nil {
		return fmt.Errorf("decode css entry object: %w", err)
	}

	c.Path = obj.Path

	return nil
}

// extractRSCManifestJSON pulls the JSON manifest object out of a Next.js 15
// page_client-reference-manifest.js, whose shape is:
//
//	globalThis.__RSC_MANIFEST=(globalThis.__RSC_MANIFEST||{});globalThis.__RSC_MANIFEST["<key>"]={...}
//
// The JSON object is everything after the first `]=` (the key bracket close).
// JSON has no `=` outside string values, so the first `]=` reliably marks the
// start of the payload.
func extractRSCManifestJSON(js []byte) ([]byte, bool) {
	s := string(js)

	_, after, ok := strings.Cut(s, "]=")
	if !ok {
		return nil, false
	}

	payload := strings.TrimSpace(after)
	payload = strings.TrimSuffix(strings.TrimSpace(payload), ";")

	payload = strings.TrimSpace(payload)
	if !json.Valid([]byte(payload)) {
		return nil, false
	}

	return []byte(payload), true
}

// attachLayoutChains walks the App Router tree for each page ref and
// records every layout.js on the path from root to the page's containing
// directory. classifyRoot lets us compute directory structure without
// re-parsing the standalone tree.
func attachLayoutChains(refs []ModuleRef, standaloneDir, classifyRoot string) []ModuleRef {
	layoutByDir := indexLayoutsByDir(refs, standaloneDir, classifyRoot)

	for idx := range refs {
		ref := &refs[idx]
		if ref.Kind != RouteKindPage {
			continue
		}

		pageAbs := filepath.Join(standaloneDir, ref.CompiledPath)

		pageRel, err := filepath.Rel(classifyRoot, pageAbs)
		if err != nil {
			continue
		}

		ref.LayoutChain = layoutChainForDir(filepath.Dir(filepath.ToSlash(pageRel)), layoutByDir)
	}

	return refs
}

// indexLayoutsByDir maps each layout's enclosing directory (relative to
// classifyRoot) to its CompiledPath. A layout at
// `server/app/dashboard/layout.js` applies to everything under
// `server/app/dashboard/**`.
func indexLayoutsByDir(refs []ModuleRef, standaloneDir, classifyRoot string) map[string]string {
	layoutByDir := map[string]string{}

	for idx := range refs {
		ref := &refs[idx]
		if ref.Kind != RouteKindLayout {
			continue
		}
		// ref.CompiledPath is relative to standaloneDir; we want it relative
		// to classifyRoot for comparison with page dirs.
		layoutAbs := filepath.Join(standaloneDir, ref.CompiledPath)

		classifyRel, err := filepath.Rel(classifyRoot, layoutAbs)
		if err != nil {
			continue
		}

		dir := filepath.Dir(filepath.ToSlash(classifyRel))
		layoutByDir[dir] = ref.CompiledPath
	}

	return layoutByDir
}

// layoutChainForDir walks from pageDir up to the app root, collecting each
// ancestor's layout.js, and returns them root-first.
//
// The loop already visits server/app (it runs while dir != "." && dir !=
// "/"), so there's no separate top-level append — that double-counted the
// root layout. A seen-set guarantees no path shape can reintroduce a
// duplicate. Collected page-nearest to root-nearest, then reversed so the
// runtime applies root-first.
func layoutChainForDir(pageDir string, layoutByDir map[string]string) []string {
	var chain []string

	seen := map[string]struct{}{}

	for dir := pageDir; dir != "." && dir != "/"; dir = filepath.Dir(dir) {
		layoutPath, ok := layoutByDir[dir]
		if ok {
			chain = appendUnseenString(chain, seen, layoutPath)
		}
	}

	slices.Reverse(chain)

	return chain
}

// nextDefaultDistDirName is Next's dist directory when next.config sets none.
const nextDefaultDistDirName = ".next"

// payloadDistDir returns the configured dist directory or the Next default.
//
//nolint:gocritic // hugeParam: signature is shared with compiler.go and dispatch.go, outside this slice.
func payloadDistDir(p Payload) string {
	if p.DistDir != "" {
		return p.DistDir
	}

	return nextDefaultDistDirName
}

// collectCompiledFiles walks serverDir and returns every .js / .mjs file
// below it. Ordered deterministically for reproducible builds.
func collectCompiledFiles(serverDir string) ([]string, error) {
	var out []string

	err := filepath.WalkDir(serverDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() {
			// Skip ONLY Next's internal build dir at <serverDir>/chunks — never
			// a user route directory that happens to be named "chunks" (e.g.
			// app/chunks/page.tsx compiles to server/app/chunks/page.js and must
			// be scanned). Matching the name at any depth silently dropped those.
			rel, relErr := filepath.Rel(serverDir, path)
			if relErr == nil && filepath.ToSlash(rel) == "chunks" {
				return fs.SkipDir
			}

			return nil
		}

		ext := filepath.Ext(path)
		if ext == compiledJSExtension || ext == compiledMJSExtension {
			out = append(out, path)
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk compiled server dir %s: %w", serverDir, err)
	}

	slices.Sort(out)

	return out, nil
}

// Extensions of the compiled server modules Next emits.
const (
	compiledJSExtension  = ".js"
	compiledMJSExtension = ".mjs"
)

// analyzeModule reads a single compiled file and extracts the facts the
// compiler needs for dispatch + binding derivation. It does NOT parse JS —
// Next's compiled output is regular enough that regex grep on the source
// is accurate and orders of magnitude faster than a full AST pass. If
// that assumption ever breaks we'll swap in esbuild's parser here.
//
// standaloneDir is the bundle root (used for CompiledPath display).
// classifyRoot is the directory whose children are `server/`, `static/`,
// etc. — normally the Next dist dir. Paths relative to classifyRoot are
// what routePathFromCompiled / kindFromCompiled are calibrated for.
func analyzeModule(standaloneDir, classifyRoot, absPath string) (ModuleRef, error) {
	displayRel, err := filepath.Rel(standaloneDir, absPath)
	if err != nil {
		return ModuleRef{}, fmt.Errorf("relativize %s to standalone dir: %w", absPath, err)
	}

	classifyRel, err := filepath.Rel(classifyRoot, absPath)
	if err != nil {
		return ModuleRef{}, fmt.Errorf("relativize %s to dist dir: %w", absPath, err)
	}

	info, err := os.Stat(absPath)
	if err != nil {
		return ModuleRef{}, fmt.Errorf("stat compiled module: %w", err)
	}

	data, err := os.ReadFile(absPath) // #nosec G304 — compiler reads its own output tree
	if err != nil {
		return ModuleRef{}, fmt.Errorf("read compiled module: %w", err)
	}

	src := string(data)

	classifySlash := filepath.ToSlash(classifyRel)
	kind := kindFromCompiled(classifySlash)
	ref := ModuleRef{
		CompiledPath:       filepath.ToSlash(displayRel),
		RoutePath:          routePathFromCompiled(classifySlash),
		Kind:               kind,
		ByteSize:           info.Size(),
		EnvRefs:            uniqueStrings(envRefPattern.FindAllStringSubmatch(src, -1), 1),
		FetchTargets:       uniqueStrings(fetchURLPattern.FindAllStringSubmatch(src, -1), 1),
		UsesRSC:            moduleUsesRSC(kind, classifySlash, src),
		HasActions:         hasActionsPattern.MatchString(src),
		PPREnabled:         pprPattern.MatchString(src),
		UsesAfter:          afterPattern.MatchString(src),
		ClientManifestPath: "",
		LayoutChain:        nil,
		BootstrapChunks:    nil,
		StylesheetChunks:   nil,
	}

	return ref, nil
}

// moduleUsesRSC reports whether a module renders through React Server
// Components: every App Router page/layout does, and any other module does
// when its source carries a Flight/RSC marker.
func moduleUsesRSC(kind RouteKind, classifySlash, src string) bool {
	isAppTreeView := (kind == RouteKindPage || kind == RouteKindLayout) &&
		strings.HasPrefix(strings.TrimPrefix(classifySlash, serverDirPrefix), appRouterPrefix)

	return isAppTreeView || usesRSCPattern.MatchString(src)
}

// ── Regex surface ────────────────────────────────────────────────────────────
//
// These are tuned against Next 13/14/15 compiled output. Patterns are
// conservative — false negatives (missing a ref) are cheaper than false
// positives (suggesting a binding that doesn't exist). When a new Next
// version lands, the CI fixture matrix (testdata/fixtures/*) will flag
// any pattern that drifts.

var (
	// process.env.FOO_BAR — minified output preserves the exact form because
	// Next explicitly doesn't rename env references (they're static-replaced
	// by webpack/turbopack in some paths, left intact in others).
	envRefPattern = regexp.MustCompile(`process\.env\.([A-Z][A-Z0-9_]*)`)

	// fetch("https://...") or fetch('https://...') — double OR single quote,
	// url-ish body up to the next quote. Template literals are intentionally
	// not matched here; they'd produce too many false positives.
	fetchURLPattern = regexp.MustCompile(`\bfetch\(\s*['"]([a-z][a-z0-9+.-]*://[^'"]+)['"]`)

	// Flight / RSC markers. Tells:
	//   - "use client" pragma preserved in compiled output
	//   - imports from react-server-dom-* runtime modules
	//   - client/server reference registrations in Next 15/16 App Router
	usesRSCPattern = regexp.MustCompile(`"use client"|react-server-dom-|registerClientReference|AppPageRouteModule`)

	// Server Actions: compiled modules tag their action exports with a
	// specific comment marker plus a $$typeof reference. We look for either.
	hasActionsPattern = regexp.MustCompile(`"use server"|__next_internal_action_entry_do_not_use__`)

	// PPR opt-in markers. Next 14+ exports `experimental_ppr = true` from
	// pages that opt into Partial Prerendering. Compiled output preserves
	// the identifier. `__NEXT_PPR_STATIC_` is a second tell observed in
	// some Next 15 canary builds where the static shell has already been
	// materialized at build time.
	pprPattern = regexp.MustCompile(`experimental_ppr\s*=\s*true|__NEXT_PPR_STATIC_`)

	// after() — Next's post-response work API (next/server). "unstable_after"
	// (Next 14.x) survives verbatim in compiled output; the stable "after"
	// (Next 15) is too common a word to match bare, so we also accept a
	// __next_after tell. Validate against a real Next 15 build before relying
	// on this signal — compiled output is the ground truth.
	afterPattern = regexp.MustCompile(`\bunstable_after\b|__next_after__`)
)

// uniqueStrings deduplicates a regex FindAllStringSubmatch result by the
// capture group at `group` (1 = first paren group). Sorted for determinism.
func uniqueStrings(matches [][]string, group int) []string {
	if len(matches) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if len(m) <= group {
			continue
		}

		seen[m[group]] = struct{}{}
	}

	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}

	slices.Sort(out)

	return out
}

// ── Path classification ─────────────────────────────────────────────────────.

// routePathFromCompiled translates a compiled path into the URL route.
// Examples:
//
//	server/app/dashboard/page.js       → /dashboard
//	server/app/api/users/route.js      → /api/users
//	server/pages/index.js              → /
//	server/pages/blog/[slug].js        → /blog/[slug]
//	server/middleware.js               → /_middleware
//	server/proxy.js                    → /_proxy
//	server/app/layout.js               → /_root_layout
func routePathFromCompiled(rel string) string {
	rel = strings.TrimPrefix(rel, serverDirPrefix)

	switch {
	case compiledFileIs(rel, middlewareModuleStem):
		return "/_middleware"
	case compiledFileIs(rel, proxyModuleStem):
		return "/_proxy"
	case strings.HasPrefix(rel, appRouterPrefix):
		return appRouteFromPath(strings.TrimPrefix(rel, appRouterPrefix))
	case strings.HasPrefix(rel, pagesRouterPrefix):
		return pagesRouteFromPath(strings.TrimPrefix(rel, pagesRouterPrefix))
	}

	return ""
}

// appRouteFromPath handles App Router conventions. page.js / route.js /
// layout.js are all nested under directories that name the route segment.
// Route groups like (marketing) are stripped. Intercepting routes
// ((..)) are preserved verbatim — the dispatcher resolves them.
func appRouteFromPath(rel string) string {
	rel = strings.TrimSuffix(rel, filepath.Ext(rel))
	base := filepath.Base(rel)
	dir := filepath.Dir(rel)

	// Special files that don't contribute their filename to the URL.
	switch base {
	case "page", "route":
		// fall through — directory is the URL.
	case "layout":
		if dir == "." {
			return "/_root_layout"
		}

		return "/" + stripRouteGroups(dir) + "/_layout"
	default:
		// Other compiled files (e.g. not-found.js, loading.js) — tag by name.
		return "/" + stripRouteGroups(dir) + "/_" + base
	}

	if dir == "." {
		return "/"
	}

	return "/" + stripRouteGroups(dir)
}

// pagesRouteFromPath handles the older Pages Router. index.js collapses to /,
// other files become their path. API routes under pages/api/ are flagged by
// kindFromCompiled, not here.
func pagesRouteFromPath(rel string) string {
	rel = strings.TrimSuffix(rel, filepath.Ext(rel))
	if rel == "index" {
		return "/"
	}

	if before, ok := strings.CutSuffix(rel, "/index"); ok {
		rel = before
	}

	return "/" + rel
}

// stripRouteGroups removes Next.js route group segments like (marketing)
// from a path. Route groups are directory-only organization; they never
// appear in URLs.
func stripRouteGroups(p string) string {
	parts := strings.Split(p, "/")

	out := parts[:0]
	for _, part := range parts {
		if strings.HasPrefix(part, "(") && strings.HasSuffix(part, ")") {
			continue
		}

		out = append(out, part)
	}

	return strings.Join(out, "/")
}

// kindFromCompiled classifies a compiled path without reading the source.
// The source-based checks (UsesRSC, HasActions) refine Kind later in
// classifyRefs — this function just gets us to a reasonable default.
func kindFromCompiled(rel string) RouteKind {
	rel = strings.TrimPrefix(rel, serverDirPrefix)

	switch {
	case compiledFileIs(rel, middlewareModuleStem):
		return RouteKindMiddleware
	case compiledFileIs(rel, proxyModuleStem):
		return RouteKindProxy
	case compiledFileEndsWith(rel, "/route"), strings.HasPrefix(rel, "pages/api/"):
		return RouteKindAPI
	case compiledFileEndsWith(rel, "/page"):
		return RouteKindPage
	case compiledFileEndsWith(rel, "/layout"):
		return RouteKindLayout
	case strings.HasPrefix(rel, pagesRouterPrefix):
		return RouteKindPage
	}

	return RouteKindUnknown
}

// serverDirPrefix is the leading segment of every dist-relative server
// module path ("server/app/page.js").
const serverDirPrefix = "server/"

// Stems of the root-level request interceptors Next compiles to
// server/<stem>.js (or .mjs).
const (
	middlewareModuleStem = "middleware"
	proxyModuleStem      = "proxy"
)

// compiledFileIs reports whether rel is exactly stem.js or stem.mjs.
func compiledFileIs(rel, stem string) bool {
	return rel == stem+compiledJSExtension || rel == stem+compiledMJSExtension
}

// compiledFileEndsWith reports whether rel ends in suffix.js or suffix.mjs.
func compiledFileEndsWith(rel, suffix string) bool {
	return strings.HasSuffix(rel, suffix+compiledJSExtension) || strings.HasSuffix(rel, suffix+compiledMJSExtension)
}

// classifyRefs refines Kind against the Payload.Routes classification.
// The compiled-path heuristic in kindFromCompiled gets the common cases
// (middleware.js, route.js, page.js); the manifest overrides only for
// edge cases like a custom API route declared outside server/api/.
//
// Intentionally not consulted here:
//   - RouteInfo.MiddlewareRoutes — this is "paths middleware APPLIES TO",
//     not "modules that ARE middleware". Mixing them reclassifies pages.
//   - HasActions — action promotion is confirmed by actions.go against
//     Next's server-reference-manifest, not the path shape alone.
func classifyRefs(refs []ModuleRef, payload *Payload) []ModuleRef {
	apiSet := sliceToSet(payload.Routes.APIRoutes)

	for idx := range refs {
		ref := &refs[idx]
		// File-name heuristics already identified these special modules;
		// don't let a RoutePath coincidence reclassify them.
		if ref.Kind == RouteKindMiddleware || ref.Kind == RouteKindProxy {
			continue
		}

		if _, ok := apiSet[ref.RoutePath]; ok {
			ref.Kind = RouteKindAPI
		}
	}

	return refs
}

func sliceToSet(ss []string) map[string]struct{} {
	out := make(map[string]struct{}, len(ss))
	for _, s := range ss {
		out[s] = struct{}{}
	}

	return out
}

// appBuildManifest is the subset of .next/app-build-manifest.json we consume:
// app-path entry → ordered client chunk list. Keys look like "/page",
// "/layout", "/blog/[id]/page", "/staff/(authed)/dashboard/page".
type appBuildManifest struct {
	Pages map[string][]string `json:"pages"`
}

// buildManifestData is used as a fallback when app-build-manifest.json is absent (e.g. Next.js 16+ standalone).
type buildManifestData struct {
	RootMainFiles []string `json:"rootMainFiles"`
}

type clientRefManifestData struct {
	ClientModules map[string]struct {
		Chunks []any `json:"chunks"`
	} `json:"clientModules"`
}

// attachBootstrapChunks fills ModuleRef.BootstrapChunks for every page ref from
// app-build-manifest.json. classifyRoot is the .next dir (parent of server/).
//
// An absent or unreadable manifest is non-fatal: Next.js 16+ standalone builds
// omit app-build-manifest.json, in which case we synthesize BootstrapChunks
// from build-manifest.json (rootMainFiles) and each route's page_client-reference-manifest.
func attachBootstrapChunks(refs []ModuleRef, classifyRoot string, standaloneDirs ...string) []ModuleRef {
	if applyAppBuildManifest(refs, classifyRoot) {
		return refs
	}

	// Fallback for Next.js 16+ standalone builds lacking app-build-manifest.json.
	var standaloneDir string
	if len(standaloneDirs) > 0 {
		standaloneDir = standaloneDirs[0]
	}

	rootMainFiles := readRootMainFiles(buildManifestCandidates(classifyRoot, standaloneDir))

	for idx := range refs {
		ref := &refs[idx]
		if ref.Kind != RouteKindPage || len(ref.BootstrapChunks) > 0 {
			continue
		}

		chunks := fallbackBootstrapChunks(rootMainFiles, clientManifestCandidates(ref, standaloneDir))
		if len(chunks) > 0 {
			ref.BootstrapChunks = chunks
		}
	}

	return refs
}

// applyAppBuildManifest fills BootstrapChunks for every page ref from
// <classifyRoot>/app-build-manifest.json. It reports false, leaving refs
// untouched, when the manifest is missing, malformed or has no pages.
func applyAppBuildManifest(refs []ModuleRef, classifyRoot string) bool {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(classifyRoot, "app-build-manifest.json")))
	if err != nil {
		return false
	}

	var manifest appBuildManifest

	err = json.Unmarshal(data, &manifest)
	if err != nil || len(manifest.Pages) == 0 {
		return false
	}

	for idx := range refs {
		ref := &refs[idx]
		if ref.Kind != RouteKindPage {
			continue
		}

		ref.BootstrapChunks = bootstrapChunksForRoute(ref.CompiledPath, manifest.Pages)
	}

	return true
}

// buildManifestCandidates lists where build-manifest.json may live, most
// specific first. standaloneDir may be empty.
func buildManifestCandidates(classifyRoot, standaloneDir string) []string {
	candidates := []string{filepath.Join(classifyRoot, "build-manifest.json")}
	if standaloneDir != "" {
		candidates = append(candidates,
			filepath.Join(standaloneDir, nextDefaultDistDirName, "build-manifest.json"),
			filepath.Join(standaloneDir, "build-manifest.json"),
		)
	}

	return candidates
}

// readRootMainFiles returns rootMainFiles from the first candidate
// build-manifest.json that parses and lists at least one file.
func readRootMainFiles(candidates []string) []string {
	for _, candidate := range candidates {
		data, err := os.ReadFile(filepath.Clean(candidate))
		if err != nil {
			continue
		}

		var manifest buildManifestData

		err = json.Unmarshal(data, &manifest)
		if err == nil && len(manifest.RootMainFiles) > 0 {
			return manifest.RootMainFiles
		}
	}

	return nil
}

// clientManifestCandidates lists the client-reference-manifest files that may
// describe ref's client chunks: the already-attached .json first, then the
// .json and .js siblings of the compiled page. Empty without standaloneDir.
func clientManifestCandidates(ref *ModuleRef, standaloneDir string) []string {
	if standaloneDir == "" {
		return nil
	}

	var candidates []string
	if ref.ClientManifestPath != "" {
		candidates = append(candidates, filepath.Join(standaloneDir, ref.ClientManifestPath))
	}

	manifestBase := clientManifestBase(standaloneDir, ref.CompiledPath)

	return append(candidates, manifestBase+".json", manifestBase+compiledJSExtension)
}

// fallbackBootstrapChunks merges rootMainFiles with the JS chunks of the
// first usable client manifest, deduped in first-seen order.
func fallbackBootstrapChunks(rootMainFiles, manifestCandidates []string) []string {
	seen := make(map[string]struct{})

	var chunks []string
	for _, file := range rootMainFiles {
		chunks = appendUnseenString(chunks, seen, file)
	}

	for _, chunk := range firstClientManifestChunks(manifestCandidates) {
		chunks = appendUnseenString(chunks, seen, chunk)
	}

	return chunks
}

// firstClientManifestChunks returns the .js chunks referenced by the first
// candidate that reads and decodes to a manifest with client modules. A .js
// candidate is Next 15's side-effecting form; its JSON payload is extracted.
func firstClientManifestChunks(candidates []string) []string {
	for _, candidate := range candidates {
		data, err := os.ReadFile(filepath.Clean(candidate))
		if err != nil {
			continue
		}

		if strings.HasSuffix(candidate, compiledJSExtension) {
			if extracted, ok := extractRSCManifestJSON(data); ok {
				data = extracted
			}
		}

		var manifest clientRefManifestData

		err = json.Unmarshal(data, &manifest)
		if err == nil && len(manifest.ClientModules) > 0 {
			return clientModuleJSChunks(&manifest)
		}
	}

	return nil
}

// clientModuleJSChunks lists every string .js chunk across the manifest's
// client modules. Modules are visited in sorted key order so the result is
// reproducible (Go map iteration is randomized).
func clientModuleJSChunks(manifest *clientRefManifestData) []string {
	var chunks []string

	for _, moduleID := range slices.Sorted(maps.Keys(manifest.ClientModules)) {
		for _, raw := range manifest.ClientModules[moduleID].Chunks {
			if chunk, ok := raw.(string); ok && strings.HasSuffix(chunk, compiledJSExtension) {
				chunks = append(chunks, chunk)
			}
		}
	}

	return chunks
}

// bootstrapChunksForRoute concatenates, in load order, the chunk lists for the
// route's ancestor layouts (root → leaf) then its own page entry, deduping
// while preserving first-seen order. Absent keys are skipped.
//
// compiledPath is the page's path relative to standaloneDir, e.g.
// "server/app/staff/(authed)/dashboard/page.js". We key off it rather than off
// ModuleRef.RoutePath deliberately: Next's manifest keys preserve route-group
// segments ("(authed)"), parallel-route slots ("@modal") and intercepting
// markers, while the user-facing URL has already dropped them. Deriving the key
// from the URL yields an empty chunk list for every route-grouped page — a page
// that renders but never hydrates. See testdata/fixtures/next15-appdir.
func bootstrapChunksForRoute(compiledPath string, pages map[string][]string) []string {
	pageKey, ok := appManifestKey(compiledPath)
	if !ok {
		return nil // Pages Router or a non-app module: different manifest.
	}

	// Ancestor layouts, root first. Layout chunk entries are keyed by the same
	// app-path prefixes as the page, so walk the page key's own directory
	// prefixes rather than consulting LayoutChain — a production build inlines
	// layouts and emits no server/app/**/layout.js for it to find.
	var keys []string
	for _, prefix := range ancestorPrefixes(pageKey) {
		keys = append(keys, prefix+"/layout")
	}

	keys = append(keys, pageKey)

	seen := map[string]struct{}{}

	var out []string

	for _, k := range keys {
		for _, chunk := range pages[k] { // nil for an absent key → no-op.
			if _, dup := seen[chunk]; dup {
				continue
			}

			seen[chunk] = struct{}{}
			out = append(out, chunk)
		}
	}

	return out
}

// appManifestKey maps a compiled App Router module path to its
// app-build-manifest key: "server/app/page.js" → "/page",
// "server/app/blog/[id]/page.js" → "/blog/[id]/page". Returns ok=false for
// anything outside server/app (Pages Router, middleware, instrumentation).
func appManifestKey(compiledPath string) (string, bool) {
	p := filepath.ToSlash(compiledPath)

	const appDir = "server/" + appRouterPrefix // "server/app/".

	_, after, ok := strings.Cut(p, appDir)
	if !ok {
		return "", false
	}

	rel := after

	rel = strings.TrimSuffix(rel, filepath.Ext(rel))
	if rel == "" {
		return "", false
	}

	return "/" + rel, true
}

// ancestorPrefixes returns the cumulative app-path prefixes whose layouts wrap
// the given page key, root first. "/page" → [""]; "/blog/[id]/page" → ["",
// "/blog", "/blog/[id]"]. Suffixed with "/layout" these become the manifest
// keys "/layout", "/blog/layout", "/blog/[id]/layout".
func ancestorPrefixes(pageKey string) []string {
	prefixes := []string{""} // root layout, key "/layout".

	cut := strings.LastIndex(pageKey, "/")
	if cut < 0 {
		return prefixes
	}

	dir := strings.Trim(pageKey[:cut], "/")
	if dir == "" {
		return prefixes
	}

	var cur strings.Builder
	for seg := range strings.SplitSeq(dir, "/") {
		cur.WriteString("/" + seg)
		prefixes = append(prefixes, cur.String())
	}

	return prefixes
}
