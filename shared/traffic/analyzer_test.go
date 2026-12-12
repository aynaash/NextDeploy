package traffic

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var errTestSource = errors.New("source failed")

// countingVerifier returns a fixed verdict and records how often it ran.
type countingVerifier struct {
	mu      sync.Mutex
	verdict Verdict
	calls   int
}

func newCountingVerifier(verdict Verdict) *countingVerifier {
	return &countingVerifier{mu: sync.Mutex{}, verdict: verdict, calls: 0}
}

func (c *countingVerifier) Verify(context.Context, netip.Addr, *Bot) Verdict {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.calls++

	return c.verdict
}

func (c *countingVerifier) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.calls
}

func testClient(kind UAKind, bot *Bot) *client {
	return newClient(netip.MustParseAddr("1.2.3.4"), "1.2.3.4", "ua", kind, bot)
}

func TestClassifyClient(t *testing.T) {
	google := googleBot()
	gpt := IdentifyBot("GPTBot/1.0")

	withCounts := func(base *client, adjust func(*client)) *client {
		adjust(base)

		return base
	}

	cases := []struct {
		name        string
		known       *client
		verdict     Verdict
		wantVisitor Visitor
		wantReason  string
	}{
		{"attack tool", testClient(UAAttackTool, nil), VerdictUnknown, VisitorScanner, "attack-tool user agent"},
		{
			"probe", withCounts(testClient(UABrowser, nil), func(c *client) { c.probes = 2 }),
			VerdictUnknown, VisitorScanner, "2 vulnerability probe(s)",
		},
		{
			"blocked", withCounts(testClient(UABrowser, nil), func(c *client) { c.blocked = 3 }),
			VerdictUnknown, VisitorScanner, "blocked 3 times by WAF/Caddy",
		},
		{
			"404 storm", withCounts(testClient(UABrowser, nil), func(c *client) { c.notFound, c.requests = 10, 12 }),
			VerdictUnknown, VisitorScanner, "404 storm (10 of 12 requests)",
		},
		{
			"many 404s but mostly fine", withCounts(testClient(UABrowser, nil), func(c *client) { c.notFound, c.requests = 10, 30 }),
			VerdictUnknown, VisitorHuman, "",
		},
		{"verified crawler", testClient(UAKnownBot, google), VerdictVerified, VisitorVerifiedBot, "forward-confirmed reverse DNS"},
		// Crawlers follow old links: a verified Googlebot fetching a dead
		// /old-page.php is still Googlebot, never a ban candidate.
		{
			"verified crawler hits a probe-looking 404",
			withCounts(testClient(UAKnownBot, googleBot()), func(c *client) { c.probes, c.weakProbes = 1, 4 }),
			VerdictVerified, VisitorVerifiedBot, "forward-confirmed reverse DNS",
		},
		{
			"unverified crawler with probes is still a scanner",
			withCounts(testClient(UAKnownBot, googleBot()), func(c *client) { c.probes = 1 }),
			VerdictFake, VisitorScanner, "1 vulnerability probe(s)",
		},
		// One 404 on a .php/.bak/.old path is an old bookmark, not a scan.
		{
			"browser with one old .php link", withCounts(testClient(UABrowser, nil), func(c *client) { c.weakProbes, c.pages, c.assets = 1, 3, 4 }),
			VerdictUnknown, VisitorHuman, "",
		},
		{
			"browser requesting many script files",
			withCounts(testClient(UABrowser, nil), func(c *client) { c.weakProbes = WeakProbeScannerThreshold }),
			VerdictUnknown, VisitorScanner, "3 requests for missing script or backup files",
		},
		{"fake crawler", testClient(UAKnownBot, google), VerdictFake, VisitorFakeBot, "claims Googlebot but IP is not Google's"},
		{
			"unverified crawler", testClient(UAKnownBot, google), VerdictUnknown, VisitorDeclaredBot,
			"identity not verified (DNS unavailable or over budget)",
		},
		{"crawler without DNS verification", testClient(UAKnownBot, gpt), VerdictFake, VisitorDeclaredBot, "OpenAI publishes no DNS verification"},
		{"generic bot", testClient(UAGenericBot, nil), VerdictUnknown, VisitorDeclaredBot, "self-declared bot"},
		{"automation", testClient(UAAutomation, nil), VerdictUnknown, VisitorAutomation, "HTTP library / headless client"},
		{"empty ua", testClient(UAEmpty, nil), VerdictUnknown, VisitorAutomation, "no user agent"},
		{"unknown ua", testClient(UAUnknown, nil), VerdictUnknown, VisitorAutomation, "unrecognized client"},
		{
			"browser without assets", withCounts(testClient(UABrowser, nil), func(c *client) { c.pages = NoAssetPageThreshold }),
			VerdictUnknown, VisitorAutomation, "browser UA but 5 pages with zero assets",
		},
		{
			"browser with assets", withCounts(testClient(UABrowser, nil), func(c *client) { c.pages, c.assets = 20, 1 }),
			VerdictUnknown, VisitorHuman, "",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			visitor, reason := classifyClient(testCase.known, testCase.verdict)
			if visitor != testCase.wantVisitor || reason != testCase.wantReason {
				t.Errorf("classifyClient = %s %q, want %s %q", visitor, reason, testCase.wantVisitor, testCase.wantReason)
			}
		})
	}
}

