package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	sidecarHealthURI = "/_nextdeploy/sidecar-healthz"

	// sidecarDefaultDistDir is the Next.js build directory when metadata does
	// not name a custom distDir.
	sidecarDefaultDistDir = ".next"
	// sidecarImageOptimizerPath is the Next.js image optimizer endpoint.
	sidecarImageOptimizerPath = "/_next/image"
	// sidecarNodeLoopbackHost is where the app's Node.js server listens.
	sidecarNodeLoopbackHost = "127.0.0.1"
	sidecarMaxTCPPort       = 65535

	sidecarImageCacheDirPerm = 0o750
	// sidecarDefaultImageWorkers bounds concurrent image work when metadata
	// carries no go_sidecar block.
	sidecarDefaultImageWorkers = 4
	// sidecarStatsLogInterval logs request counters every N requests.
	sidecarStatsLogInterval = 100

	sidecarNodeMaxIdleConns    = 512
	sidecarNodeIdleConnTimeout = 90 * time.Second

	sidecarImageTLSHandshakeTimeout   = 5 * time.Second
	sidecarImageResponseHeaderTimeout = 10 * time.Second
	sidecarImageIdleConnTimeout       = 30 * time.Second
	sidecarImageClientTimeout         = 15 * time.Second
	sidecarImageMaxRedirects          = 5

	sidecarStatsLogFormat = "[gosidecar] request stats: requests=%d html_hits=%d rsc_hits=%d image_hits=%d " +
		"node_fallbacks=%d revalidation_failures=%d"
)

var (
	errSidecarMetadataRequired     = errors.New("sidecar metadata is required")
	errSidecarInvalidNodePort      = errors.New("invalid Node.js port")
	errSidecarReleaseDirNotAbs     = errors.New("release directory must be absolute")
	errSidecarInvalidDistDir       = errors.New("invalid Next.js dist directory")
	errSidecarImageRedirectBlocked = errors.New("image redirect is not allowed")
	errSidecarRouteEscapesRoot     = errors.New("route escapes its root")
	errSidecarPathNotLocal         = errors.New("path is not local")
	errSidecarPrerenderNotRegular  = errors.New("prerender path is not a regular file")
	errSidecarPrerenderTooLarge    = errors.New("prerender file exceeded")
)

// sidecarDefaultDeviceSizes mirrors Next.js's default deviceSizes, used when
// the build metadata carries no image size configuration.
func sidecarDefaultDeviceSizes() []int {
	return []int{640, 750, 828, 1080, 1200, 1920, 2048, 3840}
}

type cachedEntry struct {
	// status and header are what next start answers the HTML with: the
	// route's .meta status (0 means 200) and headers, next.config headers()
	// and Next's Cache-Control for the route.
	status int
	header http.Header
	// rscHeader is what next start adds to an RSC answer on top of header:
	// routes-manifest onMatchHeaders such as x-nextjs-deployment-id.
	rscHeader   http.Header
	htmlPath    string
	rscPath     string
	htmlBody    []byte
	rscBody     []byte
	revalidate  time.Duration
	htmlUpdated time.Time
	rscUpdated  time.Time
	htmlReval   atomic.Bool
	rscReval    atomic.Bool
	mu          sync.RWMutex
}

// SidecarHandler serves prerendered routes and optimized images for one
// release, and reverse-proxies everything else to the release's Node.js server.
type SidecarHandler struct {
	releaseDir    string
	distDir       string
	publicDir     string
	sharedStatic  string
	imageCacheDir string
	basePath      string

	meta *nextcore.NextCorePayload
	// imageConfig is the images config the optimizer enforces; see
	// sidecarImageConfig.
	imageConfig   *nextcore.ImageConfig
	routes        map[string]*cachedEntry
	hasMiddleware bool

	imageSem chan struct{}
	// imageSweptAt is when the image cache was last swept of expired
	// entries (unix seconds); see maybeSweepImageCache.
	imageSweptAt   atomic.Int64
	deviceSizes    map[int]struct{}
	nodeOrigin     *url.URL
	nodeTransport  *http.Transport
	nodeProxy      *httputil.ReverseProxy
	imageClient    *http.Client
	imageTransport *http.Transport
	logger         *log.Logger
	// ctx lives as long as the handler. http.Handler has no constructor-level
	// context to thread, and Close must abort in-flight proxied requests and
	// background revalidations that outlive the request that started them.
	ctx           context.Context //nolint:containedctx // handler-lifetime context; Close cancels it (see comment above).
	cancel        context.CancelFunc
	lifecycleMu   sync.Mutex
	closed        bool
	revalidations sync.WaitGroup
	stats         sidecarStats
}

