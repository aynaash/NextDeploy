package traffic

import (
	"fmt"
	"io"
	"math"
	"strings"
	"time"
)

// Report is the JSON contract of `nextdeployd traffic --json` and
// `nextdeploy logs traffic --json`. Add fields; don't rename them — agents
// and the MCP tool parse this.
type Report struct {
	GeneratedAt time.Time `json:"generated_at"`
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	Hosts       []string  `json:"hosts,omitempty"`
	Files       []string  `json:"files,omitempty"`
	Lines       int64     `json:"lines"`
	ParseErrors int64     `json:"parse_errors"`

	Requests int64 `json:"requests"`
	Clients  int64 `json:"clients"`
	Bytes    int64 `json:"bytes"`

	Visitors  []VisitorStat       `json:"visitors"`
	Layers    []LayerStat         `json:"layers"`
	Sidecar   SidecarStat         `json:"sidecar"`
	Countries []CountryStat       `json:"countries"`
	Bots      []BotStat           `json:"bots"`
	TopRoutes map[Visitor][]Count `json:"top_routes"`
	Statuses  []Count             `json:"statuses"`
	Suspects  []Suspect           `json:"suspects"`
	Geo       GeoInfo             `json:"geo"`
	Notes     []string            `json:"notes,omitempty"`
}

type VisitorStat struct {
	Visitor  Visitor `json:"visitor"`
	Requests int64   `json:"requests"`
	Clients  int64   `json:"clients"`
	Pct      float64 `json:"pct"`
}

type LayerStat struct {
	Layer    Layer   `json:"layer"`
	Requests int64   `json:"requests"`
	Pct      float64 `json:"pct"`
	Humans   int64   `json:"humans"`
	Bots     int64   `json:"bots"`
	P50Ms    float64 `json:"p50_ms"` // bucket upper bound; -1 = over 10s.
	P95Ms    float64 `json:"p95_ms"`
}

// SidecarStat answers "how much did the Go sidecar serve vs hand to Node".
type SidecarStat struct {
	Requests        int64   `json:"requests"` // requests that reached the sidecar.
	ServedByGo      int64   `json:"served_by_go"`
	ForwardedToNode int64   `json:"forwarded_to_node"`
	GoPct           float64 `json:"go_pct"`
	Handlers        []Count `json:"handlers"`
	Cache           []Count `json:"cache"`
	FallbackReasons []Count `json:"fallback_reasons"`
}

type CountryStat struct {
	Country  string `json:"country"` // ISO-3166 alpha-2, "T1" = Tor, "??" = unknown.
	Requests int64  `json:"requests"`
	Human    int64  `json:"human"`
	Bots     int64  `json:"bots"` // all non-human, including fake + scanner.
	Fake     int64  `json:"fake"`
	Scanner  int64  `json:"scanner"`
}

type BotStat struct {
	Name       string `json:"name"`
	Operator   string `json:"operator"`
	Requests   int64  `json:"requests"`
	Verified   int64  `json:"verified"`
	Unverified int64  `json:"unverified"`
	Fake       int64  `json:"fake"`
}

type Suspect struct {
	IP          string   `json:"ip"`
	Country     string   `json:"country,omitempty"`
	UserAgent   string   `json:"user_agent"`
	Visitor     Visitor  `json:"visitor"`
	Requests    int64    `json:"requests"`
	Reason      string   `json:"reason"`
	SamplePaths []string `json:"sample_paths,omitempty"`
}

type Count struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}

type GeoInfo struct {
	Sources     map[string]int64 `json:"sources"`
	Attribution string           `json:"attribution,omitempty"`
}

func newReport() *Report {
	return &Report{
		GeneratedAt: time.Time{}, From: time.Time{}, To: time.Time{},
		Hosts: nil, Files: nil, Lines: 0, ParseErrors: 0,
		Requests: 0, Clients: 0, Bytes: 0,
		Visitors: nil, Layers: nil, Sidecar: SidecarStat{
			Requests: 0, ServedByGo: 0, ForwardedToNode: 0, GoPct: 0,
			Handlers: nil, Cache: nil, FallbackReasons: nil,
		},
		Countries: nil, Bots: nil, TopRoutes: nil, Statuses: nil, Suspects: nil,
		Geo: GeoInfo{Sources: nil, Attribution: ""}, Notes: nil,
	}
}

