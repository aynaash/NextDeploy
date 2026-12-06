package traffic

import (
	"net/netip"
	"slices"
	"testing"
)

func TestClassifyUA(t *testing.T) {
	cases := []struct {
		name     string
		ua       string
		wantKind UAKind
		wantBot  string
	}{
		{"empty", "", UAEmpty, ""},
		{"whitespace", "   ", UAEmpty, ""},
		{"dash", "-", UAEmpty, ""},
		{"attack tool", "sqlmap/1.7 (https://sqlmap.org)", UAAttackTool, ""},
		{"attack tool beats bot rules", "Mozilla/5.0 (compatible; Nuclei Googlebot)", UAAttackTool, ""},
		{"known bot", googlebotUA, UAKnownBot, "Googlebot"},
		{"specific google token first", "Mozilla/5.0 (compatible; Google-InspectionTool/1.0)", UAKnownBot, "Google-InspectionTool"},
		{"curl", "curl/8.5.0", UAAutomation, ""},
		{"python", "python-requests/2.31", UAAutomation, ""},
		{"headless chrome", "Mozilla/5.0 HeadlessChrome/120.0", UAAutomation, ""},
		{"generic bot", "Mozilla/5.0 (compatible; FooBot/1.2; +http://foo.example)", UAGenericBot, "FooBot"},
		{"generic crawler without version", "SomeCrawler", UAGenericBot, "SomeCrawler"},
		{"browser with bot device name", "Mozilla/5.0 (Linux; Android 10; CUBOT X30) AppleWebKit/537.36", UABrowser, ""},
		{"firefox", "Mozilla/5.0 (X11; Linux x86_64; rv:120.0) Gecko/20100101 Firefox/120.0", UABrowser, ""},
		{"chrome", chromeUA, UABrowser, ""},
		{"old mozilla", "Mozilla/4.0 (Windows)", UAUnknown, ""},
		{"opaque", "SomethingElse/1.0", UAUnknown, ""},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			kind, bot := ClassifyUA(testCase.ua)
			if kind != testCase.wantKind {
				t.Errorf("kind = %d, want %d", kind, testCase.wantKind)
			}

			gotBot := ""
			if bot != nil {
				gotBot = bot.Name
			}

			if gotBot != testCase.wantBot {
				t.Errorf("bot = %q, want %q", gotBot, testCase.wantBot)
			}
		})
	}
}

func TestIdentifyBotReturnsIndependentCopies(t *testing.T) {
	first := IdentifyBot(googlebotUA)
	if first == nil || first.Operator != "Google" || !first.Verifiable() {
		t.Fatalf("IdentifyBot(googlebot) = %+v", first)
	}

	first.Name = "mutated"

	second := IdentifyBot(googlebotUA)
	if second.Name != "Googlebot" {
		t.Errorf("mutation leaked into the rule table: %q", second.Name)
	}

	if IdentifyBot(chromeUA) != nil {
		t.Error("IdentifyBot(chrome) != nil")
	}

	gpt := IdentifyBot("GPTBot/1.2")
	if gpt == nil || gpt.Verifiable() {
		t.Errorf("GPTBot = %+v, want declared but not verifiable", gpt)
	}
}

func TestKnownBotsTokensAreLowerCaseAndUnique(t *testing.T) {
	seen := map[string]bool{}

	for _, known := range knownBots() {
		if known.token == "" || seen[known.token] {
			t.Errorf("duplicate or empty token %q", known.token)
		}

		seen[known.token] = true

		for _, r := range known.token {
			if r >= 'A' && r <= 'Z' {
				t.Errorf("token %q is not lower-case", known.token)
			}
		}

		if known.bot.Name == "" || known.bot.Operator == "" {
			t.Errorf("rule %q has an empty name or operator", known.token)
		}
	}
}

