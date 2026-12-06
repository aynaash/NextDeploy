package traffic

import (
	"net/netip"
	"strings"

	"github.com/aynaash/nextdeploy/shared/caddy"
)

var cloudflarePrefixes = func() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(caddy.CloudflareProxyRanges))
	for _, r := range caddy.CloudflareProxyRanges {
		if p, err := netip.ParsePrefix(r); err == nil {
			out = append(out, p)
		}
	}

	return out
}()

// Layer is which part of the NextDeploy VPS stack answered a request.
type Layer string

const (
	LayerCaddyStatic Layer = "caddy-static" // _next/static or public/ file, Node never woke.
	LayerSidecar     Layer = "go-sidecar"   // prerendered HTML/RSC or optimized image from the Go sidecar.
	LayerNode        Layer = "node"         // sidecar forwarded to Node (see Fallback for why).
	LayerNodeDirect  Layer = "node-direct"  // Node answered without the sidecar (none deployed, or it was down).
	LayerBlocked     Layer = "blocked"      // rejected before the app (WAF / Caddy 403).
	LayerCaddyError  Layer = "caddy-error"  // upstream unreachable (502/503/504 from Caddy itself).
	LayerOther       Layer = "caddy-other"  // answered by Caddy, origin unclear.
)

// Served describes who answered a request.
type Served struct {
	Layer    Layer
	Handler  string // go-html | go-rsc | go-image | node.
	Cache    string // HIT | STALE | MISS-SSR.
	Fallback string // why the sidecar forwarded to Node.
}

// ClassifyServed reads the attribution headers the Go sidecar stamps on every
// response it touches (X-NextDeploy-Sidecar/Handler/Cache/Fallback), which
// Caddy records in resp_headers. Responses without them never reached the
// sidecar, so they are attributed from path and status.
func ClassifyServed(e Entry) Served {
	rh := e.ResHeaders

	s := Served{
		Handler:  Header(rh, "X-NextDeploy-Handler"),
		Cache:    Header(rh, "X-NextDeploy-Cache"),
		Fallback: Header(rh, "X-NextDeploy-Fallback"),
	}
	switch {
	case strings.HasPrefix(s.Handler, "go-"):
		s.Layer = LayerSidecar

		return s
	case s.Handler == "node":
		s.Layer = LayerNode

		return s
	case Header(rh, "X-NextDeploy-Sidecar") != "":
		// Sidecar touched it but set no handler (shouldn't happen) — the
		// response still came through Node or the sidecar; call it sidecar.
		s.Layer = LayerSidecar

		return s
	}

	switch {
	case strings.HasPrefix(e.Path, "/_next/static/"):
		s.Layer = LayerCaddyStatic
	case e.Status == 403 && Header(rh, "X-Powered-By") == "":
		s.Layer = LayerBlocked
	case e.Status == 502 || e.Status == 503 || e.Status == 504:
		s.Layer = LayerCaddyError
	case looksLikeNext(rh):
		s.Layer = LayerNodeDirect
	case Header(rh, "Etag") != "" || Header(rh, "Last-Modified") != "":
		s.Layer = LayerCaddyStatic // public/ file via file_server.
	default:
		s.Layer = LayerOther
	}

	return s
}

func looksLikeNext(rh map[string][]string) bool {
	if strings.Contains(Header(rh, "X-Powered-By"), "Next.js") {
		return true
	}

	if strings.Contains(Header(rh, "Vary"), "RSC") {
		return true
	}

	for k := range rh {
		if strings.HasPrefix(strings.ToLower(k), "x-nextjs-") {
			return true
		}
	}

	return false
}

// Visitor is the kind of client behind a request.
type Visitor string

const (
	VisitorHuman       Visitor = "human"        // real browser that behaves like one.
	VisitorVerifiedBot Visitor = "verified-bot" // crawler whose IP is proven to belong to its operator.
	VisitorDeclaredBot Visitor = "declared-bot" // honest bot user agent, not (or not yet) verifiable.
	VisitorFakeBot     Visitor = "fake-bot"     // claims to be Googlebot/Bingbot/… but the IP is not theirs.
	VisitorScanner     Visitor = "scanner"      // vulnerability probes, WAF hits, 404 storms.
	VisitorAutomation  Visitor = "automation"   // curl/scripts/headless or a browser UA that never loads assets.
)

// AllVisitors is the display order.
var AllVisitors = []Visitor{VisitorHuman, VisitorVerifiedBot, VisitorDeclaredBot, VisitorFakeBot, VisitorScanner, VisitorAutomation}

// IsBot reports whether v is non-human traffic.
func (v Visitor) IsBot() bool { return v != VisitorHuman }

// Bot is a known crawler identified by its user agent.
type Bot struct {
	Name     string
	Operator string
	// RDNSSuffixes, when set, make the bot verifiable: a reverse lookup of the
	// IP must end in one of these AND the name must resolve back to the IP
	// (forward-confirmed reverse DNS, the method Google/Bing/Apple document).
	RDNSSuffixes []string
}

