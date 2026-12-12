package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	// nextCacheOneYearSeconds is Next's CACHE_ONE_YEAR_SECONDS: the s-maxage
	// of a page that never revalidates and the default expireTime.
	nextCacheOneYearSeconds = 31536000
	// nextPrerenderVary is the Vary next start sends with a prerendered page.
	nextPrerenderVary = "rsc, next-router-state-tree, next-router-prefetch, next-router-segment-prefetch"
	// nextCacheTagsHeader is stored in .meta for the cache handler; next start
	// strips it from responses outside minimal mode.
	nextCacheTagsHeader = "X-Next-Cache-Tags"
	// routesManifestName and prerenderManifestName are next build outputs.
	routesManifestName    = "routes-manifest.json"
	prerenderManifestName = "prerender-manifest.json"
	// nextPartiallyStatic is prerender-manifest's renderingMode for a PPR /
	// cacheComponents route (RenderingMode.PARTIALLY_STATIC in Next's
	// build/rendering-mode.ts): its prerendered HTML is only the static
	// shell, and next start resumes the dynamic holes into it per request.
	nextPartiallyStatic = "PARTIALLY_STATIC"
)

// prerenderMeta is the part of a route's .meta file next build wrote next to
// its HTML: the status and headers next start answers with.
type prerenderMeta struct {
	Status  int                        `json:"status"`
	Headers map[string]json.RawMessage `json:"headers"`
}

// header returns the .meta headers as an http.Header. A value is a string or
// a list of strings; anything else is dropped.
func (m *prerenderMeta) header() http.Header {
	out := make(http.Header, len(m.Headers))

	for key, raw := range m.Headers {
		if strings.EqualFold(key, nextCacheTagsHeader) {
			continue
		}

		var single string
		if json.Unmarshal(raw, &single) == nil {
			out.Add(key, single)

			continue
		}

		var list []string
		if json.Unmarshal(raw, &list) == nil {
			for _, value := range list {
				out.Add(key, value)
			}
		}
	}

	return out
}

// routesManifestHeader is one key/value of a headers() rule.
type routesManifestHeader struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// routesManifestRule is one headers/redirects/rewrites entry of
// routes-manifest.json.
type routesManifestRule struct {
	Regex    string                 `json:"regex"`
	Internal bool                   `json:"internal"`
	Has      []json.RawMessage      `json:"has"`
	Missing  []json.RawMessage      `json:"missing"`
	Headers  []routesManifestHeader `json:"headers"`
}

// prerenderManifestRoute is the part of a prerender-manifest.json route
// entry the sidecar reads.
type prerenderManifestRoute struct {
	InitialExpireSeconds json.RawMessage `json:"initialExpireSeconds"`
	RenderingMode        string          `json:"renderingMode"`
	// ExperimentalPPR is the deprecated spelling of renderingMode that Next
	// still writes next to it.
	ExperimentalPPR bool `json:"experimentalPPR"`
}

// shellOnly reports whether the route's prerendered HTML and RSC payload are
// a PPR / cacheComponents static shell rather than the whole page. The
// Cloudflare fast path leaves the same routes to Next (nextcompile's
// prerenderRoute.servedWhole).
func (r prerenderManifestRoute) shellOnly() bool {
	return r.RenderingMode == nextPartiallyStatic || r.ExperimentalPPR
}

// prerenderManifestDoc is the part of prerender-manifest.json read here.
type prerenderManifestDoc struct {
	Routes map[string]prerenderManifestRoute `json:"routes"`
}

// routesManifest is the part of routes-manifest.json the sidecar evaluates.
type routesManifest struct {
	Headers   []routesManifestRule `json:"headers"`
	Redirects []routesManifestRule `json:"redirects"`
	Rewrites  json.RawMessage      `json:"rewrites"`
	// OnMatchHeaders are headers next start adds once a route matched. With
	// a deploymentId, Next puts x-nextjs-deployment-id here for requests
	// carrying "rsc: 1" (lib/load-custom-routes.ts); the RSC payload then
	// leaves the deployment id out and the client reads the header.
	OnMatchHeaders []routesManifestRule `json:"onMatchHeaders"`
}