func TestObserveCountsKindsAndSamples(t *testing.T) {
	analyzer := NewAnalyzer(&Options{
		Since: time.Time{}, Until: time.Time{}, Hosts: nil, Geo: nil, Verifier: nil, MaxVerify: 0, TopN: 0,
	})
	list := entries(t,
		newReq("7.7.7.7", chromeUA, "/"),
		newReq("7.7.7.7", chromeUA, "/app.css"),
		newReq("7.7.7.7", chromeUA, "/form").withMethod("POST"),
		newReq("7.7.7.7", chromeUA, "/gone").withStatus(410),
		newReq("7.7.7.7", chromeUA, "/missing").withStatus(404),
		newReq("7.7.7.7", chromeUA, "/wp-admin").withStatus(404),
		newReq("7.7.7.7", chromeUA, "/admin").withStatus(403),
		newReq("7.7.7.7", chromeUA, "/.git/config").withStatus(404),
		newReq("7.7.7.7", chromeUA, "/about.php").withStatus(404),
	)

	for i := range list {
		analyzer.Observe(&list[i])
	}

	known := analyzer.clientFor(&list[0])
	if known.requests != 9 || known.pages != 4 || known.assets != 1 || known.probes != 2 || known.weakProbes != 1 {
		t.Errorf("counts = req %d pages %d assets %d probes %d weak %d",
			known.requests, known.pages, known.assets, known.probes, known.weakProbes)
	}

	if known.notFound != 5 || known.blocked != 1 {
		t.Errorf("notFound = %d blocked = %d", known.notFound, known.blocked)
	}

	wantSamples := []string{"GET /missing", "GET /wp-admin", "GET /admin"}
	if strings.Join(known.samples, ",") != strings.Join(wantSamples, ",") {
		t.Errorf("samples = %v, want %v", known.samples, wantSamples)
	}
}

func TestAnalyzeVerifyBudget(t *testing.T) {
	list := entries(t,
		newReq("66.249.66.1", googlebotUA, "/"),
		newReq("66.249.66.1", googlebotUA, "/a"),
		newReq("66.249.66.2", googlebotUA, "/"),
		newReq("66.249.66.3", googlebotUA, "/"),
	)

	verifier := newCountingVerifier(VerdictVerified)
	opts := testOptions(verifier)
	opts.MaxVerify = 1

	rep, err := Analyze(context.Background(), sliceSource(list), opts)
	if err != nil {
		t.Fatal(err)
	}

	if verifier.count() != 1 {
		t.Errorf("verifications = %d, want 1", verifier.count())
	}

	if verified := visitorOf(t, rep, VisitorVerifiedBot).Requests; verified != 2 {
		t.Errorf("verified requests = %d, want 2 (the busiest IP)", verified)
	}

	if !strings.Contains(strings.Join(rep.Notes, "\n"), "verified the busiest 1") {
		t.Errorf("notes = %v", rep.Notes)
	}
}

