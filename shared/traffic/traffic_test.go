package traffic

import (
	"bytes"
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

// testStart is the timestamp every synthetic log line is relative to.
func testStart() time.Time { return time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC) }

// req describes one synthetic Caddy access-log line. Build it with newReq and
// adjust it with the chainable setters.
type req struct {
	ip, remote, ua, method, uri, host string
	status                            int
	reqH, resH                        map[string]string
	at                                time.Duration
	dur                               float64
}

func newReq(ip, ua, uri string) *req {
	return &req{
		ip: ip, remote: ip, ua: ua, method: "GET", uri: uri, host: "example.com",
		status: 200, reqH: nil, resH: nil, at: 0, dur: 0,
	}
}

func (r *req) withStatus(status int) *req {
	r.status = status

	return r
}

func (r *req) withRemote(remote string) *req {
	r.remote = remote

	return r
}

func (r *req) withHost(host string) *req {
	r.host = host

	return r
}

func (r *req) withMethod(method string) *req {
	r.method = method

	return r
}

func (r *req) withAt(at time.Duration) *req {
	r.at = at

	return r
}

func (r *req) withDur(seconds float64) *req {
	r.dur = seconds

	return r
}

func (r *req) withReqH(headers map[string]string) *req {
	r.reqH = headers

	return r
}

func (r *req) withResH(headers map[string]string) *req {
	r.resH = headers

	return r
}

func (r *req) line(t *testing.T) []byte {
	t.Helper()

	reqHeaders := map[string][]string{}
	if r.ua != "" {
		reqHeaders["User-Agent"] = []string{r.ua}
	}

	for k, v := range r.reqH {
		reqHeaders[k] = []string{v}
	}

	resHeaders := map[string][]string{"Server": {"Caddy"}}
	for k, v := range r.resH {
		resHeaders[k] = []string{v}
	}

	encoded, err := json.Marshal(map[string]any{
		"level":  "info",
		"ts":     float64(testStart().Add(r.at).UnixNano()) / 1e9,
		"logger": "http.log.access.log0",
		"msg":    "handled request",
		"request": map[string]any{
			"remote_ip": r.remote, "client_ip": r.ip, "proto": "HTTP/2.0", "method": r.method,
			"host": r.host, "uri": r.uri, "headers": reqHeaders,
		},
		"duration": r.dur, "size": 1000, "status": r.status, "resp_headers": resHeaders,
	})
	if err != nil {
		t.Fatal(err)
	}

	return append(encoded, '\n')
}

func entries(t *testing.T, reqs ...*req) []Entry {
	t.Helper()

	out := make([]Entry, 0, len(reqs))

	for _, r := range reqs {
		entry, ok, err := ParseLine(r.line(t))
		if err != nil || !ok {
			t.Fatalf("parse %+v: ok=%v err=%v", r, ok, err)
		}

		out = append(out, entry)
	}

	return out
}

