package traffic

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"
)

// Thresholds for the behavioral (per-client) rules. Exported so docs and
// tests reference one source of truth.
const (
	// A browser UA that requests this many documents without ever fetching a
	// script, stylesheet, image or RSC payload is a scraper wearing a
	// browser's user agent: real browsers load sub-resources.
	NoAssetPageThreshold = 5
	// This many 4xx-not-found responses, making up most of a client's
	// traffic, is path enumeration.
	NotFoundStormThreshold = 10
	// Cap on distinct routes tracked per visitor class (scanners hit
	// unbounded random paths; the rest fold into "(other)").
	maxRoutesPerClass = 5000
	// Cap on clients tracked; beyond it, new clients fold into one bucket.
	maxClients = 500_000
	// Cap on DNS verifications per report (each is up to two lookups).
	DefaultMaxVerify = 500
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
	probes   int64
	blocked  int64
	country  string
	samples  []string
	visitor  Visitor
	reason   string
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
	hist [len(latencyBucketsMs) + 1]int64
}

// NewAnalyzer creates an empty analyzer.
func NewAnalyzer(opts Options) *Analyzer {
	if opts.MaxVerify == 0 {
		opts.MaxVerify = DefaultMaxVerify
	}

	if opts.TopN <= 0 {
		opts.TopN = 10
	}

	for i, h := range opts.Hosts {
		opts.Hosts[i] = strings.ToLower(h)
	}

	return &Analyzer{
		opts:      opts,
		clients:   make(map[string]*client),
		rep:       &Report{},
		routes:    make(map[Visitor]map[string]int64),
		countries: make(map[string]*CountryStat),
		bots:      make(map[string]*BotStat),
		layers:    make(map[Layer]*layerAcc),
		handlers:  make(map[string]int64),
		cache:     make(map[string]int64),
		fallbacks: make(map[string]int64),
		statuses:  make(map[string]int64),
		geoSrc:    make(map[string]int64),
	}
}

// Accept applies the time window and host filter.
func (a *Analyzer) Accept(e Entry) bool {
	if !a.opts.Since.IsZero() && e.Time.Before(a.opts.Since) {
		return false
	}

	if !a.opts.Until.IsZero() && e.Time.After(a.opts.Until) {
		return false
	}

	if len(a.opts.Hosts) == 0 {
		return true
	}

	return slices.Contains(a.opts.Hosts, e.Host)
}

func clientKey(e Entry) string { return e.ClientIP + "|" + e.UserAgent() }

func (a *Analyzer) clientFor(e Entry) *client {
	key := clientKey(e)
	if c, ok := a.clients[key]; ok {
		return c
	}

	if len(a.clients) >= maxClients {
		if a.overflow == nil {
			a.overflow = &client{ipStr: "(overflow)", kind: UAUnknown}
		}

		return a.overflow
	}

	ua := e.UserAgent()
	kind, bot := ClassifyUA(ua)
	c := &client{ip: e.Addr(), ipStr: e.ClientIP, ua: ua, kind: kind, bot: bot}
	a.clients[key] = c

	return c
}

