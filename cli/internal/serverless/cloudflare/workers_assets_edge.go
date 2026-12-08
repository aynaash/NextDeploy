package cloudflare

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	"github.com/aynaash/nextdeploy/v2/shared/nextcompile"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// Workers Static Assets serves a matching file BEFORE the Worker runs: no
// edge guard, no middleware / proxy, no next.config headers / redirects, no
// Next. So in static_assets.mode workers_assets only files that every one of
// those layers would hand back unchanged may go there:
//
//   - _next/static/**: content-hashed build output. The Worker already
//     serves it from R2 before the guard's rules (/_next/* is always public)
//     and before middleware, so the edge answers it exactly as the Worker would.
//   - public/ files, only when the app has no middleware / proxy and no
//     next.config headers / redirects / rewrites / i18n / trailingSlash (Next
//     runs those before it looks at public/), and, under
//     cloudflare.protection, only files on the guard's publicPaths.
//
// Never page output (prerendered .html / .rsc / .segments), the ISR tag map
// or anything under _nextdeploy/: the Worker reads those from R2 behind the
// guard and Next. A miss at the edge (an old build's chunk, a file kept
// back) falls through to the Worker, which serves it from R2.

// workersAssetsMaxFileBytes is Workers Static Assets' per-file limit. A
// bigger file stays on R2 behind the Worker instead of failing the upload.
const workersAssetsMaxFileBytes = 25 << 20

// edgeAssetPolicy is what decides which packaged assets may be served by
// Workers Static Assets ahead of the Worker.
type edgeAssetPolicy struct {
	// basePath is next.config basePath: the edge path of key k is basePath/k.
	basePath string
	// publicFiles are the app's public/ files (their keys), from the build.
	publicFiles map[string]struct{}
	// publicAtEdge is false when anything in front of Next's public-file
	// lookup could act on the request (middleware / proxy, routing rules).
	publicAtEdge bool
	// guarded is true under cloudflare.protection; then a public file goes to
	// the edge only if guardPublic matches it.
	guarded     bool
	guardPublic []string
}

// newEdgeAssetPolicy derives the policy from the build metadata and the
// resolved protection public paths. A nil meta keeps every public file in
// the Worker.
func newEdgeAssetPolicy(meta *nextcore.NextCorePayload, guardPublic []string, guarded bool) edgeAssetPolicy {
	policy := edgeAssetPolicy{
		basePath:     "",
		publicFiles:  map[string]struct{}{},
		publicAtEdge: false,
		guarded:      guarded,
		guardPublic:  guardPublic,
	}

	if meta == nil {
		return policy
	}

	policy.basePath = strings.TrimRight(meta.BasePath, "/")
	policy.publicAtEdge = publicFilesMayBypassWorker(meta)

	if meta.StaticAssets != nil {
		for i := range meta.StaticAssets.PublicDir {
			key := strings.TrimLeft(meta.StaticAssets.PublicDir[i].PublicPath, "/")
			if key != "" {
				policy.publicFiles[key] = struct{}{}
			}
		}
	}

	return policy
}

// publicFilesMayBypassWorker reports whether Next would serve a public/ file
// without anything running first: no middleware / proxy (Next runs it before
// the filesystem), no i18n or trailingSlash handling, and a routes manifest
// with no headers, no redirects of the app's own and no rewrites. A missing
// or unreadable routes manifest counts as rules present.
//
// The build output decides first (nextcompile.RouterLayerEmpty, the same
// verdict as the nextserver fast paths): middleware-manifest.json and
// functions-config-manifest.json list a middleware / proxy whatever its file
// is called (middleware.tsx, a custom pageExtension), which the source scan
// in meta.Middleware / meta.Proxy can miss.
func publicFilesMayBypassWorker(meta *nextcore.NextCorePayload) bool {
	if meta.Middleware != nil || meta.Proxy != nil || meta.I18n != nil || meta.TrailingSlash {
		return false
	}

	if !nextcompile.RouterLayerEmptyOnDisk(buildDistDir(meta)) {
		return false
	}

	if meta.NextBuildMetadata.RoutesManifest == nil {
		return false
	}

	raw, err := json.Marshal(meta.NextBuildMetadata.RoutesManifest)
	if err != nil {
		return false
	}

	return routesManifestRuleFree(raw)
}

