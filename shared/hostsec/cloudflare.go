package hostsec

import (
	"slices"
	"strconv"
	"strings"
)

// ── Origin behind Cloudflare ─────────────────────────────────────────────────.
//
// With app.behind_cloudflare, Caddy trusts CF-Connecting-IP and prepare lets
// only Cloudflare's ranges reach 80 and 443. If the firewall still admits
// 80/443 from anywhere, anyone who finds the origin IP skips Cloudflare's WAF
// and DDoS protection. The check reads the shipped Caddyfile, so it needs no
// flag and works from cron.

const (
	// mainCaddyfile is where the daemon writes the global block.
	mainCaddyfile = "/etc/caddy/Caddyfile"
	// cloudflareTrustLine is the global option the daemon writes only when an
	// app on the host has app.behind_cloudflare (it is commented out
	// otherwise).
	cloudflareTrustLine = "client_ip_headers CF-Connecting-IP"

	// firewallUFW and firewallFirewalld are what firewallActive reports.
	firewallUFW       = "ufw"
	firewallFirewalld = "firewalld"

	ufwAllow    = "ALLOW"
	ufwAnywhere = "Anywhere"
	ufwIn       = "IN"

	fixCloudflareOrigin = "run `nextdeploy prepare` with app.behind_cloudflare: true " +
		"(it allows 80/443 from Cloudflare's ranges only), and remove any hand-added rule opening them"
)

// behindCloudflare reports whether the host's Caddy trusts Cloudflare, which
// the daemon turns on only for app.behind_cloudflare.
func behindCloudflare(sys System) bool {
	data, err := sys.read(mainCaddyfile)
	if err != nil {
		return false
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), cloudflareTrustLine) {
			return true
		}
	}

	return false
}

// checkCloudflareOrigin flags a host behind Cloudflare whose firewall admits
// 80 or 443 from anywhere. It says nothing when the host is not behind
// Cloudflare or no firewall it can read is active.
func checkCloudflareOrigin(sys System, active string) []Finding {
	if !behindCloudflare(sys) {
		return nil
	}

	var open []string

	switch active {
	case firewallUFW:
		out, err := sys.run("ufw", "status")
		if err == nil {
			open = ufwWorldOpenWeb(out)
		}
	case firewallFirewalld:
		open = firewalldWorldOpenWeb(sys)
	default:
		return nil
	}

	if len(open) == 0 {
		return []Finding{passed(chkFirewall, "Behind Cloudflare: 80/443 are not open to everyone")}
	}

	return []Finding{{
		Severity: High, Check: chkFirewall,
		Title: "Behind Cloudflare, but 80/443 are open to everyone — " +
			"anyone with the origin IP bypasses Cloudflare's WAF and DDoS protection",
		Detail: open,
		Fix:    fixCloudflareOrigin,
	}}
}

// ufwWorldOpenWeb returns the `ufw status` rules that allow 80 or 443 from
// anywhere. Rules naming an application profile are not resolved to ports.
func ufwWorldOpenWeb(status string) []string {
	var open []string

	for line := range strings.SplitSeq(status, "\n") {
		rule, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(rule)

		at := slices.Index(fields, ufwAllow)
		if at < 1 {
			continue
		}

		from := slices.DeleteFunc(slices.Clone(fields[at+1:]), func(f string) bool { return f == ufwIn })
		if len(from) == 0 || from[0] != ufwAnywhere {
			continue
		}

		if coversWebPort(fields[0]) {
			open = append(open, strings.TrimSpace(rule))
		}
	}

	return open
}

// coversWebPort reports whether a ufw "To" column such as 80/tcp, 80,443/tcp,
// 443 or 1:1000/udp includes 80 or 443.
func coversWebPort(to string) bool {
	ports, _, _ := strings.Cut(to, "/")

	for part := range strings.SplitSeq(ports, ",") {
		low, high, isRange := strings.Cut(part, ":")
		if !isRange {
			high = low
		}

		from, errLow := strconv.Atoi(low)
		upTo, errHigh := strconv.Atoi(high)

		if errLow != nil || errHigh != nil {
			continue
		}

		for _, web := range []int{80, 443} {
			if from <= web && web <= upTo {
				return true
			}
		}
	}

	return false
}

// firewalldWorldOpenWeb returns the services and ports of firewalld's
// default zone that admit 80 or 443 from anywhere.
func firewalldWorldOpenWeb(sys System) []string {
	var open []string

	services, err := sys.run("firewall-cmd", "--list-services")
	if err == nil {
		for svc := range strings.FieldsSeq(services) {
			if svc == "http" || svc == "https" {
				open = append(open, "service "+svc)
			}
		}
	}

	ports, err := sys.run("firewall-cmd", "--list-ports")
	if err == nil {
		for port := range strings.FieldsSeq(ports) {
			if coversWebPort(strings.ReplaceAll(port, "-", ":")) {
				open = append(open, "port "+port)
			}
		}
	}

	return open
}
