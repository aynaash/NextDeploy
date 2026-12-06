package traffic

import (
	"fmt"
	"io"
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

var visitorBlurb = map[Visitor]string{
	VisitorHuman:       "real browsers",
	VisitorVerifiedBot: "crawlers proven by DNS (Google, Bing, Apple…)",
	VisitorDeclaredBot: "honest bot UAs, identity unproven",
	VisitorFakeBot:     "claim a crawler identity their IP doesn't own",
	VisitorScanner:     "vulnerability probes / WAF hits / 404 storms",
	VisitorAutomation:  "scripts, headless, browser UA w/o assets",
}

var layerBlurb = map[Layer]string{
	LayerCaddyStatic: "Caddy file_server (/_next/static, public/)",
	LayerSidecar:     "Go sidecar answered (prerendered HTML/RSC, images)",
	LayerNode:        "sidecar forwarded to Node",
	LayerNodeDirect:  "Node without sidecar (none deployed or it was down)",
	LayerBlocked:     "rejected before the app (WAF / 403)",
	LayerCaddyError:  "upstream unreachable (502/503/504)",
	LayerOther:       "answered by Caddy, origin unclear",
}

// Format renders a human-readable report.
func Format(w io.Writer, r *Report, topN int) {
	if topN <= 0 {
		topN = 10
	}

	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }

	window := "(no requests)"
	if !r.From.IsZero() {
		window = fmt.Sprintf("%s → %s", r.From.Local().Format("Jan 02 15:04"), r.To.Local().Format("Jan 02 15:04"))
	}

	p("\nTraffic report  %s\n", window)

	if len(r.Hosts) > 0 {
		p("Hosts: %s\n", strings.Join(r.Hosts, ", "))
	}

	p("%d requests · %d clients · %s\n", r.Requests, r.Clients, humanBytes(r.Bytes))

	if r.Requests == 0 {
		for _, n := range r.Notes {
			p("\n! %s\n", n)
		}

		return
	}

	p("\nWho is visiting\n")

	for _, v := range r.Visitors {
		if v.Requests == 0 {
			continue
		}

		p("  %-13s %8d  %5.1f%%  %s  %6d clients  %s\n", v.Visitor, v.Requests, v.Pct, bar(v.Pct, 16), v.Clients, visitorBlurb[v.Visitor])
	}

	p("\nWho served it\n")

	for _, l := range r.Layers {
		lat := fmt.Sprintf("p50≤%s p95≤%s", fmtMs(l.P50Ms), fmtMs(l.P95Ms))
		p("  %-13s %8d  %5.1f%%  %-22s  %s\n", l.Layer, l.Requests, l.Pct, lat, layerBlurb[l.Layer])
	}

	if s := r.Sidecar; s.Requests > 0 {
		p("\nGo sidecar: served %d of %d requests it received (%.1f%%), forwarded %d to Node\n",
			s.ServedByGo, s.Requests, s.GoPct, s.ForwardedToNode)

		if len(s.Handlers) > 0 {
			p("  handlers:  %s\n", joinCounts(s.Handlers, 6))
		}

		if len(s.Cache) > 0 {
			p("  cache:     %s\n", joinCounts(s.Cache, 6))
		}

		if len(s.FallbackReasons) > 0 {
			p("  why Node:  %s\n", joinCounts(s.FallbackReasons, 6))
		}
	}

	p("\nCountries\n")
	p("  %-8s %8s %8s %8s %8s %8s\n", "country", "requests", "human", "bots", "fake", "scanner")

	for i, c := range r.Countries {
		if i >= topN {
			break
		}

		p("  %-8s %8d %8d %8d %8d %8d\n", c.Country, c.Requests, c.Human, c.Bots, c.Fake, c.Scanner)
	}

	if len(r.Bots) > 0 {
		p("\nCrawlers\n")
		p("  %-22s %-12s %8s %8s %10s %8s\n", "bot", "operator", "requests", "verified", "unverified", "FAKE")

		for i, b := range r.Bots {
			if i >= topN {
				break
			}

			p("  %-22s %-12s %8d %8d %10d %8d\n", truncate(b.Name, 22), truncate(b.Operator, 12), b.Requests, b.Verified, b.Unverified, b.Fake)
		}
	}

	for _, v := range []Visitor{VisitorHuman, VisitorVerifiedBot, VisitorScanner} {
		routes := r.TopRoutes[v]
		if len(routes) == 0 {
			continue
		}

		p("\nTop routes — %s\n", v)

		for i, c := range routes {
			if i >= 5 {
				break
			}

			p("  %8d  %s\n", c.Count, truncate(c.Key, 90))
		}
	}

	if len(r.Suspects) > 0 {
		p("\nFake & hostile clients (candidates for a ban)\n")

		for i, s := range r.Suspects {
			if i >= topN {
				break
			}

			p("  %-39s %-3s %-10s %6d req  %s\n", s.IP, orDash(s.Country), s.Visitor, s.Requests, s.Reason)

			if len(s.SamplePaths) > 0 {
				p("      e.g. %s\n", strings.Join(s.SamplePaths, " · "))
			}

			if s.UserAgent != "" {
				p("      UA: %s\n", truncate(s.UserAgent, 100))
			}
		}
	}

	p("\nStatus: %s\n", joinCounts(r.Statuses, 6))

	for _, n := range r.Notes {
		p("! %s\n", n)
	}

	if r.Geo.Attribution != "" {
		p("%s\n", r.Geo.Attribution)
	}
}

// FormatLive renders one classified request for --follow.
func FormatLive(e Entry, v Visitor, country string) string {
	s := ClassifyServed(e)

	who := string(s.Layer)
	if s.Handler != "" && s.Layer == LayerSidecar {
		who = s.Handler
		if s.Cache != "" {
			who += "/" + s.Cache
		}
	} else if s.Layer == LayerNode && s.Fallback != "" {
		who = "node(" + s.Fallback + ")"
	}

	return fmt.Sprintf("%s  %-3s %-13s %-22s %3d %-6s %-48s %6s  %s",
		e.Time.Local().Format(time.TimeOnly), orDash(country), v, truncate(who, 22), e.Status, e.Method,
		truncate(e.URI, 48), fmtDur(e.Duration), truncate(e.UserAgent(), 40))
}

func joinCounts(cs []Count, n int) string {
	parts := make([]string, 0, n)
	for i, c := range cs {
		if i >= n {
			break
		}

		parts = append(parts, fmt.Sprintf("%s %d", c.Key, c.Count))
	}

	return strings.Join(parts, " · ")
}

func bar(pct float64, width int) string {
	n := min(int(pct/100*float64(width)+0.5), width)

	return strings.Repeat("█", n) + strings.Repeat("·", width-n)
}

func fmtMs(ms float64) string {
	switch {
	case ms < 0:
		return ">10s"
	case ms >= 1000:
		return fmt.Sprintf("%gs", ms/1000)
	default:
		return fmt.Sprintf("%gms", ms)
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

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}

	return fmt.Sprintf("%d B", n)
}
