package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxRouteBody = 32 << 20

	// sidecarRevalidationTimeout bounds one background ISR refresh, retries
	// included.
	sidecarRevalidationTimeout = 30 * time.Second
	// sidecarRevalidationAttempts is how many times a refresh asks Node.js
	// again while Node.js still reports the page as STALE.
	sidecarRevalidationAttempts = 10
	// sidecarRevalidationRetryDelay is the pause between STALE answers.
	sidecarRevalidationRetryDelay = 300 * time.Millisecond

	sidecarHTMLContentType = "text/html; charset=utf-8"
	sidecarRSCContentType  = "text/x-component"
)

var (
	errSidecarNodeRevalidationStatus = errors.New("node.js returned HTTP")
	errSidecarNodeResponseTooLarge   = errors.New("node.js response exceeded")
)

// prerenderKind selects one representation of a prerendered route.
type prerenderKind int

const (
	// prerenderHTML is the full HTML document.
	prerenderHTML prerenderKind = iota
	// prerenderRSC is the React Server Components payload used by client
	// navigations.
	prerenderRSC
)

func (k prerenderKind) contentType() string {
	if k == prerenderRSC {
		return sidecarRSCContentType
	}

	return sidecarHTMLContentType
}

// handlerLabel is the X-Nextdeploy-Handler value for a cache hit.
func (k prerenderKind) handlerLabel() string {
	if k == prerenderRSC {
		return "go-rsc"
	}

	return "go-html"
}

// cachedVariant is a copy of one representation taken under the entry lock.
type cachedVariant struct {
	body        []byte
	lastUpdated time.Time
	ttl         time.Duration
}

func (v cachedVariant) stale(now time.Time) bool {
	return v.ttl > 0 && now.Sub(v.lastUpdated) >= v.ttl
}

// variant copies the body and freshness of one representation.
func (e *cachedEntry) variant(kind prerenderKind) cachedVariant {
	e.mu.RLock()
	defer e.mu.RUnlock()

	body, lastUpdated := e.htmlBody, e.htmlUpdated
	if kind == prerenderRSC {
		body, lastUpdated = e.rscBody, e.rscUpdated
	}

	return cachedVariant{body: append([]byte(nil), body...), lastUpdated: lastUpdated, ttl: e.revalidate}
}

// store replaces one representation with a freshly revalidated body.
func (e *cachedEntry) store(kind prerenderKind, body []byte, updated time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if kind == prerenderRSC {
		e.rscBody = body
		e.rscUpdated = updated

		return
	}

	e.htmlBody = body
	e.htmlUpdated = updated
}

// revalidating is the in-flight flag that keeps one refresh per
// representation at a time.
func (e *cachedEntry) revalidating(kind prerenderKind) *atomic.Bool {
	if kind == prerenderRSC {
		return &e.rscReval
	}

	return &e.htmlReval
}

// servePrerendered writes a cached representation and reports whether it did.
// A stale HTML page is still served (stale-while-revalidate) while a refresh
// runs in the background; a stale RSC payload falls through to Node.js.
func (s *SidecarHandler) servePrerendered(
	writer http.ResponseWriter,
	req *http.Request,
	route string,
	entry *cachedEntry,
	kind prerenderKind,
) bool {
	cached := entry.variant(kind)
	if len(cached.body) == 0 {
		return false
	}

	stale := cached.stale(time.Now())
	if kind == prerenderRSC && (stale || !entry.isOK()) {
		return false
	}

	header := writer.Header()
	entry.copyHeaders(header, kind)
	header.Set("Content-Type", kind.contentType())
	header.Set("Vary", nextPrerenderVary)

	etag := prerenderETag(cached.body)
	header.Set("ETag", etag)

	if stale {
		header.Set("X-Nextdeploy-Cache", "STALE")
		s.triggerBackgroundRevalidation(req, route, entry, kind)
	} else {
		header.Set("X-Nextdeploy-Cache", "HIT")
	}

	header.Set("X-Nextdeploy-Handler", kind.handlerLabel())
	s.countPrerenderHit(kind)

	if entry.isOK() && matchesETag(req.Header.Get("If-None-Match"), etag) {
		writer.WriteHeader(http.StatusNotModified)

		return true
	}

	s.writePrerenderedBody(writer, req, route, entry.responseStatus(), cached.body)

	return true
}

// copyHeaders writes the stored response headers for kind into header. For
// RSC, next start drops the HTML-only prelude marker and adds the
// onMatchHeaders of rsc requests.
func (e *cachedEntry) copyHeaders(header http.Header, kind prerenderKind) {
	for key, values := range e.header {
		header[key] = append([]string(nil), values...)
	}

	if kind != prerenderRSC {
		return
	}

	header.Del(nextPreludeMetadataHeader)

	for key, values := range e.rscHeader {
		header[key] = append([]string(nil), values...)
	}
}

func (s *SidecarHandler) countPrerenderHit(kind prerenderKind) {
	if kind == prerenderRSC {
		s.stats.rscHits.Add(1)

		return
	}

	s.stats.htmlHits.Add(1)
}

// isOK reports whether the prerendered HTML is a 200 answer.
func (e *cachedEntry) isOK() bool {
	return e.responseStatus() == http.StatusOK
}

// responseStatus is the .meta status, 200 when none was recorded.
func (e *cachedEntry) responseStatus() int {
	if e.status == 0 {
		return http.StatusOK
	}

	return e.status
}

