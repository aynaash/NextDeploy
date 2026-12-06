package traffic

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

type req struct {
	ip, remote, ua, method, uri, host string
	status                            int
	reqH, resH                        map[string]string
	at                                time.Duration
	dur                               float64
}

func (r req) line(t *testing.T) []byte {
	t.Helper()

	if r.method == "" {
		r.method = "GET"
	}

	if r.host == "" {
		r.host = "example.com"
	}

	if r.status == 0 {
		r.status = 200
	}

	if r.remote == "" {
		r.remote = r.ip
	}

	rh := map[string][]string{}
	if r.ua != "" {
		rh["User-Agent"] = []string{r.ua}
	}

	for k, v := range r.reqH {
		rh[k] = []string{v}
	}

	sh := map[string][]string{"Server": {"Caddy"}}
	for k, v := range r.resH {
		sh[k] = []string{v}
	}

	b, err := json.Marshal(map[string]any{
		"level": "info", "ts": float64(t0.Add(r.at).UnixNano()) / 1e9, "logger": "http.log.access.log0", "msg": "handled request",
		"request": map[string]any{
			"remote_ip": r.remote, "client_ip": r.ip, "proto": "HTTP/2.0", "method": r.method,
			"host": r.host, "uri": r.uri, "headers": rh,
		},
		"duration": r.dur, "size": 1000, "status": r.status, "resp_headers": sh,
	})
	if err != nil {
		t.Fatal(err)
	}

	return append(b, '\n')
}

func entries(t *testing.T, rs ...req) []Entry {
	t.Helper()

	var out []Entry

	for _, r := range rs {
		e, ok, err := ParseLine(r.line(t))
		if err != nil || !ok {
			t.Fatalf("parse %+v: ok=%v err=%v", r, ok, err)
		}

		out = append(out, e)
	}

	return out
}

func sliceSource(es []Entry) Source {
	return func(fn func(Entry) error) error {
		for _, e := range es {
			err := fn(e)
			if err != nil {
				return err
			}
		}

		return nil
	}
}

// fakeResolver: PTR and A records from maps; anything missing is NXDOMAIN;
// ips in timeout return a temporary error.
type fakeResolver struct {
	ptr     map[string][]string
	a       map[string][]string
	timeout map[string]bool
	mu      sync.Mutex
	calls   int
}

func (f *fakeResolver) LookupAddr(_ context.Context, addr string) ([]string, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()

	if f.timeout[addr] {
		return nil, &net.DNSError{Err: "i/o timeout", Name: addr, IsTimeout: true}
	}

	if n, ok := f.ptr[addr]; ok {
		return n, nil
	}

	return nil, &net.DNSError{Err: "no such host", Name: addr, IsNotFound: true}
}

