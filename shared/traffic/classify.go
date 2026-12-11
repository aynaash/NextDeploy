package traffic

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

// cloudflarePrefixes is caddy.CloudflareProxyRanges() parsed once. ViaCloudflare
// runs several times per log line, so re-parsing the CIDRs on every call
// would put ~20 ParsePrefix calls on the hot path of a multi-million-line scan.
//
//nolint:gochecknoglobals // read-only cache of parsed constant data, built once at init.
var cloudflarePrefixes = parsePrefixes(caddy.CloudflareProxyRanges())

// parsePrefixes parses CIDR strings, skipping any that are malformed.
func parsePrefixes(cidrs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))

	for _, cidr := range cidrs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			continue
		}

		out = append(out, prefix)
	}

	return out
}

// isCloudflareEdge reports whether addr is inside a Cloudflare edge range.
func isCloudflareEdge(addr netip.Addr) bool {
	for _, prefix := range cloudflarePrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}

	return false
}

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

// Attribution headers the Go sidecar stamps on every response it touches.
const (
	headerSidecar  = "X-NextDeploy-Sidecar"
	headerHandler  = "X-NextDeploy-Handler"
	headerCache    = "X-NextDeploy-Cache"
	headerFallback = "X-NextDeploy-Fallback"
	headerPowered  = "X-Powered-By"
	handlerNode    = "node"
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
func ClassifyServed(entry *Entry) Served {
	headers := entry.ResHeaders
	served := Served{
		Layer:    "",
		Handler:  Header(headers, headerHandler),
		Cache:    Header(headers, headerCache),
		Fallback: Header(headers, headerFallback),
	}

	if layer, ok := sidecarLayer(served.Handler, headers); ok {
		served.Layer = layer
	} else {
		served.Layer = edgeLayer(entry)
	}

	return served
}

// sidecarLayer attributes a response the Go sidecar touched; ok=false when
// the sidecar never saw it.
func sidecarLayer(handler string, headers map[string][]string) (Layer, bool) {
	switch {
	case strings.HasPrefix(handler, "go-"):
		return LayerSidecar, true
	case handler == handlerNode:
		return LayerNode, true
	case Header(headers, headerSidecar) != "":
		// Sidecar touched it but set no handler (shouldn't happen) — the
		// response still came through Node or the sidecar; call it sidecar.
		return LayerSidecar, true
	default:
		return "", false
	}
}

// edgeLayer attributes a response the sidecar never saw from path and status.
func edgeLayer(entry *Entry) Layer {
	headers := entry.ResHeaders

	switch {
	case strings.HasPrefix(entry.Path, "/_next/static/"):
		return LayerCaddyStatic
	case entry.Status == http.StatusForbidden && Header(headers, headerPowered) == "":
		return LayerBlocked
	case isGatewayError(entry.Status):
		return LayerCaddyError
	case looksLikeNext(headers):
		return LayerNodeDirect
	case Header(headers, "Etag") != "" || Header(headers, "Last-Modified") != "":
		return LayerCaddyStatic // public/ file via file_server.
	default:
		return LayerOther
	}
}

func isGatewayError(status int) bool {
	return status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}

func looksLikeNext(headers map[string][]string) bool {
	if strings.Contains(Header(headers, headerPowered), "Next.js") {
		return true
	}

	if strings.Contains(Header(headers, "Vary"), "RSC") {
		return true
	}

	for k := range headers {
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

// AllVisitors returns every visitor class in display order.
func AllVisitors() []Visitor {
	return []Visitor{
		VisitorHuman, VisitorVerifiedBot, VisitorDeclaredBot,
		VisitorFakeBot, VisitorScanner, VisitorAutomation,
	}
}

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

func rule(token, name, operator string, rdnsSuffixes ...string) botRule {
	return botRule{token: token, bot: Bot{Name: name, Operator: operator, RDNSSuffixes: rdnsSuffixes}}
}

// Operators and names that appear more than once in the rule table.
const (
	opGoogle        = "Google"
	opMicrosoft     = "Microsoft"
	opOpenAI        = "OpenAI"
	opAnthropic     = "Anthropic"
	opPerplexity    = "Perplexity"
	opMeta          = "Meta"
	botMSN          = "msnbot"
	botMetaExternal = "meta-externalagent"
	botFacebook     = "facebookexternalhit"
	botUptimeRobot  = "UptimeRobot"
	rdnsGooglebot   = ".googlebot.com"
	rdnsGoogle      = ".google.com"
	rdnsMSN         = ".search.msn.com"
)

// knownBots is checked in order; put more specific tokens first.
func knownBots() []botRule {
	return []botRule{
		rule("google-inspectiontool", "Google-InspectionTool", opGoogle, rdnsGooglebot, rdnsGoogle),
		rule("googleother", "GoogleOther", opGoogle, rdnsGooglebot, rdnsGoogle),
		rule("storebot-google", "Storebot-Google", opGoogle, rdnsGooglebot, rdnsGoogle),
		rule("adsbot-google", "AdsBot-Google", opGoogle, rdnsGooglebot, rdnsGoogle),
		rule("mediapartners-google", "Mediapartners-Google", opGoogle, rdnsGooglebot, rdnsGoogle),
		rule("googlebot", "Googlebot", opGoogle, rdnsGooglebot, rdnsGoogle),
		rule("bingbot", "Bingbot", opMicrosoft, rdnsMSN),
		rule("bingpreview", "BingPreview", opMicrosoft, rdnsMSN),
		rule(botMSN, botMSN, opMicrosoft, rdnsMSN),
		rule("applebot", "Applebot", "Apple", ".applebot.apple.com"),
		rule("yandex", "YandexBot", "Yandex", ".yandex.ru", ".yandex.net", ".yandex.com"),
		rule("baiduspider", "Baiduspider", "Baidu", ".baidu.com", ".baidu.jp"),
		rule("ahrefsbot", "AhrefsBot", "Ahrefs", ".ahrefs.com", ".ahrefs.net"),
		rule("amazonbot", "Amazonbot", "Amazon", ".crawl.amazonbot.amazon"),
		rule("petalbot", "PetalBot", "Huawei", ".petalsearch.com", ".aspiegel.com"),
		rule("duckduckbot", "DuckDuckBot", "DuckDuckGo"),
		rule("gptbot", "GPTBot", opOpenAI),
		rule("oai-searchbot", "OAI-SearchBot", opOpenAI),
		rule("chatgpt-user", "ChatGPT-User", opOpenAI),
		rule("claudebot", "ClaudeBot", opAnthropic),
		rule("claude-user", "Claude-User", opAnthropic),
		rule("claude-searchbot", "Claude-SearchBot", opAnthropic),
		rule("perplexitybot", "PerplexityBot", opPerplexity),
		rule("perplexity-user", "Perplexity-User", opPerplexity),
		rule("bytespider", "Bytespider", "ByteDance"),
		rule("ccbot", "CCBot", "Common Crawl"),
		rule(botMetaExternal, botMetaExternal, opMeta),
		rule(botFacebook, botFacebook, opMeta),
		rule("semrushbot", "SemrushBot", "Semrush"),
		rule("mj12bot", "MJ12bot", "Majestic"),
		rule("dotbot", "DotBot", "Moz"),
		rule("twitterbot", "Twitterbot", "X"),
		rule("linkedinbot", "LinkedInBot", "LinkedIn"),
		rule("slackbot", "Slackbot", "Slack"),
		rule("discordbot", "Discordbot", "Discord"),
		rule("telegrambot", "TelegramBot", "Telegram"),
		rule("whatsapp", "WhatsApp", opMeta),
		rule("uptimerobot", botUptimeRobot, botUptimeRobot),
		rule("pingdom", "Pingdom", "SolarWinds"),
		rule("betteruptime", "BetterUptime", "Better Stack"),
	}
}

// genericBotTokens mark a self-declared bot we have no specific rule for.
func genericBotTokens() []string {
	return []string{"bot", "crawler", "spider", "crawl", "slurp", "fetcher", "preview"}
}

// IdentifyBot returns the crawler a user agent claims to be, or nil.
func IdentifyBot(ua string) *Bot {
	lower := strings.ToLower(ua)

	for _, known := range knownBots() {
		if strings.Contains(lower, known.token) {
			bot := known.bot

			return &bot
		}
	}

	return nil
}

// attackToolTokens are UAs of offensive scanners: always VisitorScanner.
func attackToolTokens() []string {
	return []string{
		"sqlmap", "nikto", "nuclei", "masscan", "zgrab", "nmap", "dirbuster", "gobuster",
		"wpscan", "fuzz faster", "ffuf", "censysinspect", "expanse", "l9explore", "l9tcpid",
		"internet-measurement", "openvas", "acunetix", "netsparker", "jaeles",
	}
}

// automationTokens are HTTP libraries and headless browsers.
func automationTokens() []string {
	return []string{
		"curl/", "wget/", "python-requests", "python-urllib", "python/", "aiohttp", "httpx",
		"go-http-client", "java/", "okhttp", "axios/", "node-fetch", "undici", "libwww-perl",
		"scrapy", "headlesschrome", "phantomjs", "puppeteer", "playwright", "selenium",
		"apache-httpclient", "ruby", "php/", "postmanruntime", "insomnia", "http.rb", "reqwest",
	}
}

// probePrefixes are requests no Next.js app serves; asking for them is scanning.
func probePrefixes() []string {
	return []string{
		"/.env", "/.git", "/.svn", "/.hg", "/.aws", "/.ssh", "/.docker", "/.vscode", "/.idea",
		"/.ds_store", "/.htaccess", "/.htpasswd", "/wp-", "/wordpress", "/xmlrpc.php",
		"/phpmyadmin", "/pma", "/myadmin", "/cgi-bin", "/vendor/phpunit", "/actuator",
		"/server-status", "/boaform", "/hnap1", "/solr", "/console", "/manager/html",
		"/owa", "/ecp", "/autodiscover", "/remote/", "/.well-known/security.txt.bak",
		"/config.json", "/config.js", "/config.yml", "/docker-compose", "/backup", "/db.sql",
		"/dump.sql", "/database.sql", "/.circleci", "/telescope", "/_profiler", "/debug/",
		"/admin.php", "/setup.php", "/install.php", "/shell", "/cmd", "/eval-stdin.php",
	}
}

func probeSuffixes() []string {
	return []string{".php", ".asp", ".aspx", ".jsp", ".cgi", ".bak", ".sql", ".old", ".swp"}
}

// traversalTokens anywhere in a path mean directory traversal or file theft.
func traversalTokens() []string {
	return []string{"../", "%2e%2e", "/etc/passwd"}
}

// assetSuffixes are file types a browser fetches after the document.
func assetSuffixes() []string {
	return []string{
		".js", ".css", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg", ".ico",
		".woff", ".woff2", ".ttf", ".mp4", ".webm", ".json", ".webmanifest",
	}
}

// IsProbePath reports whether a request path is a vulnerability probe.
func IsProbePath(path string) bool {
	lower := strings.ToLower(path)

	return hasAnyPrefix(lower, probePrefixes()) ||
		hasAnySuffix(lower, probeSuffixes()) ||
		containsAny(lower, traversalTokens())
}

// IsStrongProbePath reports whether a request path is one only a scanner
// asks for: a probe prefix (/.env, /wp-admin, …) or a traversal token. A path
// that only ends in a probe suffix (.php, .bak, …) is not: old sites served
// such URLs, and links to them outlive the site.
func IsStrongProbePath(path string) bool {
	lower := strings.ToLower(path)

	return hasAnyPrefix(lower, probePrefixes()) || containsAny(lower, traversalTokens())
}

// IsAsset reports whether a request is a page sub-resource a real browser
// fetches after the document: hashed chunks, images, RSC payloads, fonts.
func IsAsset(entry *Entry) bool {
	lower := strings.ToLower(entry.Path)
	if strings.HasPrefix(lower, "/_next/") || strings.HasSuffix(lower, ".rsc") || Header(entry.ReqHeaders, "RSC") == "1" {
		return true
	}

	return hasAnySuffix(lower, assetSuffixes())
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
func ClassifyUA(userAgent string) (UAKind, *Bot) {
	if strings.TrimSpace(userAgent) == "" || userAgent == "-" {
		return UAEmpty, nil
	}

	lower := strings.ToLower(userAgent)
	if containsAny(lower, attackToolTokens()) {
		return UAAttackTool, nil
	}

	if bot := IdentifyBot(userAgent); bot != nil {
		return UAKnownBot, bot
	}

	if containsAny(lower, automationTokens()) {
		return UAAutomation, nil
	}

	if !isBrowserShaped(userAgent, lower) && containsAny(lower, genericBotTokens()) {
		return UAGenericBot, &Bot{Name: genericBotName(userAgent), Operator: "unknown", RDNSSuffixes: nil}
	}

	if looksLikeBrowser(userAgent) {
		return UABrowser, nil
	}

	return UAUnknown, nil
}

// isBrowserShaped: a browser-shaped UA that merely contains "bot" in a device
// name (e.g. Android "CUBOT X30") is not a crawler; real crawlers announce
// themselves with "compatible;" or a contact URL.
func isBrowserShaped(userAgent, lower string) bool {
	return strings.HasPrefix(userAgent, "Mozilla/") &&
		!strings.Contains(lower, "compatible;") &&
		!strings.Contains(lower, "http")
}

// looksLikeBrowser reports whether ua is a modern browser engine's UA.
func looksLikeBrowser(ua string) bool {
	if !strings.HasPrefix(ua, "Mozilla/5.0") {
		return false
	}

	return strings.Contains(ua, "AppleWebKit") || strings.Contains(ua, "Gecko/") || strings.Contains(ua, "Firefox/")
}

func isUASeparator(r rune) bool {
	return r == ' ' || r == ';' || r == '(' || r == ')' || r == ','
}

// genericBotName pulls "FooBot/1.2" out of a UA for display.
func genericBotName(ua string) string {
	tokens := genericBotTokens()

	for _, field := range strings.FieldsFunc(ua, isUASeparator) {
		if !containsAny(strings.ToLower(field), tokens) {
			continue
		}

		if slash := strings.IndexByte(field, '/'); slash > 0 {
			return field[:slash]
		}

		return field
	}

	return "other-bot"
}

func containsAny(text string, tokens []string) bool {
	for _, token := range tokens {
		if strings.Contains(text, token) {
			return true
		}
	}

	return false
}

func hasAnyPrefix(text string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}

	return false
}
