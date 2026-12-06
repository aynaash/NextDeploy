package traffic

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

var errTestWrite = errors.New("write failed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errTestWrite }

func fullReport() *Report {
	rep := newReport()
	rep.From = testStart()
	rep.To = testStart().Add(time.Hour)
	rep.Hosts = []string{"a.com", "b.com"}
	rep.Requests = 100
	rep.Clients = 7
	rep.Bytes = 3 << 20
	rep.Visitors = []VisitorStat{
		{Visitor: VisitorHuman, Requests: 60, Clients: 4, Pct: 60},
		{Visitor: VisitorScanner, Requests: 40, Clients: 3, Pct: 40},
		{Visitor: VisitorAutomation, Requests: 0, Clients: 0, Pct: 0},
	}
	rep.Layers = []LayerStat{
		{Layer: LayerSidecar, Requests: 70, Pct: 70, Humans: 60, Bots: 10, P50Ms: 5, P95Ms: 2000},
		{Layer: LayerCaddyError, Requests: 30, Pct: 30, Humans: 0, Bots: 30, P50Ms: -1, P95Ms: -1},
	}
	rep.Sidecar = SidecarStat{
		Requests: 70, ServedByGo: 60, ForwardedToNode: 10, GoPct: 85.7,
		Handlers:        []Count{{Key: "go-html", Count: 60}},
		Cache:           []Count{{Key: "HIT", Count: 50}},
		FallbackReasons: []Count{{Key: "middleware", Count: 10}},
	}
	rep.Countries = []CountryStat{
		{Country: "GB", Requests: 60, Human: 60, Bots: 0, Fake: 0, Scanner: 0},
		{Country: "NL", Requests: 40, Human: 0, Bots: 40, Fake: 0, Scanner: 40},
	}
	rep.Bots = []BotStat{
		{Name: "AVeryLongCrawlerNameThatOverflows", Operator: "Operator Inc. Ltd", Requests: 3, Verified: 1, Unverified: 1, Fake: 1},
		{Name: "Second", Operator: "X", Requests: 1, Verified: 0, Unverified: 1, Fake: 0},
	}
	rep.TopRoutes = make(map[Visitor][]Count)
	rep.TopRoutes[VisitorHuman] = []Count{
		{Key: "/", Count: 30},
		{Key: "/a", Count: 1},
		{Key: "/b", Count: 1},
		{Key: "/c", Count: 1},
		{Key: "/d", Count: 1},
		{Key: "/hidden", Count: 1},
	}
	rep.TopRoutes[VisitorScanner] = []Count{{Key: "/.env", Count: 40}}
	rep.Statuses = []Count{{Key: "2xx", Count: 70}, {Key: "5xx", Count: 30}}
	rep.Suspects = []Suspect{
		{IP: "185.1.1.1", Country: "NL", UserAgent: "sqlmap", Visitor: VisitorScanner, Requests: 40, Reason: "probe", SamplePaths: []string{"GET /.env", "GET /.git"}},
		{IP: "185.1.1.2", Country: "", UserAgent: "", Visitor: VisitorScanner, Requests: 1, Reason: "probe", SamplePaths: nil},
	}
	rep.Geo = GeoInfo{Sources: map[string]int64{GeoSourceDB: 100}, Attribution: GeoAttribution}
	rep.Notes = []string{"something to know"}

	return rep
}

func TestFormatFullReport(t *testing.T) {
	var buf bytes.Buffer

	err := Format(&buf, fullReport(), 1)
	if err != nil {
		t.Fatal(err)
	}

	out := buf.String()

	for _, want := range []string{
		"Hosts: a.com, b.com",
		"100 requests · 7 clients · 3.0 MB",
		"real browsers",
		"p50≤5ms p95≤2s",
		"p50≤>10s",
		"upstream unreachable",
		"Go sidecar: served 60 of 70",
		"handlers:  go-html 60",
		"cache:     HIT 50",
		"why Node:  middleware 10",
		"AVeryLongCrawlerNameT…",
		"Top routes — human",
		"Top routes — scanner",
		"185.1.1.1",
		"e.g. GET /.env · GET /.git",
		"UA: sqlmap",
		"Status: 2xx 70 · 5xx 30",
		"! something to know",
		GeoAttribution,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}

	for _, unwanted := range []string{"automation", "  NL      ", "Second", "/hidden", "185.1.1.2"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("report should not contain %q (zero rows / topN / route limit):\n%s", unwanted, out)
		}
	}
}

func TestFormatEmptyReport(t *testing.T) {
	rep := newReport()
	rep.Notes = []string{"No GeoIP database"}

	var buf bytes.Buffer

	err := Format(&buf, rep, 0)
	if err != nil {
		t.Fatal(err)
	}

	out := buf.String()

	if !strings.Contains(out, "(no requests)") || !strings.Contains(out, "\n! No GeoIP database\n") {
		t.Errorf("empty report = %q", out)
	}

	if strings.Contains(out, "Who is visiting") {
		t.Errorf("empty report should stop after the header: %q", out)
	}
}

