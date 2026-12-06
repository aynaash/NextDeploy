package caddy

import "strings"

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
// carries the real-client-IP settings.
const GlobalOptionsMarker = "client_ip_headers CF-Connecting-IP"

// GlobalOptions is the canonical global options block for /etc/caddy/Caddyfile.
//
// trusted_proxies + client_ip_headers make Caddy resolve the REAL visitor IP
// when a domain is proxied through Cloudflare (orange cloud). Without them
// client_ip is a Cloudflare edge address: country stats are wrong and the
// fail2ban jail bans Cloudflare itself, locking out real users. Only requests
// that actually arrive from a Cloudflare range may set the header, so a
// direct-to-origin client cannot spoof its IP.
func GlobalOptions() string {
	var builder strings.Builder

	builder.WriteString("{\n\torder coraza_waf first\n\tservers {\n\t\ttrusted_proxies static")

	for _, cidr := range CloudflareProxyRanges() {
		builder.WriteString(" ")
		builder.WriteString(cidr)
	}

	builder.WriteString("\n\t\t" + GlobalOptionsMarker + " X-Forwarded-For\n\t}\n}\n")

	return builder.String()
}

// UpgradeGlobalOptions rewrites the legacy NextDeploy global block
// ("{\n\torder coraza_waf first\n}") to GlobalOptions(). Content that already
// has the marker, or a hand-edited global block it doesn't recognize, is
// returned unchanged with ok=false so an operator's customisation is never
// clobbered.
func UpgradeGlobalOptions(content string) (string, bool) {
	if strings.Contains(content, GlobalOptionsMarker) {
		return content, false
	}

	const legacy = "{\n\torder coraza_waf first\n}\n"
	if !strings.Contains(content, legacy) {
		return content, false
	}

	return strings.Replace(content, legacy, GlobalOptions(), 1), true
}
