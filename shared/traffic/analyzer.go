package traffic

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Thresholds for the behavioral (per-client) rules. Exported so docs and
// tests reference one source of truth.
const (
	// NoAssetPageThreshold is how many documents a browser UA may request
	// without ever fetching a script, stylesheet, image or RSC payload before
	// it counts as a scraper wearing a browser's user agent: real browsers
	// load sub-resources.
	NoAssetPageThreshold = 5
	// NotFoundStormThreshold is how many 4xx-not-found responses, making up
	// most of a client's traffic, count as path enumeration.
	NotFoundStormThreshold = 10
	// WeakProbeScannerThreshold is how many failed requests for paths that
	// only end in a script or backup extension (.php, .bak, …) make a
	// scanner. One is an old link; several in a row is someone looking.
	WeakProbeScannerThreshold = 3
	// maxRoutesPerClass caps distinct routes tracked per visitor class
	// (scanners hit unbounded random paths; the rest fold into "(other)").
	maxRoutesPerClass = 5000
	// maxClients caps clients tracked; beyond it, new clients fold into one
	// bucket.
	maxClients = 500_000
	// DefaultMaxVerify caps DNS verifications per report (each is up to two
	// lookups).
	DefaultMaxVerify = 500
)

const (
	defaultTopN = 10
	// blockedScannerThreshold is how many WAF/Caddy blocks make a scanner.
	blockedScannerThreshold = 3
	// maxSamplePaths is how many suspicious request lines a client keeps.
	maxSamplePaths = 3
	sampleMaxLen   = 120
	suspectUAMax   = 160
	// suspectsPerTopN makes the suspects list twice as long as other tables.
	suspectsPerTopN = 2
	// verifyConcurrency bounds parallel DNS verifications.
	verifyConcurrency = 16
	otherRoute        = "(other)"
	unknownCountry    = "??"
)

// Options configures an analysis run.
type Options struct {
	Since, Until time.Time
	Hosts        []string // only these hosts (exact, lower-case); empty = all.
	Geo          CountryLookup
	Verifier     Verifier
	MaxVerify    int
	TopN         int
}

type client struct {
	ip       netip.Addr
	ipStr    string
	ua       string
	kind     UAKind
	bot      *Bot
	requests int64
	pages    int64
	assets   int64
	notFound int64
	// probes are failed requests for paths only an attacker asks for
	// (/.env, /wp-admin, traversal); weakProbes are failed requests that
	// merely end in a script or backup extension (.php, .bak, .old), which
	// an old bookmark or a stale crawler link can also produce.
	probes     int64
	weakProbes int64
	blocked    int64
	country    string
	samples    []string
	visitor    Visitor
	reason     string
}

func newClient(addr netip.Addr, ipStr, ua string, kind UAKind, bot *Bot) *client {
	return &client{
		ip: addr, ipStr: ipStr, ua: ua, kind: kind, bot: bot,
		requests: 0, pages: 0, assets: 0, notFound: 0, probes: 0, weakProbes: 0, blocked: 0,
		country: "", samples: nil, visitor: "", reason: "",
	}
}

// Analyzer accumulates a two-pass analysis. Use Analyze unless streaming.
type Analyzer struct {
	opts      Options
	clients   map[string]*client
	overflow  *client
	finalized bool
	rep       *Report

	routes           map[Visitor]map[string]int64
	countries        map[string]*CountryStat
	bots             map[string]*BotStat
	layers           map[Layer]*layerAcc
	handlers         map[string]int64
	cache            map[string]int64
	fallbacks        map[string]int64
	statuses         map[string]int64
	geoSrc           map[string]int64
	cfEdgeUnresolved int64
}

type layerAcc struct {
	stat LayerStat
	hist [numLatencyBuckets + 1]int64
}

// NewAnalyzer creates an empty analyzer from a copy of *opts.
func NewAnalyzer(opts *Options) *Analyzer {
	cfg := *opts
	if cfg.MaxVerify == 0 {
		cfg.MaxVerify = DefaultMaxVerify
	}

	if cfg.TopN <= 0 {
		cfg.TopN = defaultTopN
	}

	for i, host := range cfg.Hosts {
		cfg.Hosts[i] = strings.ToLower(host)
	}

	return &Analyzer{
		opts:             cfg,
		clients:          make(map[string]*client),
		overflow:         nil,
		finalized:        false,
		rep:              newReport(),
		routes:           make(map[Visitor]map[string]int64),
		countries:        make(map[string]*CountryStat),
		bots:             make(map[string]*BotStat),
		layers:           make(map[Layer]*layerAcc),
		handlers:         make(map[string]int64),
		cache:            make(map[string]int64),
		fallbacks:        make(map[string]int64),
		statuses:         make(map[string]int64),
		geoSrc:           make(map[string]int64),
		cfEdgeUnresolved: 0,
	}
}

