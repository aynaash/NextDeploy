//go:build sim

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	edgeReadHeaderTimeout = 10 * time.Second
	probeTimeout          = 2 * time.Second
	defaultProbeInterval  = 2 * time.Second
	defaultCacheTTL       = 60 * time.Second
	idleConnTimeout       = 30 * time.Second
	maxIdlePerOrigin      = 256
	maxCachedBody         = 8 << 20

	// Headers the edge owns, the way Cloudflare does (canonical forms).
	headerConnectingIP = "Cf-Connecting-Ip"
	headerForwardedFor = "X-Forwarded-For"
	headerForwardProto = "X-Forwarded-Proto"
	headerCFRay        = "Cf-Ray"
	headerCacheStatus  = "Cf-Cache-Status"
	headerOrigin       = "X-Sim-Origin"
	headerRSC          = "Rsc"
	headerNextAction   = "Next-Action"

	schemeHTTPS  = "https"
	staticPrefix = "/_next/static/"
	edgeAdmin    = "/__edge/"
)

var errNoOrigin = errors.New("request reached the proxy without an origin")

// edgeConfig is the edge's flags.
type edgeConfig struct {
	listen        string
	origins       []string
	sni           string
	probePath     string
	probeInterval time.Duration
	cacheStatic   bool
	cacheHTML     bool
	cacheTTL      time.Duration
}

func parseEdgeFlags(args []string, stderr io.Writer) (*edgeConfig, error) {
	flagSet := flag.NewFlagSet("edge", flag.ContinueOnError)
	flagSet.SetOutput(stderr)

	cfg := &edgeConfig{
		listen: "", origins: nil, sni: "", probePath: "", probeInterval: 0,
		cacheStatic: false, cacheHTML: false, cacheTTL: 0,
	}

	origins := flagSet.String("origins", "", "comma-separated origin host:port list (HTTPS)")
	flagSet.StringVar(&cfg.listen, "listen", ":8080", "address visitors connect to (plain HTTP)")
	flagSet.StringVar(&cfg.sni, "sni", "", "TLS server name and Host header sent to the origin")
	flagSet.StringVar(&cfg.probePath, "probe", "", "health probe path; empty disables pool health checks")
	flagSet.DurationVar(&cfg.probeInterval, "probe-interval", defaultProbeInterval, "health probe interval")
	flagSet.BoolVar(&cfg.cacheStatic, "cache-static", true, "cache /_next/static/* (Cloudflare's default)")
	flagSet.BoolVar(&cfg.cacheHTML, "cache-html", false, "also cache HTML (a 'Cache Everything' rule)")
	flagSet.DurationVar(&cfg.cacheTTL, "cache-ttl", defaultCacheTTL, "edge cache TTL")

	err := flagSet.Parse(args)
	if err != nil {
		return nil, fmt.Errorf("edge flags: %w", err)
	}

	for origin := range strings.SplitSeq(*origins, ",") {
		origin = strings.TrimSpace(origin)
		if origin != "" {
			cfg.origins = append(cfg.origins, origin)
		}
	}

	if len(cfg.origins) == 0 {
		return nil, fmt.Errorf("%w: edge needs -origins", errUsage)
	}

	return cfg, nil
}

// origin is one pool member.
type origin struct {
	addr    string
	healthy atomic.Bool
	served  atomic.Int64
}

// cachedResponse is one edge cache entry.
type cachedResponse struct {
	status  int
	header  http.Header
	body    []byte
	expires time.Time
}

// edge is the Cloudflare stand-in.
type edge struct {
	cfg     *edgeConfig
	pool    []*origin
	next    atomic.Uint64
	ray     atomic.Uint64
	proxy   *httputil.ReverseProxy
	client  *http.Client
	cacheMu sync.Mutex
	cache   map[string]cachedResponse
	stderr  io.Writer
}

type originKey struct{}

func runEdge(args []string, stderr io.Writer) error {
	cfg, err := parseEdgeFlags(args, stderr)
	if err != nil {
		return err
	}

	srv := newEdge(cfg, stderr)

	if cfg.probePath != "" {
		go srv.probeLoop(context.Background())
	}

	writeLine(stderr, fmt.Sprintf("edge listening on %s, origins %v", cfg.listen, cfg.origins))

	server := &http.Server{
		Addr:              cfg.listen,
		Handler:           srv,
		ReadHeaderTimeout: edgeReadHeaderTimeout,
	}

	err = server.ListenAndServe()
	if err != nil {
		return fmt.Errorf("edge: %w", err)
	}

	return nil
}

