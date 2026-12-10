//go:build realfirewall

// This file drives the firewall step against the real ufw or firewalld of a
// throwaway root container, so the generated scripts and the Done checks are
// proven against the tools rather than only against fakes. Never run it on a
// machine you care about: it rewrites the firewall.
//
//	GOOS=linux go test -c -tags realfirewall -o prepare.test ./daemon/internal/prepare
//	docker run -d --name fw --privileged debian:12 sleep infinity   # ufw + openssh-server
//	docker cp prepare.test fw:/ && docker exec fw /prepare.test -test.run TestRealFirewall -test.v
//
// firewalld needs systemd as PID 1 (rockylinux:9 with firewalld and
// openssh-server, started as /usr/sbin/init). The test starts from the daemon
// stopped, so the first run goes through firewall-offline-cmd.

package prepare

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// realFirewallProxies stand in for a provider load balancer's addresses.
// A single address is in its canonical bare form (config.FormatTrustedProxy).
func realFirewallProxies() []string { return []string{"10.10.0.0/16", "192.0.2.7", "2001:db8:10::/48"} }

// realFirewallModes are the modes the test switches between, by name.
func realFirewallModes() map[string]webPolicy {
	return map[string]webPolicy{
		"open":       {access: WebAccessAnywhere, proxies: nil},
		"cloudflare": {access: WebAccessCloudflare, proxies: nil},
		"proxies":    {access: WebAccessProxies, proxies: realFirewallProxies()},
		"proxies2":   {access: WebAccessProxies, proxies: []string{"10.20.0.0/16"}},
	}
}

// TestRealFirewallConverges runs every mode in turn (open, Cloudflare, a
// provider load balancer, the load balancer's addresses changing), each
// twice, and checks after each apply that the Done check holds, that a
// second plan would skip the step, and that no other mode claims done.
func TestRealFirewallConverges(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root in a throwaway container")
	}

	host := NewHost()
	manager := DetectPackageManager(host)
	modes := realFirewallModes()

	// NEXTDEPLOY_FIREWALL_FIRST=cloudflare or =proxies starts from that mode
	// instead, so each mode gets a run from a stopped firewalld (the offline
	// path).
	sequence := []string{"open", "open", "cloudflare", "cloudflare", "proxies", "proxies", "proxies2", "open", "proxies", "cloudflare"}

	switch os.Getenv("NEXTDEPLOY_FIREWALL_FIRST") {
	case "cloudflare":
		sequence = []string{"cloudflare", "cloudflare", "open", "open", "cloudflare", "proxies", "open"}
	case "proxies":
		sequence = []string{"proxies", "proxies", "open", "proxies", "cloudflare", "proxies2"}
	case "", "open":
		// The default sequence above already starts from open.
	default:
		// A typo would otherwise run the default sequence and pass silently.
		t.Fatalf("NEXTDEPLOY_FIREWALL_FIRST=%q: want cloudflare, proxies or open",
			os.Getenv("NEXTDEPLOY_FIREWALL_FIRST"))
	}

	for pass, name := range sequence {
		web := modes[name]
		step := firewallStep(manager, web)

		done := step.Done(host)
		if pass > 0 && sequence[pass-1] == name && !done {
			t.Fatalf("pass %d: a repeated %s run must already be done", pass, name)
		}

		if !done {
			err := step.Apply(host)
			if err != nil {
				t.Fatalf("pass %d (%s): apply: %v", pass, name, err)
			}
		}

		if !step.Done(host) {
			t.Fatalf("pass %d (%s): not done after apply", pass, name)
		}

		checkDetectedMode(t, host, manager, pass, web)

		for otherName, other := range modes {
			if otherName != name && firewallStep(manager, other).Done(host) {
				t.Errorf("pass %d: the %s step claims done on a %s host", pass, otherName, name)
			}
		}

		out, err := host.RunShell("ufw status 2>/dev/null || firewall-cmd --list-all")
		if err != nil {
			t.Fatalf("pass %d: read the firewall: %v", pass, err)
		}

		t.Logf("after pass %d (%s):\n%s", pass, name, strings.TrimSpace(out))
	}
}

// checkDetectedMode checks that a prepare from an older CLI (no flag) would
// keep the mode, and for a load balancer the addresses, that the pass left.
func checkDetectedMode(t *testing.T, host Host, manager PackageManager, pass int, web webPolicy) {
	t.Helper()

	got := resolveWebPolicy(host, manager, webOf(WebAccessKeep))
	if got.access != web.access {
		t.Errorf("pass %d: detected mode %v, want %v", pass, got.access, web.access)
	}

	want := slices.Clone(web.proxies)
	if manager == PkgApt && !ufwIPv6Enabled(host) {
		want = slices.DeleteFunc(want, isIPv6Range)
	}

	slices.Sort(want)

	have := slices.Clone(got.proxies)
	slices.Sort(have)

	if !slices.Equal(have, want) {
		t.Errorf("pass %d: detected proxies %v, want %v", pass, have, want)
	}
}