// Verifiable reports whether the bot's identity can be proven via DNS.
func (b *Bot) Verifiable() bool { return b != nil && len(b.RDNSSuffixes) > 0 }

type botRule struct {
	token string // lower-case UA substring.
	bot   Bot
}

// knownBots is checked in order; put more specific tokens first.
var knownBots = []botRule{
	{"google-inspectiontool", Bot{"Google-InspectionTool", "Google", []string{".googlebot.com", ".google.com"}}},
	{"googleother", Bot{"GoogleOther", "Google", []string{".googlebot.com", ".google.com"}}},
	{"storebot-google", Bot{"Storebot-Google", "Google", []string{".googlebot.com", ".google.com"}}},
	{"adsbot-google", Bot{"AdsBot-Google", "Google", []string{".googlebot.com", ".google.com"}}},
	{"mediapartners-google", Bot{"Mediapartners-Google", "Google", []string{".googlebot.com", ".google.com"}}},
	{"googlebot", Bot{"Googlebot", "Google", []string{".googlebot.com", ".google.com"}}},
	{"bingbot", Bot{"Bingbot", "Microsoft", []string{".search.msn.com"}}},
	{"bingpreview", Bot{"BingPreview", "Microsoft", []string{".search.msn.com"}}},
	{"msnbot", Bot{"msnbot", "Microsoft", []string{".search.msn.com"}}},
	{"applebot", Bot{"Applebot", "Apple", []string{".applebot.apple.com"}}},
	{"yandex", Bot{"YandexBot", "Yandex", []string{".yandex.ru", ".yandex.net", ".yandex.com"}}},
	{"baiduspider", Bot{"Baiduspider", "Baidu", []string{".baidu.com", ".baidu.jp"}}},
	{"ahrefsbot", Bot{"AhrefsBot", "Ahrefs", []string{".ahrefs.com", ".ahrefs.net"}}},
	{"amazonbot", Bot{"Amazonbot", "Amazon", []string{".crawl.amazonbot.amazon"}}},
	{"petalbot", Bot{"PetalBot", "Huawei", []string{".petalsearch.com", ".aspiegel.com"}}},
	{"duckduckbot", Bot{"DuckDuckBot", "DuckDuckGo", nil}},
	{"gptbot", Bot{"GPTBot", "OpenAI", nil}},
	{"oai-searchbot", Bot{"OAI-SearchBot", "OpenAI", nil}},
	{"chatgpt-user", Bot{"ChatGPT-User", "OpenAI", nil}},
	{"claudebot", Bot{"ClaudeBot", "Anthropic", nil}},
	{"claude-user", Bot{"Claude-User", "Anthropic", nil}},
	{"claude-searchbot", Bot{"Claude-SearchBot", "Anthropic", nil}},
	{"perplexitybot", Bot{"PerplexityBot", "Perplexity", nil}},
	{"perplexity-user", Bot{"Perplexity-User", "Perplexity", nil}},
	{"bytespider", Bot{"Bytespider", "ByteDance", nil}},
	{"ccbot", Bot{"CCBot", "Common Crawl", nil}},
	{"meta-externalagent", Bot{"meta-externalagent", "Meta", nil}},
	{"facebookexternalhit", Bot{"facebookexternalhit", "Meta", nil}},
	{"semrushbot", Bot{"SemrushBot", "Semrush", nil}},
	{"mj12bot", Bot{"MJ12bot", "Majestic", nil}},
	{"dotbot", Bot{"DotBot", "Moz", nil}},
	{"twitterbot", Bot{"Twitterbot", "X", nil}},
	{"linkedinbot", Bot{"LinkedInBot", "LinkedIn", nil}},
	{"slackbot", Bot{"Slackbot", "Slack", nil}},
	{"discordbot", Bot{"Discordbot", "Discord", nil}},
	{"telegrambot", Bot{"TelegramBot", "Telegram", nil}},
	{"whatsapp", Bot{"WhatsApp", "Meta", nil}},
	{"uptimerobot", Bot{"UptimeRobot", "UptimeRobot", nil}},
	{"pingdom", Bot{"Pingdom", "SolarWinds", nil}},
	{"betteruptime", Bot{"BetterUptime", "Better Stack", nil}},
}

// genericBotTokens mark a self-declared bot we have no specific rule for.
var genericBotTokens = []string{"bot", "crawler", "spider", "crawl", "slurp", "fetcher", "preview"}

// IdentifyBot returns the crawler a user agent claims to be, or nil.
func IdentifyBot(ua string) *Bot {
	l := strings.ToLower(ua)
	for i := range knownBots {
		if strings.Contains(l, knownBots[i].token) {
			b := knownBots[i].bot

			return &b
		}
	}

	return nil
}

// attackToolTokens are UAs of offensive scanners: always VisitorScanner.
var attackToolTokens = []string{
	"sqlmap", "nikto", "nuclei", "masscan", "zgrab", "nmap", "dirbuster", "gobuster",
	"wpscan", "fuzz faster", "ffuf", "censysinspect", "expanse", "l9explore", "l9tcpid",
	"internet-measurement", "openvas", "acunetix", "netsparker", "jaeles",
}