func newEdge(cfg *edgeConfig, stderr io.Writer) *edge {
	transport := &http.Transport{
		// The origin's certificate comes from Caddy's internal CA; the edge
		// checks nothing, like Cloudflare's "Full" (not strict) SSL mode.
		TLSClientConfig: &tls.Config{
			ServerName:         cfg.sni,
			InsecureSkipVerify: true, // #nosec G402 -- simulator: the origin uses Caddy's internal CA.
			MinVersion:         tls.VersionTLS12,
		},
		MaxIdleConnsPerHost: maxIdlePerOrigin,
		IdleConnTimeout:     idleConnTimeout,
		DialContext:         (&net.Dialer{Timeout: probeTimeout}).DialContext,
	}

	srv := &edge{
		cfg:     cfg,
		pool:    make([]*origin, 0, len(cfg.origins)),
		next:    atomic.Uint64{},
		ray:     atomic.Uint64{},
		proxy:   nil,
		client:  &http.Client{Transport: transport, Timeout: probeTimeout},
		cacheMu: sync.Mutex{},
		cache:   make(map[string]cachedResponse),
		stderr:  stderr,
	}

	for _, addr := range cfg.origins {
		member := &origin{addr: addr, healthy: atomic.Bool{}, served: atomic.Int64{}}
		member.healthy.Store(true)
		srv.pool = append(srv.pool, member)
	}

	srv.proxy = &httputil.ReverseProxy{
		Rewrite:   srv.rewrite,
		Transport: transport,
		ErrorHandler: func(writer http.ResponseWriter, req *http.Request, err error) {
			writeLine(stderr, fmt.Sprintf("edge: %s %s: %v", req.Method, req.URL.Path, err))
			// Cloudflare's "origin unreachable".
			writer.WriteHeader(http.StatusBadGateway)
		},
	}

	return srv
}

func (e *edge) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	if strings.HasPrefix(req.URL.Path, edgeAdmin) {
		e.admin(writer, req)

		return
	}

	cacheable := e.cacheable(req)
	if cacheable && e.serveCached(writer, req) {
		return
	}

	member := e.pick()
	if member == nil {
		// Cloudflare's "no healthy origin" for a pool.
		writer.WriteHeader(http.StatusServiceUnavailable)

		return
	}

	member.served.Add(1)
	writer.Header().Set(headerOrigin, member.addr)

	ctx := context.WithValue(req.Context(), originKey{}, member)
	req = req.WithContext(ctx)

	if !cacheable {
		e.proxy.ServeHTTP(writer, req)

		return
	}

	recorder := &recordingWriter{ResponseWriter: writer, status: http.StatusOK, body: bytes.Buffer{}}
	recorder.Header().Set(headerCacheStatus, "MISS")
	e.proxy.ServeHTTP(recorder, req)
	e.store(req, recorder)
}

// pick returns the next healthy origin, round robin, or nil.
func (e *edge) pick() *origin {
	count := uint64(len(e.pool))
	start := e.next.Add(1)

	for i := range count {
		member := e.pool[(start+i)%count]
		if member.healthy.Load() {
			return member
		}
	}

	return nil
}

// rewrite sets the headers Cloudflare sets, replacing anything the visitor sent.
func (e *edge) rewrite(proxyReq *httputil.ProxyRequest) {
	member, found := proxyReq.In.Context().Value(originKey{}).(*origin)
	if !found {
		// ServeHTTP always sets the origin; reaching here is a harness bug,
		// and an unroutable URL makes the proxy answer 502 rather than guess.
		writeLine(e.stderr, "edge: "+errNoOrigin.Error())
		proxyReq.SetURL(&url.URL{Scheme: schemeHTTPS, Host: "invalid.invalid"})

		return
	}

	proxyReq.SetURL(&url.URL{Scheme: schemeHTTPS, Host: member.addr})
	proxyReq.Out.Host = e.cfg.sni

	clientIP := remoteIP(proxyReq.In.RemoteAddr)
	proxyReq.Out.Header.Set(headerConnectingIP, clientIP)
	proxyReq.Out.Header.Set(headerForwardedFor, clientIP)
	proxyReq.Out.Header.Set(headerForwardProto, schemeHTTPS)
	proxyReq.Out.Header.Set(headerCFRay, fmt.Sprintf("%016x-SIM", e.ray.Add(1)))
}

func remoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}

	return host
}

// cacheable reports whether the edge may cache req's response: static
// assets by default, HTML too with -cache-html. Requests that vary per user
// (RSC, Server Actions) are never cached.
func (e *edge) cacheable(req *http.Request) bool {
	if req.Method != http.MethodGet || req.Header.Get(headerRSC) != "" || req.Header.Get(headerNextAction) != "" {
		return false
	}

	if strings.HasPrefix(req.URL.Path, staticPrefix) {
		return e.cfg.cacheStatic
	}

	return e.cfg.cacheHTML
}

func (e *edge) serveCached(writer http.ResponseWriter, req *http.Request) bool {
	e.cacheMu.Lock()
	entry, found := e.cache[req.URL.RequestURI()]
	e.cacheMu.Unlock()

	if !found || time.Now().After(entry.expires) {
		return false
	}

	maps.Copy(writer.Header(), entry.header)
	writer.Header().Set(headerCacheStatus, "HIT")
	writer.WriteHeader(entry.status)

	_, err := writer.Write(entry.body)
	if err != nil {
		writeLine(e.stderr, "edge: write cached body: "+err.Error())
	}

	return true
}

func (e *edge) store(req *http.Request, recorder *recordingWriter) {
	if recorder.status != http.StatusOK || recorder.body.Len() > maxCachedBody {
		return
	}

	isHTML := strings.HasPrefix(recorder.Header().Get("Content-Type"), "text/html")
	if !strings.HasPrefix(req.URL.Path, staticPrefix) && !isHTML {
		return
	}

	e.cacheMu.Lock()
	defer e.cacheMu.Unlock()

	e.cache[req.URL.RequestURI()] = cachedResponse{
		status:  recorder.status,
		header:  recorder.Header().Clone(),
		body:    bytes.Clone(recorder.body.Bytes()),
		expires: time.Now().Add(e.cfg.cacheTTL),
	}
}

// poolMember is one origin in the /__edge/pool answer.
type poolMember struct {
	Addr    string `json:"addr"`
	Healthy bool   `json:"healthy"`
	Served  int64  `json:"served"`
}

// admin serves the harness's endpoints: health, pool state, cache purge.
func (e *edge) admin(writer http.ResponseWriter, req *http.Request) {
	switch req.URL.Path {
	case edgeAdmin + "health":
		writer.WriteHeader(http.StatusOK)
	case edgeAdmin + "pool":
		state := make([]poolMember, 0, len(e.pool))
		for _, m := range e.pool {
			state = append(state, poolMember{Addr: m.addr, Healthy: m.healthy.Load(), Served: m.served.Load()})
		}

		writer.Header().Set("Content-Type", "application/json")

		err := json.NewEncoder(writer).Encode(state)
		if err != nil {
			writeLine(e.stderr, "edge: encode pool: "+err.Error())
		}
	case edgeAdmin + "purge":
		e.cacheMu.Lock()
		clear(e.cache)
		e.cacheMu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	default:
		writer.WriteHeader(http.StatusNotFound)
	}
}

// probeLoop marks origins healthy or not, like a Cloudflare LB monitor.
func (e *edge) probeLoop(ctx context.Context) {
	ticker := time.NewTicker(e.cfg.probeInterval)
	defer ticker.Stop()

	for {
		for _, member := range e.pool {
			healthy := e.probe(ctx, member.addr)
			if member.healthy.Swap(healthy) != healthy {
				writeLine(e.stderr, fmt.Sprintf("edge: origin %s healthy=%v", member.addr, healthy))
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (e *edge) probe(ctx context.Context, addr string) bool {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, schemeHTTPS+"://"+addr+e.cfg.probePath, http.NoBody)
	if err != nil {
		return false
	}

	req.Host = e.cfg.sni

	resp, err := e.client.Do(req)
	if err != nil {
		return false
	}

	_, copyErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()

	return copyErr == nil && closeErr == nil && resp.StatusCode < http.StatusInternalServerError
}

// recordingWriter tees a response so the edge can cache it.
type recordingWriter struct {
	http.ResponseWriter

	status int
	body   bytes.Buffer
}

func (r *recordingWriter) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *recordingWriter) Write(data []byte) (int, error) {
	r.body.Write(data)

	written, err := r.ResponseWriter.Write(data)
	if err != nil {
		return written, fmt.Errorf("write response: %w", err)
	}

	return written, nil
}
