package caddy

import (
	"regexp"
	"strings"
)

// CloudflareProxyRanges returns Cloudflare's published edge ranges
// (https://www.cloudflare.com/ips/). They change rarely; when they do, update
// this list and re-ship — EnsureMainCaddyfile rewrites the global block.
//
// The list decides which peers may set CF-Connecting-IP, so every call builds
// a fresh slice: a caller that appends to or overwrites its copy cannot widen
// the trusted set for anyone else.
func CloudflareProxyRanges() []string {
	return []string{
		"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
		"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
		"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
		"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
		"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
		"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
	}
}

// GlobalOptionsMarker identifies a main Caddyfile whose global block already
// carries the real-client-IP settings. Both generated blocks contain it (the
// untrusted one as a comment), so prepare's seeded check holds either way.
const GlobalOptionsMarker = "client_ip_headers CF-Connecting-IP"

// legacyGlobal is the global block written before v1.3.0.
const legacyGlobal = "{\n\torder coraza_waf first\n}\n"

// v130Global matches the block v1.3.0 wrote, whatever range list it carried.
// It trusted X-Forwarded-For from any Cloudflare address, and anyone can run
// a Cloudflare Worker that sets that header to any IP.
var v130GlobalRe = regexp.MustCompile(`\{\n\torder coraza_waf first\n\tservers \{\n` +
	`\t\ttrusted_proxies static [0-9a-fA-F:./ ]+\n\t\tclient_ip_headers CF-Connecting-IP X-Forwarded-For\n\t\}\n\}\n`)

// ClientIPSource says where Caddy takes the visitor IP from.
type ClientIPSource int

const (
	// ClientIPDirect trusts no proxy: client_ip is the connecting address.
	ClientIPDirect ClientIPSource = iota
	// ClientIPCloudflare trusts CF-Connecting-IP on requests from
	// Cloudflare's ranges (app.behind_cloudflare).
	ClientIPCloudflare
	// ClientIPProxies trusts the right-most untrusted X-Forwarded-For entry
	// on requests from ingress.trusted_proxies (ingress.type: external), or
	// the PROXY protocol header from them with ingress.proxy_protocol.
	ClientIPProxies
)

// ClientIP is where Caddy takes the visitor IP from: the source, plus the
// load balancer's CIDRs and its PROXY protocol for ClientIPProxies.
type ClientIP struct {
	Source ClientIPSource
	// Proxies are the trusted load balancer CIDRs (ClientIPProxies only).
	Proxies []string
	// ProxyProtocol reads the visitor IP from the PROXY protocol header the
	// load balancer sends, instead of X-Forwarded-For (ClientIPProxies only).
	ProxyProtocol bool
}

// proxiesComment is the second line of the ClientIPProxies block. It keeps
// GlobalOptionsMarker in the file (prepare's seeded check looks for it) and
// lets proxiesGlobalRe find the block again whatever proxies it lists.
const proxiesComment = "# " + GlobalOptionsMarker + "  (off: ingress.type external, the visitor IP comes from " +
	"ingress.trusted_proxies)"

// proxyProtocolTimeout bounds how long Caddy waits for a PROXY header.
const proxyProtocolTimeout = "5s"

// proxiesGlobalRe matches a ClientIPProxies block with any proxy list.
var proxiesGlobalRe = regexp.MustCompile(`\{\n\torder coraza_waf first\n\t` + regexp.QuoteMeta(proxiesComment) +
	`\n\tservers \{\n(?:\t\t[^\n]*\n)+?\t\}\n\}\n`)

// GlobalOptions is the global options block for /etc/caddy/Caddyfile on a
// server with no app behind Cloudflare: no proxy is trusted, so client_ip is
// the connecting address.
func GlobalOptions() string {
	return GlobalOptionsFor(ClientIPDirect)
}

// GlobalOptionsFor is the canonical global options block. With
// ClientIPCloudflare (app.behind_cloudflare in nextdeploy.yml), Caddy takes the
// visitor IP from CF-Connecting-IP on requests that arrive from a Cloudflare
// range — without it, client_ip behind the orange cloud is a Cloudflare edge,
// country stats are wrong and fail2ban bans Cloudflare itself. Cloudflare
// overwrites CF-Connecting-IP on every request, Worker subrequests included,
// so it cannot be spoofed; X-Forwarded-For is never trusted.
func GlobalOptionsFor(source ClientIPSource) string {
	return GlobalOptionsForClientIP(ClientIP{Source: source, Proxies: nil, ProxyProtocol: false})
}