func newLayerStat(layer Layer) LayerStat {
	return LayerStat{Layer: layer, Requests: 0, Pct: 0, Humans: 0, Bots: 0, P50Ms: 0, P95Ms: 0}
}

func newCountryStat(country string) *CountryStat {
	return &CountryStat{Country: country, Requests: 0, Human: 0, Bots: 0, Fake: 0, Scanner: 0}
}

// add counts one request from visitor; Bots includes fakes and scanners.
func (c *CountryStat) add(visitor Visitor) {
	c.Requests++

	if visitor == VisitorHuman {
		c.Human++

		return
	}

	c.Bots++

	if visitor == VisitorFakeBot {
		c.Fake++
	}

	if visitor == VisitorScanner {
		c.Scanner++
	}
}

func newBotStat(bot *Bot) *BotStat {
	return &BotStat{Name: bot.Name, Operator: bot.Operator, Requests: 0, Verified: 0, Unverified: 0, Fake: 0}
}

// add counts one request from a crawler-claiming visitor.
func (b *BotStat) add(visitor Visitor) {
	b.Requests++

	if visitor == VisitorVerifiedBot {
		b.Verified++

		return
	}

	if visitor == VisitorFakeBot {
		b.Fake++

		return
	}

	b.Unverified++
}

// blurb is the one-line explanation shown next to a visitor class.
func (v Visitor) blurb() string {
	switch v {
	case VisitorHuman:
		return "real browsers"
	case VisitorVerifiedBot:
		return "crawlers proven by DNS (Google, Bing, Apple…)"
	case VisitorDeclaredBot:
		return "honest bot UAs, identity unproven"
	case VisitorFakeBot:
		return "claim a crawler identity their IP doesn't own"
	case VisitorScanner:
		return "vulnerability probes / WAF hits / 404 storms"
	case VisitorAutomation:
		return "scripts, headless, browser UA w/o assets"
	default:
		return ""
	}
}

// blurb is the one-line explanation shown next to a serving layer.
func (l Layer) blurb() string {
	switch l {
	case LayerCaddyStatic:
		return "Caddy file_server (/_next/static, public/)"
	case LayerSidecar:
		return "Go sidecar answered (prerendered HTML/RSC, images)"
	case LayerNode:
		return "sidecar forwarded to Node"
	case LayerNodeDirect:
		return "Node without sidecar (none deployed or it was down)"
	case LayerBlocked:
		return "rejected before the app (WAF / 403)"
	case LayerCaddyError:
		return "upstream unreachable (502/503/504)"
	case LayerOther:
		return "answered by Caddy, origin unclear"
	default:
		return ""
	}
}

// Column widths and row limits of the text report.
const (
	barWidth        = 16
	countsShown     = 6
	botNameWidth    = 22
	operatorWidth   = 12
	routesShown     = 5
	routeWidth      = 90
	suspectUAWidth  = 100
	liveServedWidth = 22
	liveURIWidth    = 48
	liveUAWidth     = 40
	percent         = 100
	msPerSecond     = 1000
	kib             = 1 << 10
	mib             = 1 << 20
	gib             = 1 << 30
)

// Format renders a human-readable report.
func Format(writer io.Writer, rep *Report, topN int) {
	if topN <= 0 {
		topN = defaultTopN
	}

	var out strings.Builder

	renderReport(&out, rep, topN)

	//nolint:errcheck // Format has no error result (exported API used by cli and daemon); nobody to report to.
	_, _ = io.WriteString(writer, out.String())
}

// renderReport writes the whole text report into out.
func renderReport(out *strings.Builder, rep *Report, topN int) {
	renderHeader(out, rep)

	if rep.Requests == 0 {
		for _, note := range rep.Notes {
			fmt.Fprintf(out, "\n! %s\n", note)
		}

		return
	}

	renderVisitors(out, rep)
	renderLayers(out, rep)
	renderSidecar(out, &rep.Sidecar)
	renderCountries(out, rep, topN)
	renderBots(out, rep, topN)
	renderRoutes(out, rep)
	renderSuspects(out, rep, topN)
	renderFooter(out, rep)
}