// defaultDistDir is Next's build output dir when next.config sets none.
const defaultDistDir = ".next"

// buildDistDir is the app's `next build` output dir (next.config distDir,
// ".next" by default), relative to the project dir the CLI runs in.
func buildDistDir(meta *nextcore.NextCorePayload) string {
	if meta.DistDir != "" {
		return meta.DistDir
	}

	return defaultDistDir
}

// routesManifestRedirectEntry is one routes-manifest redirect; Internal marks
// Next's own trailing-slash redirect.
type routesManifestRedirectEntry struct {
	Internal bool `json:"internal"`
}

// routesManifestRuleFree reports whether a routes-manifest.json declares no
// headers, no redirects other than Next's internal trailing-slash one, no
// rewrites in any phase and no i18n.
func routesManifestRuleFree(raw []byte) bool {
	var rules struct {
		Headers   []json.RawMessage             `json:"headers"`
		Redirects []routesManifestRedirectEntry `json:"redirects"`
		Rewrites  json.RawMessage               `json:"rewrites"`
		I18n      json.RawMessage               `json:"i18n"`
	}

	err := json.Unmarshal(raw, &rules)
	if err != nil || len(rules.Headers) > 0 || !rawJSONAbsent(rules.I18n) {
		return false
	}

	for _, redirect := range rules.Redirects {
		if !redirect.Internal {
			return false
		}
	}

	return rewritesRuleFree(rules.Rewrites)
}

// rewritesRuleFree reports whether routes-manifest rewrites hold no rule, in
// either shape Next writes: a flat array or beforeFiles/afterFiles/fallback.
func rewritesRuleFree(raw json.RawMessage) bool {
	if rawJSONAbsent(raw) {
		return true
	}

	var flat []json.RawMessage
	if json.Unmarshal(raw, &flat) == nil {
		return len(flat) == 0
	}

	var phased map[string][]json.RawMessage
	if json.Unmarshal(raw, &phased) != nil {
		return false
	}

	for _, phase := range phased {
		if len(phase) > 0 {
			return false
		}
	}

	return true
}