type sidecarStats struct {
	requests             atomic.Uint64
	htmlHits             atomic.Uint64
	rscHits              atomic.Uint64
	imageHits            atomic.Uint64
	nodeFallbacks        atomic.Uint64
	revalidationFailures atomic.Uint64
}

type sidecarStatsSnapshot struct {
	Requests             uint64
	HTMLHits             uint64
	RSCHits              uint64
	ImageHits            uint64
	NodeFallbacks        uint64
	RevalidationFailures uint64
}

func (s *sidecarStats) snapshot() sidecarStatsSnapshot {
	return sidecarStatsSnapshot{
		Requests:             s.requests.Load(),
		HTMLHits:             s.htmlHits.Load(),
		RSCHits:              s.rscHits.Load(),
		ImageHits:            s.imageHits.Load(),
		NodeFallbacks:        s.nodeFallbacks.Load(),
		RevalidationFailures: s.revalidationFailures.Load(),
	}
}

// NewSidecarHandler builds the handler for one release. releaseDir must be
// absolute; sharedStatic defaults to the release's own static directory.
func NewSidecarHandler(
	releaseDir, sharedStatic, imageCacheDir string,
	nodePort int,
	meta *nextcore.NextCorePayload,
) (*SidecarHandler, error) {
	err := validateSidecarInputs(releaseDir, nodePort, meta)
	if err != nil {
		return nil, err
	}

	resolvedDist, err := resolveSidecarDistDir(releaseDir, meta.DistDir)
	if err != nil {
		return nil, err
	}

	if sharedStatic == "" {
		sharedStatic = filepath.Join(resolvedDist, "static")
	}

	err = os.MkdirAll(imageCacheDir, sidecarImageCacheDirPerm)
	if err != nil {
		return nil, fmt.Errorf("create image cache directory: %w", err)
	}

	nodeOrigin, err := sidecarNodeOrigin(nodePort)
	if err != nil {
		return nil, err
	}

	handler := newSidecarHandlerState(releaseDir, resolvedDist, sharedStatic, imageCacheDir, nodeOrigin, meta)
	handler.applyImageConfig(sidecarImageConfig(meta, resolvedDist))
	handler.nodeTransport, handler.nodeProxy = newSidecarNodeProxy(nodeOrigin, handler.logf)
	handler.imageTransport, handler.imageClient = newSidecarImageClient(handler.remoteImageAllowed)

	if meta.GoSidecar != nil && meta.GoSidecar.ISRCacheEnabled() {
		handler.indexPrerenderedRoutes()
	}

	return handler, nil
}

// Close stops background revalidation, waits for it to drain, logs the final
// request counters and releases idle upstream connections. It is idempotent.
func (s *SidecarHandler) Close() {
	s.lifecycleMu.Lock()
	if !s.closed {
		s.closed = true
		if s.cancel != nil {
			s.cancel()
		}
	}
	s.lifecycleMu.Unlock()
	s.revalidations.Wait()

	if s.stats.requests.Load() > 0 {
		s.logStats()
	}

	if s.nodeTransport != nil {
		s.nodeTransport.CloseIdleConnections()
	}

	if s.imageTransport != nil {
		s.imageTransport.CloseIdleConnections()
	}
}

// ServeHTTP answers from the prerender or image cache when the request is
// safe to serve without Node.js, and proxies to Node.js otherwise.
func (s *SidecarHandler) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	req, release := s.bindRequestToHandlerLifetime(req)
	defer release()

	writer.Header().Set("X-Nextdeploy-Sidecar", "go")

	if req.URL.Path == sidecarHealthURI {
		writer.WriteHeader(http.StatusOK)

		return
	}

	if s.stats.requests.Add(1)%sidecarStatsLogInterval == 0 {
		s.logStats()
	}

	class := s.classifyRequest(req)

	if class.servableByGo() && class.path == sidecarImageOptimizerPath && s.imageOptimizationEnabled() {
		s.handleImageOptimization(writer, req)

		return
	}

	if class.servableByGo() && s.tryServePrerendered(writer, req, class) {
		return
	}

	writer.Header().Set("X-Nextdeploy-Cache", "MISS-SSR")
	s.proxyToNode(writer, req, class.fallbackReason())
}

