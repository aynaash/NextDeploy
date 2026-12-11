package prepare

import (
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

// ufwAddedOpen is `ufw show added` on a host prepared without
// behind_cloudflare, in the format ufw's UFWCommandRule.get_command prints.
const ufwAddedOpen = `Added user rules (see 'ufw status' for running firewall):
ufw allow 22/tcp comment 'ssh (nextdeploy)'
ufw allow 80/tcp comment 'http (nextdeploy)'
ufw allow 443/tcp comment 'https (nextdeploy)'
ufw allow 443/udp comment 'http3 (nextdeploy)'
`

// testProxies is a provider load balancer with an IPv4 and an IPv6 range.
func testProxies() webPolicy {
	return webPolicy{access: WebAccessProxies, proxies: []string{"10.0.0.0/16", "2001:db8::/48"}}
}

// ufwAddedProxies renders `ufw show added` for a host locked to
// testProxies.
func ufwAddedProxies() string {
	rules := ufwWebRules(WebAccessProxies, testProxies().proxies)
	lines := make([]string, 0, 2+len(rules))
	lines = append(lines,
		"Added user rules (see 'ufw status' for running firewall):",
		"ufw allow 22/tcp comment 'ssh (nextdeploy)'",
	)

	for _, rule := range rules {
		lines = append(lines, "ufw allow "+rule.spec()+" comment '"+rule.comment+"'")
	}

	return strings.Join(lines, "\n") + "\n"
}

// webOf is access as a webPolicy without proxies.
func webOf(access WebAccess) webPolicy { return webPolicy{access: access, proxies: nil} }

// cloudflareRanges is every Cloudflare range, as on a ufw with IPv6.
func cloudflareRanges() []string { return caddy.CloudflareProxyRanges() }

// ufwAddedCloudflare renders `ufw show added` for a host whose web rules are
// the behind_cloudflare ones, plus extra lines.
func ufwAddedCloudflare(extra ...string) string {
	lines := []string{
		"Added user rules (see 'ufw status' for running firewall):",
		"ufw allow 22/tcp comment 'ssh (nextdeploy)'",
	}

	for _, rule := range ufwWebRules(WebAccessCloudflare, cloudflareRanges()) {
		lines = append(lines, "ufw allow "+rule.spec()+" comment '"+rule.comment+"'")
	}

	return strings.Join(append(lines, extra...), "\n") + "\n"
}

// checkGolden compares got with testdata/<name>.golden. Regenerate with
// NEXTDEPLOY_UPDATE_GOLDEN=1 after an intended change and review the diff.
func checkGolden(t *testing.T, name, got string) {
	t.Helper()

	if os.Getenv("NEXTDEPLOY_UPDATE_GOLDEN") == "1" {
		err := os.WriteFile("testdata/"+name+".golden", []byte(got), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	want, err := fs.ReadFile(os.DirFS("testdata"), name+".golden")
	if err != nil {
		t.Fatal(err)
	}

	if got != string(want) {
		t.Fatalf("output drifted from testdata/%s.golden\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

// TestFirewallScriptGoldens pins the exact scripts for both modes, including
// the switch in each direction.
func TestFirewallScriptGoldens(t *testing.T) {
	t.Parallel()

	open := ufwWebRules(WebAccessAnywhere, cloudflareRanges())
	cloudflare := ufwWebRules(WebAccessCloudflare, cloudflareRanges())
	lbRules := ufwWebRules(WebAccessProxies, testProxies().proxies)

	cases := map[string]string{
		"ufw_open_fresh":              ufwScript([]int{22}, open, nil),
		"ufw_cloudflare_from_open":    ufwScript([]int{22}, cloudflare, staleUFWWebRules(ufwAddedOpen, cloudflare)),
		"ufw_open_from_cloudflare":    ufwScript([]int{22}, open, staleUFWWebRules(ufwAddedCloudflare(), open)),
		"firewalld_open":              firewalldScript([]int{22}, webOf(WebAccessAnywhere)),
		"firewalld_cloudflare":        firewalldScript([]int{22}, webOf(WebAccessCloudflare)),
		"fail2ban_action_caddy_ban":   actionCaddyBan,
		"fail2ban_jail_caddy_cf":      jailCaddy(webOf(WebAccessCloudflare)),
		"fail2ban_jail_caddy_waf_cf":  jailCaddyWAF(webOf(WebAccessCloudflare)),
		"main_caddyfile":              mainCaddyfile(),
		"ufw_proxies_from_open":       ufwScript([]int{22}, lbRules, staleUFWWebRules(ufwAddedOpen, lbRules)),
		"ufw_proxies_from_cloudflare": ufwScript([]int{22}, lbRules, staleUFWWebRules(ufwAddedCloudflare(), lbRules)),
		"ufw_open_from_proxies":       ufwScript([]int{22}, open, staleUFWWebRules(ufwAddedProxies(), open)),
		"firewalld_proxies":           firewalldScript([]int{22}, testProxies()),
		"fail2ban_jail_caddy_lb":      jailCaddy(testProxies()),
		"fail2ban_jail_caddy_waf_lb":  jailCaddyWAF(testProxies()),
	}

	for name, got := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkGolden(t, name, got)
		})
	}
}

func TestUFWWebRulesFollowTheMode(t *testing.T) {
	t.Parallel()

	open := ufwWebRules(WebAccessAnywhere, cloudflareRanges())
	if len(open) != 3 || open[0].from != "" {
		t.Fatalf("open rules = %+v, want 80/tcp, 443/tcp, 443/udp from anywhere", open)
	}

	all := ufwWebRules(WebAccessCloudflare, cloudflareRanges())
	if len(all) != 2*len(cloudflareRanges()) {
		t.Fatalf("got %d Cloudflare rules, want two per range", len(all))
	}

	for _, rule := range all {
		if rule.from == "" {
			t.Fatalf("behind Cloudflare no rule may be open to anywhere: %+v", rule)
		}
	}
}

// TestResolveWebAccessKeepsTheHostsMode covers a prepare without
// --behind-cloudflare (an older CLI): it keeps whatever the last prepare
// left, and a fresh host is open.
func TestResolveWebAccessKeepsTheHostsMode(t *testing.T) {
	t.Parallel()

	fresh := aptHost()
	if got := resolveWebPolicy(fresh, PkgApt, webOf(WebAccessKeep)).access; got != WebAccessAnywhere {
		t.Errorf("fresh host = %v, want anywhere", got)
	}

	for _, want := range []WebAccess{WebAccessAnywhere, WebAccessCloudflare} {
		if got := resolveWebPolicy(fresh, PkgApt, webOf(want)).access; got != want {
			t.Errorf("explicit %v = %v", want, got)
		}
	}

	ufwLocked := aptHost()
	ufwLocked.outputs["ufw show added"] = ufwAddedCloudflare()

	if got := resolveWebPolicy(ufwLocked, PkgApt, webOf(WebAccessKeep)).access; got != WebAccessCloudflare {
		t.Errorf("ufw with Cloudflare rules = %v, want cloudflare", got)
	}

	if got := resolveWebPolicy(ufwLocked, PkgApt, webOf(WebAccessAnywhere)).access; got != WebAccessAnywhere {
		t.Error("an explicit behind_cloudflare: false must switch a locked host back to open")
	}

	ufwOpen := aptHost()
	ufwOpen.outputs["ufw show added"] = ufwAddedOpen

	if got := resolveWebPolicy(ufwOpen, PkgApt, webOf(WebAccessKeep)).access; got != WebAccessAnywhere {
		t.Errorf("ufw with open rules = %v, want anywhere", got)
	}

	jailOnly := aptHost()
	jailOnly.files[jailCaddyPath] = []byte(jailCaddy(webOf(WebAccessCloudflare)))

	if got := resolveWebPolicy(jailOnly, PkgApt, webOf(WebAccessKeep)).access; got != WebAccessCloudflare {
		t.Errorf("--skip-firewall host with the Caddy ban jail = %v, want cloudflare", got)
	}

	firewalld := dnfHost()
	firewalld.outputs[firewalldPermanentIPSets] = firewalldIPSet4 + " " + firewalldIPSet6

	if got := resolveWebPolicy(firewalld, PkgDnf, webOf(WebAccessKeep)).access; got != WebAccessCloudflare {
		t.Errorf("firewalld with the Cloudflare ipsets = %v, want cloudflare", got)
	}

	if got := resolveWebPolicy(dnfHost(), PkgYum, webOf(WebAccessKeep)).access; got != WebAccessAnywhere {
		t.Errorf("fresh firewalld = %v, want anywhere", got)
	}

	if got := resolveWebPolicy(newFakeHost(), PkgUnknown, webOf(WebAccessKeep)).access; got != WebAccessAnywhere {
		t.Errorf("unknown manager = %v, want anywhere", got)
	}
}

// TestPlanKeepsCloudflareWithoutTheFlag runs Plan the way an old CLI does,
// with no --behind-cloudflare, on a host already locked to Cloudflare: the
// firewall step must stay in Cloudflare mode.
func TestPlanKeepsCloudflareWithoutTheFlag(t *testing.T) {
	t.Parallel()

	host := aptHost()
	host.outputs["ufw show added"] = ufwAddedCloudflare()

	for _, step := range Plan(host, defaultOptions()) {
		if strings.HasPrefix(step.Name, "Enable firewall") && !strings.Contains(step.Name, "Cloudflare only") {
			t.Fatalf("firewall step = %q, want the Cloudflare one", step.Name)
		}
	}
}

func TestUFWCloudflareRangesDropIPv6WithoutIt(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	for _, cidr := range ufwCloudflareRanges(host) {
		if isIPv6Range(cidr) {
			t.Fatalf("ufw without IPv6 got the IPv6 range %s", cidr)
		}
	}

	host.files[ufwDefaultsPath] = []byte("IPV6=yes\n")
	if got := ufwCloudflareRanges(host); len(got) != len(cloudflareRanges()) {
		t.Fatalf("ufw with IPv6 got %d ranges, want all %d", len(got), len(cloudflareRanges()))
	}
}

func TestParseUFWAdded(t *testing.T) {
	t.Parallel()

	none := ufwRule{from: "", port: "", proto: "", comment: ""}
	cases := []struct {
		line string
		want ufwRule
		ok   bool
	}{
		{
			"ufw allow 80/tcp comment 'http (nextdeploy)'",
			ufwRule{from: "", port: "80", proto: protoTCP, comment: ufwCommentHTTP},
			true,
		},
		{"ufw allow 443/udp", ufwRule{from: "", port: "443", proto: protoUDP, comment: ""}, true},
		{
			"ufw allow from 2400:cb00::/32 to any port 80,443 proto tcp comment 'web via cloudflare (nextdeploy)'",
			ufwRule{from: "2400:cb00::/32", port: "80,443", proto: protoTCP, comment: ufwCommentCFWeb},
			true,
		},
		{"ufw allow to 10.0.0.1 port 80 proto tcp", none, false},
		{"ufw allow in on eth0 to any port 80 proto tcp", none, false},
		{"ufw allow from any to any port 80", none, false},
		{"ufw deny 80/tcp", none, false},
		{"ufw allow OpenSSH", none, false},
		{"Added user rules (see 'ufw status' for running firewall):", none, false},
	}

	for _, testCase := range cases {
		got, ok := parseUFWAdded(testCase.line)
		if ok != testCase.ok || (ok && got != testCase.want) {
			t.Errorf("parseUFWAdded(%q) = %+v, %v; want %+v, %v", testCase.line, got, ok, testCase.want, testCase.ok)
		}
	}
}

// TestStaleUFWWebRules checks the convergence set: the other mode's rules and
// dropped Cloudflare ranges go, the operator's own rules and SSH stay.
func TestStaleUFWWebRules(t *testing.T) {
	t.Parallel()

	cloudflare := ufwWebRules(WebAccessCloudflare, cloudflareRanges())

	stale := staleUFWWebRules(ufwAddedOpen+"ufw allow 8080/tcp comment 'mine'\nufw allow 80/tcp\n", cloudflare)
	if len(stale) != 3 {
		t.Fatalf("stale = %+v, want the three open nextdeploy rules only", stale)
	}

	dropped := "ufw allow from 192.0.2.0/24 to any port 80,443 proto tcp comment 'web via cloudflare (nextdeploy)'"

	stale = staleUFWWebRules(ufwAddedCloudflare(dropped), cloudflare)
	if len(stale) != 1 || stale[0].from != "192.0.2.0/24" {
		t.Fatalf("stale = %+v, want only the range Cloudflare dropped", stale)
	}

	if !ufwWebConverged(ufwAddedCloudflare(), cloudflare) {
		t.Error("exactly the wanted rules should be converged")
	}

	if ufwWebConverged(ufwAddedCloudflare(dropped), cloudflare) {
		t.Error("an extra managed rule is not converged")
	}

	if ufwWebConverged(ufwAddedOpen, cloudflare) {
		t.Error("open rules are not converged for behind_cloudflare")
	}
}

func TestUFWIPv6Enabled(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	if ufwIPv6Enabled(host) {
		t.Error("no /etc/default/ufw should count as no IPv6")
	}

	host.files[ufwDefaultsPath] = []byte("# comment\nIPV6=no\n")
	if ufwIPv6Enabled(host) {
		t.Error("IPV6=no is not enabled")
	}

	host.files[ufwDefaultsPath] = []byte("IPV6=\"yes\"\n")
	if !ufwIPv6Enabled(host) {
		t.Error("IPV6=yes is enabled")
	}
}

// TestUFWBehindCloudflareConverges runs the ufw step on a host prepared in
// open mode: Done is false, Apply adds the Cloudflare rules before deleting
// the open ones, and SSH is never deleted.
func TestUFWBehindCloudflareConverges(t *testing.T) {
	t.Parallel()

	host := aptHost()
	host.bins["ufw"] = "/usr/sbin/ufw"
	host.files[ufwDefaultsPath] = []byte("IPV6=yes\n")
	host.outputs["ufw status"] = "Status: active\n22/tcp ALLOW Anywhere\n"
	host.outputs["ufw show added"] = ufwAddedOpen

	step := firewallStep(PkgApt, webOf(WebAccessCloudflare))
	if step.Done(host) {
		t.Fatal("open web rules must not satisfy behind_cloudflare")
	}

	err := step.Apply(host)
	if err != nil {
		t.Fatal(err)
	}

	scripts := host.commandsMatching("ufw --force enable")
	if len(scripts) != 1 {
		t.Fatalf("ran %d ufw scripts, want 1", len(scripts))
	}

	script := scripts[0]

	firstCF := strings.Index(script, "ufw allow from 173.245.48.0/20 to any port 80,443 proto tcp")
	deleteOpen := strings.Index(script, "ufw delete allow 80/tcp\n")

	if firstCF < 0 || deleteOpen < 0 || firstCF > deleteOpen {
		t.Fatalf("want Cloudflare rules added before the open rules are deleted:\n%s", script)
	}

	if strings.Contains(script, "delete allow 22/tcp") {
		t.Fatalf("the SSH rule must never be deleted:\n%s", script)
	}

	host.outputs["ufw show added"] = ufwAddedCloudflare()
	if !step.Done(host) {
		t.Error("the Cloudflare rules in place should satisfy the step")
	}

	if firewallStep(PkgApt, webOf(WebAccessAnywhere)).Done(host) {
		t.Error("Cloudflare rules must not satisfy open mode: switching back has to reopen 80/443")
	}
}

func TestUFWNeedsShowAdded(t *testing.T) {
	t.Parallel()

	host := aptHost()
	host.bins["ufw"] = "/usr/sbin/ufw"
	host.outputs["ufw show added"] = "ERROR: something else"

	err := enableFirewall(host, PkgApt, webOf(WebAccessCloudflare))
	if err == nil || !strings.Contains(err.Error(), "unexpected `ufw show added` output") {
		t.Fatalf("err = %v, want the unexpected-output error", err)
	}

	host.failCmd["ufw show added"] = errInjected
	wantInjected(t, enableFirewall(host, PkgApt, webOf(WebAccessCloudflare)), "ufw show added")
}

// cloudflareFirewalld is a firewalld host converged to behind_cloudflare.
func cloudflareFirewalld() *fakeHost {
	host := dnfHost()
	host.outputs["firewall-cmd --list-services"] = "ssh"
	host.outputs["firewall-cmd --list-ports"] = ""
	host.outputs["firewall-cmd --get-ipsets"] = firewalldIPSet4 + " " + firewalldIPSet6

	var rules []string

	for _, set := range firewalldIPSets() {
		rules = append(rules, set.richRules()...)
		host.outputs["firewall-cmd --ipset="+set.name+" --get-entries"] = strings.Join(set.ranges, "\n")
	}

	host.outputs["firewall-cmd --list-rich-rules"] = strings.Join(rules, "\n")

	return host
}

func TestFirewalldWebConverged(t *testing.T) {
	t.Parallel()

	if !firewallEnabled(cloudflareFirewalld(), PkgDnf, webOf(WebAccessCloudflare)) {
		t.Error("a converged Cloudflare firewalld should satisfy the step")
	}

	if firewallEnabled(cloudflareFirewalld(), PkgDnf, webOf(WebAccessAnywhere)) {
		t.Error("Cloudflare ipsets must not satisfy open mode")
	}

	stillOpen := cloudflareFirewalld()
	stillOpen.outputs["firewall-cmd --list-services"] = "ssh http https"

	if firewallEnabled(stillOpen, PkgDnf, webOf(WebAccessCloudflare)) {
		t.Error("http/https still open to all is not converged")
	}

	staleSet := cloudflareFirewalld()
	staleSet.outputs["firewall-cmd --ipset="+firewalldIPSet4+" --get-entries"] = "192.0.2.0/24"

	if firewallEnabled(staleSet, PkgDnf, webOf(WebAccessCloudflare)) {
		t.Error("an ipset that is not Cloudflare's list is not converged")
	}

	noRule := cloudflareFirewalld()
	noRule.outputs["firewall-cmd --list-rich-rules"] = ""

	if firewallEnabled(noRule, PkgDnf, webOf(WebAccessCloudflare)) {
		t.Error("missing rich rules are not converged")
	}

	for _, frag := range []string{"--get-ipsets", "--list-rich-rules", "--get-entries"} {
		failing := cloudflareFirewalld()
		failing.failCmd[frag] = errInjected

		if firewallEnabled(failing, PkgDnf, webOf(WebAccessCloudflare)) {
			t.Errorf("firewall-cmd %s failing should not count as satisfied", frag)
		}
	}
}

// TestPrepareBehindCloudflare runs the whole plan with behind_cloudflare on a
// bare apt host and a bare dnf host: the firewall step must succeed, not warn,
// and fail2ban must ban through Caddy.
func TestPrepareBehindCloudflare(t *testing.T) {
	t.Parallel()

	opts := Options{SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, WebAccess: WebAccessCloudflare, TrustedProxies: nil}

	for name, host := range map[string]*fakeHost{"apt": aptHost(), "dnf": dnfHost()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host.bins[fail2banClient] = "/usr/bin/" + fail2banClient
			report := runPrepare(t, host, opts)

			for _, res := range report.Results {
				if strings.Contains(res.Name, "firewall") && res.Status != StatusOK {
					t.Errorf("%s: %s (%v), want ok", res.Name, res.Status, res.Err)
				}
			}

			if got := string(host.files["/etc/fail2ban/jail.d/caddy.conf"]); got != jailCaddy(webOf(WebAccessCloudflare)) {
				t.Errorf("caddy jail = %q, want the Caddy ban action", got)
			}

			if got := string(host.files["/etc/fail2ban/action.d/"+caddyBanAction+".conf"]); got != actionCaddyBan {
				t.Errorf("action = %q", got)
			}

			if !host.Exists(caddy.BanFilePath) || !caddyfileSeeded(host) {
				t.Error("the main Caddyfile must import an existing ban file")
			}
		})
	}
}

// TestPrepareBehindCloudflareNamesTheHostnames: locking a host to Cloudflare
// lists every hostname on it that must be proxied; an open host says nothing.
func TestPrepareBehindCloudflareNamesTheHostnames(t *testing.T) {
	t.Parallel()

	fragments := "shop.example.com, www.shop.example.com {\n\timport nextdeploy_bans\n\thandle /x {\n\t}\n}\n" +
		":8080 {\n}\nlocalhost, 127.0.0.1 {\n}\nhttps://blog.example.org:443 {\n}\n"

	for _, test := range []struct {
		access WebAccess
		want   string
	}{
		{access: WebAccessCloudflare, want: cloudflareNotice([]string{
			"blog.example.org", "shop.example.com", "www.shop.example.com",
		})},
		{access: WebAccessAnywhere, want: ""},
	} {
		host := aptHost()
		host.bins[fail2banClient] = "/usr/bin/" + fail2banClient
		host.onRun = installEverything
		host.outputs[catFragments] = fragments

		var out strings.Builder

		report := Run(host, Options{SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, WebAccess: test.access, TrustedProxies: nil}, &out)
		if report.Failed() {
			t.Fatalf("%v: prepare failed:\n%s", test.access, report.Summary())
		}

		got := strings.Contains(out.String(), "must be proxied")
		if test.want == "" && got {
			t.Errorf("open host printed the Cloudflare notice:\n%s", out.String())
		}

		if test.want != "" && !strings.HasSuffix(out.String(), test.want) {
			t.Errorf("output does not end with %q:\n%s", test.want, out.String())
		}
	}

	if got := cloudflareNotice(nil); !strings.Contains(got, "no sites on this host yet") {
		t.Errorf("empty host notice = %q", got)
	}

	unreadable := aptHost()
	unreadable.failCmd[catFragments] = errInjected

	var out strings.Builder

	printCloudflareNotice(unreadable, &out)

	if out.String() != cloudflareNotice(nil) {
		t.Errorf("unreadable fragments: notice = %q, want the generic one", out.String())
	}
}