// Accept applies the time window and host filter.
func (a *Analyzer) Accept(entry *Entry) bool {
	if !a.opts.Since.IsZero() && entry.Time.Before(a.opts.Since) {
		return false
	}

	if !a.opts.Until.IsZero() && entry.Time.After(a.opts.Until) {
		return false
	}

	if len(a.opts.Hosts) == 0 {
		return true
	}

	return slices.Contains(a.opts.Hosts, entry.Host)
}

// Observe is pass 1: build per-client behavior profiles.
func (a *Analyzer) Observe(entry *Entry) {
	visitor := a.clientFor(entry)
	visitor.requests++

	served := ClassifyServed(entry)
	probe := IsProbePath(entry.Path) && entry.Status >= http.StatusBadRequest
	visitor.countKind(entry, probe)

	notFound := isNotFoundStatus(entry.Status)
	if notFound {
		visitor.notFound++
	}

	blocked := served.Layer == LayerBlocked
	if blocked {
		visitor.blocked++
	}

	if (probe || entry.Status == http.StatusNotFound || blocked) && len(visitor.samples) < maxSamplePaths {
		visitor.samples = append(visitor.samples, truncate(entry.Method+" "+entry.URI, sampleMaxLen))
	}

	if visitor.country == "" {
		visitor.country, _ = ResolveCountry(entry, a.opts.Geo)
	}
}

// FinalizeClients labels every client. Crawler claims are DNS-verified here
// (bounded by MaxVerify, busiest claimants first).
func (a *Analyzer) FinalizeClients(ctx context.Context) {
	if a.finalized {
		return
	}

	a.finalized = true
	verdicts := a.verifyClaims(ctx)

	all := make([]*client, 0, len(a.clients)+1)
	for _, known := range a.clients {
		all = append(all, known)
	}

	if a.overflow != nil {
		all = append(all, a.overflow)
	}

	for _, known := range all {
		known.visitor, known.reason = classifyClient(known, verdicts[known.ipStr+"|"+botOperator(known.bot)])
	}
}

// Tally is pass 2: count every request under its client's final label.
func (a *Analyzer) Tally(entry *Entry) {
	known := a.clientFor(entry)

	visitor := known.visitor
	if visitor == "" {
		visitor = VisitorAutomation
	}

	a.tallyTotals(entry)

	served := ClassifyServed(entry)
	a.tallyLayer(entry, served, visitor)
	a.tallySidecar(served)
	a.statuses[statusClass(entry.Status)]++
	a.tallyCountry(entry, visitor)

	if entry.ClientIP == entry.RemoteIP && entry.ViaCloudflare() {
		a.cfEdgeUnresolved++
	}

	a.tallyBot(known.bot, visitor)
	a.tallyRoute(visitor, entry.Path)
}

// Report finalizes and returns the report.
func (a *Analyzer) Report() *Report {
	rep := a.rep
	rep.GeneratedAt = time.Now().UTC()
	rep.Hosts = a.opts.Hosts
	topN := a.opts.TopN

	a.buildVisitors(rep)
	a.buildLayers(rep)
	rep.Sidecar = a.sidecarStat()
	rep.Countries = sortedByRequests(a.countries, func(stat CountryStat) int64 { return stat.Requests })
	rep.Bots = sortedByRequests(a.bots, func(stat BotStat) int64 { return stat.Requests })

	rep.TopRoutes = make(map[Visitor][]Count)
	for visitor, routes := range a.routes {
		rep.TopRoutes[visitor] = rank(routes, topN)
	}

	rep.Statuses = rank(a.statuses, 0)
	rep.Suspects = a.suspects(topN * suspectsPerTopN)
	rep.Geo = GeoInfo{Sources: a.geoSrc, Attribution: ""}

	if a.geoSrc[GeoSourceDB] > 0 {
		rep.Geo.Attribution = GeoAttribution
	}

	rep.Notes = append(rep.Notes, a.notes()...)

	return rep
}

