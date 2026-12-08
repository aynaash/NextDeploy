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
}

// loadPrerenderRules reads routes-manifest.json and prerender-manifest.json
// from the dist dir through readWithinRoot. A missing file means no rules.
func loadPrerenderRules(distDir string) *prerenderRules {
	rules := &prerenderRules{
		manifest: routesManifest{Headers: nil, Redirects: nil, Rewrites: nil},
		unknown:  false,
		expire:   map[string]int{},
	}

	routesFile, err := readWithinRoot(distDir, routesManifestName)
	if err == nil {
		rules.unknown = json.Unmarshal(routesFile.body, &rules.manifest) != nil
	} else if !isNotExist(err) {
		rules.unknown = true
	}

	manifestFile, err := readWithinRoot(distDir, prerenderManifestName)
	if err == nil {
		var doc prerenderManifestDoc

		if json.Unmarshal(manifestFile.body, &doc) == nil {
			for route, detail := range doc.Routes {
				expire, convErr := strconv.Atoi(string(detail.InitialExpireSeconds))
				if convErr == nil && expire > 0 {
					rules.expire[route] = expire
				}
			}
		}
	}

	return rules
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
	if reqPath == "/" || strings.HasSuffix(reqPath, ".rsc") {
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
