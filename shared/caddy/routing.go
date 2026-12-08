package caddy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
)

// defaultDistDir is Next's build directory when next.config sets no distDir.
const defaultDistDir = ".next"

// staticProbePath stands in for any /_next/static asset when a middleware
// matcher is tested against the hashed-asset prefix.
const staticProbePath = "/_next/static/chunks/nextdeploy-probe.js"

// buildRouting is what the build on disk allows Caddy to answer without Next.
type buildRouting struct {
	// publicFromDisk: nothing in Next's router layer (proxy/middleware,
	// next.config headers, redirects, rewrites, i18n, basePath) can touch a
	// public/ request, so Caddy may serve the file itself.
	publicFromDisk bool
	// staticViaNode: a proxy/middleware matcher covers /_next/static (or
	// might), so Next must see those requests first.
	staticViaNode bool
}

// routesManifest is the part of <distDir>/routes-manifest.json that decides
// whether a request for a public/ file would be changed by Next.
type routesManifest struct {
	BasePath  string             `json:"basePath"`
	Headers   []json.RawMessage  `json:"headers"`
	I18n      json.RawMessage    `json:"i18n"`
	Rewrites  json.RawMessage    `json:"rewrites"`
	Redirects []manifestRedirect `json:"redirects"`
}

// manifestRedirect is one routes-manifest.json redirect; Next marks its own
// (the trailing-slash one) internal.
type manifestRedirect struct {
	Internal bool `json:"internal"`
}

// middlewareMatcher is one compiled matcher of a proxy/middleware function.
type middlewareMatcher struct {
	Regexp string `json:"regexp"`
}

// inspectBuild reads the release's build manifests. Anything it cannot read
// or parse counts against serving from disk: Caddy answering a request Next
// would have refused (a proxy.ts auth check, a next.config header) is a
// security bug, while proxying a file Caddy could have served costs only a
// little speed.
func inspectBuild(appDir, distDir string) buildRouting {
	if distDir == "" {
		distDir = defaultDistDir
	}

	dist := filepath.Join(appDir, distDir)

	matchers, known := middlewareMatchers(dist)

	return buildRouting{
		publicFromDisk: known && matchers == nil && routesManifestEmpty(dist),
		staticViaNode:  !known || anyMatches(matchers, staticProbePath),
	}
}

// routesManifestEmpty reports whether routes-manifest.json has no rule that
// could apply to a public/ file. Next's own internal redirects (the
// trailing-slash one) never do.
func routesManifestEmpty(dist string) bool {
	raw, err := os.ReadFile(filepath.Join(dist, "routes-manifest.json")) // #nosec G304 -- the app's own build output
	if err != nil {
		return false
	}

	var manifest routesManifest

	err = json.Unmarshal(raw, &manifest)
	if err != nil {
		return false
	}

	if manifest.BasePath != "" || len(manifest.Headers) > 0 || !jsonEmpty(manifest.I18n) ||
		!rewritesEmpty(manifest.Rewrites) {
		return false
	}

	for _, redirect := range manifest.Redirects {
		if !redirect.Internal {
			return false
		}
	}

	return true
}

// rewritesEmpty accepts both shapes Next writes: a flat array, or the
// beforeFiles / afterFiles / fallback phases.
func rewritesEmpty(raw json.RawMessage) bool {
	if jsonEmpty(raw) {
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

// jsonEmpty reports whether raw is absent or null.
func jsonEmpty(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// middlewareMatchers collects the matchers of the build's proxy/middleware:
// the edge one from server/middleware-manifest.json and the Node one (Next
// 15.5+ proxy.ts / runtime "nodejs") from server/functions-config-manifest.json.
// matchers is nil when there is none. known is false when a manifest that
// must exist is missing or unreadable. A function without matchers runs for
// every path and gets a catch-all.
func middlewareMatchers(dist string) (matchers []middlewareMatcher, known bool) {
	serverDir := filepath.Join(dist, "server")

	edgeRaw, err := os.ReadFile(filepath.Join(serverDir, "middleware-manifest.json")) // #nosec G304 -- build output
	if err != nil {
		return nil, false
	}

	var edge struct {
		Middleware map[string]struct {
			Matchers []middlewareMatcher `json:"matchers"`
		} `json:"middleware"`
	}

	err = json.Unmarshal(edgeRaw, &edge)
	if err != nil {
		return nil, false
	}

	for _, fn := range edge.Middleware {
		matchers = append(matchers, orCatchAll(fn.Matchers)...)
	}

	// Older Next versions write no functions-config-manifest.json; they have
	// no Node-runtime middleware either.
	nodeRaw, err := os.ReadFile(filepath.Join(serverDir, "functions-config-manifest.json")) // #nosec G304 -- build output
	if os.IsNotExist(err) {
		return matchers, true
	}

	if err != nil {
		return nil, false
	}

	var node struct {
		Functions map[string]struct {
			Matchers []middlewareMatcher `json:"matchers"`
		} `json:"functions"`
	}

	err = json.Unmarshal(nodeRaw, &node)
	if err != nil {
		return nil, false
	}

	if fn, ok := node.Functions["/_middleware"]; ok {
		matchers = append(matchers, orCatchAll(fn.Matchers)...)
	}

	return matchers, true
}

// orCatchAll returns matchers, or a match-everything matcher when there are
// none.
func orCatchAll(matchers []middlewareMatcher) []middlewareMatcher {
	if len(matchers) == 0 {
		return []middlewareMatcher{{Regexp: "^.*$"}}
	}

	return matchers
}

// anyMatches reports whether any matcher matches path. Next compiles
// matchers to JavaScript regular expressions; one Go cannot compile (the
// lookaheads of a negative matcher) counts as matching. has/missing
// conditions are ignored, which errs the same way.
func anyMatches(matchers []middlewareMatcher, path string) bool {
	for _, matcher := range matchers {
		re, err := regexp.Compile(matcher.Regexp)
		if err != nil || re.MatchString(path) {
			return true
		}
	}

	return false
}