func (a *Analyzer) clientFor(entry *Entry) *client {
	key := clientKey(entry)
	if known, ok := a.clients[key]; ok {
		return known
	}

	if len(a.clients) >= maxClients {
		if a.overflow == nil {
			a.overflow = newClient(netip.Addr{}, "(overflow)", "", UAUnknown, nil)
		}

		return a.overflow
	}

	ua := entry.UserAgent()
	kind, bot := ClassifyUA(ua)
	known := newClient(entry.Addr(), entry.ClientIP, ua, kind, bot)
	a.clients[key] = known

	return known
}

// claim is one (IP, operator) pair whose crawler identity can be DNS-verified.
type claim struct {
	ip    netip.Addr
	key   string
	bot   *Bot
	count int64
}

type claimResult struct {
	key     string
	verdict Verdict
}

func (a *Analyzer) verifyClaims(ctx context.Context) map[string]Verdict {
	if a.opts.Verifier == nil || a.opts.MaxVerify < 0 {
		return make(map[string]Verdict)
	}

	claims := a.collectClaims()
	if len(claims) > a.opts.MaxVerify {
		a.rep.Notes = append(a.rep.Notes, fmt.Sprintf(
			"%d crawler IPs claimed a verifiable identity; verified the busiest %d, "+
				"the rest are reported as declared-bot (unverified).",
			len(claims), a.opts.MaxVerify))
		claims = claims[:a.opts.MaxVerify]
	}

	return runVerifications(ctx, a.opts.Verifier, claims)
}

// collectClaims groups verifiable crawler clients by (IP, operator), busiest
// first.
func (a *Analyzer) collectClaims() []*claim {
	byKey := make(map[string]*claim)

	for _, known := range a.clients {
		if known.kind != UAKnownBot || !known.bot.Verifiable() {
			continue
		}

		key := known.ipStr + "|" + known.bot.Operator
		if existing, ok := byKey[key]; ok {
			existing.count += known.requests

			continue
		}

		byKey[key] = &claim{ip: known.ip, key: key, bot: known.bot, count: known.requests}
	}

	claims := make([]*claim, 0, len(byKey))
	for _, pending := range byKey {
		claims = append(claims, pending)
	}

	slices.SortFunc(claims, func(x, y *claim) int { return cmp.Compare(y.count, x.count) })

	return claims
}

// runVerifications verifies claims with bounded concurrency.
func runVerifications(ctx context.Context, verifier Verifier, claims []*claim) map[string]Verdict {
	results := make(chan claimResult, len(claims))
	sem := make(chan struct{}, verifyConcurrency)

	for _, pending := range claims {
		sem <- struct{}{}

		go func(pending *claim) {
			defer func() { <-sem }()

			results <- claimResult{key: pending.key, verdict: verifier.Verify(ctx, pending.ip, pending.bot)}
		}(pending)
	}

	out := make(map[string]Verdict, len(claims))
	for range claims {
		res := <-results
		out[res.key] = res.verdict
	}

	return out
}

func (a *Analyzer) tallyTotals(entry *Entry) {
	rep := a.rep
	rep.Requests++
	rep.Bytes += entry.Size

	if rep.From.IsZero() || entry.Time.Before(rep.From) {
		rep.From = entry.Time
	}

	if entry.Time.After(rep.To) {
		rep.To = entry.Time
	}
}

func (a *Analyzer) tallyLayer(entry *Entry, served Served, visitor Visitor) {
	acc := a.layers[served.Layer]
	if acc == nil {
		acc = &layerAcc{stat: newLayerStat(served.Layer), hist: [numLatencyBuckets + 1]int64{}}
		a.layers[served.Layer] = acc
	}

	acc.stat.Requests++
	if visitor == VisitorHuman {
		acc.stat.Humans++
	} else {
		acc.stat.Bots++
	}

	acc.hist[latencyBucket(entry.Duration)]++
}

func (a *Analyzer) tallySidecar(served Served) {
	if served.Layer != LayerSidecar && served.Layer != LayerNode {
		return
	}

	if served.Handler != "" {
		a.handlers[served.Handler]++
	}

	if served.Cache != "" {
		a.cache[served.Cache]++
	}

	if served.Fallback != "" {
		a.fallbacks[served.Fallback]++
	}
}

func (a *Analyzer) tallyCountry(entry *Entry, visitor Visitor) {
	country, src := ResolveCountry(entry, a.opts.Geo)
	a.geoSrc[src]++

	if country == "" {
		country = unknownCountry
	}

	stat := a.countries[country]
	if stat == nil {
		stat = newCountryStat(country)
		a.countries[country] = stat
	}

	stat.add(visitor)
}