// newSidecarHandlerState fills in every handler field except the upstream
// clients, which need the handler itself for logging and redirect checks.
func newSidecarHandlerState(
	releaseDir, resolvedDist, sharedStatic, imageCacheDir string,
	nodeOrigin *url.URL,
	meta *nextcore.NextCorePayload,
) *SidecarHandler {
	handlerCtx, cancel := context.WithCancel(context.Background())

	return &SidecarHandler{
		releaseDir:     releaseDir,
		distDir:        resolvedDist,
		publicDir:      filepath.Join(releaseDir, "public"),
		sharedStatic:   sharedStatic,
		imageCacheDir:  imageCacheDir,
		basePath:       strings.TrimSuffix(meta.BasePath, "/"),
		meta:           meta,
		imageConfig:    meta.ImageConfig,
		routes:         make(map[string]*cachedEntry),
		hasMiddleware:  sidecarHasMiddleware(meta),
		imageSem:       make(chan struct{}, memoryAwareImageWorkers(sidecarImageWorkers(meta))),
		imageSweptAt:   atomic.Int64{},
		deviceSizes:    sidecarDeviceSizes(meta),
		nodeOrigin:     nodeOrigin,
		nodeTransport:  nil,
		nodeProxy:      nil,
		imageClient:    nil,
		imageTransport: nil,
		logger:         log.Default(),
		ctx:            handlerCtx,
		cancel:         cancel,
		lifecycleMu:    sync.Mutex{},
		closed:         false,
		revalidations:  sync.WaitGroup{},
		stats: sidecarStats{
			requests:             atomic.Uint64{},
			htmlHits:             atomic.Uint64{},
			rscHits:              atomic.Uint64{},
			imageHits:            atomic.Uint64{},
			nodeFallbacks:        atomic.Uint64{},
			revalidationFailures: atomic.Uint64{},
		},
	}
}

// validateSidecarInputs rejects arguments that would make the handler serve
// the wrong files or proxy to the wrong port.
func validateSidecarInputs(releaseDir string, nodePort int, meta *nextcore.NextCorePayload) error {
	if meta == nil {
		return errSidecarMetadataRequired
	}

	if nodePort < 1 || nodePort > sidecarMaxTCPPort {
		return fmt.Errorf("%w %d", errSidecarInvalidNodePort, nodePort)
	}

	if !filepath.IsAbs(releaseDir) {
		return errSidecarReleaseDirNotAbs
	}

	return nil
}

// resolveSidecarDistDir finds the release's Next.js build directory. A custom
// distDir that is missing on disk falls back to the legacy .next directory.
func resolveSidecarDistDir(releaseDir, distDir string) (string, error) {
	if distDir == "" {
		distDir = sidecarDefaultDistDir
	}

	if !filepath.IsLocal(distDir) {
		return "", fmt.Errorf("%w %q", errSidecarInvalidDistDir, distDir)
	}

	resolvedDist := filepath.Join(releaseDir, distDir)

	_, err := os.Stat(resolvedDist)
	if err == nil {
		return resolvedDist, nil
	}

	if !os.IsNotExist(err) || distDir == sidecarDefaultDistDir {
		return "", fmt.Errorf("stat Next.js dist directory %s: %w", resolvedDist, err)
	}

	legacyDist := filepath.Join(releaseDir, sidecarDefaultDistDir)

	_, legacyErr := os.Stat(legacyDist)
	if legacyErr != nil {
		return "", fmt.Errorf("next.js dist directory %s is unavailable: %w (legacy %s: %w)",
			resolvedDist, err, legacyDist, legacyErr)
	}

	return legacyDist, nil
}

// sidecarNodeOrigin is the loopback URL of the release's Node.js server.
func sidecarNodeOrigin(nodePort int) (*url.URL, error) {
	origin, err := url.Parse("http://" + net.JoinHostPort(sidecarNodeLoopbackHost, strconv.Itoa(nodePort)))
	if err != nil {
		return nil, fmt.Errorf("build Node.js origin for port %d: %w", nodePort, err)
	}

	return origin, nil
}

// sidecarHasMiddleware reports whether the build declares any middleware, in
// which case requests must be checked against its matchers before caching.
func sidecarHasMiddleware(meta *nextcore.NextCorePayload) bool {
	return (meta.Middleware != nil && len(meta.Middleware.Matchers) > 0) || len(meta.RouteInfo.MiddlewareRoutes) > 0
}

