package prepare

import (
	"strings"
	"testing"
)

const ipv6GlobalAddress = "    inet6 2001:db8::10/64 scope global\n"

// TestLockdownWarnsWhenUFWLeavesIPv6Open is finding 7a on the prepare side:
// locking a host whose ufw has IPV6=no covers IPv4 only, and prepare said
// nothing about the public IPv6 address left open.
func TestLockdownWarnsWhenUFWLeavesIPv6Open(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		access   WebAccess
		defaults string
		address  string
		warn     bool
	}{
		{name: "cloudflare, IPV6=no", access: WebAccessCloudflare, defaults: "IPV6=no\n", address: ipv6GlobalAddress, warn: true},
		{name: "proxies, no defaults file", access: WebAccessProxies, defaults: "", address: ipv6GlobalAddress, warn: true},
		{name: "IPV6=yes", access: WebAccessCloudflare, defaults: "IPV6=yes\n", address: ipv6GlobalAddress, warn: false},
		{name: "no public IPv6", access: WebAccessCloudflare, defaults: "IPV6=no\n", address: "", warn: false},
		{name: "open host", access: WebAccessAnywhere, defaults: "IPV6=no\n", address: ipv6GlobalAddress, warn: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			host := aptHost()
			host.bins[fail2banClient] = "/usr/bin/" + fail2banClient
			host.onRun = installEverything
			host.outputs["ip -6 addr show scope global"] = test.address

			if test.defaults != "" {
				host.files[ufwDefaultsPath] = []byte(test.defaults)
			}

			var out strings.Builder

			report := Run(host, Options{
				SkipRuntimes: false, SkipHardening: false, SkipFirewall: false,
				WebAccess: test.access, TrustedProxies: []string{"10.0.0.0/16"},
			}, &out)
			if report.Failed() {
				t.Fatalf("prepare failed:\n%s", report.Summary())
			}

			if got := strings.Contains(out.String(), "covers IPv4 only"); got != test.warn {
				t.Errorf("IPv6 warning printed = %v, want %v:\n%s", got, test.warn, out.String())
			}
		})
	}
}

// firewalld filters IPv6 itself: no warning on a dnf host.
func TestUFWLeavesIPv6OpenIsUFWOnly(t *testing.T) {
	t.Parallel()

	host := dnfHost()
	host.outputs["ip -6 addr show scope global"] = ipv6GlobalAddress

	if ufwLeavesIPv6Open(host) {
		t.Error("a firewalld host was flagged")
	}
}