// localClock formats t in the host's local time zone.
func localClock(t time.Time, layout string) string {
	//nolint:gosmopolitan // operator-facing output is intentionally shown in the server's local time.
	return t.Local().Format(layout)
}

func renderHeader(out *strings.Builder, rep *Report) {
	window := "(no requests)"
	if !rep.From.IsZero() {
		window = fmt.Sprintf("%s → %s", localClock(rep.From, "Jan 02 15:04"), localClock(rep.To, "Jan 02 15:04"))
	}

	fmt.Fprintf(out, "\nTraffic report  %s\n", window)

	if len(rep.Hosts) > 0 {
		fmt.Fprintf(out, "Hosts: %s\n", strings.Join(rep.Hosts, ", "))
	}

	fmt.Fprintf(out, "%d requests · %d clients · %s\n", rep.Requests, rep.Clients, humanBytes(rep.Bytes))
}

func renderVisitors(out *strings.Builder, rep *Report) {
	out.WriteString("\nWho is visiting\n")

	for _, stat := range rep.Visitors {
		if stat.Requests == 0 {
			continue
		}

		fmt.Fprintf(out, "  %-13s %8d  %5.1f%%  %s  %6d clients  %s\n",
			stat.Visitor, stat.Requests, stat.Pct, bar(stat.Pct, barWidth), stat.Clients, stat.Visitor.blurb())
	}
}

func renderLayers(out *strings.Builder, rep *Report) {
	out.WriteString("\nWho served it\n")

	for _, stat := range rep.Layers {
		lat := fmt.Sprintf("p50≤%s p95≤%s", fmtMs(stat.P50Ms), fmtMs(stat.P95Ms))
		fmt.Fprintf(out, "  %-13s %8d  %5.1f%%  %-22s  %s\n", stat.Layer, stat.Requests, stat.Pct, lat, stat.Layer.blurb())
	}
}

func renderSidecar(out *strings.Builder, sidecar *SidecarStat) {
	if sidecar.Requests <= 0 {
		return
	}

	fmt.Fprintf(out, "\nGo sidecar: served %d of %d requests it received (%.1f%%), forwarded %d to Node\n",
		sidecar.ServedByGo, sidecar.Requests, sidecar.GoPct, sidecar.ForwardedToNode)

	if len(sidecar.Handlers) > 0 {
		fmt.Fprintf(out, "  handlers:  %s\n", joinCounts(sidecar.Handlers))
	}

	if len(sidecar.Cache) > 0 {
		fmt.Fprintf(out, "  cache:     %s\n", joinCounts(sidecar.Cache))
	}

	if len(sidecar.FallbackReasons) > 0 {
		fmt.Fprintf(out, "  why Node:  %s\n", joinCounts(sidecar.FallbackReasons))
	}
}

func renderCountries(out *strings.Builder, rep *Report, topN int) {
	out.WriteString("\nCountries\n")
	fmt.Fprintf(out, "  %-8s %8s %8s %8s %8s %8s\n", "country", "requests", "human", "bots", "fake", "scanner")

	for i, stat := range rep.Countries {
		if i >= topN {
			break
		}

		fmt.Fprintf(out, "  %-8s %8d %8d %8d %8d %8d\n",
			stat.Country, stat.Requests, stat.Human, stat.Bots, stat.Fake, stat.Scanner)
	}
}

func renderBots(out *strings.Builder, rep *Report, topN int) {
	if len(rep.Bots) == 0 {
		return
	}

	out.WriteString("\nCrawlers\n")
	fmt.Fprintf(out, "  %-22s %-12s %8s %8s %10s %8s\n", "bot", "operator", "requests", "verified", "unverified", "FAKE")

	for i, stat := range rep.Bots {
		if i >= topN {
			break
		}

		fmt.Fprintf(out, "  %-22s %-12s %8d %8d %10d %8d\n",
			truncate(stat.Name, botNameWidth), truncate(stat.Operator, operatorWidth),
			stat.Requests, stat.Verified, stat.Unverified, stat.Fake)
	}
}

