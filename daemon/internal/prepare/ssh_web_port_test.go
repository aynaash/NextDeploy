package prepare

import (
	"io"
	"strings"
	"testing"
)

// ufwAddedOpenSSHOn443 is an open host whose sshd listens on 443: ufw keeps
// one rule for 443/tcp, whatever comment it carries.
const ufwAddedOpenSSHOn443 = `Added user rules (see 'ufw status' for running firewall):
ufw allow 443/tcp comment 'https (nextdeploy)'
ufw allow 80/tcp comment 'http (nextdeploy)'
ufw allow 443/udp comment 'http3 (nextdeploy)'
`

// TestLockdownRefusedWhenSSHIsOnAWebPort is finding 4: with sshd on 443,
// switching to behind_cloudflare deleted `443/tcp` as a stale web rule,
// which is SSH's rule too, and switched ufw on: SSH locked out. The lockdown
// is refused instead, on ufw and firewalld alike.
func TestLockdownRefusedWhenSSHIsOnAWebPort(t *testing.T) {
	t.Parallel()

	for _, access := range []WebAccess{WebAccessCloudflare, WebAccessProxies} {
		for name, newHost := range map[string]func() *fakeHost{"apt": aptHost, "dnf": dnfHost} {
			t.Run(name+"/"+firewallStepName(access), func(t *testing.T) {
				t.Parallel()

				host := newHost()
				host.outputs["sshd -T"] = "port 443\npasswordauthentication no\n"
				host.bins["ufw"] = "/usr/sbin/ufw"
				host.outputs["ufw show added"] = ufwAddedOpenSSHOn443
				host.onRun = installEverything

				opts := Options{
					SkipRuntimes: false, SkipHardening: false, SkipFirewall: false,
					WebAccess: access, TrustedProxies: []string{"10.0.0.0/16"},
				}

				report := Run(host, opts, io.Discard)

				for _, command := range []string{"ufw delete allow 443/tcp", "ufw --force enable"} {
					if ranContaining(host, command) {
						t.Errorf("ran %q with SSH on 443", command)
					}
				}

				if ranContaining(host, "systemctl enable --now firewalld") || ranContaining(host, "firewall-cmd --reload") {
					t.Error("switched firewalld on with SSH on 443")
				}

				if !strings.Contains(report.Summary(), "sshd listens on a web port") ||
					!strings.Contains(report.Summary(), "sshd Port 443") {
					t.Errorf("summary does not explain the refusal:\n%s", report.Summary())
				}
			})
		}
	}
}

// Open mode allows 80 and 443 to everyone anyway: SSH on 443 is fine.
func TestOpenFirewallAllowsSSHOnAWebPort(t *testing.T) {
	t.Parallel()

	err := checkSSHOffWebPorts([]int{443}, webOf(WebAccessAnywhere))
	if err != nil {
		t.Errorf("open mode refused SSH on 443: %v", err)
	}

	err = checkSSHOffWebPorts([]int{22, 2222}, webOf(WebAccessCloudflare))
	if err != nil {
		t.Errorf("lockdown refused SSH off the web ports: %v", err)
	}
}

// Defense in depth: even if a lockdown script were built with SSH on a web
// port, it never deletes a rule SSH comes in through.
func TestUFWScriptNeverDeletesAnSSHPortRule(t *testing.T) {
	t.Parallel()

	cloudflare := ufwWebRules(WebAccessCloudflare, cloudflareRanges())
	stale := staleUFWWebRules(ufwAddedOpenSSHOn443, cloudflare)

	script := ufwScript([]int{443}, cloudflare, stale)
	if strings.Contains(script, "ufw delete allow 443/tcp") {
		t.Errorf("the script deletes SSH's 443/tcp rule:\n%s", script)
	}

	if !strings.Contains(script, "ufw delete allow 80/tcp") || !strings.Contains(script, "ufw delete allow 443/udp") {
		t.Errorf("the other stale web rules must still go:\n%s", script)
	}

	checkGolden(t, "ufw_cloudflare_from_open_ssh_on_443", script)

	for rule, spares := range map[ufwRule]bool{
		{from: "", port: "80,443", proto: protoTCP, comment: ""}:   false,
		{from: "", port: "8080", proto: protoTCP, comment: ""}:     true,
		{from: "", port: "443", proto: protoUDP, comment: ""}:      true,
		{from: "", port: "web", proto: protoTCP, comment: ""}:      false,
		{from: "x", port: "80,8443", proto: protoTCP, comment: ""}: true,
	} {
		if got := rule.sparesSSH([]int{443}); got != spares {
			t.Errorf("%+v sparesSSH(443) = %v, want %v", rule, got, spares)
		}
	}
}