func TestAnalyzeNegativeMaxVerifyDisablesDNS(t *testing.T) {
	list := entries(t, newReq("66.249.66.1", googlebotUA, "/"))

	verifier := newCountingVerifier(VerdictFake)
	opts := testOptions(verifier)
	opts.MaxVerify = -1

	rep, err := Analyze(context.Background(), sliceSource(list), opts)
	if err != nil {
		t.Fatal(err)
	}

	if verifier.count() != 0 {
		t.Errorf("verifications = %d, want 0", verifier.count())
	}

	if declared := visitorOf(t, rep, VisitorDeclaredBot).Requests; declared != 1 {
		t.Errorf("declared = %d, want 1", declared)
	}
}

func TestAnalyzePropagatesErrors(t *testing.T) {
	failing := func(func(Entry) error) error { return errTestSource }

	_, err := Analyze(context.Background(), failing, testOptions(nil))
	if !errors.Is(err, errTestSource) {
		t.Errorf("first pass: err = %v", err)
	}

	pass := 0
	secondFails := func(emit func(Entry) error) error {
		pass++
		if pass == 2 {
			return errTestSource
		}

		return sliceSource(nil)(emit)
	}

	_, err = Analyze(context.Background(), secondFails, testOptions(nil))
	if !errors.Is(err, errTestSource) {
		t.Errorf("second pass: err = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = Analyze(ctx, sliceSource(entries(t, newReq("1.1.1.1", chromeUA, "/"))), testOptions(nil))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: err = %v", err)
	}
}

func TestReportAggregates(t *testing.T) {
	geo := mapGeo{"81.2.69.142": "GB"}
	list := entries(t,
		newReq("81.2.69.142", chromeUA, "/").withDur(0.003),
		newReq("81.2.69.142", chromeUA, "/_next/static/a.js").withDur(0.0005),
		newReq("185.1.1.1", chromeUA, "/.env").withStatus(404).withDur(12),
		newReq("45.9.20.1", googlebotUA, "/"),
	)

	opts := testOptions(newTestVerifier(newFakeResolver(nil, nil, nil)))
	opts.Geo = geo

	rep, err := Analyze(context.Background(), sliceSource(list), opts)
	if err != nil {
		t.Fatal(err)
	}

	if rep.Requests != 4 || rep.Clients != 3 || rep.Bytes != 4000 {
		t.Errorf("totals = req %d clients %d bytes %d", rep.Requests, rep.Clients, rep.Bytes)
	}

	if rep.Geo.Attribution != GeoAttribution || rep.Geo.Sources[GeoSourceDB] != 2 {
		t.Errorf("geo = %+v", rep.Geo)
	}

	countries := map[string]CountryStat{}
	for _, stat := range rep.Countries {
		countries[stat.Country] = stat
	}

	if gb := countries["GB"]; gb.Human != 2 || gb.Requests != 2 {
		t.Errorf("GB = %+v", gb)
	}

	if unknown := countries[unknownCountry]; unknown.Scanner != 1 || unknown.Fake != 1 || unknown.Bots != 2 {
		t.Errorf("?? = %+v", unknown)
	}

	if len(rep.Suspects) != 2 {
		t.Errorf("suspects = %+v", rep.Suspects)
	}

	if len(rep.Statuses) != 2 || rep.Statuses[0].Key != "2xx" || rep.Statuses[0].Count != 3 {
		t.Errorf("statuses = %+v", rep.Statuses)
	}

	if routes := rep.TopRoutes[VisitorHuman]; len(routes) != 2 {
		t.Errorf("human routes = %+v", routes)
	}

	for _, layer := range rep.Layers {
		if layer.Layer == LayerOther && layer.P95Ms != -1 {
			t.Errorf("12s request should land in the overflow bucket: %+v", layer)
		}
	}
}

