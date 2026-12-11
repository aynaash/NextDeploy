package prepare

import (
	"io"
	"net"
	"slices"
	"strings"
)

// The firewall is host-wide but app.behind_cloudflare is per app, so locking
// a host to Cloudflare silently cuts off every site on it whose DNS record is
// not proxied. Run prints the hostnames that must be orange-clouded instead
// of leaving the operator to find out from an outage.

// catFragments prints every app's Caddy site fragment; none is not an error.
const catFragments = "cat " + CaddyFragmentDir + "/*.caddy 2>/dev/null || true"

// cloudflareNotice is what Run prints after locking a host to Cloudflare.
func cloudflareNotice(hostnames []string) string {
	var notice strings.Builder

	notice.WriteString("\n  80/443 now accept only Cloudflare. Every hostname served here must be proxied\n" +
		"  in Cloudflare DNS (orange cloud), or it stops answering:\n")

	if len(hostnames) == 0 {
		notice.WriteString("    (no sites on this host yet: proxy the domain of each app you ship here)\n")
	}

	for _, hostname := range hostnames {
		notice.WriteString("    - " + hostname + "\n")
	}

	return notice.String()
}

// ipv6OpenNotice is what Run prints after a lockdown that ufw applied to
// IPv4 only.
const ipv6OpenNotice = "\n  WARNING: the lockdown covers IPv4 only. ufw does not manage IPv6 here (IPV6=no in\n" +
	"  " + ufwDefaultsPath + "), and this host has a public IPv6 address: anyone can reach 80/443 over IPv6.\n" +
	"  Set IPV6=yes in " + ufwDefaultsPath + ", run `ufw reload`, then run prepare again.\n"

// ufwLeavesIPv6Open reports whether a ufw lockdown misses IPv6: ufw does
// not manage it, and the host has a global IPv6 address. firewalld filters
// both families. A host whose addresses can't be read is not flagged.
func ufwLeavesIPv6Open(host Host) bool {
	if DetectPackageManager(host) != PkgApt || ufwIPv6Enabled(host) {
		return false
	}

	out, err := host.Run("ip", "-6", "addr", "show", "scope", "global")

	return err == nil && strings.Contains(out, "inet6 ")
}

// proxiesNotice is what Run prints after locking a host to a provider load
// balancer (ingress.type: external).
func proxiesNotice(proxies []string) string {
	return "\n  80/443 now accept only the load balancer (" + strings.Join(proxies, " ") + ").\n" +
		"  Point DNS at the load balancer, not at this server: direct visitors are refused.\n" +
		"  fail2ban bans visitors in Caddy and never bans these addresses.\n"
}

// printCloudflareNotice lists the hostnames of every Caddy site on the host.
func printCloudflareNotice(host Host, out io.Writer) {
	fragments, err := host.RunShell(catFragments)
	if err != nil {
		fragments = ""
	}

	live := newProgress(out)
	live.print(cloudflareNotice(siteHostnames(fragments)))
}

// siteHostnames reads the site addresses of Caddy fragments: the top-level
// lines that open a block, as shared/caddy writes them ("a.com, www.a.com {").
// Snippets, named routes, ports and local addresses are skipped.
func siteHostnames(fragments string) []string {
	var hostnames []string

	for line := range strings.SplitSeq(fragments, "\n") {
		head, isSite := siteAddressLine(line)
		if !isSite {
			continue
		}

		for address := range strings.FieldsSeq(strings.ReplaceAll(head, ",", " ")) {
			if hostname := siteHostname(address); hostname != "" && !slices.Contains(hostnames, hostname) {
				hostnames = append(hostnames, hostname)
			}
		}
	}

	slices.Sort(hostnames)

	return hostnames
}

// siteAddressLine returns the addresses of a line that opens a site block,
// and false for anything else: indented lines, snippets, named routes.
func siteAddressLine(line string) (head string, isSite bool) {
	head, opens := strings.CutSuffix(strings.TrimRight(line, " \t\r"), "{")
	if !opens || head == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") ||
		strings.HasPrefix(head, "(") || strings.HasPrefix(head, "&(") {
		return "", false
	}

	return head, true
}

// siteHostname is the DNS name in a Caddy site address, or "" for one that
// has none (":80", "localhost", an IP).
func siteHostname(address string) string {
	hostname := strings.TrimPrefix(strings.TrimPrefix(address, "https://"), "http://")
	hostname, _, _ = strings.Cut(hostname, "/")

	host, _, err := net.SplitHostPort(hostname)
	if err == nil {
		hostname = host
	}

	if hostname == "" || hostname == "localhost" || net.ParseIP(hostname) != nil || !strings.Contains(hostname, ".") {
		return ""
	}

	return hostname
}