// GlobalOptionsForClientIP is GlobalOptionsFor with the proxies of
// ClientIPProxies. ClientIPProxies without proxies trusts nothing: the
// direct block.
func GlobalOptionsForClientIP(clientIP ClientIP) string {
	if clientIP.Source == ClientIPProxies && len(clientIP.Proxies) > 0 {
		return proxiesGlobalOptions(clientIP)
	}

	if clientIP.Source != ClientIPCloudflare {
		return "{\n\torder coraza_waf first\n\t# " + GlobalOptionsMarker +
			"  (off: set app.behind_cloudflare: true when the domain is proxied by Cloudflare)\n}\n"
	}

	var builder strings.Builder

	builder.WriteString("{\n\torder coraza_waf first\n\tservers {\n\t\ttrusted_proxies static")

	for _, cidr := range CloudflareProxyRanges() {
		builder.WriteString(" ")
		builder.WriteString(cidr)
	}

	builder.WriteString("\n\t\t" + GlobalOptionsMarker + "\n\t}\n}\n")

	return builder.String()
}

// proxiesGlobalOptions is the block for a provider load balancer. Caddy
// takes the right-most X-Forwarded-For entry that is not a trusted proxy
// (trusted_proxies_strict): the load balancer appends the address it saw, so
// whatever a visitor put in the header themselves is to the left of it and
// ignored. With the PROXY protocol the load balancer's header replaces the
// connection's address instead, and only connections from the proxies may
// send one; from anywhere else it is ignored.
func proxiesGlobalOptions(clientIP ClientIP) string {
	proxies := strings.Join(clientIP.Proxies, " ")

	var builder strings.Builder

	builder.WriteString("{\n\torder coraza_waf first\n\t" + proxiesComment + "\n\tservers {\n")

	if clientIP.ProxyProtocol {
		builder.WriteString("\t\tlistener_wrappers {\n\t\t\tproxy_protocol {\n\t\t\t\ttimeout " + proxyProtocolTimeout +
			"\n\t\t\t\tallow " + proxies + "\n\t\t\t}\n\t\t\ttls\n\t\t}\n")
	} else {
		builder.WriteString("\t\ttrusted_proxies static " + proxies +
			"\n\t\ttrusted_proxies_strict\n\t\tclient_ip_headers X-Forwarded-For\n")
	}

	builder.WriteString("\t}\n}\n")

	return builder.String()
}

// UpgradeGlobalOptions rewrites an outdated NextDeploy global block without
// changing whether Cloudflare is trusted: the pre-1.3.0 block becomes the
// untrusted one, and the v1.3.0 block keeps its Cloudflare trust but loses
// X-Forwarded-For. Anything else (a current block, or a hand-edited one) is
// returned unchanged with ok=false so an operator's customisation is never
// clobbered.
func UpgradeGlobalOptions(content string) (string, bool) {
	if loc := v130GlobalRe.FindStringIndex(content); loc != nil {
		return content[:loc[0]] + GlobalOptionsFor(ClientIPCloudflare) + content[loc[1]:], true
	}

	if strings.Contains(content, GlobalOptionsMarker) || !strings.Contains(content, legacyGlobal) {
		return content, false
	}

	return strings.Replace(content, legacyGlobal, GlobalOptionsFor(ClientIPDirect), 1), true
}

// ConvergeGlobalOptions rewrites any NextDeploy-generated global block
// (pre-1.3.0, v1.3.0, or either current one) to GlobalOptionsFor(source),
// so turning app.behind_cloudflare on or off takes effect on the next ship.
// A hand-edited block is left alone (changed=false).
func ConvergeGlobalOptions(content string, source ClientIPSource) (string, bool) {
	return ConvergeClientIP(content, ClientIP{Source: source, Proxies: nil, ProxyProtocol: false})
}

// ConvergeClientIP is ConvergeGlobalOptions for any ClientIP, so switching
// ingress.type to or from external, or changing its proxies, takes effect
// on the next ship too.
func ConvergeClientIP(content string, clientIP ClientIP) (string, bool) {
	want := GlobalOptionsForClientIP(clientIP)

	for _, known := range []string{GlobalOptionsFor(ClientIPDirect), GlobalOptionsFor(ClientIPCloudflare), legacyGlobal} {
		if known == want {
			continue
		}

		if before, after, found := strings.Cut(content, known); found {
			return before + want + after, true
		}
	}

	for _, pattern := range []*regexp.Regexp{v130GlobalRe, proxiesGlobalRe} {
		if loc := pattern.FindStringIndex(content); loc != nil {
			out := content[:loc[0]] + want + content[loc[1]:]

			return out, out != content
		}
	}

	return content, false
}
