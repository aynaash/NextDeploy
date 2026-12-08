package nextcompile

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Next compiles every middleware/proxy matcher at build time: the source
// ("/dashboard/:path*", "/((?!api|_next/static).*)") goes through
// path-to-regexp with basePath, the i18n locale segment and the
// /_next/data prefix folded in, and the resulting regexp is what Next's
// server tests against the full request pathname. Reading that regexp
// instead of re-parsing the source keeps the Worker's matching identical to
// Next's, basePath and i18n included.
//
// Node-runtime middleware and proxy.ts land in
// server/functions-config-manifest.json under "/_middleware"; edge
// middleware lands in server/middleware-manifest.json under "/".

// compiledMatcherJSON is one matcher as Next writes it in either manifest.
type compiledMatcherJSON struct {
	Regexp         string                  `json:"regexp"`
	OriginalSource string                  `json:"originalSource"`
	Has            []compiledConditionJSON `json:"has"`
	Missing        []compiledConditionJSON `json:"missing"`
}

type compiledConditionJSON struct {
	Type  string `json:"type"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

type functionsConfigManifest struct {
	Functions map[string]struct {
		Matchers []compiledMatcherJSON `json:"matchers"`
	} `json:"functions"`
}

type edgeMiddlewareManifest struct {
	Middleware map[string]struct {
		Matchers []compiledMatcherJSON `json:"matchers"`
	} `json:"middleware"`
}

// DetectCompiledMatchers returns the matchers Next compiled for the app's
// middleware or proxy, or nil when the build has none (or the manifests are
// missing or malformed, in which case the source-parsed matchers stay).
func DetectCompiledMatchers(standaloneDir, distDir string) []ManifestMiddleMat {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	server := filepath.Join(standaloneDir, distDir, "server")

	var functions functionsConfigManifest
	if readBuildJSON(filepath.Join(server, "functions-config-manifest.json"), &functions) {
		if fn, ok := functions.Functions["/_middleware"]; ok && len(fn.Matchers) > 0 {
			return convertCompiledMatchers(fn.Matchers)
		}
	}

	var edge edgeMiddlewareManifest
	if readBuildJSON(filepath.Join(server, "middleware-manifest.json"), &edge) {
		if mw, ok := edge.Middleware["/"]; ok && len(mw.Matchers) > 0 {
			return convertCompiledMatchers(mw.Matchers)
		}
	}

	return nil
}

// readBuildJSON decodes one of the build's own manifests into out, reporting
// whether it could.
func readBuildJSON(path string, out any) bool {
	data, err := os.ReadFile(path) // #nosec G304 -- the build's own output
	if err != nil {
		return false
	}

	return json.Unmarshal(data, out) == nil
}

func convertCompiledMatchers(matchers []compiledMatcherJSON) []ManifestMiddleMat {
	out := make([]ManifestMiddleMat, 0, len(matchers))
	for i := range matchers {
		matcher := &matchers[i]
		out = append(out, ManifestMiddleMat{
			Pathname: matcher.OriginalSource,
			Pattern:  matcher.Regexp,
			Has:      convertCompiledConditions(matcher.Has),
			Missing:  convertCompiledConditions(matcher.Missing),
		})
	}

	return out
}

func convertCompiledConditions(conditions []compiledConditionJSON) []ManifestMiddleCond {
	if len(conditions) == 0 {
		return nil
	}

	out := make([]ManifestMiddleCond, 0, len(conditions))
	for _, c := range conditions {
		out = append(out, ManifestMiddleCond(c))
	}

	return out
}

// applyCompiledMatchers swaps Next's compiled matchers in for the
// source-parsed ones on whichever interceptor the app declares. Next builds
// one interceptor per app, so the same list serves middleware or proxy.
func applyCompiledMatchers(manifest *Manifest, compiled []ManifestMiddleMat) {
	if manifest == nil || len(compiled) == 0 {
		return
	}

	if manifest.Middleware != nil {
		manifest.Middleware.Matchers = compiled
	}

	if manifest.Proxy != nil {
		manifest.Proxy.Matchers = compiled
	}
}

// HasEdgeMiddleware reports whether the build compiled an Edge-runtime
// middleware: server/middleware-manifest.json lists one. Its middleware.js
// only registers itself on self._ENTRIES for Next's edge sandbox and exports
// nothing the legacy engine can call. A manifest that is present but
// unreadable counts as listing one, so the caller fails closed. Node-runtime
// middleware and proxy.ts are listed in functions-config-manifest.json
// instead, with an empty edge manifest beside it.
func HasEdgeMiddleware(standaloneDir, distDir string) bool {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	path := filepath.Join(standaloneDir, distDir, "server", "middleware-manifest.json")

	_, err := os.Stat(path)
	if err != nil {
		return false
	}

	var edge edgeMiddlewareManifest
	if !readBuildJSON(path, &edge) {
		return true
	}

	return len(edge.Middleware) > 0
}