// sidecarImageWorkers is the configured image worker count before the
// memory-aware cap is applied.
func sidecarImageWorkers(meta *nextcore.NextCorePayload) int {
	if meta.GoSidecar != nil {
		return meta.GoSidecar.Workers()
	}

	return sidecarDefaultImageWorkers
}

// sidecarDeviceSizes is the set of widths the image optimizer accepts for
// the metadata's next.config: deviceSizes plus imageSizes, each defaulting
// to Next's list when it is not configured.
func sidecarDeviceSizes(meta *nextcore.NextCorePayload) map[int]struct{} {
	return imageWidthsFor(meta.ImageConfig)
}

// newSidecarNodeProxy builds the pooled transport and reverse proxy to the
// release's Node.js server. Proxy failures are logged through logf and
// answered with 502.
func newSidecarNodeProxy(
	nodeOrigin *url.URL,
	logf func(format string, args ...any),
) (*http.Transport, *httputil.ReverseProxy) {
	transport := &http.Transport{
		MaxIdleConns:        sidecarNodeMaxIdleConns,
		MaxIdleConnsPerHost: sidecarNodeMaxIdleConns,
		IdleConnTimeout:     sidecarNodeIdleConnTimeout,
	}
	proxy := httputil.NewSingleHostReverseProxy(nodeOrigin)
	proxy.Transport = transport
	proxy.ErrorHandler = func(writer http.ResponseWriter, _ *http.Request, err error) {
		logf("[gosidecar] proxy to Node.js failed: %v", err)
		http.Error(writer, "upstream application unavailable", http.StatusBadGateway)
	}

	return transport, proxy
}

// newSidecarImageClient builds the client for remote image sources. It dials
// only public IPs, has tight timeouts, and follows a redirect only while the
// target stays inside the configured remote patterns.
func newSidecarImageClient(remoteAllowed func(*url.URL) bool) (*http.Transport, *http.Client) {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialPublicImageHost,
		TLSHandshakeTimeout:   sidecarImageTLSHandshakeTimeout,
		ResponseHeaderTimeout: sidecarImageResponseHeaderTimeout,
		IdleConnTimeout:       sidecarImageIdleConnTimeout,
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   sidecarImageClientTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= sidecarImageMaxRedirects || !remoteAllowed(req.URL) {
				return errSidecarImageRedirectBlocked
			}

			return nil
		},
	}

	return transport, client
}

func (s *SidecarHandler) startRevalidation(run func()) bool {
	s.lifecycleMu.Lock()
	if s.closed {
		s.lifecycleMu.Unlock()

		return false
	}

	s.revalidations.Add(1)

	s.lifecycleMu.Unlock()
	go func() {
		defer s.revalidations.Done()

		run()
	}()

	return true
}

// cancelWhenClosed arranges for cancel to run when the handler is closed. The
// returned stop func detaches it again; it reports whether it did so.
func (s *SidecarHandler) cancelWhenClosed(cancel context.CancelFunc) func() bool {
	if s.ctx == nil {
		return func() bool { return false }
	}

	return context.AfterFunc(s.ctx, cancel)
}

// bindRequestToHandlerLifetime derives a request whose context ends when
// either the client goes away or the handler is closed. Call release when the
// request is done.
func (s *SidecarHandler) bindRequestToHandlerLifetime(req *http.Request) (bound *http.Request, release func()) {
	ctx, cancel := context.WithCancel(req.Context())
	stop := s.cancelWhenClosed(cancel)

	return req.WithContext(ctx), func() {
		stop()
		cancel()
	}
}

func (s *SidecarHandler) imageOptimizationEnabled() bool {
	return s.meta.GoSidecar != nil && s.meta.GoSidecar.ImageOptEnabled()
}

// stripBasePath removes the configured basePath so routes can be looked up
// by their build-time paths.
func (s *SidecarHandler) stripBasePath(reqPath string) string {
	if s.basePath == "" || (reqPath != s.basePath && !strings.HasPrefix(reqPath, s.basePath+"/")) {
		return reqPath
	}

	reqPath = strings.TrimPrefix(reqPath, s.basePath)
	if reqPath == "" {
		return "/"
	}

	return reqPath
}

