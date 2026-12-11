package prepare

import (
	"slices"
	"strings"
)

// webPolicy is a resolved WebAccess: the mode, and for WebAccessProxies the
// load balancer's CIDRs (ingress.trusted_proxies).
type webPolicy struct {
	access  WebAccess
	proxies []string
}

// webPolicyOf is opts' WebAccess and TrustedProxies as a webPolicy.
func webPolicyOf(opts Options) webPolicy {
	if opts.WebAccess != WebAccessProxies {
		return webPolicy{access: opts.WebAccess, proxies: nil}
	}

	return webPolicy{access: opts.WebAccess, proxies: slices.Clone(opts.TrustedProxies)}
}

// bansInCaddy reports whether fail2ban bans by client_ip in Caddy: behind a
// proxy every packet comes from the proxy, so a firewall ban on the visitor's
// address never matches.
func (web webPolicy) bansInCaddy() bool {
	return web.access == WebAccessCloudflare || web.access == WebAccessProxies
}

// resolveWebPolicy turns WebAccessKeep into the mode the host is in now
// (see detectWebPolicy), so a CLI from before --behind-cloudflare cannot
// reopen a locked host. Any other mode is returned as asked.
func resolveWebPolicy(host Host, manager PackageManager, want webPolicy) webPolicy {
	if want.access != WebAccessKeep {
		return want
	}

	return detectWebPolicy(host, manager)
}

// detectWebPolicy reads the mode the last prepare left: a fail2ban jail
// that bans through Caddy (with the load balancer in ignoreip for
// WebAccessProxies), or allowlist rules in the firewall. A fresh host is
// WebAccessAnywhere.
func detectWebPolicy(host Host, manager PackageManager) webPolicy {
	jail, err := host.ReadFile(jailCaddyPath)
	if err == nil && strings.Contains(string(jail), caddyBanAction) {
		if proxies := jailIgnoredProxies(string(jail)); len(proxies) > 0 {
			return webPolicy{access: WebAccessProxies, proxies: proxies}
		}

		return webPolicy{access: WebAccessCloudflare, proxies: nil}
	}

	switch manager {
	case PkgApt:
		return ufwWebPolicy(host)
	case PkgDnf, PkgYum:
		return firewalldWebPolicy(host)
	case PkgUnknown:
		// No firewall prepare manages: the jail alone said.
		return webPolicy{access: WebAccessAnywhere, proxies: nil}
	}

	return webPolicy{access: WebAccessAnywhere, proxies: nil}
}

// ufwWebPolicy reads the mode from the web rules prepare added to ufw.
func ufwWebPolicy(host Host) webPolicy {
	added, err := ufwAddedRules(host)
	if err != nil {
		return webPolicy{access: WebAccessAnywhere, proxies: nil}
	}

	var proxies []string

	for _, rule := range managedUFWWebRules(added) {
		switch rule.comment {
		case ufwCommentCFWeb, ufwCommentCFHTTP3:
			return webPolicy{access: WebAccessCloudflare, proxies: nil}
		case ufwCommentLBWeb:
			if !slices.Contains(proxies, rule.from) {
				proxies = append(proxies, rule.from)
			}
		default:
		}
	}

	if len(proxies) > 0 {
		return webPolicy{access: WebAccessProxies, proxies: proxies}
	}

	return webPolicy{access: WebAccessAnywhere, proxies: nil}
}

// firewalldWebPolicy reads the mode from the ipsets prepare created.
func firewalldWebPolicy(host Host) webPolicy {
	ipsets, err := host.RunShell(firewalldPermanentIPSets)
	if err != nil {
		return webPolicy{access: WebAccessAnywhere, proxies: nil}
	}

	names := strings.Fields(ipsets)
	if slices.Contains(names, firewalldIPSet4) {
		return webPolicy{access: WebAccessCloudflare, proxies: nil}
	}

	var proxies []string

	for _, name := range []string{firewalldLBSet4, firewalldLBSet6} {
		if !slices.Contains(names, name) {
			continue
		}

		entries, entriesErr := host.RunShell(firewalldPermanentEntries(name))
		if entriesErr == nil {
			proxies = append(proxies, strings.Fields(entries)...)
		}
	}

	if len(proxies) > 0 {
		return webPolicy{access: WebAccessProxies, proxies: proxies}
	}

	return webPolicy{access: WebAccessAnywhere, proxies: nil}
}

// firewalldPermanentEntries lists a permanent ipset's entries whether or not
// firewalld is running.
func firewalldPermanentEntries(name string) string {
	return "firewall-cmd --permanent --ipset=" + name + " --get-entries 2>/dev/null || " +
		"firewall-offline-cmd --ipset=" + name + " --get-entries"
}

// jailLoopback is what every jail's ignoreip starts with: fail2ban's own
// default, which an ignoreip line replaces rather than extends.
const jailLoopback = "127.0.0.1/8 ::1"

// jailIgnoreLine is the ignoreip line of a WebAccessProxies jail: the load
// balancer must never be banned, or every visitor is locked out with it.
func jailIgnoreLine(proxies []string) string {
	return "ignoreip = " + jailLoopback + " " + strings.Join(proxies, " ") + "\n"
}

// jailIgnoredProxies reads the proxies back from a jail's ignoreip line;
// none when the jail has no such line.
func jailIgnoredProxies(jail string) []string {
	for line := range strings.SplitSeq(jail, "\n") {
		key, value, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(key) != "ignoreip" {
			continue
		}

		return slices.DeleteFunc(strings.Fields(value), func(entry string) bool {
			return slices.Contains(strings.Fields(jailLoopback), entry)
		})
	}

	return nil
}