func sliceSource(list []Entry) Source {
	return func(emit func(Entry) error) error {
		for i := range list {
			err := emit(list[i])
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

func newFakeResolver(ptr, forward map[string][]string, timeout map[string]bool) *fakeResolver {
	return &fakeResolver{ptr: ptr, a: forward, timeout: timeout, mu: sync.Mutex{}, calls: 0}
}

func (f *fakeResolver) LookupAddr(_ context.Context, addr string) ([]string, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()

	if f.timeout[addr] {
		return nil, &net.DNSError{Err: "i/o timeout", Name: addr, IsTimeout: true}
	}

	if names, ok := f.ptr[addr]; ok {
		return names, nil
	}

	return nil, &net.DNSError{Err: "no such host", Name: addr, IsNotFound: true}
}

func (f *fakeResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	if addrs, ok := f.a[host]; ok {
		return addrs, nil
	}

	if f.timeout[host] {
		return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
	}

	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (f *fakeResolver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.calls
}

const (
	chromeUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	googlebotUA = "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)"
)

func testOptions(verifier Verifier) *Options {
	return &Options{
		Since: time.Time{}, Until: time.Time{}, Hosts: nil, Geo: nil,
		Verifier: verifier, MaxVerify: 0, TopN: 0,
	}
}

func newTestVerifier(res Resolver) *DNSVerifier {
	return &DNSVerifier{Resolver: res, Timeout: 0, mu: sync.Mutex{}, cache: nil}
}

func runAnalysis(t *testing.T, res *fakeResolver, list []Entry) *Report {
	t.Helper()

	if res == nil {
		res = newFakeResolver(nil, nil, nil)
	}

	rep, err := Analyze(context.Background(), sliceSource(list), testOptions(newTestVerifier(res)))
	if err != nil {
		t.Fatal(err)
	}

	return rep
}

func visitorOf(t *testing.T, rep *Report, visitor Visitor) VisitorStat {
	t.Helper()

	for _, stat := range rep.Visitors {
		if stat.Visitor == visitor {
			return stat
		}
	}

	t.Fatalf("visitor %s missing", visitor)

	return VisitorStat{Visitor: "", Requests: 0, Clients: 0, Pct: 0}
}

func TestVisitorClassification(t *testing.T) {
	res := newFakeResolver(
		map[string][]string{
			"66.249.66.1": {"crawl-66-249-66-1.googlebot.com."},
			// PTR claims Google, but googlebot.com doesn't resolve back to it.
			"203.0.113.9": {"crawl-1-2-3-4.googlebot.com."},
		},
		map[string][]string{"crawl-66-249-66-1.googlebot.com": {"66.249.66.1"}},
		map[string]bool{"198.51.100.7": true},
	)
	cubotUA := "Mozilla/5.0 (Linux; Android 10; CUBOT X30) AppleWebKit/537.36 (KHTML, like Gecko) " +
		"Chrome/120 Mobile Safari/537.36"
	gptbotUA := "Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; " +
		"+https://openai.com/gptbot)"
	list := entries(t,
		// Human: page + assets.
		newReq("81.2.69.142", chromeUA, "/"),
		newReq("81.2.69.142", chromeUA, "/_next/static/chunks/app.js"),
		// Human with a device name containing "bot" must stay human.
		newReq("81.2.69.143", cubotUA, "/docs"),
		// Real Googlebot.
		newReq("66.249.66.1", googlebotUA, "/docs"),
		// Fake Googlebot: no PTR at all.
		newReq("45.9.20.1", googlebotUA, "/"),
		// Fake Googlebot: spoofed PTR without forward confirmation.
		newReq("203.0.113.9", googlebotUA, "/"),
		// DNS timeout: unverified, never fake.
		newReq("198.51.100.7", googlebotUA, "/"),
		// GPTBot: declared, OpenAI has no DNS verification.
		newReq("20.171.1.1", gptbotUA, "/"),
		// Scanner probing .env.
		newReq("185.1.1.1", chromeUA, "/.env").withStatus(404),
		// Curl.
		newReq("1.1.1.2", "curl/8.5.0", "/api/health"),
	)
	// Browser UA, 5 pages, no assets → automation.
	for i := range NoAssetPageThreshold {
		list = append(list, entries(t, newReq("5.5.5.5", chromeUA, "/p"+string(rune('a'+i))))...)
	}

	rep := runAnalysis(t, res, list)

	want := map[Visitor]int64{
		VisitorHuman:       3,
		VisitorVerifiedBot: 1,
		VisitorFakeBot:     2,
		VisitorDeclaredBot: 2, // timeout Googlebot + GPTBot.
		VisitorScanner:     1,
		VisitorAutomation:  1 + NoAssetPageThreshold,
	}
	for visitor, n := range want {
		if got := visitorOf(t, rep, visitor).Requests; got != n {
			t.Errorf("%s requests = %d, want %d", visitor, got, n)
		}
	}

	var fakeIPs []string

	for _, suspect := range rep.Suspects {
		if suspect.Visitor == VisitorFakeBot {
			fakeIPs = append(fakeIPs, suspect.IP)
		}
	}

	if len(fakeIPs) != 2 || !strings.Contains(strings.Join(fakeIPs, ","), "203.0.113.9") {
		t.Errorf("fake suspects = %v", fakeIPs)
	}

	for _, bot := range rep.Bots {
		if bot.Name == "Googlebot" && (bot.Verified != 1 || bot.Fake != 2 || bot.Unverified != 1) {
			t.Errorf("Googlebot stat = %+v", bot)
		}
	}
}

func TestOne404IsNotAScanButAStormIs(t *testing.T) {
	list := entries(t,
		newReq("9.9.9.1", chromeUA, "/old-page").withStatus(404),
		newReq("9.9.9.1", chromeUA, "/_next/static/x.js"),
	)
	for i := range NotFoundStormThreshold {
		list = append(list, entries(t, newReq("9.9.9.2", chromeUA, "/guess"+string(rune('a'+i))).withStatus(404))...)
	}

	rep := runAnalysis(t, nil, list)
	if human := visitorOf(t, rep, VisitorHuman).Requests; human != 2 {
		t.Errorf("human = %d, want 2 (a single broken link is not scanning)", human)
	}

	if scanner := visitorOf(t, rep, VisitorScanner).Requests; scanner != NotFoundStormThreshold {
		t.Errorf("scanner = %d, want %d", scanner, NotFoundStormThreshold)
	}
}

func TestServedByLayers(t *testing.T) {
	cases := []struct {
		r       *req
		want    Layer
		handler string
	}{
		{newReq("1.2.3.4", "", "/_next/static/a.js").withResH(map[string]string{"Etag": "x"}), LayerCaddyStatic, ""},
		{
			newReq("1.2.3.4", "", "/logo.png").withResH(map[string]string{"Etag": "x", "Last-Modified": "y"}),
			LayerCaddyStatic, "",
		},
		{
			newReq("1.2.3.4", "", "/").withResH(map[string]string{
				"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "go-html", "X-Nextdeploy-Cache": "HIT",
			}),
			LayerSidecar, "go-html",
		},
		{
			newReq("1.2.3.4", "", "/_next/image?url=x").withResH(map[string]string{
				"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "go-image",
			}),
			LayerSidecar, "go-image",
		},
		{
			newReq("1.2.3.4", "", "/api/x").withResH(map[string]string{
				"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "node", "X-Nextdeploy-Fallback": "not-prerendered",
			}),
			LayerNode, "node",
		},
		{
			newReq("1.2.3.4", "", "/odd").withResH(map[string]string{"X-Nextdeploy-Sidecar": "go"}),
			LayerSidecar, "",
		},
		{newReq("1.2.3.4", "", "/ssr").withResH(map[string]string{"X-Powered-By": "Next.js"}), LayerNodeDirect, ""},
		{newReq("1.2.3.4", "", "/rsc").withResH(map[string]string{"Vary": "RSC, Accept"}), LayerNodeDirect, ""},
		{newReq("1.2.3.4", "", "/c").withResH(map[string]string{"X-Nextjs-Cache": "HIT"}), LayerNodeDirect, ""},
		{newReq("1.2.3.4", "", "/.env").withStatus(403), LayerBlocked, ""},
		{
			newReq("1.2.3.4", "", "/app-403").withStatus(403).withResH(map[string]string{"X-Powered-By": "Next.js"}),
			LayerNodeDirect, "",
		},
		{newReq("1.2.3.4", "", "/").withStatus(502), LayerCaddyError, ""},
		{newReq("1.2.3.4", "", "/").withStatus(503), LayerCaddyError, ""},
		{newReq("1.2.3.4", "", "/").withStatus(504), LayerCaddyError, ""},
		{newReq("1.2.3.4", "", "/plain"), LayerOther, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.r.uri, func(t *testing.T) {
			entry := entries(t, testCase.r)[0]

			got := ClassifyServed(&entry)
			if got.Layer != testCase.want || got.Handler != testCase.handler {
				t.Errorf("%s: got %+v, want %s/%s", testCase.r.uri, got, testCase.want, testCase.handler)
			}
		})
	}
}

func sidecarHeaders(handler, cache, fallback string) map[string]string {
	headers := map[string]string{"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": handler}
	if cache != "" {
		headers["X-Nextdeploy-Cache"] = cache
	}

	if fallback != "" {
		headers["X-Nextdeploy-Fallback"] = fallback
	}

	return headers
}

func TestSidecarSummary(t *testing.T) {
	list := entries(t,
		newReq("1.1.1.1", chromeUA, "/").withResH(sidecarHeaders("go-html", "HIT", "")),
		newReq("1.1.1.1", chromeUA, "/a").withResH(sidecarHeaders("go-html", "STALE", "")),
		newReq("1.1.1.1", chromeUA, "/b").withResH(sidecarHeaders("go-rsc", "HIT", "")),
		newReq("1.1.1.1", chromeUA, "/api").withResH(sidecarHeaders("node", "MISS-SSR", "middleware")),
	)

	sidecar := runAnalysis(t, nil, list).Sidecar
	if sidecar.Requests != 4 || sidecar.ServedByGo != 3 || sidecar.ForwardedToNode != 1 || sidecar.GoPct != 75 {
		t.Errorf("sidecar = %+v", sidecar)
	}

	if len(sidecar.FallbackReasons) != 1 || sidecar.FallbackReasons[0].Key != "middleware" {
		t.Errorf("fallbacks = %+v", sidecar.FallbackReasons)
	}
}

type mapGeo map[string]string

func (m mapGeo) Country(ip netip.Addr) string { return m[ip.String()] }
func (mapGeo) Close() error                   { return nil }

func TestCountryTrustsCFHeaderOnlyFromCloudflare(t *testing.T) {
	geo := mapGeo{"81.2.69.142": "GB", "45.9.20.1": "NL"}

	viaCF := entries(t, newReq("81.2.69.142", chromeUA, "/").
		withRemote("172.70.1.1").withReqH(map[string]string{"Cf-Ipcountry": "SO"}))[0]
	if code, src := ResolveCountry(&viaCF, geo); code != "SO" || src != GeoSourceCloudflare {
		t.Errorf("via Cloudflare: %s/%s, want SO from header", code, src)
	}
	// Direct-to-origin client forging the header: ignore it, use the DB.
	spoof := entries(t, newReq("45.9.20.1", chromeUA, "/").withReqH(map[string]string{"Cf-Ipcountry": "US"}))[0]
	if code, src := ResolveCountry(&spoof, geo); code != "NL" || src != GeoSourceDB {
		t.Errorf("spoofed header: %s/%s, want NL from DB", code, src)
	}
}

func TestReportWarnsWhenRealIPIsNotResolved(t *testing.T) {
	// client_ip == a Cloudflare edge: trusted_proxies isn't applied yet.
	list := entries(t, newReq("172.70.1.1", chromeUA, "/"))

	rep := runAnalysis(t, nil, list)
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "trusted_proxies") {
		t.Errorf("expected trusted_proxies note, got %v", rep.Notes)
	}
}

func TestHostAndWindowFilter(t *testing.T) {
	list := entries(t,
		newReq("1.1.1.1", chromeUA, "/").withHost("a.com"),
		newReq("1.1.1.1", chromeUA, "/").withHost("b.com"),
		newReq("1.1.1.1", chromeUA, "/").withHost("a.com").withAt(-48*time.Hour),
		newReq("1.1.1.1", chromeUA, "/").withHost("a.com").withAt(48*time.Hour),
	)

	opts := testOptions(nil)
	opts.Hosts = []string{"A.com"}
	opts.Since = testStart().Add(-time.Hour)
	opts.Until = testStart().Add(time.Hour)

	rep, err := Analyze(context.Background(), sliceSource(list), opts)
	if err != nil {
		t.Fatal(err)
	}

	if rep.Requests != 1 {
		t.Errorf("requests = %d, want 1", rep.Requests)
	}

	if rep.Lines != 4 {
		t.Errorf("lines = %d, want 4", rep.Lines)
	}
}

func logBytes(t *testing.T, reqs ...*req) []byte {
	t.Helper()

	var buf bytes.Buffer
	for _, r := range reqs {
		buf.Write(r.line(t))
	}

	return buf.Bytes()
}

func writeLog(t *testing.T, path string, reqs ...*req) {
	t.Helper()

	err := os.WriteFile(path, logBytes(t, reqs...), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func writeGzipLog(t *testing.T, path string, reqs ...*req) {
	t.Helper()

	err := os.WriteFile(path, gzipBytes(t, logBytes(t, reqs...)), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func appendToFile(t *testing.T, path string, data []byte) {
	t.Helper()

	file, err := os.OpenFile(filepath.Clean(path), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = file.Write(data)
	if err != nil {
		t.Fatal(err)
	}

	err = file.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverAndReadRotatedLogs(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "access.log")

	writeGzipLog(t, base+".2.gz", newReq("1.1.1.1", chromeUA, "/oldest"))
	writeLog(t, base+".1", newReq("1.1.1.1", chromeUA, "/middle"))
	writeLog(t, base, newReq("1.1.1.1", chromeUA, "/newest"))

	err := os.WriteFile(base+".1.bak-junk", []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	appendToFile(t, base, []byte("{not json\n"))

	paths, err := DiscoverLogs(base, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if len(paths) != 3 || !strings.HasSuffix(paths[0], ".2.gz") || paths[2] != base {
		t.Fatalf("paths = %v", paths)
	}

	source := &FileSource{Paths: paths, ParseErrors: 0, counting: false}

	var uris []string

	src := source.Source()

	err = src(func(entry Entry) error {
		uris = append(uris, entry.URI)

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The second pass must not double-count errors.
	err = src(func(Entry) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	if strings.Join(uris, ",") != "/oldest,/middle,/newest" {
		t.Errorf("order = %v", uris)
	}

	if source.ParseErrors != 1 {
		t.Errorf("parse errors = %d, want 1", source.ParseErrors)
	}
}

func TestFollowSurvivesCopytruncate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")

	err := os.WriteFile(path, newReq("1.1.1.1", "", "/before").line(t), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	got := make(chan string, 10)
	done := make(chan error, 1)

	go func() {
		done <- Follow(ctx, path, 20*time.Millisecond, func(entry Entry) error {
			got <- entry.URI

			return nil
		})
	}()

	next := func() string {
		select {
		case uri := <-got:
			return uri
		case <-ctx.Done():
			return "(timeout)"
		}
	}

	time.Sleep(60 * time.Millisecond)
	appendToFile(t, path, newReq("1.1.1.1", "", "/one").line(t))

	if uri := next(); uri != "/one" {
		t.Fatalf("first = %s (must start at end, skipping /before)", uri)
	}

	// Logrotate copytruncate.
	err = os.Truncate(path, 0)
	if err != nil {
		t.Fatal(err)
	}

	time.Sleep(60 * time.Millisecond)
	appendToFile(t, path, newReq("1.1.1.1", "", "/two").line(t))

	if uri := next(); uri != "/two" {
		t.Fatalf("after truncate = %s", uri)
	}

	cancel()

	err = <-done
	if err != nil {
		t.Errorf("Follow returned %v after cancel", err)
	}
}

func TestFormatSmoke(t *testing.T) {
	list := entries(t,
		newReq("1.1.1.1", chromeUA, "/").withResH(map[string]string{
			"X-Nextdeploy-Sidecar": "go", "X-Nextdeploy-Handler": "go-html", "X-Nextdeploy-Cache": "HIT",
		}),
		newReq("45.9.20.1", googlebotUA, "/"),
	)

	var buf bytes.Buffer

	err := Format(&buf, runAnalysis(t, nil, list), 10)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"Who is visiting", "Who served it", "Go sidecar: served 1", "fake-bot", "45.9.20.1"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("report missing %q:\n%s", want, buf.String())
		}
	}

	line := FormatLive(&list[0], VisitorHuman, "GB")
	if !strings.Contains(line, "go-html/HIT") || !strings.Contains(line, "human") {
		t.Errorf("live line = %q", line)
	}
}