// sidecarRequestClass captures what the router needs to know about a request
// to decide between the Go caches and Node.js.
type sidecarRequestClass struct {
	path            string
	rscHeader       string
	cacheable       bool
	middlewareMatch bool
	// hasQuery is set for a query string other than an RSC request's _rsc.
	hasQuery bool
	// rscPrefetch is set for an RSC router prefetch.
	rscPrefetch bool
	// rscKeyMismatch is set for an RSC request whose _rsc is missing or
	// does not match its headers.
	rscKeyMismatch bool
}

func (s *SidecarHandler) classifyRequest(req *http.Request) sidecarRequestClass {
	reqPath := s.stripBasePath(req.URL.Path)
	class := sidecarRequestClass{
		path:            reqPath,
		rscHeader:       req.Header.Get(nextRSCHeader),
		cacheable:       isSidecarCacheableRequest(req),
		middlewareMatch: s.middlewareMayMatch(req, reqPath),
		hasQuery:        req.URL.RawQuery != "",
		rscPrefetch:     false,
		rscKeyMismatch:  false,
	}

	if class.rscHeader == "1" {
		key := classifyRSCRequest(req)
		class.hasQuery = key.otherQuery
		class.rscPrefetch = key.prefetch
		class.rscKeyMismatch = !key.prefetch && !key.otherQuery && !key.keyMatches
	}

	return class
}

// isSidecarCacheableRequest reports whether a request may be answered from a
// cache: a body-less GET/HEAD that is not a preview or a server action.
func isSidecarCacheableRequest(req *http.Request) bool {
	return (req.Method == http.MethodGet || req.Method == http.MethodHead) &&
		(req.Body == nil || req.ContentLength == 0) && !hasBypassCookie(req) &&
		req.Header.Get("Next-Action") == ""
}

func (c sidecarRequestClass) servableByGo() bool {
	return c.cacheable && !c.middlewareMatch
}

// fallbackReason is the X-Nextdeploy-Fallback value when Node.js answers.
func (c sidecarRequestClass) fallbackReason() string {
	switch {
	case c.middlewareMatch:
		return "middleware"
	case !c.cacheable:
		return "request-not-cacheable"
	case c.path == sidecarImageOptimizerPath:
		return "image-disabled"
	case c.hasQuery:
		return "query-string"
	case c.rscPrefetch:
		return "rsc-prefetch"
	case c.rscKeyMismatch:
		return "rsc-cache-key"
	default:
		return "not-prerendered"
	}
}

// prerenderLookup maps a request path to its prerender table key and the
// representation (HTML or RSC payload) the client asked for. next start
// tells them apart by the rsc header only: a ".rsc" path is not exposed
// outside minimal mode (server/base-server.ts), so it is Node's to answer.
func (c sidecarRequestClass) prerenderLookup() (route string, kind prerenderKind) {
	cleanRoute := c.path
	if cleanRoute != "/" {
		cleanRoute = strings.TrimSuffix(cleanRoute, "/")
	}

	if c.rscHeader == "1" {
		return cleanRoute, prerenderRSC
	}

	return cleanRoute, prerenderHTML
}

// tryServePrerendered answers from the prerender table and reports whether it
// wrote a response. Requests with a query string go to Node.js, except an RSC
// navigation whose only parameter is the _rsc hash of its headers.
func (s *SidecarHandler) tryServePrerendered(
	writer http.ResponseWriter,
	req *http.Request,
	class sidecarRequestClass,
) bool {
	route, kind := class.prerenderLookup()

	entry, ok := s.routes[route]
	if !ok || class.hasQuery || class.rscPrefetch || class.rscKeyMismatch || !s.canonicalPrerenderPath(class.path) {
		return false
	}

	return s.servePrerendered(writer, req, route, entry, kind)
}

func (s *SidecarHandler) indexPrerenderedRoutes() {
	isrTTLs := make(map[string]int, len(s.meta.RouteInfo.ISRDetail))
	for _, detail := range s.meta.RouteInfo.ISRDetail {
		isrTTLs[detail.Path] = detail.Revalidate
	}

	rules := loadPrerenderRules(s.distDir)

	for route := range s.meta.RouteInfo.SSGRoutes {
		s.indexPrerenderedRoute(rules, route, 0)
	}

	for route := range s.meta.RouteInfo.ISRRoutes {
		ttl := isrTTLs[route]
		if ttl > 0 {
			s.indexPrerenderedRoute(rules, route, time.Duration(ttl)*time.Second)
		}
	}
}