// beforeFilesRewrites are the rewrites that run before a prerendered page
// is matched. A plain array is afterFiles only.
func (m *routesManifest) beforeFilesRewrites() []routesManifestRule {
	var grouped struct {
		BeforeFiles []routesManifestRule `json:"beforeFiles"`
	}

	if len(m.Rewrites) == 0 || m.Rewrites[0] != '{' || json.Unmarshal(m.Rewrites, &grouped) != nil {
		return nil
	}

	return grouped.BeforeFiles
}

// prerenderRules decides, per prerendered route, which next.config headers
// the sidecar adds and whether Node must answer instead.
type prerenderRules struct {
	manifest routesManifest
	// unknown is set when routes-manifest.json exists but cannot be read:
	// no route is safe to serve without Node.
	unknown bool
	// expire is prerender-manifest's initialExpireSeconds per route.
	expire map[string]int
	// shells are the prerender-manifest routes whose prerender is only a
	// PPR static shell: only Node can fill in their dynamic holes.
	shells map[string]bool
	// manifestUnknown is set when prerender-manifest.json exists but cannot
	// be read, so no route can be told apart from a shell.
	manifestUnknown bool
}

// loadPrerenderRules reads routes-manifest.json and prerender-manifest.json
// from the dist dir through readWithinRoot. A missing file means no rules.
func loadPrerenderRules(distDir string) *prerenderRules {
	rules := &prerenderRules{
		manifest:        routesManifest{Headers: nil, Redirects: nil, Rewrites: nil, OnMatchHeaders: nil},
		unknown:         false,
		expire:          map[string]int{},
		shells:          map[string]bool{},
		manifestUnknown: false,
	}

	routesFile, err := readWithinRoot(distDir, routesManifestName)
	if err == nil {
		rules.unknown = json.Unmarshal(routesFile.body, &rules.manifest) != nil
	} else if !isNotExist(err) {
		rules.unknown = true
	}

	rules.loadPrerenderManifest(distDir)

	return rules
}

// loadPrerenderManifest records each route's expire time and whether it is
// a PPR shell. A missing manifest means no shells; one that exists but
// cannot be read marks every route as possibly a shell.
func (r *prerenderRules) loadPrerenderManifest(distDir string) {
	manifestFile, err := readWithinRoot(distDir, prerenderManifestName)
	if err != nil {
		r.manifestUnknown = !isNotExist(err)

		return
	}

	var doc prerenderManifestDoc

	if json.Unmarshal(manifestFile.body, &doc) != nil {
		r.manifestUnknown = true

		return
	}

	for route, detail := range doc.Routes {
		if detail.shellOnly() {
			r.shells[route] = true
		}

		expire, convErr := strconv.Atoi(string(detail.InitialExpireSeconds))
		if convErr == nil && expire > 0 {
			r.expire[route] = expire
		}
	}
}

// servedWhole reports whether route's prerender is the whole page Next
// would answer with, as opposed to a PPR shell (or unknown).
func (r *prerenderRules) servedWhole(route string) bool {
	return !r.manifestUnknown && !r.shells[route]
}

// headersFor returns the next.config headers for requestPath, and ok=false
// when a rule may apply that the sidecar cannot evaluate exactly (has/missing
// conditions, a regex Go cannot compile, a value with :param substitution),
// or a redirect or beforeFiles rewrite matches: Node must answer then.
func (r *prerenderRules) headersFor(requestPath string) (http.Header, bool) {
	if r.unknown || r.routingRuleMatches(requestPath) {
		return nil, false
	}

	out := make(http.Header)

	for i := range r.manifest.Headers {
		rule := &r.manifest.Headers[i]

		matches, exact := rule.matches(requestPath)
		if !matches {
			continue
		}

		if !exact || rule.hasParamReference() {
			return nil, false
		}

		for _, header := range rule.Headers {
			out.Set(header.Key, header.Value)
		}
	}

	return out, true
}

// rscHeadersFor returns the onMatchHeaders next start adds to an RSC
// request ("rsc: 1") for requestPath, and ok=false when a matching rule has
// a condition other than that header or a :param value: Node must answer
// the RSC request then.
func (r *prerenderRules) rscHeadersFor(requestPath string) (http.Header, bool) {
	out := make(http.Header)

	for i := range r.manifest.OnMatchHeaders {
		rule := &r.manifest.OnMatchHeaders[i]

		compiled, err := regexp.Compile(rule.Regex)
		if err != nil {
			return nil, false
		}

		if !compiled.MatchString(requestPath) {
			continue
		}

		if !rule.onlyNeedsRSCHeader() || rule.hasParamReference() {
			return nil, false
		}

		for _, header := range rule.Headers {
			out.Set(header.Key, header.Value)
		}
	}

	return out, true
}

