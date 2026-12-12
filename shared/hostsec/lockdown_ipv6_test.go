package hostsec

import (
	"strings"
	"testing"
)

// globalIPv6 is `ip -6 addr show scope global` on a host with a public
// IPv6 address.
const globalIPv6 = "2: eth0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 state UP qlen 1000\n" +
	"    inet6 2001:db8::10/64 scope global\n       valid_lft forever preferred_lft forever\n"

const ipv6Command = "ip -6 addr show scope global"

func ipv6Findings(findings []Finding) []Finding {
	var out []Finding

	for i := range findings {
		if strings.Contains(findings[i].Title, "over IPv4 only") {
			out = append(out, findings[i])
		}
	}

	return out
}

// TestLockdownWarnsWhenUFWLeavesIPv6Open is finding 7a: with IPV6=no ufw
// filters IPv4 only, so a host with a public IPv6 address serves 80/443 to
// anyone over IPv6 while the check said "Locked to Cloudflare". It is High
// (finding S4), like the same bypass over IPv4.
func TestLockdownWarnsWhenUFWLeavesIPv6Open(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		status string
		check  func(System, string) []Finding
		who    string
	}{
		"cloudflare": {status: ufwStatusCloudflare, check: checkCloudflareLockdown, who: "Cloudflare"},
		"proxies":    {status: ufwStatusProxies, check: checkProxiesLockdown, who: "the load balancer"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sys := scriptedSystem(t, map[string]string{"ufw status": test.status, ipv6Command: globalIPv6})
			writeRooted(t, sys, ufwDefaultsPath, "# /etc/default/ufw\nIPV6=no\n")
			writeAppMetadata(t, sys, "shop",
				`{"config":{"app_name":"shop","behind_cloudflare":true,"trusted_proxies":["10.0.0.0/16"]}}`)

			got := ipv6Findings(test.check(sys, firewallUFW))
			if len(got) != 1 || got[0].Severity != High || got[0].Check != chkFirewall ||
				!strings.Contains(got[0].Title, "locked to "+test.who) || !strings.Contains(got[0].Fix, "IPV6=yes") {
				t.Fatalf("findings = %+v, want one high IPv6 warning", got)
			}

			warnings := LockdownWarnings(sys)
			if len(warnings) != 1 || !strings.Contains(warnings[0], "locked over IPv4 only") {
				t.Errorf("status warnings = %q", warnings)
			}
		})
	}
}

func TestLockdownIPv6StaysQuiet(t *testing.T) {
	t.Parallel()

	managed := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare, ipv6Command: globalIPv6})
	writeRooted(t, managed, ufwDefaultsPath, "IPV6=\"yes\"\n")

	if got := ipv6Findings(checkCloudflareLockdown(managed, firewallUFW)); got != nil {
		t.Errorf("ufw manages IPv6: %+v", got)
	}

	noAddress := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare, ipv6Command: ""})
	if got := ipv6Findings(checkCloudflareLockdown(noAddress, firewallUFW)); got != nil {
		t.Errorf("no public IPv6 address: %+v", got)
	}

	unknown := scriptedSystem(t, map[string]string{"ufw status": ufwStatusCloudflare})
	if got := ipv6Findings(checkCloudflareLockdown(unknown, firewallUFW)); got != nil {
		t.Errorf("addresses unreadable: %+v", got)
	}

	firewalld := scriptedSystem(t, map[string]string{
		"firewall-cmd --get-ipsets": "nextdeploy-cf4 nextdeploy-cf6", ipv6Command: globalIPv6,
	})
	if got := ipv6Findings(checkCloudflareLockdown(firewalld, firewallFirewalld)); got != nil {
		t.Errorf("firewalld filters IPv6 itself: %+v", got)
	}

	open := scriptedSystem(t, map[string]string{"ufw status": ufwStatusOpen, ipv6Command: globalIPv6})
	if warnings := LockdownWarnings(open); len(warnings) != 0 {
		t.Errorf("an open host is not locked down: %q", warnings)
	}
}