// Observe is pass 1: build per-client behavior profiles.
func (a *Analyzer) Observe(e Entry) {
	c := a.clientFor(e)
	c.requests++
	served := ClassifyServed(e)

	probe := IsProbePath(e.Path) && e.Status >= 400
	switch {
	case probe:
		c.probes++
	case IsAsset(e):
		c.assets++
	case e.Method == http.MethodGet || e.Method == http.MethodHead:
		c.pages++
	}

	if e.Status == 404 || e.Status == 410 {
		c.notFound++
	}

	if served.Layer == LayerBlocked {
		c.blocked++
	}

	if (probe || e.Status == 404 || served.Layer == LayerBlocked) && len(c.samples) < 3 {
		c.samples = append(c.samples, truncate(e.Method+" "+e.URI, 120))
	}

	if c.country == "" {
		c.country, _ = ResolveCountry(e, a.opts.Geo)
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
	for _, c := range a.clients {
		all = append(all, c)
	}

	if a.overflow != nil {
		all = append(all, a.overflow)
	}

	for _, c := range all {
		c.visitor, c.reason = classifyClient(c, verdicts[c.ipStr+"|"+botOperator(c.bot)])
	}
}

func botOperator(b *Bot) string {
	if b == nil {
		return ""
	}

	return b.Operator
}

func (a *Analyzer) verifyClaims(ctx context.Context) map[string]Verdict {
	out := make(map[string]Verdict)
	if a.opts.Verifier == nil || a.opts.MaxVerify < 0 {
		return out
	}

	type claim struct {
		ip    netip.Addr
		key   string
		bot   *Bot
		count int64
	}

	byKey := make(map[string]*claim)

	for _, c := range a.clients {
		if c.kind != UAKnownBot || !c.bot.Verifiable() {
			continue
		}

		k := c.ipStr + "|" + c.bot.Operator
		if cl, ok := byKey[k]; ok {
			cl.count += c.requests

			continue
		}

		byKey[k] = &claim{ip: c.ip, key: k, bot: c.bot, count: c.requests}
	}

	claims := make([]*claim, 0, len(byKey))
	for _, cl := range byKey {
		claims = append(claims, cl)
	}

	sort.Slice(claims, func(i, j int) bool { return claims[i].count > claims[j].count })

	if len(claims) > a.opts.MaxVerify {
		a.rep.Notes = append(a.rep.Notes, fmt.Sprintf(
			"%d crawler IPs claimed a verifiable identity; verified the busiest %d, the rest are reported as declared-bot (unverified).",
			len(claims), a.opts.MaxVerify))
		claims = claims[:a.opts.MaxVerify]
	}

	results := make(chan [2]any, len(claims))

	sem := make(chan struct{}, 16)
	for _, cl := range claims {
		sem <- struct{}{}

		go func(cl *claim) {
			defer func() { <-sem }()

			results <- [2]any{cl.key, a.opts.Verifier.Verify(ctx, cl.ip, cl.bot)}
		}(cl)
	}

	for range claims {
		r := <-results
		out[r[0].(string)] = r[1].(Verdict)
	}

	return out
}

func classifyClient(c *client, verdict Verdict) (Visitor, string) {
	switch {
	case c.kind == UAAttackTool:
		return VisitorScanner, "attack-tool user agent"
	case c.probes > 0:
		return VisitorScanner, fmt.Sprintf("%d vulnerability probe(s)", c.probes)
	case c.blocked >= 3:
		return VisitorScanner, fmt.Sprintf("blocked %d times by WAF/Caddy", c.blocked)
	case c.notFound >= NotFoundStormThreshold && c.notFound*2 > c.requests:
		return VisitorScanner, fmt.Sprintf("404 storm (%d of %d requests)", c.notFound, c.requests)
	}

	switch c.kind {
	case UAKnownBot:
		if c.bot.Verifiable() {
			switch verdict {
			case VerdictVerified:
				return VisitorVerifiedBot, "forward-confirmed reverse DNS"
			case VerdictFake:
				return VisitorFakeBot, fmt.Sprintf("claims %s but IP is not %s's", c.bot.Name, c.bot.Operator)
			}

			return VisitorDeclaredBot, "identity not verified (DNS unavailable or over budget)"
		}

		return VisitorDeclaredBot, c.bot.Operator + " publishes no DNS verification"
	case UAGenericBot:
		return VisitorDeclaredBot, "self-declared bot"
	case UAAutomation:
		return VisitorAutomation, "HTTP library / headless client"
	case UAEmpty:
		return VisitorAutomation, "no user agent"
	case UAUnknown:
		return VisitorAutomation, "unrecognized client"
	}

	if c.pages >= NoAssetPageThreshold && c.assets == 0 {
		return VisitorAutomation, fmt.Sprintf("browser UA but %d pages with zero assets", c.pages)
	}

	return VisitorHuman, ""
}

// Tally is pass 2: count every request under its client's final label.
func (a *Analyzer) Tally(e Entry) {
	c := a.clientFor(e)

	v := c.visitor
	if v == "" {
		v = VisitorAutomation
	}

	r := a.rep
	r.Requests++

	r.Bytes += e.Size
	if r.From.IsZero() || e.Time.Before(r.From) {
		r.From = e.Time
	}

	if e.Time.After(r.To) {
		r.To = e.Time
	}

	served := ClassifyServed(e)

	la := a.layers[served.Layer]
	if la == nil {
		la = &layerAcc{stat: LayerStat{Layer: served.Layer}}
		a.layers[served.Layer] = la
	}

	la.stat.Requests++
	if v == VisitorHuman {
		la.stat.Humans++
	} else {
		la.stat.Bots++
	}

	la.hist[latencyBucket(e.Duration)]++

	if served.Layer == LayerSidecar || served.Layer == LayerNode {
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

	a.statuses[statusClass(e.Status)]++

	country, src := ResolveCountry(e, a.opts.Geo)
	a.geoSrc[src]++

	if country == "" {
		country = "??"
	}

	cs := a.countries[country]
	if cs == nil {
		cs = &CountryStat{Country: country}
		a.countries[country] = cs
	}

	cs.Requests++

	switch v {
	case VisitorHuman:
		cs.Human++
	case VisitorFakeBot:
		cs.Fake++
		cs.Bots++
	case VisitorScanner:
		cs.Scanner++
		cs.Bots++
	default:
		cs.Bots++
	}

	if e.ClientIP == e.RemoteIP && e.ViaCloudflare() {
		a.cfEdgeUnresolved++
	}

	if c.bot != nil && (v == VisitorVerifiedBot || v == VisitorDeclaredBot || v == VisitorFakeBot) {
		bs := a.bots[c.bot.Name]
		if bs == nil {
			bs = &BotStat{Name: c.bot.Name, Operator: c.bot.Operator}
			a.bots[c.bot.Name] = bs
		}

		bs.Requests++

		switch v {
		case VisitorVerifiedBot:
			bs.Verified++
		case VisitorFakeBot:
			bs.Fake++
		default:
			bs.Unverified++
		}
	}

	rm := a.routes[v]
	if rm == nil {
		rm = make(map[string]int64)
		a.routes[v] = rm
	}

	route := e.Path
	if _, ok := rm[route]; !ok && len(rm) >= maxRoutesPerClass {
		route = "(other)"
	}

	rm[route]++
}

// Report finalizes and returns the report.
func (a *Analyzer) Report() *Report {
	r := a.rep
	r.GeneratedAt = time.Now().UTC()
	r.Hosts = a.opts.Hosts
	topN := a.opts.TopN

	perVisitor := make(map[Visitor]*VisitorStat)
	for _, v := range AllVisitors {
		perVisitor[v] = &VisitorStat{Visitor: v}
	}

	for _, c := range a.clients {
		if c.visitor == "" {
			continue // seen in pass 1 but filtered out of pass 2.
		}

		vs := perVisitor[c.visitor]
		vs.Clients++
	}

	for v, rm := range a.routes {
		var n int64
		for _, cnt := range rm {
			n += cnt
		}

		perVisitor[v].Requests = n
	}

	for _, v := range AllVisitors {
		vs := perVisitor[v]
		vs.Pct = pct(vs.Requests, r.Requests)

		r.Visitors = append(r.Visitors, *vs)
		if vs.Clients > 0 {
			r.Clients += vs.Clients
		}
	}

	for _, la := range a.layers {
		s := la.stat
		s.Pct = pct(s.Requests, r.Requests)
		s.P50Ms = histPercentile(la.hist[:], 0.50)
		s.P95Ms = histPercentile(la.hist[:], 0.95)
		r.Layers = append(r.Layers, s)
	}

	sort.Slice(r.Layers, func(i, j int) bool { return r.Layers[i].Requests > r.Layers[j].Requests })

	var goServed, toNode int64
	if l := a.layers[LayerSidecar]; l != nil {
		goServed = l.stat.Requests
	}

	if l := a.layers[LayerNode]; l != nil {
		toNode = l.stat.Requests
	}

	r.Sidecar = SidecarStat{
		Requests:        goServed + toNode,
		ServedByGo:      goServed,
		ForwardedToNode: toNode,
		GoPct:           pct(goServed, goServed+toNode),
		Handlers:        rank(a.handlers, 0),
		Cache:           rank(a.cache, 0),
		FallbackReasons: rank(a.fallbacks, 0),
	}

	for _, cs := range a.countries {
		r.Countries = append(r.Countries, *cs)
	}

	sort.Slice(r.Countries, func(i, j int) bool { return r.Countries[i].Requests > r.Countries[j].Requests })

	for _, bs := range a.bots {
		r.Bots = append(r.Bots, *bs)
	}

	sort.Slice(r.Bots, func(i, j int) bool { return r.Bots[i].Requests > r.Bots[j].Requests })

	r.TopRoutes = make(map[Visitor][]Count)
	for v, rm := range a.routes {
		r.TopRoutes[v] = rank(rm, topN)
	}

	r.Statuses = rank(a.statuses, 0)

	for _, c := range a.clients {
		if c.visitor != VisitorFakeBot && c.visitor != VisitorScanner {
			continue
		}

		r.Suspects = append(r.Suspects, Suspect{
			IP: c.ipStr, Country: c.country, UserAgent: truncate(c.ua, 160),
			Visitor: c.visitor, Requests: c.requests, Reason: c.reason, SamplePaths: c.samples,
		})
	}

	sort.Slice(r.Suspects, func(i, j int) bool { return r.Suspects[i].Requests > r.Suspects[j].Requests })

	if len(r.Suspects) > topN*2 {
		r.Suspects = r.Suspects[:topN*2]
	}

	r.Geo = GeoInfo{Sources: a.geoSrc}
	if a.geoSrc[GeoSourceDB] > 0 {
		r.Geo.Attribution = GeoAttribution
	}

	if a.geoSrc[GeoSourceNone] > 0 && a.opts.Geo == nil {
		r.Notes = append(r.Notes, "No GeoIP database on this host — countries only come from Cloudflare. Run `sudo nextdeployd geoip update` (or re-run prepare).")
	}

	if a.cfEdgeUnresolved > 0 {
		r.Notes = append(r.Notes, fmt.Sprintf(
			"%d request(s) logged a Cloudflare edge as the visitor IP — Caddy isn't resolving real client IPs yet. Re-ship to apply trusted_proxies.",
			a.cfEdgeUnresolved))
	}

	if a.overflow != nil {
		r.Notes = append(r.Notes, fmt.Sprintf("More than %d distinct clients; extra clients were pooled.", maxClients))
	}

	return r
}

// Source replays the input once per call; Analyze calls it twice.
type Source func(fn func(Entry) error) error

// Analyze runs both passes over src.
func Analyze(ctx context.Context, src Source, opts Options) (*Report, error) {
	a := NewAnalyzer(opts)

	var lines int64

	if err := src(func(e Entry) error {
		lines++

		if a.Accept(e) {
			a.Observe(e)
		}

		return ctx.Err()
	}); err != nil {
		return nil, err
	}

	a.FinalizeClients(ctx)

	if err := src(func(e Entry) error {
		if a.Accept(e) {
			a.Tally(e)
		}

		return ctx.Err()
	}); err != nil {
		return nil, err
	}

	rep := a.Report()
	rep.Lines = lines

	return rep, nil
}

// Live classifies entries one at a time for `--follow`, using whatever it has
// seen so far about each client (no second pass).
type Live struct{ a *Analyzer }

// NewLive creates a streaming classifier.
func NewLive(opts Options) *Live { return &Live{a: NewAnalyzer(opts)} }

// Classify observes e and returns the client's current label.
func (l *Live) Classify(ctx context.Context, e Entry) (Visitor, string, string) {
	l.a.Observe(e)
	c := l.a.clientFor(e)

	verdict := VerdictUnknown
	if c.kind == UAKnownBot && c.bot.Verifiable() && l.a.opts.Verifier != nil {
		verdict = l.a.opts.Verifier.Verify(ctx, c.ip, c.bot)
	}

	v, reason := classifyClient(c, verdict)

	return v, reason, c.country
}

// Accept exposes the filter for the live path.
func (l *Live) Accept(e Entry) bool { return l.a.Accept(e) }

var latencyBucketsMs = [...]float64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000}

func latencyBucket(d time.Duration) int {
	ms := float64(d) / float64(time.Millisecond)
	for i, b := range latencyBucketsMs {
		if ms <= b {
			return i
		}
	}

	return len(latencyBucketsMs)
}

// histPercentile returns the upper bound (ms) of the bucket holding the q-th
// request; -1 for the overflow bucket.
func histPercentile(h []int64, q float64) float64 {
	var total int64
	for _, n := range h {
		total += n
	}

	if total == 0 {
		return 0
	}

	target := max(int64(float64(total)*q+0.5), 1)

	var seen int64
	for i, n := range h {
		seen += n
		if seen >= target {
			if i < len(latencyBucketsMs) {
				return latencyBucketsMs[i]
			}

			return -1
		}
	}

	return -1
}

func statusClass(s int) string {
	if s < 100 {
		return "other"
	}

	return fmt.Sprintf("%dxx", s/100)
}

func pct(n, total int64) float64 {
	if total == 0 {
		return 0
	}

	return float64(int(float64(n)/float64(total)*1000+0.5)) / 10
}

func rank(m map[string]int64, limit int) []Count {
	out := make([]Count, 0, len(m))
	for k, v := range m {
		out = append(out, Count{Key: k, Count: v})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}

		return out[i].Key < out[j].Key
	})

	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}

	return out
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n-1] + "…"
}