func TestReportNotesWithoutGeoDB(t *testing.T) {
	rep := runAnalysis(t, nil, entries(t, newReq("81.2.69.142", chromeUA, "/")))

	if !strings.Contains(strings.Join(rep.Notes, "\n"), "No GeoIP database") {
		t.Errorf("notes = %v", rep.Notes)
	}

	if rep.Geo.Attribution != "" {
		t.Errorf("attribution without DB data: %q", rep.Geo.Attribution)
	}
}

func TestEmptyReportKeepsNullSlices(t *testing.T) {
	rep := runAnalysis(t, nil, nil)

	if rep.Countries != nil || rep.Bots != nil || rep.Layers != nil || rep.Suspects != nil {
		t.Errorf("empty report slices should stay nil for JSON null: %+v", rep)
	}

	if len(rep.Visitors) != len(AllVisitors()) {
		t.Errorf("visitors = %+v", rep.Visitors)
	}
}

func TestFinalizeClientsRunsOnce(t *testing.T) {
	verifier := newCountingVerifier(VerdictVerified)
	analyzer := NewAnalyzer(&Options{
		Since: time.Time{}, Until: time.Time{}, Hosts: nil, Geo: nil, Verifier: verifier, MaxVerify: 0, TopN: 0,
	})
	entry := entries(t, newReq("66.249.66.1", googlebotUA, "/"))[0]
	analyzer.Observe(&entry)

	analyzer.FinalizeClients(context.Background())
	analyzer.FinalizeClients(context.Background())

	if verifier.count() != 1 {
		t.Errorf("verifications = %d, want 1", verifier.count())
	}
}

func TestTallyRouteCapsDistinctRoutes(t *testing.T) {
	analyzer := NewAnalyzer(&Options{
		Since: time.Time{}, Until: time.Time{}, Hosts: nil, Geo: nil, Verifier: nil, MaxVerify: 0, TopN: 0,
	})

	routes := make(map[string]int64, maxRoutesPerClass)
	for i := range maxRoutesPerClass {
		routes["/r"+string(rune('a'+i%26))+strings.Repeat("x", i/26)] = 1
	}

	analyzer.routes[VisitorScanner] = routes
	analyzer.tallyRoute(VisitorScanner, "/brand-new")
	analyzer.tallyRoute(VisitorScanner, "/ra")

	if routes[otherRoute] != 1 || routes["/ra"] != 2 {
		t.Errorf("(other) = %d, /ra = %d", routes[otherRoute], routes["/ra"])
	}
}

func TestLiveClassify(t *testing.T) {
	verifier := newCountingVerifier(VerdictFake)
	opts := testOptions(verifier)
	opts.Hosts = []string{"Example.com"}
	live := NewLive(opts)

	list := entries(t,
		newReq("45.9.20.1", googlebotUA, "/"),
		newReq("1.1.1.1", chromeUA, "/").withHost("other.com"),
		newReq("2.2.2.2", "curl/8", "/"),
	)

	if !live.Accept(&list[0]) || live.Accept(&list[1]) {
		t.Fatal("host filter not applied")
	}

	visitor, reason, country := live.Classify(context.Background(), &list[0])
	if visitor != VisitorFakeBot || !strings.Contains(reason, "Googlebot") || country != "" {
		t.Errorf("googlebot = %s %q %q", visitor, reason, country)
	}

	visitor, _, _ = live.Classify(context.Background(), &list[2])
	if visitor != VisitorAutomation {
		t.Errorf("curl = %s", visitor)
	}

	if verifier.count() != 1 {
		t.Errorf("verifications = %d, want 1", verifier.count())
	}
}

