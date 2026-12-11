package prepare

import (
	"slices"
	"strings"
	"testing"
)

func TestWebPolicyOf(t *testing.T) {
	t.Parallel()

	opts := Options{SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, WebAccess: WebAccessCloudflare, TrustedProxies: []string{"10.0.0.0/16"}}
	if got := webPolicyOf(opts); got.access != WebAccessCloudflare || got.proxies != nil {
		t.Errorf("proxies only count for WebAccessProxies: %+v", got)
	}

	opts.WebAccess = WebAccessProxies
	if got := webPolicyOf(opts); got.access != WebAccessProxies || !slices.Equal(got.proxies, opts.TrustedProxies) {
		t.Errorf("proxies mode: %+v", got)
	}

	for access, want := range map[WebAccess]bool{
		WebAccessKeep: false, WebAccessAnywhere: false, WebAccessCloudflare: true, WebAccessProxies: true,
	} {
		if got := webOf(access).bansInCaddy(); got != want {
			t.Errorf("%v bansInCaddy = %v, want %v", access, got, want)
		}
	}
}

// The jail must never ban the load balancer: a request without
// X-Forwarded-For (a health check) has it as client_ip.
func TestProxiesJailIgnoresTheLoadBalancer(t *testing.T) {
	t.Parallel()

	for _, jail := range []string{jailCaddy(testProxies()), jailCaddyWAF(testProxies())} {
		if !strings.Contains(jail, "action   = "+caddyBanAction) {
			t.Errorf("behind a load balancer the jail must ban in Caddy:\n%s", jail)
		}

		if !strings.Contains(jail, "\nignoreip = 127.0.0.1/8 ::1 10.0.0.0/16 2001:db8::/48\n") {
			t.Errorf("the jail must ignore the load balancer and loopback:\n%s", jail)
		}

		if got := jailIgnoredProxies(jail); !slices.Equal(got, testProxies().proxies) {
			t.Errorf("proxies read back = %v", got)
		}
	}

	for _, jail := range []string{jailCaddy(webOf(WebAccessCloudflare)), jailCaddy(webOf(WebAccessAnywhere))} {
		if strings.Contains(jail, "ignoreip") || jailIgnoredProxies(jail) != nil {
			t.Errorf("only a load balancer jail has ignoreip:\n%s", jail)
		}
	}
}

func TestUFWProxiesRules(t *testing.T) {
	t.Parallel()

	rules := ufwWebRules(WebAccessProxies, []string{"10.0.0.0/16"})
	if len(rules) != 2 || rules[0].comment != ufwCommentLBWeb || rules[1].comment != ufwCommentLBHTTP3 ||
		rules[0].from != "10.0.0.0/16" || rules[0].port != "80,443" {
		t.Fatalf("rules = %+v", rules)
	}

	// Switching to the load balancer from Cloudflare deletes every Cloudflare
	// rule, and back again deletes every load balancer rule.
	lbRules := ufwWebRules(WebAccessProxies, testProxies().proxies)

	stale := staleUFWWebRules(ufwAddedCloudflare(), lbRules)
	if len(stale) != len(ufwWebRules(WebAccessCloudflare, cloudflareRanges())) {
		t.Errorf("stale = %d rules, want every Cloudflare rule", len(stale))
	}

	if !ufwWebConverged(ufwAddedProxies(), lbRules) || ufwWebConverged(ufwAddedProxies(), ufwWebRules(WebAccessProxies, []string{"10.0.0.0/16"})) {
		t.Error("converged must compare the exact proxies")
	}
}

func TestUFWAllowRangesDropsIPv6WithoutUFWIPv6(t *testing.T) {
	t.Parallel()

	host := aptHost()
	if got := ufwAllowRanges(host, testProxies()); !slices.Equal(got, []string{"10.0.0.0/16"}) {
		t.Errorf("ufw without IPv6: %v", got)
	}

	host.files[ufwDefaultsPath] = []byte("IPV6=yes\n")
	if got := ufwAllowRanges(host, testProxies()); !slices.Equal(got, testProxies().proxies) {
		t.Errorf("ufw with IPv6: %v", got)
	}

	if got := ufwAllowRanges(host, webOf(WebAccessCloudflare)); len(got) != len(cloudflareRanges()) {
		t.Errorf("Cloudflare mode: %d ranges", len(got))
	}
}

// proxiesFirewalld is a firewalld converged on testProxies.
func proxiesFirewalld() *fakeHost {
	host := dnfHost()
	host.outputs["firewall-cmd --list-services"] = "ssh"
	host.outputs["firewall-cmd --list-ports"] = ""
	host.outputs["firewall-cmd --get-ipsets"] = firewalldLBSet4 + " " + firewalldLBSet6

	var rules []string

	for _, set := range firewalldSetsFor(testProxies()) {
		rules = append(rules, set.richRules()...)
		host.outputs["firewall-cmd --ipset="+set.name+" --get-entries"] = strings.Join(set.ranges, "\n")
	}

	host.outputs["firewall-cmd --list-rich-rules"] = strings.Join(rules, "\n")

	return host
}