func TestGenericBotName(t *testing.T) {
	cases := map[string]string{
		"Mozilla/5.0 (compatible; FooBot/1.2; +http://foo.example)": "FooBot",
		"ExampleSpider":            "ExampleSpider",
		"agent (preview,crawl/3)":  "preview",
		"nothing to see here":      "other-bot",
		"x;y(z)FetcherThing/9,abc": "FetcherThing",
	}
	for ua, want := range cases {
		if got := genericBotName(ua); got != want {
			t.Errorf("genericBotName(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestIsProbePath(t *testing.T) {
	cases := map[string]bool{
		"/.env":                 true,
		"/.ENV.local":           true,
		"/wp-login.php":         true,
		"/index.php":            true,
		"/backup.SQL":           true,
		"/static/../etc":        true,
		"/a/%2E%2E/b":           true,
		"/x?file=/etc/passwd":   true,
		"/":                     false,
		"/docs/getting-started": false,
		"/_next/static/app.js":  false,
	}
	for path, want := range cases {
		if got := IsProbePath(path); got != want {
			t.Errorf("IsProbePath(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestIsAsset(t *testing.T) {
	cases := []struct {
		path    string
		headers map[string][]string
		want    bool
	}{
		{"/_next/data/x.json", nil, true},
		{"/page.rsc", nil, true},
		{"/page", map[string][]string{"Rsc": {"1"}}, true},
		{"/logo.PNG", nil, true},
		{"/fonts/a.woff2", nil, true},
		{"/site.webmanifest", nil, true},
		{"/docs", nil, false},
		{"/page", map[string][]string{"Rsc": {"0"}}, false},
	}
	for _, testCase := range cases {
		entry := testEntry("1.1.1.1", "1.1.1.1", testCase.headers)
		entry.Path = testCase.path

		if got := IsAsset(&entry); got != testCase.want {
			t.Errorf("IsAsset(%s) = %v, want %v", testCase.path, got, testCase.want)
		}
	}
}

func TestVisitorHelpers(t *testing.T) {
	all := AllVisitors()
	if len(all) != 6 || all[0] != VisitorHuman {
		t.Fatalf("AllVisitors = %v", all)
	}

	for _, visitor := range all {
		if got, want := visitor.IsBot(), visitor != VisitorHuman; got != want {
			t.Errorf("%s.IsBot() = %v, want %v", visitor, got, want)
		}
	}

	all[0] = VisitorScanner

	if AllVisitors()[0] != VisitorHuman {
		t.Error("AllVisitors returned a shared slice")
	}
}

func TestBotVerifiable(t *testing.T) {
	var nilBot *Bot
	if nilBot.Verifiable() {
		t.Error("nil bot is verifiable")
	}

	if (&Bot{Name: "x", Operator: "y", RDNSSuffixes: nil}).Verifiable() {
		t.Error("bot without suffixes is verifiable")
	}

	if !(&Bot{Name: "x", Operator: "y", RDNSSuffixes: []string{".y.com"}}).Verifiable() {
		t.Error("bot with suffixes is not verifiable")
	}
}

func TestParsePrefixesSkipsMalformed(t *testing.T) {
	got := parsePrefixes([]string{"10.0.0.0/8", "not-a-cidr", "2001:db8::/32"})
	want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("2001:db8::/32")}

	if !slices.Equal(got, want) {
		t.Errorf("parsePrefixes = %v, want %v", got, want)
	}

	if len(cloudflarePrefixes) == 0 {
		t.Error("cloudflare prefixes failed to parse")
	}
}

func TestIsCloudflareEdge(t *testing.T) {
	cases := map[string]bool{
		"172.70.1.1":     true,
		"2606:4700::1":   true,
		"81.2.69.142":    false,
		"192.168.10.200": false,
	}
	for addr, want := range cases {
		if got := isCloudflareEdge(netip.MustParseAddr(addr)); got != want {
			t.Errorf("isCloudflareEdge(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestStringSetHelpers(t *testing.T) {
	tokens := []string{"foo", "bar"}

	if !containsAny("xxbarxx", tokens) || containsAny("baz", tokens) {
		t.Error("containsAny mismatch")
	}

	if !hasAnyPrefix("foobar", tokens) || hasAnyPrefix("xfoo", tokens) {
		t.Error("hasAnyPrefix mismatch")
	}

	if !hasAnySuffix("xbar", tokens) || hasAnySuffix("barx", tokens) {
		t.Error("hasAnySuffix mismatch")
	}

	if containsAny("anything", nil) || hasAnyPrefix("anything", nil) || hasAnySuffix("anything", nil) {
		t.Error("empty token lists must never match")
	}
}

func TestSidecarAndEdgeLayerHelpers(t *testing.T) {
	if layer, ok := sidecarLayer("", nil); ok || layer != "" {
		t.Errorf("sidecarLayer(no headers) = %q, %v", layer, ok)
	}

	if layer, ok := sidecarLayer("go-rsc", nil); !ok || layer != LayerSidecar {
		t.Errorf("sidecarLayer(go-rsc) = %q, %v", layer, ok)
	}

	for _, status := range []int{502, 503, 504} {
		if !isGatewayError(status) {
			t.Errorf("isGatewayError(%d) = false", status)
		}
	}

	if isGatewayError(500) {
		t.Error("isGatewayError(500) = true")
	}

	entry := testEntry("1.1.1.1", "1.1.1.1", nil)
	entry.Path = "/_next/static/chunk.js"
	entry.Status = 404

	if got := edgeLayer(&entry); got != LayerCaddyStatic {
		t.Errorf("edgeLayer(static 404) = %s", got)
	}
}
