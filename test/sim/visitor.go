//go:build sim

package sim

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Class is what a visitor saw for one request.
type Class string

// Failure classes. Only ClassOK is not a failure.
const (
	ClassOK             Class = "ok"
	ClassChunk404       Class = "chunk-404"
	ClassActionNotFound Class = "action-not-found"
	ClassRSCMismatch    Class = "rsc-mismatch"
	Class5xx            Class = "5xx"
	ClassConnError      Class = "conn-error"
	// ClassOther is any other unexpected status (a 403 ban, a 404 page).
	ClassOther Class = "other"
)

// Kinds of request a tab makes.
const (
	KindPage   = "page"
	KindChunk  = "chunk"
	KindRSC    = "rsc"
	KindAction = "action"
	KindHealth = "health"
)

const (
	visitorTimeout   = 10 * time.Second
	idleTimeout      = 30 * time.Second
	maxIdleConns     = 1024
	maxBody          = 4 << 20
	openConcurrency  = 32
	reopenBackoff    = time.Second
	headerActionNF   = "X-Nextjs-Action-Not-Found"
	headerEdgeOrigin = "X-Sim-Origin"
	headerStateTree  = "Next-Router-State-Tree"
	rscBustLen       = 5
	seedMix          = 0x9e3779b97f4a7c15
	coinSides        = 2

	// Weights of a tab's next click, out of clickWeightTotal.
	clickChunk       = 50
	clickRSC         = 20
	clickAction      = 20
	clickWeightTotal = 100

	// routerStateTree is the Next-Router-State-Tree header Next's router
	// sends from the home page: the URL-encoded JSON of its segment tree.
	routerStateTree = "%5B%22%22%2C%7B%22children%22%3A%5B%22__PAGE__%22%2C%7B%7D%2Cnull%2Cnull%5D%7D" +
		"%2Cnull%2Cnull%2Ctrue%5D"

	// actionBoundary is the multipart boundary of a form submission.
	actionBoundary = "----ndsimFormBoundary7MA4YWxkTrZu0gW"
)

var (
	releaseRe = regexp.MustCompile(`sim-release:([A-Za-z0-9._-]+)`)
	actionRe  = regexp.MustCompile(`\$ACTION_ID_([0-9a-f]+)`)
	// chunkRe matches chunk references in HTML, RSC payloads and chunk
	// bodies, with or without the /_next/ prefix.
	chunkRe = regexp.MustCompile(`(?:/_next/)?static/(?:chunks|css|media)/[A-Za-z0-9._~-]+\.(?:js|css)`)

	errTabLoad = errors.New("tab failed to load")
)

// FrontDoor is where visitors connect: the edge, the LB, or a node directly.
type FrontDoor struct {
	Name   string
	Addr   string // 127.0.0.1:port.
	Scheme string // http (edge, LB) or https (a node's Caddy).
	client *http.Client
}

// NewFrontDoor returns a front door; every request goes to addr with Host
// (and SNI) set to the app's domain.
func NewFrontDoor(name, addr, scheme string) *FrontDoor {
	dialer := &net.Dialer{Timeout: visitorTimeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{
			ServerName:         Domain,
			InsecureSkipVerify: true, // #nosec G402 -- Caddy's internal CA on a simulated origin.
			MinVersion:         tls.VersionTLS12,
		},
		MaxIdleConns:        maxIdleConns,
		MaxIdleConnsPerHost: maxIdleConns,
		IdleConnTimeout:     idleTimeout,
		ForceAttemptHTTP2:   true,
	}

	return &FrontDoor{
		Name:   name,
		Addr:   addr,
		Scheme: scheme,
		client: &http.Client{Transport: transport, Timeout: visitorTimeout},
	}
}

// Probe GETs path once through the door and returns the status (0 on a
// transport error) and the body.
func (f *FrontDoor) Probe(ctx context.Context, path string) (status int, body string) {
	resp, err := f.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return 0, err.Error()
	}

	return resp.status, resp.body
}

func (f *FrontDoor) url(path string) string {
	return f.Scheme + "://" + Domain + path
}

// response is the part of an HTTP response a classifier needs.
type response struct {
	status int
	header http.Header
	body   string
}

func (f *FrontDoor) do(ctx context.Context, method, path string, header http.Header, body string) (response, error) {
	empty := response{status: 0, header: http.Header{}, body: ""}

	req, err := http.NewRequestWithContext(ctx, method, f.url(path), strings.NewReader(body))
	if err != nil {
		return empty, fmt.Errorf("build request: %w", err)
	}

	maps.Copy(req.Header, header)

	resp, err := f.client.Do(req)
	if err != nil {
		return empty, fmt.Errorf("%s %s: %w", method, path, err)
	}

	data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	closeErr := resp.Body.Close()

	if readErr != nil || closeErr != nil {
		return empty, fmt.Errorf("read %s: %w", path, errors.Join(readErr, closeErr))
	}

	return response{status: resp.StatusCode, header: resp.Header, body: string(data)}, nil
}