func TestFormatReturnsWriteErrors(t *testing.T) {
	rep := newReport()

	err := Format(failingWriter{}, rep, 10)
	if !errors.Is(err, errTestWrite) || !strings.Contains(err.Error(), "write traffic report") {
		t.Errorf("Format to a failing writer = %v, want a write error", err)
	}

	if rep.Requests != 0 {
		t.Errorf("Format mutated the report: %+v", rep)
	}
}

func TestFormatLiveServedBy(t *testing.T) {
	cases := []struct {
		name string
		resH map[string]string
		want string
	}{
		{"sidecar with cache", sidecarHeaders("go-html", "HIT", ""), "go-html/HIT"},
		{"sidecar without cache", sidecarHeaders("go-image", "", ""), "go-image"},
		{"node with fallback", sidecarHeaders("node", "", "middleware"), "node(middleware)"},
		{"node without fallback", sidecarHeaders("node", "", ""), "node"},
		{"edge layer", nil, "caddy-other"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			entry := entries(t, newReq("1.1.1.1", chromeUA, "/x").withResH(testCase.resH).withDur(1.5))[0]

			line := FormatLive(&entry, VisitorHuman, "")
			if !strings.Contains(line, " "+testCase.want+" ") {
				t.Errorf("line %q missing served-by %q", line, testCase.want)
			}

			if !strings.Contains(line, " -   human") || !strings.Contains(line, "1.5s") {
				t.Errorf("line %q missing country dash or duration", line)
			}
		})
	}
}

func TestBlurbsCoverEveryValue(t *testing.T) {
	for _, visitor := range AllVisitors() {
		if visitor.blurb() == "" {
			t.Errorf("visitor %s has no blurb", visitor)
		}
	}

	layers := []Layer{
		LayerCaddyStatic, LayerSidecar, LayerNode, LayerNodeDirect, LayerBlocked, LayerCaddyError, LayerOther,
	}
	for _, layer := range layers {
		if layer.blurb() == "" {
			t.Errorf("layer %s has no blurb", layer)
		}
	}

	if Visitor("x").blurb() != "" || Layer("x").blurb() != "" {
		t.Error("unknown values should have empty blurbs")
	}
}

func TestStatAdders(t *testing.T) {
	country := newCountryStat("GB")
	for _, visitor := range AllVisitors() {
		country.add(visitor)
	}

	if country.Requests != 6 || country.Human != 1 || country.Bots != 5 || country.Fake != 1 || country.Scanner != 1 {
		t.Errorf("country = %+v", country)
	}

	bot := newBotStat(googleBot())
	for _, visitor := range []Visitor{VisitorVerifiedBot, VisitorFakeBot, VisitorDeclaredBot} {
		bot.add(visitor)
	}

	if bot.Requests != 3 || bot.Verified != 1 || bot.Fake != 1 || bot.Unverified != 1 {
		t.Errorf("bot = %+v", bot)
	}
}

func TestFormattingHelpers(t *testing.T) {
	msCases := map[float64]string{-1: ">10s", 5: "5ms", 1000: "1s", 2500: "2.5s"}
	for in, want := range msCases {
		if got := fmtMs(in); got != want {
			t.Errorf("fmtMs(%v) = %q, want %q", in, got, want)
		}
	}

	if got := fmtDur(1500 * time.Millisecond); got != "1.5s" {
		t.Errorf("fmtDur(1.5s) = %q", got)
	}

	if got := fmtDur(250 * time.Millisecond); got != "250ms" {
		t.Errorf("fmtDur(250ms) = %q", got)
	}

	byteCases := map[int64]string{512: "512 B", 2048: "2.0 KB", 5 << 20: "5.0 MB", 3 << 30: "3.0 GB"}
	for in, want := range byteCases {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", in, got, want)
		}
	}

	if got := bar(50, 4); got != "██··" {
		t.Errorf("bar(50) = %q", got)
	}

	if got := bar(150, 4); got != "████" {
		t.Errorf("bar(150) = %q, want clamped", got)
	}

	if orDash("") != "-" || orDash("GB") != "GB" {
		t.Error("orDash mismatch")
	}

	counts := []Count{
		{Key: "a", Count: 1},
		{Key: "b", Count: 2},
		{Key: "c", Count: 3},
		{Key: "d", Count: 4},
		{Key: "e", Count: 5},
		{Key: "f", Count: 6},
		{Key: "g", Count: 7},
	}
	if got := joinCounts(counts); got != "a 1 · b 2 · c 3 · d 4 · e 5 · f 6" {
		t.Errorf("joinCounts = %q", got)
	}

	if got := joinCounts(nil); got != "" {
		t.Errorf("joinCounts(nil) = %q", got)
	}
}