func (a *Analyzer) tallyBot(bot *Bot, visitor Visitor) {
	if bot == nil || !isCrawlerVisitor(visitor) {
		return
	}

	stat := a.bots[bot.Name]
	if stat == nil {
		stat = newBotStat(bot)
		a.bots[bot.Name] = stat
	}

	stat.add(visitor)
}

func (a *Analyzer) tallyRoute(visitor Visitor, path string) {
	routes := a.routes[visitor]
	if routes == nil {
		routes = make(map[string]int64)
		a.routes[visitor] = routes
	}

	route := path
	if _, ok := routes[route]; !ok && len(routes) >= maxRoutesPerClass {
		route = otherRoute
	}

	routes[route]++
}

func (a *Analyzer) buildVisitors(rep *Report) {
	perVisitor := make(map[Visitor]*VisitorStat)
	for _, visitor := range AllVisitors() {
		perVisitor[visitor] = &VisitorStat{Visitor: visitor, Requests: 0, Clients: 0, Pct: 0}
	}

	for _, known := range a.clients {
		if known.visitor == "" {
			continue // seen in pass 1 but filtered out of pass 2.
		}

		perVisitor[known.visitor].Clients++
	}

	for visitor, routes := range a.routes {
		var total int64
		for _, count := range routes {
			total += count
		}

		perVisitor[visitor].Requests = total
	}

	for _, visitor := range AllVisitors() {
		stat := perVisitor[visitor]
		stat.Pct = pct(stat.Requests, rep.Requests)
		rep.Visitors = append(rep.Visitors, *stat)
		rep.Clients += stat.Clients
	}
}

func (a *Analyzer) buildLayers(rep *Report) {
	for _, acc := range a.layers {
		stat := acc.stat
		stat.Pct = pct(stat.Requests, rep.Requests)
		stat.P50Ms = histPercentile(acc.hist[:], p50)
		stat.P95Ms = histPercentile(acc.hist[:], p95)
		rep.Layers = append(rep.Layers, stat)
	}

	slices.SortFunc(rep.Layers, func(x, y LayerStat) int { return cmp.Compare(y.Requests, x.Requests) })
}

func (a *Analyzer) layerRequests(layer Layer) int64 {
	if acc := a.layers[layer]; acc != nil {
		return acc.stat.Requests
	}

	return 0
}

func (a *Analyzer) sidecarStat() SidecarStat {
	goServed := a.layerRequests(LayerSidecar)
	toNode := a.layerRequests(LayerNode)

	return SidecarStat{
		Requests:        goServed + toNode,
		ServedByGo:      goServed,
		ForwardedToNode: toNode,
		GoPct:           pct(goServed, goServed+toNode),
		Handlers:        rank(a.handlers, 0),
		Cache:           rank(a.cache, 0),
		FallbackReasons: rank(a.fallbacks, 0),
	}
}

// suspects lists fake bots and scanners, busiest first, at most limit.
func (a *Analyzer) suspects(limit int) []Suspect {
	var out []Suspect

	for _, known := range a.clients {
		if known.visitor != VisitorFakeBot && known.visitor != VisitorScanner {
			continue
		}

		out = append(out, Suspect{
			IP: known.ipStr, Country: known.country, UserAgent: truncate(known.ua, suspectUAMax),
			Visitor: known.visitor, Requests: known.requests, Reason: known.reason, SamplePaths: known.samples,
		})
	}

	slices.SortFunc(out, func(x, y Suspect) int { return cmp.Compare(y.Requests, x.Requests) })

	if len(out) > limit {
		out = out[:limit]
	}

	return out
}

// notes are the operator-facing warnings appended at the end of a report.
func (a *Analyzer) notes() []string {
	var out []string

	if a.geoSrc[GeoSourceNone] > 0 && a.opts.Geo == nil {
		out = append(out, "No GeoIP database on this host — countries only come from Cloudflare. "+
			"Run `sudo nextdeployd geoip update` (or re-run prepare).")
	}

	if a.cfEdgeUnresolved > 0 {
		out = append(out, fmt.Sprintf(
			"%d request(s) logged a Cloudflare edge as the visitor IP — Caddy isn't resolving real client IPs yet. "+
				"Re-ship to apply trusted_proxies.",
			a.cfEdgeUnresolved))
	}

	if a.overflow != nil {
		out = append(out, fmt.Sprintf("More than %d distinct clients; extra clients were pooled.", maxClients))
	}

	return out
}