// Observation is one request a tab made.
type Observation struct {
	At      time.Time
	Kind    string
	Path    string
	Class   Class
	Status  int
	Latency time.Duration
	// Release is the release that answered, when the response says.
	Release string
	// Origin is the node that answered, when the edge says.
	Origin string
}

// classify turns a response into a failure class. tabRelease is the
// release the tab loaded; err is a transport error.
func classify(kind string, resp response, err error, tabRelease string) Class {
	if err != nil {
		return ClassConnError
	}

	return classifyResponse(kind, resp, tabRelease)
}

// classifyResponse classifies a response that arrived.
func classifyResponse(kind string, resp response, tabRelease string) Class {
	switch {
	case resp.status >= http.StatusInternalServerError:
		return Class5xx
	case kind == KindAction && resp.header.Get(headerActionNF) != "":
		return ClassActionNotFound
	case kind == KindChunk && resp.status == http.StatusNotFound:
		return ClassChunk404
	case resp.status != http.StatusOK:
		return ClassOther
	case kind == KindRSC && servedOther(resp.body, tabRelease):
		return ClassRSCMismatch
	default:
		return ClassOK
	}
}

// servedOther reports whether body names a release other than tabRelease.
func servedOther(body, tabRelease string) bool {
	served := releaseOf(body)

	return tabRelease != "" && served != "" && served != tabRelease
}

func releaseOf(body string) string {
	match := releaseRe.FindStringSubmatch(body)
	if match == nil {
		return ""
	}

	return match[1]
}

// chunkURLs returns the distinct chunk paths referenced in body, each with
// the /_next/ prefix.
func chunkURLs(body string) []string {
	seen := make(map[string]bool)

	var urls []string

	for _, match := range chunkRe.FindAllString(body, -1) {
		if !strings.HasPrefix(match, "/_next/") {
			match = "/_next/" + match
		}

		if !seen[match] {
			seen[match] = true
			urls = append(urls, match)
		}
	}

	return urls
}

// rscHeader marks a request as an RSC fetch. It sends no router state
// tree: a hand-made tree that does not match the page makes Next 16 answer
// 500, which would be the harness's fault, not the deploy's. Without one
// Next renders the whole page's payload, as for a hard navigation.
func rscHeader() http.Header {
	return http.Header{"Rsc": {"1"}}
}

// formActionBody is a Server Action posted by a form, the way React sends
// it: multipart, the form's fields prefixed with the argument's id, then the
// encoded argument list.
func formActionBody() (contentType, body string) {
	part := func(name, value string) string {
		return "--" + actionBoundary + "\r\nContent-Disposition: form-data; name=\"" + name +
			"\"\r\n\r\n" + value + "\r\n"
	}

	return "multipart/form-data; boundary=" + actionBoundary,
		part("1_n", "1") + part("0", `["$K1"]`) + "--" + actionBoundary + "--\r\n"
}

// callActionBody is a Server Action called from client code with no
// arguments: Next posts the JSON "[]" as text/plain.
func callActionBody() (contentType, body string) {
	return "text/plain;charset=UTF-8", "[]"
}

// Tab is one simulated browser tab, pinned to the release it loaded.
type Tab struct {
	door     *FrontDoor
	rec      *Recorder
	rng      *rand.Rand
	Release  string
	ActionID string
	Chunks   []string
}

// NewTab returns a tab that has not loaded yet.
func NewTab(door *FrontDoor, rec *Recorder, seed uint64) *Tab {
	return &Tab{
		door: door, rec: rec,
		rng:     rand.New(rand.NewPCG(seed, seed^seedMix)), // #nosec G404 -- load pattern, not crypto.
		Release: "", ActionID: "", Chunks: nil,
	}
}

// Load opens the tab: the page, the lazy route's RSC payload (as a
// prefetch would), and every chunk they reference, one level deep so the
// lazily imported chunks are known too.
func (tab *Tab) Load(ctx context.Context) error {
	page, class := tab.request(ctx, KindPage, http.MethodGet, "/", nil, "")
	if class != ClassOK {
		return fmt.Errorf("%w: / answered %d (%s)", errTabLoad, page.status, class)
	}

	tab.Release = releaseOf(page.body)

	tab.ActionID = ""
	if match := actionRe.FindStringSubmatch(page.body); match != nil {
		tab.ActionID = match[1]
	}

	chunks := chunkURLs(page.body)

	lazy, class := tab.request(ctx, KindRSC, http.MethodGet, "/lazy?_rsc="+tab.bust(), rscHeader(), "")
	if class == ClassOK {
		chunks = append(chunks, chunkURLs(lazy.body)...)
	}

	tab.Chunks = tab.Chunks[:0]
	seen := make(map[string]bool, len(chunks))

	for _, chunk := range chunks {
		if seen[chunk] {
			continue
		}

		seen[chunk] = true
		tab.Chunks = append(tab.Chunks, chunk)

		body, chunkClass := tab.request(ctx, KindChunk, http.MethodGet, chunk, nil, "")
		if chunkClass != ClassOK {
			continue
		}

		for _, nested := range chunkURLs(body.body) {
			if !seen[nested] {
				seen[nested] = true
				tab.Chunks = append(tab.Chunks, nested)
			}
		}
	}

	return nil
}