// rawJSONAbsent reports whether a raw JSON field is missing or null.
func rawJSONAbsent(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// edgeAssets returns the assets to upload to Workers Static Assets, re-keyed
// to the path they are served at (basePath + "/" + key). keyCount guards
// against a public file sharing its key with page output: such a key never
// goes to the edge.
func (policy edgeAssetPolicy) edgeAssets(assets []packaging.S3Asset) []packaging.S3Asset {
	keyCount := make(map[string]int, len(assets))
	for _, asset := range assets {
		keyCount[strings.TrimLeft(asset.S3Key, "/")]++
	}

	out := make([]packaging.S3Asset, 0, len(assets))

	for _, asset := range assets {
		key := strings.TrimLeft(asset.S3Key, "/")
		if keyCount[key] != 1 || !policy.allows(asset, key) || assetTooLargeForEdge(asset.LocalPath) {
			continue
		}

		edge := asset
		edge.S3Key = strings.TrimLeft(policy.basePath+"/"+key, "/")
		out = append(out, edge)
	}

	return out
}

// allows reports whether one packaged asset may be served ahead of the Worker.
func (policy edgeAssetPolicy) allows(asset packaging.S3Asset, key string) bool {
	if !edgeSafeKey(key) {
		return false
	}

	if strings.HasPrefix(key, immutableKeyPrefix) {
		return true
	}

	return policy.allowsPublicFile(asset, key)
}

// allowsPublicFile reports whether key is a public/ file the edge may serve.
// It must be listed as a public file by the build AND come from public/ on
// disk, must not look like page output, and must not be guarded.
func (policy edgeAssetPolicy) allowsPublicFile(asset packaging.S3Asset, key string) bool {
	if !policy.publicAtEdge {
		return false
	}

	if _, listed := policy.publicFiles[key]; !listed {
		return false
	}

	if !strings.HasSuffix(filepath.ToSlash(asset.LocalPath), "/public/"+key) || looksLikePageOutput(key) {
		return false
	}

	if !policy.guarded {
		return true
	}

	route := "/" + key

	return guardPathPublic(route, policy.guardPublic) ||
		(policy.basePath != "" && guardPathPublic(policy.basePath+route, policy.guardPublic))
}

// edgeSafeKey accepts only keys whose URL path is spelled one way: plain
// URL-safe characters, no empty, "." or ".." segments, nothing internal to
// NextDeploy, no Next route namespace other than _next/static, and no
// dotfile Next would hide.
func edgeSafeKey(key string) bool {
	return edgeSafeNamespace(key) && edgeSafeSpelling(key) && !isDotfileKey(key)
}

// isDotfileKey reports whether Next's send hides key: its last segment is
// longer than one character and starts with "." ("/.env", "/a/.htaccess"
// answer 404; "/.well-known/x" is served). serve.mjs isServableKey applies
// the same rule in the Worker.
func isDotfileKey(key string) bool {
	name := path.Base(key)

	return len(name) > 1 && strings.HasPrefix(name, ".")
}

// edgeSafeNamespace rejects NextDeploy's internal keys and Next's route
// namespaces (/_next/data, /_next/image, ...) other than _next/static.
func edgeSafeNamespace(key string) bool {
	if key == "" || key == isrTagMapKey || strings.HasPrefix(key, "_nextdeploy/") {
		return false
	}

	return !strings.HasPrefix(key, "_next/") || strings.HasPrefix(key, immutableKeyPrefix)
}

// edgeSafeSpelling rejects empty, "." and ".." segments and any character a
// URL would have to percent-encode.
func edgeSafeSpelling(key string) bool {
	for segment := range strings.SplitSeq(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}

	for _, char := range key {
		if !urlSafeKeyChar(char) {
			return false
		}
	}

	return true
}

// urlSafeKeyChar reports whether char needs no percent-encoding in a path.
func urlSafeKeyChar(char rune) bool {
	switch {
	case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9':
		return true
	default:
		return strings.ContainsRune("-._~/@+", char)
	}
}

// looksLikePageOutput reports whether key has the shape of prerendered page
// output or its sidecars. Such a public/ file is still served, by the Worker.
func looksLikePageOutput(key string) bool {
	if strings.Contains(key, ".segments/") {
		return true
	}

	switch strings.ToLower(path.Ext(key)) {
	case ".html", ".htm", ".rsc", ".json", ".meta", ".body", ".prefetch":
		return true
	default:
		return false
	}
}

// assetTooLargeForEdge reports whether the file is over the Workers Static
// Assets limit, or cannot be stat'd (the R2 upload reports that).
func assetTooLargeForEdge(localPath string) bool {
	info, err := os.Stat(localPath)

	return err != nil || info.Size() > workersAssetsMaxFileBytes
}

// guardPathPublic mirrors guard.mjs pathMatches over publicPaths: a pattern
// equal to the path, "<p>/*" matching "<p>" itself, or a glob where "*"
// matches any run of characters (slashes included).
func guardPathPublic(route string, patterns []string) bool {
	for _, pattern := range patterns {
		if pattern == route || (strings.HasSuffix(pattern, "/*") && route == strings.TrimSuffix(pattern, "/*")) {
			return true
		}

		if guardGlobMatch(route, pattern) {
			return true
		}
	}

	return false
}

// guardGlobMatch is guard.mjs globMatch: "*" is any run of characters,
// everything else is literal.
func guardGlobMatch(subject, pattern string) bool {
	patternIdx, subjectIdx, star, mark := 0, 0, -1, 0

	for subjectIdx < len(subject) {
		switch {
		case patternIdx < len(pattern) && pattern[patternIdx] == '*':
			star = patternIdx
			patternIdx++
			mark = subjectIdx
		case patternIdx < len(pattern) && pattern[patternIdx] == subject[subjectIdx]:
			patternIdx++
			subjectIdx++
		case star != -1:
			patternIdx = star + 1
			mark++
			subjectIdx = mark
		default:
			return false
		}
	}

	for patternIdx < len(pattern) && pattern[patternIdx] == '*' {
		patternIdx++
	}

	return patternIdx == len(pattern)
}