// writePrerenderedBody writes status and, except for HEAD, the body.
func (s *SidecarHandler) writePrerenderedBody(
	writer http.ResponseWriter,
	req *http.Request,
	route string,
	status int,
	body []byte,
) {
	writer.Header().Set("Content-Length", strconv.Itoa(len(body)))
	writer.WriteHeader(status)

	if req.Method == http.MethodHead {
		return
	}

	_, err := writer.Write(body)
	if err != nil {
		s.logf("[gosidecar] write prerendered route %q: %v", route, err)
	}
}

// prerenderETag is the strong ETag for a cached body.
func prerenderETag(body []byte) string {
	return `"` + fmt.Sprintf("%x", sha256.Sum256(body)) + `"`
}

func matchesETag(header, etag string) bool {
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || candidate == etag {
			return true
		}
	}

	return false
}

// triggerBackgroundRevalidation refreshes one representation from Node.js
// without blocking the request. At most one refresh per representation runs
// at a time, and none starts after Close.
func (s *SidecarHandler) triggerBackgroundRevalidation(
	req *http.Request,
	route string,
	entry *cachedEntry,
	kind prerenderKind,
) {
	requestURI := req.URL.RequestURI()
	if requestURI == "" {
		requestURI = "/"
	}

	headers := req.Header.Clone()
	// The refresh must outlive the request that noticed the page was stale,
	// so it keeps the request's values but not its cancellation.
	detached := context.WithoutCancel(req.Context())

	inFlight := entry.revalidating(kind)
	if !inFlight.CompareAndSwap(false, true) {
		return
	}

	started := s.startRevalidation(func() {
		defer inFlight.Store(false)

		ctx, cancel := context.WithTimeout(detached, sidecarRevalidationTimeout)
		defer cancel()

		stop := s.cancelWhenClosed(cancel)
		defer stop()

		s.revalidateRoute(ctx, route, entry, kind, requestURI, headers)
	})
	if !started {
		inFlight.Store(false)
	}
}

// revalidateRoute asks Node.js for the route until Node.js confirms a fresh
// render, then publishes it. Anything else is counted as a failure and the
// cached copy is kept.
func (s *SidecarHandler) revalidateRoute(
	ctx context.Context,
	route string,
	entry *cachedEntry,
	kind prerenderKind,
	requestURI string,
	headers http.Header,
) {
	for range sidecarRevalidationAttempts {
		body, state, err := s.requestNodeForRevalidation(ctx, requestURI, headers)
		if err != nil {
			s.recordRevalidationFailuref("revalidate %q: %v", route, err)

			return
		}

		switch strings.ToUpper(state) {
		case "MISS", "HIT", "REVALIDATED":
			entry.store(kind, body, time.Now())

			return
		case "STALE":
			if !waitForRevalidationRetry(ctx) {
				return
			}
		default:
			s.recordRevalidationFailuref("Node.js did not confirm revalidation for %q (x-nextjs-cache=%q)", route, state)

			return
		}
	}

	s.recordRevalidationFailuref("revalidation did not complete for %q before retry limit", route)
}

// waitForRevalidationRetry pauses before asking Node.js again and reports
// false if ctx ended first.
func waitForRevalidationRetry(ctx context.Context) bool {
	timer := time.NewTimer(sidecarRevalidationRetryDelay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *SidecarHandler) recordRevalidationFailuref(format string, args ...any) {
	s.stats.revalidationFailures.Add(1)
	s.logf("[gosidecar] "+format, args...)
}

// revalidationHeaders keeps only the visitor headers that pick the
// representation being refreshed. The refreshed body is stored and served to
// every visitor, so Cookie and Authorization must not shape it, and without
// a hand-set Accept-Encoding Go's transport asks for gzip and decodes it:
// with the visitor's, Next's compressed bytes were stored as the page.
// Conditional headers are dropped so Node always sends a body.
func revalidationHeaders(visitor http.Header) http.Header {
	kept := make(http.Header)

	for _, name := range []string{
		nextRSCHeader, nextRouterStateTreeHeader, nextURLHeader, "Accept", "X-Forwarded-Host", "X-Forwarded-Proto",
	} {
		values := visitor.Values(name)
		if len(values) > 0 {
			kept[http.CanonicalHeaderKey(name)] = slices.Clone(values)
		}
	}

	return kept
}

// requestNodeForRevalidation fetches requestURI from Node.js and returns the
// body with Node's X-Nextjs-Cache state.
func (s *SidecarHandler) requestNodeForRevalidation(
	ctx context.Context,
	requestURI string,
	headers http.Header,
) (body []byte, cacheState string, err error) {
	parsed, err := url.ParseRequestURI(requestURI)
	if err != nil {
		return nil, "", fmt.Errorf("parse revalidation request URI: %w", err)
	}

	target := *s.nodeOrigin
	target.Path, target.RawPath, target.RawQuery = parsed.Path, parsed.RawPath, parsed.RawQuery

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return nil, "", fmt.Errorf("create revalidation request: %w", err)
	}

	req.Header = revalidationHeaders(headers)

	resp, err := s.nodeTransport.RoundTrip(req)
	if err != nil {
		return nil, "", fmt.Errorf("request Node.js: %w", err)
	}

	defer closeSidecarReadOnly(resp.Body, "revalidation response")

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, "", fmt.Errorf("%w %d", errSidecarNodeRevalidationStatus, resp.StatusCode)
	}

	body, err = io.ReadAll(io.LimitReader(resp.Body, maxRouteBody+1))
	if err != nil {
		return nil, "", fmt.Errorf("read Node.js response: %w", err)
	}

	if len(body) > maxRouteBody {
		return nil, "", fmt.Errorf("%w %d bytes", errSidecarNodeResponseTooLarge, maxRouteBody)
	}

	return body, resp.Header.Get("X-Nextjs-Cache"), nil
}