// countKind counts a request as a probe, an asset or a page view.
func (c *client) countKind(entry *Entry, probe bool) {
	switch {
	case probe && IsStrongProbePath(entry.Path):
		c.probes++
	case probe:
		c.weakProbes++
	case IsAsset(entry):
		c.assets++
	case entry.Method == http.MethodGet || entry.Method == http.MethodHead:
		c.pages++
	default:
		// Other methods (POST, PUT, …) are neither pages nor assets.
	}
}

func isNotFoundStatus(status int) bool {
	return status == http.StatusNotFound || status == http.StatusGone
}

func isCrawlerVisitor(visitor Visitor) bool {
	return visitor == VisitorVerifiedBot || visitor == VisitorDeclaredBot || visitor == VisitorFakeBot
}

func clientKey(entry *Entry) string { return entry.ClientIP + "|" + entry.UserAgent() }

func botOperator(b *Bot) string {
	if b == nil {
		return ""
	}

	return b.Operator
}

// reasonVerifiedDNS is the label reason of a DNS-verified crawler.
const reasonVerifiedDNS = "forward-confirmed reverse DNS"

func classifyClient(known *client, verdict Verdict) (visitor Visitor, reason string) {
	// A DNS-verified crawler is who it says it is. It requests whatever old
	// links point at, so its 404s are never evidence of a scan.
	if known.kind == UAKnownBot && known.bot.Verifiable() && verdict == VerdictVerified {
		return VisitorVerifiedBot, reasonVerifiedDNS
	}

	if why, ok := scannerReason(known); ok {
		return VisitorScanner, why
	}

	if label, why, ok := classifyByUA(known, verdict); ok {
		return label, why
	}

	if known.pages >= NoAssetPageThreshold && known.assets == 0 {
		return VisitorAutomation, fmt.Sprintf("browser UA but %d pages with zero assets", known.pages)
	}

	return VisitorHuman, ""
}

// scannerReason reports why a client is a scanner, if it is one.
func scannerReason(known *client) (string, bool) {
	switch {
	case known.kind == UAAttackTool:
		return "attack-tool user agent", true
	case known.probes > 0:
		return fmt.Sprintf("%d vulnerability probe(s)", known.probes), true
	case known.weakProbes >= WeakProbeScannerThreshold:
		return fmt.Sprintf("%d requests for missing script or backup files", known.weakProbes), true
	case known.blocked >= blockedScannerThreshold:
		return fmt.Sprintf("blocked %d times by WAF/Caddy", known.blocked), true
	case known.notFound >= NotFoundStormThreshold && known.notFound*2 > known.requests:
		return fmt.Sprintf("404 storm (%d of %d requests)", known.notFound, known.requests), true
	default:
		return "", false
	}
}

// classifyByUA labels non-browser user agents; ok=false for browsers, whose
// label depends on behavior instead.
func classifyByUA(known *client, verdict Verdict) (visitor Visitor, reason string, ok bool) {
	if known.kind == UAKnownBot {
		visitor, reason = knownBotLabel(known.bot, verdict)

		return visitor, reason, true
	}

	if known.kind == UAGenericBot {
		return VisitorDeclaredBot, "self-declared bot", true
	}

	if known.kind == UAAutomation {
		return VisitorAutomation, "HTTP library / headless client", true
	}

	if known.kind == UAEmpty {
		return VisitorAutomation, "no user agent", true
	}

	if known.kind == UAUnknown {
		return VisitorAutomation, "unrecognized client", true
	}

	return "", "", false
}

// knownBotLabel turns a DNS verdict for a known crawler into a label.
func knownBotLabel(bot *Bot, verdict Verdict) (visitor Visitor, reason string) {
	if !bot.Verifiable() {
		return VisitorDeclaredBot, bot.Operator + " publishes no DNS verification"
	}

	if verdict == VerdictVerified {
		return VisitorVerifiedBot, reasonVerifiedDNS
	}

	if verdict == VerdictFake {
		return VisitorFakeBot, fmt.Sprintf("claims %s but IP is not %s's", bot.Name, bot.Operator)
	}

	return VisitorDeclaredBot, "identity not verified (DNS unavailable or over budget)"
}

// Source replays the input once per call; Analyze calls it twice.
type Source func(fn func(Entry) error) error

