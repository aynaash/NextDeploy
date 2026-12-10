package daemon

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The request headers and query parameter Next's app router uses for a
// client-side navigation (client/components/app-router-headers.ts).
const (
	nextRSCHeader                   = "Rsc"
	nextRouterPrefetchHeader        = "Next-Router-Prefetch"
	nextRouterSegmentPrefetchHeader = "Next-Router-Segment-Prefetch"
	nextRouterStateTreeHeader       = "Next-Router-State-Tree"
	nextURLHeader                   = "Next-Url"
	// nextRSCUnionQuery is the cache-busting search parameter the client adds
	// to every RSC fetch: a hash of the four headers above.
	nextRSCUnionQuery = "_rsc"
	// nextPreludeMetadataHeader is an HTML-only marker next start drops from
	// a cached RSC response.
	nextPreludeMetadataHeader = "X-Next-Prelude-Metadata"

	// nextCacheBustingDigestBytes is how much of the SHA-256 the _rsc value
	// keeps (shared/lib/router/utils/cache-busting-search-param.ts).
	nextCacheBustingDigestBytes = 12
	// nextLegacyCacheBustingLength is the length of the legacy djb2 _rsc
	// value that clients without crypto.subtle send.
	nextLegacyCacheBustingLength = 5
	// djb2Seed is the starting value of Next's djb2Hash (shared/lib/hash.ts).
	djb2Seed = 5381
	// djb2Shift is djb2's hash<<5 + hash step.
	djb2Shift = 5
	// base36 is the radix of the legacy _rsc value (Number#toString(36)).
	base36 = 36
	// routeConditionHeader is the has/missing type that tests a request
	// header, in routes-manifest rules and middleware matchers alike.
	routeConditionHeader = "header"
	// asciiMax is the highest byte that means the same character to Node's
	// latin1 header decoding and to Go.
	asciiMax = 0x7f
)

// rscRequestKey is what decides whether a prerendered .rsc payload is the
// answer next start would give to an RSC request.
type rscRequestKey struct {
	// prefetch is set for a router prefetch (Next-Router-Prefetch or
	// Next-Router-Segment-Prefetch). Those are answered from segment data or
	// a prefetch payload, never from the full .rsc, so Node answers.
	prefetch bool
	// keyMatches is set when the _rsc parameter is the hash next start
	// expects for the request's headers. With validateRSCRequestHeaders on
	// (the default) next start redirects any other value with a 307, so only
	// a matching request may be answered from the cache.
	keyMatches bool
	// otherQuery is set when the query holds anything besides _rsc.
	otherQuery bool
}

// classifyRSCRequest reads the router headers and the _rsc parameter of an
// RSC request.
//
// next start answers a navigation to a fully static (non-PPR) app page with
// the prerendered .rsc whatever the Next-Router-State-Tree or Next-Url say
// (build/templates/app-page-runtime.ts serves cachedData.rscData), so those
// two headers only have to agree with _rsc. Interception routes, the one
// place Next-Url changes the page, are beforeFiles rewrites with a has
// condition: prerenderRules already leaves those routes to Node.
func classifyRSCRequest(req *http.Request) rscRequestKey {
	key := rscRequestKey{prefetch: false, keyMatches: false, otherQuery: false}

	if len(req.Header.Values(nextRouterPrefetchHeader)) > 0 ||
		len(req.Header.Values(nextRouterSegmentPrefetchHeader)) > 0 {
		key.prefetch = true

		return key
	}

	value, onlyRSC, present := rscUnionQueryValue(req.URL.RawQuery)
	if !onlyRSC {
		key.otherQuery = true

		return key
	}

	if !present {
		return key
	}

	expected, legacy, ok := expectedRSCUnionQuery(req.Header)
	key.keyMatches = ok && (value == expected || value == legacy)

	return key
}

// rscUnionQueryValue returns the decoded _rsc value of rawQuery. onlyRSC is
// false when the query has any other parameter or more than one _rsc;
// present is false when there is no _rsc at all.
func rscUnionQueryValue(rawQuery string) (value string, onlyRSC, present bool) {
	var pairs []string

	for pair := range strings.SplitSeq(rawQuery, "&") {
		if pair != "" {
			pairs = append(pairs, pair)
		}
	}

	if len(pairs) == 0 {
		return "", true, false
	}

	if len(pairs) > 1 {
		return "", false, false
	}

	name, raw, _ := strings.Cut(pairs[0], "=")
	if name != nextRSCUnionQuery {
		return "", false, false
	}

	decoded, err := url.QueryUnescape(raw)
	if err != nil {
		return "", false, false
	}

	return decoded, true, true
}

// expectedRSCUnionQuery is next start's computeCacheBustingSearchParam and
// computeLegacyCacheBustingSearchParam for a non-prefetch request: both are
// "" when neither Next-Router-State-Tree nor Next-Url is sent. ok is false
// when a header is repeated or not ASCII, where Node's view of the value
// (joined, latin1-decoded) could differ from Go's.
func expectedRSCUnionQuery(header http.Header) (current, legacy string, ok bool) {
	stateTree, stateOK := singleASCIIHeader(header, nextRouterStateTreeHeader)
	nextURL, urlOK := singleASCIIHeader(header, nextURLHeader)

	if !stateOK || !urlOK {
		return "", "", false
	}

	if stateTree == nil && nextURL == nil {
		return "", "", true
	}

	// Prefetch and segment prefetch are absent here, which Next spells "0".
	input := strings.Join([]string{"0", "0", orZero(stateTree), orZero(nextURL)}, ",")

	digest := sha256.Sum256([]byte(input))
	current = base64.RawURLEncoding.EncodeToString(digest[:nextCacheBustingDigestBytes])

	legacy = strconv.FormatUint(uint64(djb2Hash(input)), base36)
	if len(legacy) > nextLegacyCacheBustingLength {
		legacy = legacy[:nextLegacyCacheBustingLength]
	}

	return current, legacy, true
}

// singleASCIIHeader returns the header's only value (nil when absent) and
// false when it is repeated or holds a non-ASCII byte.
func singleASCIIHeader(header http.Header, name string) (*string, bool) {
	values := header.Values(name)

	switch len(values) {
	case 0:
		return nil, true
	case 1:
	default:
		return nil, false
	}

	for i := range len(values[0]) {
		if values[0][i] > asciiMax {
			return nil, false
		}
	}

	return &values[0], true
}

// orZero is Next's normalizeCacheBustingInput: an absent header is "0".
func orZero(value *string) string {
	if value == nil {
		return "0"
	}

	return *value
}

// djb2Hash is Next's 32-bit djb2 (shared/lib/hash.ts) over an ASCII string,
// where charCodeAt is the byte.
func djb2Hash(input string) uint32 {
	hash := uint32(djb2Seed)
	for i := range len(input) {
		hash = (hash << djb2Shift) + hash + uint32(input[i])
	}

	return hash
}