// indexPrerenderedRoute adds route to the prerender table when its prerender
// is the whole page and every next.config rule for it can be evaluated here.
func (s *SidecarHandler) indexPrerenderedRoute(rules *prerenderRules, route string, revalidate time.Duration) {
	if !s.prerenderServedWhole(rules, route) {
		return
	}

	entry := s.loadRouteFiles(route, revalidate)
	if entry != nil && s.applyPrerenderRules(rules, route, entry) {
		s.routes[route] = entry
	}
}

// prerenderServedWhole reports whether route's prerender is the whole page.
// A PPR / cacheComponents route's prerender is only its static shell: next
// start resumes the dynamic holes into it per request, so Node answers.
func (s *SidecarHandler) prerenderServedWhole(rules *prerenderRules, route string) bool {
	if rules.servedWhole(route) {
		return true
	}

	s.logf("[gosidecar] %s is prerendered as a partial (PPR) shell; leaving it to Node.js", route)

	return false
}

// applyPrerenderRules adds next.config headers and Next's Cache-Control to
// entry, reporting false when a next.config rule needs Node to evaluate.
func (s *SidecarHandler) applyPrerenderRules(rules *prerenderRules, route string, entry *cachedEntry) bool {
	requestPath := s.basePath + route
	if s.basePath != "" && route == "/" {
		requestPath = s.basePath
	}

	configHeaders, ok := rules.headersFor(requestPath)
	if !ok {
		s.logf("[gosidecar] %s has next.config rules only Node.js can evaluate; not caching it", route)

		return false
	}

	merged := make(http.Header, len(configHeaders)+len(entry.header)+1)
	for key, values := range configHeaders {
		merged[key] = append([]string(nil), values...)
	}

	for key, values := range entry.header {
		merged[key] = append([]string(nil), values...)
	}

	// Next overwrites a next.config Cache-Control on pages with its own.
	merged.Set("Cache-Control", prerenderCacheControl(int(entry.revalidate/time.Second), rules.expire[route]))
	entry.header = merged

	rscHeader, rscOK := rules.rscHeadersFor(requestPath)
	if !rscOK {
		// The HTML is still exact; only the RSC answer needs Node.
		entry.clearRSC()
	}

	entry.rscHeader = rscHeader

	return true
}

func (s *SidecarHandler) loadRouteFiles(route string, revalidate time.Duration) *cachedEntry {
	relative, err := routeFileName(route)
	if err != nil {
		s.logf("[gosidecar] ignoring unsafe prerender route %q: %v", route, err)

		return nil
	}

	for _, router := range []string{"app", "pages"} {
		root := filepath.Join(s.distDir, "server", router)

		html, readErr := readWithinRoot(root, relative+".html")
		if readErr != nil {
			continue
		}

		meta, metaErr := readPrerenderMeta(root, relative)
		if metaErr != nil {
			s.logf("[gosidecar] ignoring prerender route %q with unreadable .meta: %v", route, metaErr)

			return nil
		}

		entry := newCachedEntry(html, revalidate)
		entry.status = meta.Status
		entry.header = meta.header()

		rsc, rscErr := readWithinRoot(root, relative+".rsc")
		if rscErr == nil {
			entry.rscPath = rsc.path
			entry.rscBody = rsc.body
			entry.rscUpdated = rsc.modTime
		}

		entry.clampUpdatedTo(s.meta.GeneratedAt)

		return entry
	}

	return nil
}

// newCachedEntry builds a prerender table entry from its HTML file.
func newCachedEntry(html prerenderFile, revalidate time.Duration) *cachedEntry {
	return &cachedEntry{
		status:      0,
		header:      http.Header{},
		rscHeader:   http.Header{},
		htmlPath:    html.path,
		rscPath:     "",
		htmlBody:    html.body,
		rscBody:     nil,
		revalidate:  revalidate,
		htmlUpdated: html.modTime,
		rscUpdated:  time.Time{},
		htmlReval:   atomic.Bool{},
		rscReval:    atomic.Bool{},
		mu:          sync.RWMutex{},
	}
}

// clearRSC drops the RSC payload so RSC requests for the route go to Node.
func (e *cachedEntry) clearRSC() {
	e.rscPath = ""
	e.rscBody = nil
	e.rscUpdated = time.Time{}
}

