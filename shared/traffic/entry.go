// Package traffic turns Caddy's JSON access log into an answer to "who is
// hitting my VPS, from where, and which layer served them": real visitors vs
// verified crawlers vs bots faking a crawler's identity vs scanners, broken
// down by country and by serving layer (Caddy static, Go sidecar, Node).
//
// Everything here is pure and side-effect free except the DNS verifier and the
// GeoIP reader, both of which sit behind interfaces so tests stay offline.
package traffic

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Entry is the subset of a Caddy access-log line the analyzer needs.
type Entry struct {
	Time       time.Time
	RemoteIP   string // TCP peer (a Cloudflare edge when proxied).
	ClientIP   string // real visitor once trusted_proxies is configured.
	Method     string
	Host       string
	URI        string
	Path       string
	Proto      string
	Status     int
	Size       int64
	Duration   time.Duration
	ReqHeaders map[string][]string
	ResHeaders map[string][]string
}

// caddyRequest is the "request" object of a Caddy access-log line.
type caddyRequest struct {
	RemoteIP string              `json:"remote_ip"`
	ClientIP string              `json:"client_ip"`
	Proto    string              `json:"proto"`
	Method   string              `json:"method"`
	Host     string              `json:"host"`
	URI      string              `json:"uri"`
	Headers  map[string][]string `json:"headers"`
}

type caddyLine struct {
	TS          json.RawMessage     `json:"ts"`
	Msg         string              `json:"msg"`
	Request     caddyRequest        `json:"request"`
	Duration    float64             `json:"duration"`
	Size        int64               `json:"size"`
	Status      int                 `json:"status"`
	RespHeaders map[string][]string `json:"resp_headers"`
}

// ParseLine decodes one Caddy JSON access-log line. ok=false for blank lines
// and non-access entries (Caddy writes other loggers to the same file on some
// setups); err only for malformed JSON.
func ParseLine(line []byte) (Entry, bool, error) {
	var none Entry

	if strings.TrimSpace(string(line)) == "" {
		return none, false, nil
	}

	var raw caddyLine

	err := json.Unmarshal(line, &raw)
	if err != nil {
		return none, false, fmt.Errorf("decode caddy access log line: %w", err)
	}

	if raw.Request.URI == "" && raw.Request.Method == "" {
		return none, false, nil
	}

	return raw.entry(), true, nil
}

// entry converts a decoded access-log line into an Entry: the path loses its
// query/fragment and a missing client IP falls back to the TCP peer.
func (c *caddyLine) entry() Entry {
	entry := Entry{
		Time:       parseTS(c.TS),
		RemoteIP:   c.Request.RemoteIP,
		ClientIP:   c.Request.ClientIP,
		Method:     c.Request.Method,
		Host:       strings.ToLower(stripPort(c.Request.Host)),
		URI:        c.Request.URI,
		Path:       c.Request.URI,
		Proto:      c.Request.Proto,
		Status:     c.Status,
		Size:       c.Size,
		Duration:   time.Duration(c.Duration * float64(time.Second)),
		ReqHeaders: c.Request.Headers,
		ResHeaders: c.RespHeaders,
	}

	if i := strings.IndexAny(entry.Path, "?#"); i >= 0 {
		entry.Path = entry.Path[:i]
	}

	if entry.ClientIP == "" {
		entry.ClientIP = entry.RemoteIP
	}

	return entry
}

// parseTS accepts Caddy's default unix-seconds float as well as the string
// formats (RFC3339 / wall clock) an operator may have configured.
func parseTS(raw json.RawMessage) time.Time {
	text := strings.Trim(string(raw), `"`)
	if text == "" {
		return time.Time{}
	}

	secs, err := strconv.ParseFloat(text, 64)
	if err == nil {
		whole := int64(secs)

		return time.Unix(whole, int64((secs-float64(whole))*float64(time.Second))).UTC()
	}

	for _, layout := range []string{time.RFC3339Nano, "2006/01/02 15:04:05.000", "2006-01-02T15:04:05.000Z0700"} {
		parsed, perr := time.Parse(layout, text)
		if perr == nil {
			return parsed.UTC()
		}
	}

	return time.Time{}
}

func stripPort(host string) string {
	if strings.HasPrefix(host, "[") {
		if i := strings.Index(host, "]"); i > 0 {
			return host[1:i]
		}
	}

	if i := strings.LastIndexByte(host, ':'); i > 0 && strings.Count(host, ":") == 1 {
		return host[:i]
	}

	return host
}

// Header returns the first value of a header, case-insensitively (Caddy logs
// Go-canonicalised keys such as "Cf-Ipcountry" / "X-Nextdeploy-Handler").
func Header(h map[string][]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) && len(v) > 0 {
			return v[0]
		}
	}

	return ""
}

// UserAgent is the request's User-Agent ("" when absent).
func (e *Entry) UserAgent() string { return Header(e.ReqHeaders, "User-Agent") }

// Addr parses the visitor IP; invalid → zero Addr.
func (e *Entry) Addr() netip.Addr {
	addr, err := netip.ParseAddr(e.ClientIP)
	if err != nil {
		return netip.Addr{}
	}

	return addr.Unmap()
}

// ViaCloudflare reports whether the TCP peer is a Cloudflare edge — the only
// case in which Cloudflare-set request headers (CF-IPCountry) can be trusted.
func (e *Entry) ViaCloudflare() bool {
	peer, err := netip.ParseAddr(e.RemoteIP)
	if err != nil {
		return false
	}

	return isCloudflareEdge(peer.Unmap())
}