func renderRoutes(out *strings.Builder, rep *Report) {
	for _, visitor := range []Visitor{VisitorHuman, VisitorVerifiedBot, VisitorScanner} {
		routes := rep.TopRoutes[visitor]
		if len(routes) == 0 {
			continue
		}

		fmt.Fprintf(out, "\nTop routes — %s\n", visitor)

		for i, route := range routes {
			if i >= routesShown {
				break
			}

			fmt.Fprintf(out, "  %8d  %s\n", route.Count, truncate(route.Key, routeWidth))
		}
	}
}

func renderSuspects(out *strings.Builder, rep *Report, topN int) {
	if len(rep.Suspects) == 0 {
		return
	}

	out.WriteString("\nFake & hostile clients (candidates for a ban)\n")

	for i := range rep.Suspects {
		if i >= topN {
			break
		}

		renderSuspect(out, &rep.Suspects[i])
	}
}

func renderSuspect(out *strings.Builder, suspect *Suspect) {
	fmt.Fprintf(out, "  %-39s %-3s %-10s %6d req  %s\n",
		suspect.IP, orDash(suspect.Country), suspect.Visitor, suspect.Requests, suspect.Reason)

	if len(suspect.SamplePaths) > 0 {
		fmt.Fprintf(out, "      e.g. %s\n", strings.Join(suspect.SamplePaths, " · "))
	}

	if suspect.UserAgent != "" {
		fmt.Fprintf(out, "      UA: %s\n", truncate(suspect.UserAgent, suspectUAWidth))
	}
}

func renderFooter(out *strings.Builder, rep *Report) {
	fmt.Fprintf(out, "\nStatus: %s\n", joinCounts(rep.Statuses))

	for _, note := range rep.Notes {
		fmt.Fprintf(out, "! %s\n", note)
	}

	if rep.Geo.Attribution != "" {
		fmt.Fprintf(out, "%s\n", rep.Geo.Attribution)
	}
}

// FormatLive renders one classified request for --follow.
//
//nolint:gocritic // hugeParam: exported API taken by value in daemon/cmd/nextdeployd; signature is frozen.
func FormatLive(entry Entry, visitor Visitor, country string) string {
	return fmt.Sprintf("%s  %-3s %-13s %-22s %3d %-6s %-48s %6s  %s",
		localClock(entry.Time, time.TimeOnly), orDash(country), visitor,
		truncate(servedBy(attribute(&entry)), liveServedWidth), entry.Status, entry.Method,
		truncate(entry.URI, liveURIWidth), fmtDur(entry.Duration), truncate(entry.UserAgent(), liveUAWidth))
}

// servedBy is the "served by" column of a live line: the sidecar handler
// (plus cache state), node(<fallback reason>), or the layer name.
func servedBy(served Served) string {
	switch {
	case served.Handler != "" && served.Layer == LayerSidecar:
		if served.Cache != "" {
			return served.Handler + "/" + served.Cache
		}

		return served.Handler
	case served.Layer == LayerNode && served.Fallback != "":
		return "node(" + served.Fallback + ")"
	default:
		return string(served.Layer)
	}
}

// joinCounts renders the first countsShown counts as "key n · key n".
func joinCounts(counts []Count) string {
	parts := make([]string, 0, countsShown)

	for i, count := range counts {
		if i >= countsShown {
			break
		}

		parts = append(parts, fmt.Sprintf("%s %d", count.Key, count.Count))
	}

	return strings.Join(parts, " · ")
}

func bar(pct float64, width int) string {
	filled := min(int(math.Round(pct/percent*float64(width))), width)

	return strings.Repeat("█", filled) + strings.Repeat("·", width-filled)
}

func fmtMs(millis float64) string {
	switch {
	case millis < 0:
		return ">10s"
	case millis >= msPerSecond:
		return fmt.Sprintf("%gs", millis/msPerSecond)
	default:
		return fmt.Sprintf("%gms", millis)
	}
}

func fmtDur(d time.Duration) string {
	if d >= time.Second {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}

	return fmt.Sprintf("%dms", d.Milliseconds())
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

func humanBytes(size int64) string {
	switch {
	case size >= gib:
		return fmt.Sprintf("%.1f GB", float64(size)/gib)
	case size >= mib:
		return fmt.Sprintf("%.1f MB", float64(size)/mib)
	case size >= kib:
		return fmt.Sprintf("%.1f KB", float64(size)/kib)
	default:
		return fmt.Sprintf("%d B", size)
	}
}