// automationTokens are HTTP libraries and headless browsers.
var automationTokens = []string{
	"curl/", "wget/", "python-requests", "python-urllib", "python/", "aiohttp", "httpx",
	"go-http-client", "java/", "okhttp", "axios/", "node-fetch", "undici", "libwww-perl",
	"scrapy", "headlesschrome", "phantomjs", "puppeteer", "playwright", "selenium",
	"apache-httpclient", "ruby", "php/", "postmanruntime", "insomnia", "http.rb", "reqwest",
}

// probePaths are requests no Next.js app serves; asking for them is scanning.
var probePrefixes = []string{
	"/.env", "/.git", "/.svn", "/.hg", "/.aws", "/.ssh", "/.docker", "/.vscode", "/.idea",
	"/.ds_store", "/.htaccess", "/.htpasswd", "/wp-", "/wordpress", "/xmlrpc.php",
	"/phpmyadmin", "/pma", "/myadmin", "/cgi-bin", "/vendor/phpunit", "/actuator",
	"/server-status", "/boaform", "/hnap1", "/solr", "/console", "/manager/html",
	"/owa", "/ecp", "/autodiscover", "/remote/", "/.well-known/security.txt.bak",
	"/config.json", "/config.js", "/config.yml", "/docker-compose", "/backup", "/db.sql",
	"/dump.sql", "/database.sql", "/.circleci", "/telescope", "/_profiler", "/debug/",
	"/admin.php", "/setup.php", "/install.php", "/shell", "/cmd", "/eval-stdin.php",
}

var probeSuffixes = []string{".php", ".asp", ".aspx", ".jsp", ".cgi", ".bak", ".sql", ".old", ".swp"}

// IsProbePath reports whether a request path is a vulnerability probe.
func IsProbePath(path string) bool {
	l := strings.ToLower(path)
	for _, p := range probePrefixes {
		if strings.HasPrefix(l, p) {
			return true
		}
	}

	for _, s := range probeSuffixes {
		if strings.HasSuffix(l, s) {
			return true
		}
	}

	return strings.Contains(l, "../") || strings.Contains(l, "%2e%2e") || strings.Contains(l, "/etc/passwd")
}

// IsAsset reports whether a request is a page sub-resource a real browser
// fetches after the document: hashed chunks, images, RSC payloads, fonts.
func IsAsset(e Entry) bool {
	p := strings.ToLower(e.Path)
	if strings.HasPrefix(p, "/_next/") || strings.HasSuffix(p, ".rsc") || Header(e.ReqHeaders, "RSC") == "1" {
		return true
	}

	for _, ext := range []string{".js", ".css", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg", ".ico", ".woff", ".woff2", ".ttf", ".mp4", ".webm", ".json", ".webmanifest"} {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}

	return false
}

// UAKind is the first-pass, per-request reading of a user agent.
type UAKind int

const (
	UABrowser UAKind = iota
	UAKnownBot
	UAGenericBot
	UAAttackTool
	UAAutomation
	UAEmpty
	UAUnknown
)

// ClassifyUA reads a user agent string.
func ClassifyUA(ua string) (UAKind, *Bot) {
	if strings.TrimSpace(ua) == "" || ua == "-" {
		return UAEmpty, nil
	}

	l := strings.ToLower(ua)
	for _, t := range attackToolTokens {
		if strings.Contains(l, t) {
			return UAAttackTool, nil
		}
	}

	if b := IdentifyBot(ua); b != nil {
		return UAKnownBot, b
	}

	for _, t := range automationTokens {
		if strings.Contains(l, t) {
			return UAAutomation, nil
		}
	}
	// A browser-shaped UA that merely contains "bot" in a device name (e.g.
	// Android "CUBOT X30") is not a crawler; real crawlers announce
	// themselves with "compatible;" or a contact URL.
	browserShaped := strings.HasPrefix(ua, "Mozilla/") && !strings.Contains(l, "compatible;") && !strings.Contains(l, "http")
	if !browserShaped {
		for _, t := range genericBotTokens {
			if strings.Contains(l, t) {
				return UAGenericBot, &Bot{Name: genericBotName(ua), Operator: "unknown"}
			}
		}
	}

	if strings.HasPrefix(ua, "Mozilla/5.0") && (strings.Contains(ua, "AppleWebKit") || strings.Contains(ua, "Gecko/") || strings.Contains(ua, "Firefox/")) {
		return UABrowser, nil
	}

	return UAUnknown, nil
}

// genericBotName pulls "FooBot/1.2" out of a UA for display.
func genericBotName(ua string) string {
	for _, f := range strings.FieldsFunc(ua, func(r rune) bool { return r == ' ' || r == ';' || r == '(' || r == ')' || r == ',' }) {
		l := strings.ToLower(f)
		for _, t := range genericBotTokens {
			if strings.Contains(l, t) {
				if i := strings.IndexByte(f, '/'); i > 0 {
					return f[:i]
				}

				return f
			}
		}
	}

	return "other-bot"
}