// routesManifestCondition is one has/missing entry of a routes-manifest rule.
type routesManifestCondition struct {
	Type  string `json:"type"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

// onlyNeedsRSCHeader reports whether the rule's only condition is the
// "rsc: 1" request header, which every RSC request the sidecar serves has.
func (rule *routesManifestRule) onlyNeedsRSCHeader() bool {
	if len(rule.Missing) != 0 || len(rule.Has) != 1 {
		return false
	}

	var condition routesManifestCondition

	if json.Unmarshal(rule.Has[0], &condition) != nil {
		return false
	}

	return condition.Type == routeConditionHeader &&
		strings.EqualFold(condition.Key, nextRSCHeader) &&
		condition.Value == "1"
}

// routingRuleMatches reports whether a user redirect or beforeFiles rewrite
// may apply to requestPath. Next's own internal redirects (the trailing
// slash one) are handled by canonicalPrerenderPath instead.
func (r *prerenderRules) routingRuleMatches(requestPath string) bool {
	rules := append(append([]routesManifestRule(nil), r.manifest.Redirects...), r.manifest.beforeFilesRewrites()...)

	for i := range rules {
		if rules[i].Internal {
			continue
		}

		matches, _ := rules[i].matches(requestPath)
		if matches {
			return true
		}
	}

	return false
}

// matches reports whether the rule may apply to requestPath. exact is false
// when it can only be assumed (conditions or an uncompilable regex), in
// which case matches is true.
func (rule *routesManifestRule) matches(requestPath string) (matches, exact bool) {
	compiled, err := regexp.Compile(rule.Regex)
	if err != nil {
		return true, false
	}

	if !compiled.MatchString(requestPath) {
		return false, true
	}

	return true, len(rule.Has) == 0 && len(rule.Missing) == 0
}

// nextParamReference is a :name token Next substitutes into header keys and
// values from the source's named parameters.
var nextParamReference = regexp.MustCompile(`:[A-Za-z_]\w*`)

// hasParamReference reports whether any header key or value may carry a
// :param substitution the sidecar does not perform.
func (rule *routesManifestRule) hasParamReference() bool {
	for _, header := range rule.Headers {
		if nextParamReference.MatchString(header.Key) || nextParamReference.MatchString(header.Value) {
			return true
		}
	}

	return false
}

// prerenderCacheControl is next start's Cache-Control for a prerendered page
// (getCacheControlHeader): one year for a page that never revalidates,
// otherwise s-maxage=revalidate plus stale-while-revalidate up to expire.
func prerenderCacheControl(revalidateSeconds, expireSeconds int) string {
	if expireSeconds <= 0 {
		expireSeconds = nextCacheOneYearSeconds
	}

	if revalidateSeconds <= 0 {
		return "s-maxage=" + strconv.Itoa(nextCacheOneYearSeconds)
	}

	value := "s-maxage=" + strconv.Itoa(revalidateSeconds)
	if revalidateSeconds < expireSeconds {
		value += ", stale-while-revalidate=" + strconv.Itoa(expireSeconds-revalidateSeconds)
	}

	return value
}

// readPrerenderMeta reads root/relative.meta; a missing file is a plain 200
// with no stored headers.
func readPrerenderMeta(root, relative string) (prerenderMeta, error) {
	meta := prerenderMeta{Status: 0, Headers: nil}

	file, err := readWithinRoot(root, relative+".meta")
	if err != nil {
		if isNotExist(err) {
			return meta, nil
		}

		return meta, err
	}

	err = json.Unmarshal(file.body, &meta)
	if err != nil {
		return meta, fmt.Errorf("parse %s.meta: %w", relative, err)
	}

	return meta, nil
}

// canonicalPrerenderPath reports whether reqPath is the spelling Next serves
// rather than redirects: with trailingSlash, "/about/"; without, "/about".
func (s *SidecarHandler) canonicalPrerenderPath(reqPath string) bool {
	if reqPath == "/" {
		return true
	}

	if s.meta.TrailingSlash {
		return strings.HasSuffix(reqPath, "/") || filepath.Ext(reqPath) != ""
	}

	return !strings.HasSuffix(reqPath, "/")
}

// isNotExist reports whether err, however wrapped, is a missing file.
func isNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}