// Click makes the tab's next request: a lazy chunk, an RSC navigation, a
// Server Action (from the form, or called from code) or a health check. An
// RSC answer from another release makes the tab reload, which is what Next's
// router does on a build id mismatch.
func (tab *Tab) Click(ctx context.Context) {
	roll := tab.rng.IntN(clickWeightTotal)

	switch {
	case roll < clickChunk && len(tab.Chunks) > 0:
		tab.request(ctx, KindChunk, http.MethodGet, tab.Chunks[tab.rng.IntN(len(tab.Chunks))], nil, "")
	case roll < clickChunk+clickRSC:
		tab.navigate(ctx)
	case roll < clickChunk+clickRSC+clickAction && tab.ActionID != "":
		contentType, body := callActionBody()
		if tab.rng.IntN(coinSides) == 0 {
			contentType, body = formActionBody()
		}

		header := http.Header{
			"Next-Action":   {tab.ActionID},
			"Accept":        {"text/x-component"},
			"Content-Type":  {contentType},
			headerStateTree: {routerStateTree},
		}
		tab.request(ctx, KindAction, http.MethodPost, "/", header, body)
	default:
		tab.request(ctx, KindHealth, http.MethodGet, "/api/health", nil, "")
	}
}

// navigate is a client-side navigation: an RSC request for / or /lazy.
func (tab *Tab) navigate(ctx context.Context) {
	path := "/"
	if tab.rng.IntN(coinSides) == 0 {
		path = "/lazy"
	}

	_, class := tab.request(ctx, KindRSC, http.MethodGet, path+"?_rsc="+tab.bust(), rscHeader(), "")
	if class == ClassRSCMismatch {
		// A reload that fails is recorded by request; the tab retries it on
		// its next turn.
		loadErr := tab.Load(ctx)
		if loadErr != nil {
			tab.Release = ""
		}
	}
}

// request makes one request and records it.
func (tab *Tab) request(ctx context.Context, kind, method, path string, header http.Header,
	body string,
) (response, Class) {
	start := time.Now()
	resp, err := tab.door.do(ctx, method, path, header, body)

	if ctx.Err() != nil {
		// The run ended mid-request: not something a visitor saw.
		return resp, ClassOK
	}

	class := classify(kind, resp, err, tab.Release)
	tab.rec.Record(&Observation{
		At: start, Kind: kind, Path: path, Class: class, Status: resp.status,
		Latency: time.Since(start), Release: releaseOf(resp.body), Origin: resp.header.Get(headerEdgeOrigin),
	})

	return resp, class
}

// bust is the _rsc cache-busting parameter Next's router adds.
func (tab *Tab) bust() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

	var builder strings.Builder
	for range rscBustLen {
		builder.WriteByte(alphabet[tab.rng.IntN(len(alphabet))])
	}

	return builder.String()
}

// LoadOptions shapes a load run.
type LoadOptions struct {
	Tabs int
	Seed uint64
}

// OpenTabs loads opts.Tabs tabs concurrently. Tabs that fail to load are
// returned unloaded; RunTabs retries them.
func OpenTabs(ctx context.Context, door *FrontDoor, rec *Recorder, opts LoadOptions) []*Tab {
	tabs := make([]*Tab, opts.Tabs)
	sem := make(chan struct{}, openConcurrency)

	var group sync.WaitGroup

	for index := range tabs {
		tabs[index] = NewTab(door, rec, opts.Seed+uint64(index)) // #nosec G115 -- index is a small tab number.

		group.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()

			loadErr := tabs[index].Load(ctx)
			if loadErr != nil {
				rec.Notef("open tab %d: %v", index, loadErr)
			}
		})
	}

	group.Wait()

	return tabs
}

// RunTabs keeps every tab clicking until ctx ends; think is the pause
// between a tab's clicks (jittered ±50%).
func RunTabs(ctx context.Context, tabs []*Tab, think time.Duration) {
	var group sync.WaitGroup

	for _, tab := range tabs {
		group.Go(func() {
			for ctx.Err() == nil {
				if tab.Release == "" {
					loadErr := tab.Load(ctx)
					if loadErr != nil {
						sleepCtx(ctx, reopenBackoff)

						continue
					}
				}

				tab.Click(ctx)
				sleepCtx(ctx, jitter(tab.rng, think))
			}
		})
	}

	group.Wait()
}

func jitter(rng *rand.Rand, base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}

	return base/coinSides + time.Duration(rng.Int64N(int64(base)))
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// formatClasses renders counts in a fixed order for logs.
func formatClasses(counts map[Class]int) string {
	order := []Class{ClassOK, ClassChunk404, ClassActionNotFound, ClassRSCMismatch, Class5xx, ClassConnError, ClassOther}

	parts := make([]string, 0, len(order))
	for _, class := range order {
		parts = append(parts, string(class)+"="+strconv.Itoa(counts[class]))
	}

	return strings.Join(parts, " ")
}