func TestFirewalldProxiesConverged(t *testing.T) {
	t.Parallel()

	if !firewallEnabled(proxiesFirewalld(), PkgDnf, testProxies()) {
		t.Error("a converged load balancer firewalld should satisfy the step")
	}

	for name, web := range map[string]webPolicy{
		"open":       webOf(WebAccessAnywhere),
		"cloudflare": webOf(WebAccessCloudflare),
		"other lb":   {access: WebAccessProxies, proxies: []string{"10.9.0.0/16"}},
	} {
		if firewallEnabled(proxiesFirewalld(), PkgDnf, web) {
			t.Errorf("load balancer ipsets must not satisfy %s", name)
		}
	}

	// A Cloudflare ipset left next to the load balancer's is not converged:
	// Cloudflare could still reach the origin.
	leftover := proxiesFirewalld()
	leftover.outputs["firewall-cmd --get-ipsets"] += " " + firewalldIPSet4

	if firewallEnabled(leftover, PkgDnf, testProxies()) {
		t.Error("a leftover Cloudflare ipset must make Apply run")
	}

	if !firewallEnabled(cloudflareFirewalld(), PkgDnf, webOf(WebAccessCloudflare)) {
		t.Error("Cloudflare mode still converges")
	}
}

// TestDetectWebPolicyFindsTheLoadBalancer covers a prepare without any flag
// (a CLI from before --behind-cloudflare) on a host locked to a load
// balancer: it keeps the mode and the addresses.
func TestDetectWebPolicyFindsTheLoadBalancer(t *testing.T) {
	t.Parallel()

	keep := webOf(WebAccessKeep)
	want := testProxies().proxies

	jailOnly := aptHost()
	jailOnly.files[jailCaddyPath] = []byte(jailCaddy(testProxies()))

	if got := resolveWebPolicy(jailOnly, PkgUnknown, keep); got.access != WebAccessProxies || !slices.Equal(got.proxies, want) {
		t.Errorf("jail: %+v", got)
	}

	ufw := aptHost()
	ufw.outputs["ufw show added"] = ufwAddedProxies()

	if got := resolveWebPolicy(ufw, PkgApt, keep); got.access != WebAccessProxies || !slices.Equal(got.proxies, want) {
		t.Errorf("ufw: %+v", got)
	}

	firewalld := dnfHost()
	firewalld.outputs[firewalldPermanentIPSets] = firewalldLBSet4 + " " + firewalldLBSet6
	firewalld.outputs[firewalldPermanentEntries(firewalldLBSet4)] = "10.0.0.0/16"
	firewalld.outputs[firewalldPermanentEntries(firewalldLBSet6)] = "2001:db8::/48"

	if got := resolveWebPolicy(firewalld, PkgDnf, keep); got.access != WebAccessProxies || !slices.Equal(got.proxies, want) {
		t.Errorf("firewalld: %+v", got)
	}

	empty := dnfHost()
	empty.outputs[firewalldPermanentIPSets] = firewalldLBSet4

	if got := resolveWebPolicy(empty, PkgDnf, keep); got.access != WebAccessAnywhere {
		t.Errorf("an empty load balancer ipset admits nobody; treat the host as open: %+v", got)
	}

	if got := resolveWebPolicy(ufw, PkgApt, webOf(WebAccessAnywhere)); got.access != WebAccessAnywhere {
		t.Error("an explicit mode always wins")
	}
}

// TestPrepareBehindALoadBalancer runs the whole plan for ingress.type
// external on a bare apt host and a bare dnf host.
func TestPrepareBehindALoadBalancer(t *testing.T) {
	t.Parallel()

	opts := Options{
		SkipRuntimes: false, SkipHardening: false, SkipFirewall: false,
		WebAccess: WebAccessProxies, TrustedProxies: testProxies().proxies,
	}

	for name, host := range map[string]*fakeHost{"apt": aptHost(), "dnf": dnfHost()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host.bins[fail2banClient] = "/usr/bin/" + fail2banClient
			host.onRun = installEverything

			var out strings.Builder

			report := Run(host, opts, &out)
			if report.Failed() {
				t.Fatalf("prepare failed:\n%s", report.Summary())
			}

			for _, res := range report.Results {
				if strings.Contains(res.Name, "firewall") &&
					(res.Status != StatusOK || !strings.Contains(res.Name, "from the load balancer only")) {
					t.Errorf("%s: %s (%v)", res.Name, res.Status, res.Err)
				}
			}

			if got := string(host.files[jailCaddyPath]); got != jailCaddy(testProxies()) {
				t.Errorf("caddy jail = %q", got)
			}

			if !strings.HasSuffix(out.String(), proxiesNotice(testProxies().proxies)) {
				t.Errorf("output does not end with the load balancer notice:\n%s", out.String())
			}

			script := strings.Join(host.ran, "\n")
			if !strings.Contains(script, "10.0.0.0/16") {
				t.Errorf("the firewall script never admitted the load balancer:\n%s", script)
			}
		})
	}
}