// clampUpdatedTo treats the build time as the newest possible freshness for
// files copied after the build (copying bumps mtimes), so ISR TTLs count from
// when the page was generated. An unparsable timestamp leaves times alone.
func (e *cachedEntry) clampUpdatedTo(generatedAtRFC3339 string) {
	generatedAt, err := time.Parse(time.RFC3339, generatedAtRFC3339)
	if err != nil {
		return
	}

	if generatedAt.Before(e.htmlUpdated) {
		e.htmlUpdated = generatedAt
	}

	if !e.rscUpdated.IsZero() && generatedAt.Before(e.rscUpdated) {
		e.rscUpdated = generatedAt
	}
}

func routeFileName(route string) (string, error) {
	route = strings.TrimPrefix(route, "/")
	if route == "" {
		route = "index"
	}

	relative := filepath.FromSlash(route)
	if !filepath.IsLocal(relative) {
		return "", errSidecarRouteEscapesRoot
	}

	return relative, nil
}

// prerenderFile is one prerendered file read from the build output.
type prerenderFile struct {
	path    string
	body    []byte
	modTime time.Time
}

// readWithinRoot reads root/relative through an os.Root, so symlinks cannot
// escape root, and refuses non-regular files and files over maxRouteBody.
func readWithinRoot(root, relative string) (prerenderFile, error) {
	var file prerenderFile

	if !filepath.IsLocal(relative) {
		return file, errSidecarPathNotLocal
	}

	rootHandle, err := os.OpenRoot(root)
	if err != nil {
		return file, fmt.Errorf("open prerender root %s: %w", root, err)
	}

	defer closeSidecarReadOnly(rootHandle, root)

	handle, err := rootHandle.Open(relative)
	if err != nil {
		return file, fmt.Errorf("open prerender file %s: %w", relative, err)
	}

	defer closeSidecarReadOnly(handle, relative)

	info, err := handle.Stat()
	if err != nil {
		return file, fmt.Errorf("stat prerender file %s: %w", relative, err)
	}

	// The release tree is writable by the app user and this daemon runs as
	// root: os.Root keeps a symlink from leaving root, and the leaf must not
	// be a symlink at all (nor be swapped between the open and this check).
	if !regularLeafWithinRoot(rootHandle, relative, info) {
		return file, errSidecarPrerenderNotRegular
	}

	body, err := io.ReadAll(io.LimitReader(handle, maxRouteBody+1))
	if err != nil {
		return file, fmt.Errorf("read prerender file %s: %w", relative, err)
	}

	if len(body) > maxRouteBody {
		return file, fmt.Errorf("%w %d bytes", errSidecarPrerenderTooLarge, maxRouteBody)
	}

	return prerenderFile{path: filepath.Join(root, relative), body: body, modTime: info.ModTime()}, nil
}

// regularLeafWithinRoot reports whether opened (the Stat of the handle
// opened at relative) is a regular file and relative's leaf is that same
// file rather than a symlink to it.
func regularLeafWithinRoot(root *os.Root, relative string, opened os.FileInfo) bool {
	linkInfo, err := root.Lstat(relative)

	return err == nil && opened.Mode().IsRegular() && linkInfo.Mode().IsRegular() && os.SameFile(opened, linkInfo)
}

// closeSidecarReadOnly closes a handle that was only read. A close error
// cannot lose data here, so it is logged rather than returned.
func closeSidecarReadOnly(closer io.Closer, name string) {
	err := closer.Close()
	if err != nil {
		log.Printf("[gosidecar] close %s: %v", name, err)
	}
}

func (s *SidecarHandler) proxyToNode(w http.ResponseWriter, r *http.Request, reason string) {
	w.Header().Set("X-Nextdeploy-Handler", "node")
	w.Header().Set("X-Nextdeploy-Fallback", reason)
	s.stats.nodeFallbacks.Add(1)
	s.nodeProxy.ServeHTTP(w, r)
}

func (s *SidecarHandler) logStats() {
	stats := s.stats.snapshot()
	s.logf(sidecarStatsLogFormat,
		stats.Requests, stats.HTMLHits, stats.RSCHits, stats.ImageHits, stats.NodeFallbacks, stats.RevalidationFailures)
}

func (s *SidecarHandler) logf(format string, args ...any) {
	logger := s.logger
	if logger == nil {
		logger = log.Default()
	}

	logger.Printf(format, args...)
}

func hasBypassCookie(req *http.Request) bool {
	for _, name := range []string{"__prerender_bypass", "__next_preview_data"} {
		cookie, err := req.Cookie(name)
		if err == nil && cookie.Value != "" {
			return true
		}
	}

	return false
}
