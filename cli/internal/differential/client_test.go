//go:build differential

package differential

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// burstGap separates two bursts of a streamed body: reads closer than
	// this count as one chunk arriving.
	burstGap = 50 * time.Millisecond
	// incrementalMargin: a body counts as streamed incrementally when its
	// first byte came at least this long before its last.
	incrementalMargin = 4 * burstGap

	readBufferSize = 32 * 1024
	hashBytes      = 8

	acceptHTML = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
)

var (
	timestampRE = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z`)
	labTimeRE   = regexp.MustCompile(`\d{4}-\d\d-\d\d \d\d:\d\d:\d\d UTC`)
	uuidRE      = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	uptimeRE    = regexp.MustCompile(`"uptime":\d+`)
	elapsedRE   = regexp.MustCompile(`"ms":\d+`)
	nonceRE     = regexp.MustCompile(`nonce="[^"]*"`)
	jobDigestRE = regexp.MustCompile(`sha256=[0-9a-f]{16}`)
)

// isComparedHeader reports whether a header is compared: every x-* header
// and these.
func isComparedHeader(lower string) bool {
	switch lower {
	case "allow", "cache-control", "content-disposition", "content-security-policy",
		"content-type", "location", "vary", "set-cookie", "retry-after":
		return true
	default:
		return strings.HasPrefix(lower, "x-")
	}
}

// probe is one request/response exchange as one side saw it.
type probe struct {
	Label    string            `json:"label"`
	Request  string            `json:"request"`
	Status   int               `json:"status"`
	Headers  map[string]string `json:"headers"`
	BodyHash string            `json:"bodyHash"`
	Facts    map[string]string `json:"facts,omitempty"`
	Body     string            `json:"-"`
	// cookies are the raw Set-Cookie values, for scenarios that sign in
	// through the app and send its session cookie back. Never compared.
	cookies []string
}

// observation is everything one side produced for one scenario.
type observation struct {
	Probes []*probe          `json:"probes"`
	Facts  map[string]string `json:"facts,omitempty"`
	Err    string            `json:"error,omitempty"`

	side *sideCtx
	ip   string
	raw  map[string][]byte
}

func newObservation(side *sideCtx, ip string) *observation {
	return &observation{Probes: nil, Facts: map[string]string{}, Err: "", side: side, ip: ip, raw: map[string][]byte{}}
}

func (obs *observation) fact(name, value string) {
	obs.Facts[name] = value
}

// request is what a scenario sends. Build one with get or send and the
// chainable setters.
type request struct {
	method      string
	path        string
	accept      string
	cookie      string
	header      map[string]string
	body        []byte
	contentType string
	stream      bool // Record how the body arrived.
	rawBody     bool // Keep the body as bytes: downloads, images.
}

func get(path string) *request {
	return &request{
		method: http.MethodGet, path: path, accept: acceptHTML, cookie: "", header: map[string]string{},
		body: nil, contentType: "", stream: false, rawBody: false,
	}
}

func send(method, path string, body []byte, contentType string) *request {
	req := get(path)
	req.method, req.body, req.contentType = method, body, contentType

	return req
}

func (r *request) withAccept(accept string) *request {
	r.accept = accept

	return r
}

func (r *request) withCookie(cookie string) *request {
	r.cookie = cookie

	return r
}

func (r *request) withStream() *request {
	r.stream = true

	return r
}

func (r *request) withRawBody() *request {
	r.rawBody = true

	return r
}

func (r *request) withHeader(name, value string) *request {
	r.header[name] = value

	return r
}

// do sends req to the side and records it as a probe named label. A
// transport error is recorded as status 0 with the error as a fact.
func (obs *observation) do(label string, req *request) *probe {
	side := obs.side
	if side.pace > 0 {
		time.Sleep(side.pace)
	}

	prb := &probe{
		Label: label, Request: req.method + " " + req.path, Status: 0,
		Headers: map[string]string{}, BodyHash: "", Facts: map[string]string{}, Body: "", cookies: nil,
	}
	obs.Probes = append(obs.Probes, prb)

	res, started, err := obs.roundTrip(req)
	if err != nil {
		prb.Facts["error"] = err.Error()

		return prb
	}

	body, timing, readErr := readTimed(res.Body, started)

	err = errors.Join(readErr, res.Body.Close())
	if err != nil {
		prb.Facts["readError"] = err.Error()
	}

	prb.Status = res.StatusCode
	prb.Headers = selectHeaders(res.Header, side.base)
	prb.cookies = res.Header.Values("Set-Cookie")

	if req.stream {
		prb.Facts["bursts>1"] = strconv.FormatBool(timing.bursts > 1)
		prb.Facts["incremental"] = strconv.FormatBool(timing.total-timing.firstByte > incrementalMargin)
	}

	obs.raw[label] = body

	if req.rawBody || !isText(res.Header.Get("Content-Type")) {
		prb.Body = fmt.Sprintf("<%d bytes>", len(body))
		prb.BodyHash = hashOf(body)
		prb.Facts["bodyLength"] = strconv.Itoa(len(body))

		return prb
	}

	prb.Body = canonicalBody(normaliseBody(string(body), side.base), res.Header.Get("Content-Type"))
	prb.BodyHash = hashOf([]byte(prb.Body))

	return prb
}