func (f *fakeResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	if a, ok := f.a[host]; ok {
		return a, nil
	}

	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

const (
	chromeUA    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	googlebotUA = "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"
)

func analyze(t *testing.T, res *fakeResolver, es []Entry) *Report {
	t.Helper()

	if res == nil {
		res = &fakeResolver{}
	}

	rep, err := Analyze(context.Background(), sliceSource(es), Options{Verifier: &DNSVerifier{Resolver: res}})
	if err != nil {
		t.Fatal(err)
	}

	return rep
}

func visitorOf(t *testing.T, rep *Report, v Visitor) VisitorStat {
	t.Helper()

	for _, s := range rep.Visitors {
		if s.Visitor == v {
			return s
		}
	}

	t.Fatalf("visitor %s missing", v)

	return VisitorStat{}
}

func TestVisitorClassification(t *testing.T) {
	res := &fakeResolver{
		ptr: map[string][]string{
			"66.249.66.1": {"crawl-66-249-66-1.googlebot.com."},
			// PTR claims Google, but googlebot.com doesn't resolve back to it.
			"203.0.113.9": {"crawl-1-2-3-4.googlebot.com."},
		},
		a:       map[string][]string{"crawl-66-249-66-1.googlebot.com": {"66.249.66.1"}},
		timeout: map[string]bool{"198.51.100.7": true},
	}
	es := entries(t,
		// human: page + assets
		req{ip: "81.2.69.142", ua: chromeUA, uri: "/"},
		req{ip: "81.2.69.142", ua: chromeUA, uri: "/_next/static/chunks/app.js"},
		// human with a device name containing "bot" must stay human
		req{ip: "81.2.69.143", ua: "Mozilla/5.0 (Linux; Android 10; CUBOT X30) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120 Mobile Safari/537.36", uri: "/docs"},
		// real Googlebot
		req{ip: "66.249.66.1", ua: googlebotUA, uri: "/docs"},
		// fake Googlebot: no PTR at all
		req{ip: "45.9.20.1", ua: googlebotUA, uri: "/"},
		// fake Googlebot: spoofed PTR without forward confirmation
		req{ip: "203.0.113.9", ua: googlebotUA, uri: "/"},
		// DNS timeout: unverified, never fake
		req{ip: "198.51.100.7", ua: googlebotUA, uri: "/"},
		// GPTBot: declared, OpenAI has no DNS verification
		req{ip: "20.171.1.1", ua: "Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; +https://openai.com/gptbot)", uri: "/"},
		// scanner probing .env
		req{ip: "185.1.1.1", ua: chromeUA, uri: "/.env", status: 404},
		// curl
		req{ip: "1.1.1.2", ua: "curl/8.5.0", uri: "/api/health"},
	)
	// browser UA, 5 pages, no assets → automation
	for i := range NoAssetPageThreshold {
		es = append(es, entries(t, req{ip: "5.5.5.5", ua: chromeUA, uri: "/p" + string(rune('a'+i))})...)
	}

	rep := analyze(t, res, es)

	want := map[Visitor]int64{
		VisitorHuman:       3,
		VisitorVerifiedBot: 1,
		VisitorFakeBot:     2,
		VisitorDeclaredBot: 2, // timeout Googlebot + GPTBot
		VisitorScanner:     1,
		VisitorAutomation:  1 + NoAssetPageThreshold,
	}
	for v, n := range want {
		if got := visitorOf(t, rep, v).Requests; got != n {
			t.Errorf("%s requests = %d, want %d", v, got, n)
		}
	}

	var fakeIPs []string

	for _, s := range rep.Suspects {
		if s.Visitor == VisitorFakeBot {
			fakeIPs = append(fakeIPs, s.IP)
		}
	}

	if len(fakeIPs) != 2 || !strings.Contains(strings.Join(fakeIPs, ","), "203.0.113.9") {
		t.Errorf("fake suspects = %v", fakeIPs)
	}

	for _, b := range rep.Bots {
		if b.Name == "Googlebot" && (b.Verified != 1 || b.Fake != 2 || b.Unverified != 1) {
			t.Errorf("Googlebot stat = %+v", b)
		}
	}
}

func TestOne404IsNotAScanButAStormIs(t *testing.T) {
	es := entries(t,
		req{ip: "9.9.9.1", ua: chromeUA, uri: "/old-page", status: 404},
		req{ip: "9.9.9.1", ua: chromeUA, uri: "/_next/static/x.js"},
	)
	for i := range NotFoundStormThreshold {
		es = append(es, entries(t, req{ip: "9.9.9.2", ua: chromeUA, uri: "/guess" + string(rune('a'+i)), status: 404})...)
	}

	rep := analyze(t, nil, es)
	if h := visitorOf(t, rep, VisitorHuman).Requests; h != 2 {
		t.Errorf("human = %d, want 2 (a single broken link is not scanning)", h)
	}

	if s := visitorOf(t, rep, VisitorScanner).Requests; s != NotFoundStormThreshold {
		t.Errorf("scanner = %d, want %d", s, NotFoundStormThreshold)
	}
}

func TestServedByLayers(t *testing.T) {
	cases := []struct {
		r    req
		want Layer
		h    string
	}{
		{req{uri: "/_next/static/a.js", resH: map[string]string{"Etag": "x"}}, LayerCaddyStatic, ""},
		{req{uri: "/logo.png", resH: map[string]string{"Etag": "x", "Last-Modified": "y"}}, LayerCaddyStatic, ""},
		{req{uri: "/", resH: map[string]string{"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "go-html", "X-Nextdeploy-Cache": "HIT"}}, LayerSidecar, "go-html"},
		{req{uri: "/_next/image?url=x", resH: map[string]string{"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "go-image"}}, LayerSidecar, "go-image"},
		{req{uri: "/api/x", resH: map[string]string{"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "node", "X-Nextdeploy-Fallback": "not-prerendered"}}, LayerNode, "node"},
		{req{uri: "/ssr", resH: map[string]string{"X-Powered-By": "Next.js"}}, LayerNodeDirect, ""},
		{req{uri: "/.env", status: 403}, LayerBlocked, ""},
		{req{uri: "/", status: 502}, LayerCaddyError, ""},
	}
	for _, c := range cases {
		c.r.ip = "1.2.3.4"
		e := entries(t, c.r)[0]

		got := ClassifyServed(e)
		if got.Layer != c.want || got.Handler != c.h {
			t.Errorf("%s: got %+v, want %s/%s", c.r.uri, got, c.want, c.h)
		}
	}
}

func TestSidecarSummary(t *testing.T) {
	sc := func(h, cache, fb string) map[string]string {
		m := map[string]string{"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": h}
		if cache != "" {
			m["X-Nextdeploy-Cache"] = cache
		}

		if fb != "" {
			m["X-Nextdeploy-Fallback"] = fb
		}

		return m
	}
	es := entries(t,
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/", resH: sc("go-html", "HIT", "")},
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/a", resH: sc("go-html", "STALE", "")},
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/b", resH: sc("go-rsc", "HIT", "")},
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/api", resH: sc("node", "MISS-SSR", "middleware")},
	)

	s := analyze(t, nil, es).Sidecar
	if s.Requests != 4 || s.ServedByGo != 3 || s.ForwardedToNode != 1 || s.GoPct != 75 {
		t.Errorf("sidecar = %+v", s)
	}

	if len(s.FallbackReasons) != 1 || s.FallbackReasons[0].Key != "middleware" {
		t.Errorf("fallbacks = %+v", s.FallbackReasons)
	}
}

type mapGeo map[string]string

func (m mapGeo) Country(ip netip.Addr) string { return m[ip.String()] }
func (mapGeo) Close() error                   { return nil }

func TestCountryTrustsCFHeaderOnlyFromCloudflare(t *testing.T) {
	geo := mapGeo{"81.2.69.142": "GB", "45.9.20.1": "NL"}

	viaCF := entries(t, req{ip: "81.2.69.142", remote: "172.70.1.1", ua: chromeUA, uri: "/", reqH: map[string]string{"Cf-Ipcountry": "SO"}})[0]
	if c, src := ResolveCountry(viaCF, geo); c != "SO" || src != GeoSourceCloudflare {
		t.Errorf("via Cloudflare: %s/%s, want SO from header", c, src)
	}
	// Direct-to-origin client forging the header: ignore it, use the DB.
	spoof := entries(t, req{ip: "45.9.20.1", ua: chromeUA, uri: "/", reqH: map[string]string{"Cf-Ipcountry": "US"}})[0]
	if c, src := ResolveCountry(spoof, geo); c != "NL" || src != GeoSourceDB {
		t.Errorf("spoofed header: %s/%s, want NL from DB", c, src)
	}
}

func TestReportWarnsWhenRealIPIsNotResolved(t *testing.T) {
	// client_ip == a Cloudflare edge: trusted_proxies isn't applied yet.
	es := entries(t, req{ip: "172.70.1.1", remote: "172.70.1.1", ua: chromeUA, uri: "/"})

	rep := analyze(t, nil, es)
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "trusted_proxies") {
		t.Errorf("expected trusted_proxies note, got %v", rep.Notes)
	}
}

func TestHostAndWindowFilter(t *testing.T) {
	es := entries(t,
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/", host: "a.com"},
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/", host: "b.com"},
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/", host: "a.com", at: -48 * time.Hour},
	)

	rep, err := Analyze(context.Background(), sliceSource(es), Options{Hosts: []string{"A.com"}, Since: t0.Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	if rep.Requests != 1 {
		t.Errorf("requests = %d, want 1", rep.Requests)
	}
}

func TestDiscoverAndReadRotatedLogs(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "access.log")
	write := func(p string, gz bool, rs ...req) {
		var buf bytes.Buffer
		for _, r := range rs {
			buf.Write(r.line(t))
		}

		data := buf.Bytes()

		if gz {
			var z bytes.Buffer

			w := gzip.NewWriter(&z)
			_, _ = w.Write(data)
			_ = w.Close()
			data = z.Bytes()
		}

		err := os.WriteFile(p, data, 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	write(base+".2.gz", true, req{ip: "1.1.1.1", ua: chromeUA, uri: "/oldest"})
	write(base+".1", false, req{ip: "1.1.1.1", ua: chromeUA, uri: "/middle"})
	write(base, false, req{ip: "1.1.1.1", ua: chromeUA, uri: "/newest"})

	if err := os.WriteFile(base+".1.bak-junk", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(base, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = f.WriteString("{not json\n")
	_ = f.Close()

	paths, err := DiscoverLogs(base, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if len(paths) != 3 || !strings.HasSuffix(paths[0], ".2.gz") || paths[2] != base {
		t.Fatalf("paths = %v", paths)
	}

	fs := &FileSource{Paths: paths}

	var uris []string

	src := fs.Source()
	_ = src(func(e Entry) error {
		uris = append(uris, e.URI)
		return nil
	})
	_ = src(func(Entry) error { return nil }) // second pass must not double-count errors

	if strings.Join(uris, ",") != "/oldest,/middle,/newest" {
		t.Errorf("order = %v", uris)
	}

	if fs.ParseErrors != 1 {
		t.Errorf("parse errors = %d, want 1", fs.ParseErrors)
	}
}

func TestFollowSurvivesCopytruncate(t *testing.T) {
	dir := t.TempDir()

	path := filepath.Join(dir, "access.log")
	err := os.WriteFile(path, req{ip: "1.1.1.1", uri: "/before"}.line(t), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got := make(chan string, 10)

	go func() {
		_ = Follow(ctx, path, 20*time.Millisecond, func(e Entry) error {
			got <- e.URI
			return nil
		})
	}()

	appendLine := func(uri string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}

		_, _ = f.Write(req{ip: "1.1.1.1", uri: uri}.line(t))
		_ = f.Close()
	}
	next := func() string {
		select {
		case u := <-got:
			return u
		case <-ctx.Done():
			return "(timeout)"
		}
	}

	time.Sleep(60 * time.Millisecond)
	appendLine("/one")

	if u := next(); u != "/one" {
		t.Fatalf("first = %s (must start at end, skipping /before)", u)
	}

	err = os.Truncate(path, 0)
	if err != nil { // logrotate copytruncate
		t.Fatal(err)
	}

	time.Sleep(60 * time.Millisecond)
	appendLine("/two")

	if u := next(); u != "/two" {
		t.Fatalf("after truncate = %s", u)
	}
}

func TestFormatSmoke(t *testing.T) {
	es := entries(t,
		req{ip: "1.1.1.1", ua: chromeUA, uri: "/", resH: map[string]string{"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "go-html", "X-Nextdeploy-Cache": "HIT"}},
		req{ip: "45.9.20.1", ua: googlebotUA, uri: "/"},
	)

	var buf bytes.Buffer
	Format(&buf, analyze(t, nil, es), 10)

	for _, want := range []string{"Who is visiting", "Who served it", "Go sidecar: served 1", "fake-bot", "45.9.20.1"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("report missing %q:\n%s", want, buf.String())
		}
	}

	line := FormatLive(es[0], VisitorHuman, "GB")
	if !strings.Contains(line, "go-html/HIT") || !strings.Contains(line, "human") {
		t.Errorf("live line = %q", line)
	}
}