func TestLatencyHistogram(t *testing.T) {
	cases := []struct {
		dur  time.Duration
		want int
	}{
		{0, 0},
		{time.Millisecond, 0},
		{1500 * time.Microsecond, 1},
		{10 * time.Second, numLatencyBuckets - 1},
		{11 * time.Second, numLatencyBuckets},
	}
	for _, testCase := range cases {
		if got := latencyBucket(testCase.dur); got != testCase.want {
			t.Errorf("latencyBucket(%v) = %d, want %d", testCase.dur, got, testCase.want)
		}
	}

	bounds := latencyBucketsMs()
	if bounds[0] != 1 || bounds[numLatencyBuckets-1] != 10000 {
		t.Errorf("bucket bounds = %v", bounds)
	}

	hist := make([]int64, numLatencyBuckets+1)
	if got := histPercentile(hist, p50); got != 0 {
		t.Errorf("empty histogram p50 = %v", got)
	}

	hist[0], hist[3] = 9, 1
	if got := histPercentile(hist, p50); got != 1 {
		t.Errorf("p50 = %v, want 1", got)
	}

	if got := histPercentile(hist, 1); got != 10 {
		t.Errorf("p100 = %v, want 10", got)
	}

	hist[numLatencyBuckets] = 100
	if got := histPercentile(hist, p95); got != -1 {
		t.Errorf("overflow p95 = %v, want -1", got)
	}
}

func TestSmallHelpers(t *testing.T) {
	if got := statusClass(204); got != "2xx" {
		t.Errorf("statusClass(204) = %s", got)
	}

	if got := statusClass(0); got != "other" {
		t.Errorf("statusClass(0) = %s", got)
	}

	pctCases := []struct {
		n, total int64
		want     float64
	}{{0, 0, 0}, {1, 3, 33.3}, {2, 3, 66.7}, {3, 4, 75}, {1, 1, 100}}
	for _, testCase := range pctCases {
		if got := pct(testCase.n, testCase.total); got != testCase.want {
			t.Errorf("pct(%d,%d) = %v, want %v", testCase.n, testCase.total, got, testCase.want)
		}
	}

	ranked := rank(map[string]int64{"b": 2, "a": 2, "c": 5}, 2)
	if len(ranked) != 2 || ranked[0].Key != "c" || ranked[1].Key != "a" {
		t.Errorf("rank = %+v", ranked)
	}

	if got := truncate("abcdef", 4); got != "abc…" {
		t.Errorf("truncate = %q", got)
	}

	if got := truncate("abc", 4); got != "abc" {
		t.Errorf("truncate short = %q", got)
	}

	if botOperator(nil) != "" || botOperator(googleBot()) != "Google" {
		t.Error("botOperator mismatch")
	}

	if !isCrawlerVisitor(VisitorFakeBot) || isCrawlerVisitor(VisitorScanner) {
		t.Error("isCrawlerVisitor mismatch")
	}

	if !isNotFoundStatus(410) || isNotFoundStatus(403) {
		t.Error("isNotFoundStatus mismatch")
	}
}

func TestSortedByRequests(t *testing.T) {
	stats := map[string]*BotStat{
		"a": newBotStat(&Bot{Name: "a", Operator: "x", RDNSSuffixes: nil}),
		"b": newBotStat(&Bot{Name: "b", Operator: "x", RDNSSuffixes: nil}),
	}
	stats["b"].Requests = 5

	got := sortedByRequests(stats, func(stat BotStat) int64 { return stat.Requests })
	if len(got) != 2 || got[0].Name != "b" {
		t.Errorf("sorted = %+v", got)
	}

	empty := sortedByRequests(map[string]*BotStat{}, func(stat BotStat) int64 { return stat.Requests })
	if empty != nil {
		t.Errorf("empty = %#v, want nil", empty)
	}
}

func TestClientOverflowPoolsExtraClients(t *testing.T) {
	analyzer := NewAnalyzer(&Options{
		Since: time.Time{}, Until: time.Time{}, Hosts: nil, Geo: nil, Verifier: nil, MaxVerify: 0, TopN: 0,
	})

	filler := testClient(UABrowser, nil)
	for i := range maxClients {
		analyzer.clients[strconv.Itoa(i)] = filler
	}

	list := entries(t, newReq("8.8.8.8", chromeUA, "/a"), newReq("8.8.4.4", "curl/8", "/b"))
	first := analyzer.clientFor(&list[0])
	second := analyzer.clientFor(&list[1])

	if first != second || first.ipStr != "(overflow)" {
		t.Fatalf("extra clients not pooled: %+v %+v", first, second)
	}

	notes := strings.Join(analyzer.notes(), "\n")
	if !strings.Contains(notes, "extra clients were pooled") {
		t.Errorf("notes = %q", notes)
	}
}