// Analyze runs both passes over src. opts is only read.
func Analyze(ctx context.Context, src Source, opts *Options) (*Report, error) {
	analyzer := NewAnalyzer(opts)

	var lines int64

	observe := func(entry Entry) error {
		lines++

		if analyzer.Accept(&entry) {
			analyzer.Observe(&entry)
		}

		return ctx.Err()
	}

	err := src(observe)
	if err != nil {
		return nil, err
	}

	analyzer.FinalizeClients(ctx)

	tally := func(entry Entry) error {
		if analyzer.Accept(&entry) {
			analyzer.Tally(&entry)
		}

		return ctx.Err()
	}

	err = src(tally)
	if err != nil {
		return nil, err
	}

	rep := analyzer.Report()
	rep.Lines = lines

	return rep, nil
}

// Live classifies entries one at a time for `--follow`, using whatever it has
// seen so far about each client (no second pass).
type Live struct{ a *Analyzer }

// NewLive creates a streaming classifier. opts is only read.
func NewLive(opts *Options) *Live { return &Live{a: NewAnalyzer(opts)} }

// Classify observes entry and returns the client's current label. entry is
// only read and not retained.
func (l *Live) Classify(ctx context.Context, entry *Entry) (visitor Visitor, reason, country string) {
	l.a.Observe(entry)
	known := l.a.clientFor(entry)

	verdict := VerdictUnknown
	if known.kind == UAKnownBot && known.bot.Verifiable() && l.a.opts.Verifier != nil {
		verdict = l.a.opts.Verifier.Verify(ctx, known.ip, known.bot)
	}

	visitor, reason = classifyClient(known, verdict)

	return visitor, reason, known.country
}

// Accept exposes the filter for the live path.
func (l *Live) Accept(entry *Entry) bool { return l.a.Accept(entry) }

// Latency histogram percentiles reported per layer.
const (
	p50 = 0.50
	p95 = 0.95
)

// numLatencyBuckets is len(latencyBucketsMs()); layerAcc adds one overflow
// bucket on top.
const numLatencyBuckets = 13

// latencyBucketsMs are the histogram upper bounds in milliseconds.
func latencyBucketsMs() [numLatencyBuckets]float64 {
	return [numLatencyBuckets]float64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000}
}

func latencyBucket(d time.Duration) int {
	ms := float64(d) / float64(time.Millisecond)
	for idx, bound := range latencyBucketsMs() {
		if ms <= bound {
			return idx
		}
	}

	return numLatencyBuckets
}

// histPercentile returns the upper bound (ms) of the bucket holding the
// quantile-th request; -1 for the overflow bucket.
func histPercentile(hist []int64, quantile float64) float64 {
	var total int64
	for _, n := range hist {
		total += n
	}

	if total == 0 {
		return 0
	}

	target := max(int64(math.Round(float64(total)*quantile)), 1)
	bounds := latencyBucketsMs()

	var seen int64
	for bucket, n := range hist {
		seen += n
		if seen < target {
			continue
		}

		if bucket < len(bounds) {
			return bounds[bucket]
		}

		return -1
	}

	return -1
}

// statusClassWidth groups HTTP statuses into 1xx…5xx.
const statusClassWidth = 100

func statusClass(status int) string {
	if status < statusClassWidth {
		return "other"
	}

	return fmt.Sprintf("%dxx", status/statusClassWidth)
}

// pct rounds via per-mille so percentages keep one decimal place.
const (
	perMille           = 1000
	perMillePerPercent = 10
)

// pct returns n as a percentage of total, rounded to one decimal place.
func pct(n, total int64) float64 {
	if total == 0 {
		return 0
	}

	return math.Round(float64(n)/float64(total)*perMille) / perMillePerPercent
}

func rank(counts map[string]int64, limit int) []Count {
	out := make([]Count, 0, len(counts))
	for key, count := range counts {
		out = append(out, Count{Key: key, Count: count})
	}

	slices.SortFunc(out, func(x, y Count) int {
		if c := cmp.Compare(y.Count, x.Count); c != 0 {
			return c
		}

		return cmp.Compare(x.Key, y.Key)
	})

	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}

	return out
}

// sortedByRequests flattens a stats map into a slice, busiest first.
// It returns nil for an empty map so the JSON report keeps emitting null.
func sortedByRequests[T any](stats map[string]*T, requests func(T) int64) []T {
	if len(stats) == 0 {
		return nil
	}

	out := make([]T, 0, len(stats))
	for _, stat := range stats {
		out = append(out, *stat)
	}

	slices.SortFunc(out, func(x, y T) int { return cmp.Compare(requests(y), requests(x)) })

	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n-1] + "…"
}