func (obs *observation) roundTrip(req *request) (*http.Response, time.Time, error) {
	side := obs.side

	httpReq, err := http.NewRequestWithContext(side.ctx, req.method, side.base+req.path, bytes.NewReader(req.body))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("build request: %w", err)
	}

	httpReq.Header.Set("Accept", req.accept)
	httpReq.Header.Set("User-Agent", "nextdeploy-differential")
	// Locally each scenario is its own client to the guard's rate limiter.
	// Cloudflare replaces this header with the real address.
	httpReq.Header.Set("Cf-Connecting-Ip", obs.ip)

	if req.cookie != "" {
		httpReq.Header.Set("Cookie", req.cookie)
	}

	if req.contentType != "" {
		httpReq.Header.Set("Content-Type", req.contentType)
	}

	for name, value := range req.header {
		httpReq.Header.Set(name, value)
	}

	started := time.Now()

	res, err := side.client.Do(httpReq)
	if err != nil {
		return nil, started, fmt.Errorf("%s %s: %w", req.method, req.path, err)
	}

	return res, started, nil
}

// bodyTiming is how a body arrived.
type bodyTiming struct {
	bursts    int
	firstByte time.Duration
	total     time.Duration
}

// readTimed reads body to the end, counting bursts of reads separated by
// more than burstGap.
func readTimed(body io.Reader, started time.Time) ([]byte, bodyTiming, error) {
	var (
		out    []byte
		timing bodyTiming
		last   time.Time
	)

	buf := make([]byte, readBufferSize)

	for {
		read, err := body.Read(buf)
		if read > 0 {
			now := time.Now()

			switch {
			case last.IsZero():
				timing.firstByte = now.Sub(started)
				timing.bursts = 1
			case now.Sub(last) > burstGap:
				timing.bursts++
			default:
			}

			last = now

			out = append(out, buf[:read]...)
		}

		if errors.Is(err, io.EOF) {
			timing.total = time.Since(started)

			return out, timing, nil
		}

		if err != nil {
			return out, timing, fmt.Errorf("read body: %w", err)
		}
	}
}

func isText(contentType string) bool {
	lower := strings.ToLower(contentType)

	return lower == "" || strings.HasPrefix(lower, "text/") || strings.Contains(lower, "json") ||
		strings.Contains(lower, "xml") || strings.Contains(lower, "javascript")
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:hashBytes])
}

// selectHeaders keeps the compared headers, normalised so only meaningful
// differences remain.
func selectHeaders(header http.Header, base string) map[string]string {
	out := map[string]string{}

	for name, values := range header {
		lower := strings.ToLower(name)
		if !isComparedHeader(lower) {
			continue
		}

		switch lower {
		case "set-cookie":
			out[lower] = cookieNames(values)
		case "location":
			out[lower] = strings.TrimPrefix(values[0], base)
		case "content-type":
			// Parameter values like charset are case-insensitive (RFC 9110).
			out[lower] = strings.ReplaceAll(strings.ToLower(strings.Join(values, ", ")), "; ", ";")
		case "vary":
			out[lower] = varyWithoutEncoding(values)
		default:
			out[lower] = strings.Join(values, ", ")
		}
	}

	return out
}

// varyWithoutEncoding drops Accept-Encoding from Vary. next start compresses
// and varies on it; on Workers compression belongs to Cloudflare's edge
// (shared/nextcompile/nextserver.go sets compress: false), which adds its
// own Vary. Comparing it would only restate that design.
func varyWithoutEncoding(values []string) string {
	var keep []string

	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			// Header names are case-insensitive: "Accept" and "accept" are
			// the same Vary.
			part = strings.ToLower(strings.TrimSpace(part))
			if part != "" && part != "accept-encoding" {
				keep = append(keep, part)
			}
		}
	}

	return strings.Join(keep, ", ")
}

// cookieNames reduces Set-Cookie to the sorted cookie names, marking the
// ones that expire the cookie.
func cookieNames(values []string) string {
	names := make([]string, 0, len(values))

	for _, value := range values {
		name, _, _ := strings.Cut(value, "=")

		lower := strings.ToLower(value)
		if strings.Contains(lower, "max-age=0") || strings.Contains(lower, "expires=thu, 01 jan 1970") {
			name += "(expired)"
		}

		names = append(names, name)
	}

	slices.Sort(names)

	return strings.Join(names, ",")
}

// normaliseBody replaces what legitimately differs per request: the side's
// own origin, timestamps, ids, nonces.
func normaliseBody(body, base string) string {
	body = strings.ReplaceAll(body, base, "<ORIGIN>")
	body = strings.ReplaceAll(body, strings.TrimPrefix(base, "http://"), "<HOST>")
	body = timestampRE.ReplaceAllString(body, "<TS>")
	body = labTimeRE.ReplaceAllString(body, "<TS>")
	body = uuidRE.ReplaceAllString(body, "<UUID>")
	body = uptimeRE.ReplaceAllString(body, `"uptime":<N>`)
	body = elapsedRE.ReplaceAllString(body, `"ms":<N>`)
	body = nonceRE.ReplaceAllString(body, `nonce="<NONCE>"`)

	return jobDigestRE.ReplaceAllString(body, "sha256=<HASH>")
}
