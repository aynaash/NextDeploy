package prepare

import (
	"io"
	"slices"
	"strings"
	"testing"
)

func runPrepare(t *testing.T, host *fakeHost, opts Options) *Report {
	t.Helper()

	host.onRun = installEverything

	report := Run(host, opts, io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	return report
}

func ranContaining(host *fakeHost, frag string) bool {
	return slices.ContainsFunc(host.ran, func(c string) bool { return strings.Contains(c, frag) })
}

func TestSSHHardeningWithKeysDisablesPasswords(t *testing.T) {
	host := aptHost()
	runPrepare(t, host, defaultOptions())

	got := string(host.files[SSHHardeningPath])
	for _, want := range []string{"PasswordAuthentication no", "PermitRootLogin prohibit-password", "MaxAuthTries 4"} {
		if !strings.Contains(got, want) {
			t.Errorf("hardening missing %q:\n%s", want, got)
		}
	}

	if !ranContaining(host, "sshd -t") || !ranContaining(host, "try-reload-or-restart") {
		t.Errorf("config must be validated then reloaded; ran=%v", host.ran)
	}
}

func TestSSHHardeningNeverLocksOutAPasswordUser(t *testing.T) {
	host := aptHost()
	delete(host.files, "/root/.ssh/authorized_keys") // operator logs in as root with a password.
	report := runPrepare(t, host, defaultOptions())

	got := string(host.files[SSHHardeningPath])
	if strings.Contains(got, "PasswordAuthentication no") {
		t.Errorf("disabled passwords for a user with no key — lockout:\n%s", got)
	}

	if strings.Contains(got, "PermitRootLogin") {
		t.Errorf("restricted root login while root logs in by password — lockout:\n%s", got)
	}

	if !strings.Contains(report.Summary(), "password login stays ON") {
		t.Errorf("operator must be told why passwords stay on:\n%s", report.Summary())
	}
}

func TestSSHHardeningChecksTheSudoUserNotRoot(t *testing.T) {
	host := aptHost()
	delete(host.files, "/root/.ssh/authorized_keys")
	host.outputs["SUDO_USER"] = "deploy"
	host.outputs["getent passwd deploy"] = "deploy:x:1000:1000::/home/deploy:/bin/bash"
	host.files["/home/deploy/.ssh/authorized_keys"] = []byte("ssh-ed25519 AAAA deploy@laptop\n")
	runPrepare(t, host, defaultOptions())

	got := string(host.files[SSHHardeningPath])
	if !strings.Contains(got, "PasswordAuthentication no") || !strings.Contains(got, "PermitRootLogin prohibit-password") {
		t.Errorf("deploy has a key and isn't root — full hardening expected:\n%s", got)
	}
}

func TestSSHHardeningRevertsWhenSshdRejectsIt(t *testing.T) {
	host := aptHost()
	host.failCmd["sshd -t"] = errInjected

	report := runPrepare(t, host, defaultOptions())
	if !ranContaining(host, "rm -f "+SSHHardeningPath) {
		t.Errorf("invalid config was not removed; ran=%v", host.ran)
	}

	if ranContaining(host, "try-reload-or-restart") {
		t.Error("reloaded sshd with a config it rejected")
	}

	if !strings.Contains(report.Summary(), "reverted") {
		t.Errorf("summary should say it reverted:\n%s", report.Summary())
	}
}

func TestSSHHardeningLeavesHostsWithoutIncludeAlone(t *testing.T) {
	host := aptHost()
	host.failCmd["grep -Eqi"] = errInjected
	runPrepare(t, host, defaultOptions())

	if _, ok := host.files[SSHHardeningPath]; ok {
		t.Error("wrote a drop-in sshd would never read")
	}
}

func TestFirewallAllowsTheRealSSHPortBeforeEnabling(t *testing.T) {
	host := aptHost()
	host.outputs["sshd -T"] = "port 2222\n"
	runPrepare(t, host, defaultOptions())

	var script string

	for _, c := range host.ran {
		if strings.Contains(c, "ufw --force enable") {
			script = c
		}
	}

	allow, enable := strings.Index(script, "ufw allow 2222/tcp"), strings.Index(script, "ufw --force enable")
	if allow < 0 || enable < 0 || allow > enable {
		t.Fatalf("SSH port 2222 must be allowed before ufw is enabled:\n%s", script)
	}

	if strings.Contains(script, "allow 22/tcp") {
		t.Errorf("allowed a guessed port 22:\n%s", script)
	}
}

func TestFirewallRefusesWhenSSHPortIsUnknown(t *testing.T) {
	host := aptHost()
	host.failCmd["sshd -T"] = errInjected

	report := runPrepare(t, host, defaultOptions())
	if ranContaining(host, "ufw --force enable") {
		t.Fatal("enabled a firewall without knowing the SSH port")
	}

	if !strings.Contains(report.Summary(), "could lock you out") {
		t.Errorf("summary should explain the refusal:\n%s", report.Summary())
	}
}

func TestSkipFirewall(t *testing.T) {
	host := aptHost()
	runPrepare(t, host, Options{SkipRuntimes: false, SkipHardening: false, SkipFirewall: true, WebAccess: WebAccessKeep, TrustedProxies: nil})

	if ranContaining(host, "ufw") {
		t.Error("--skip-firewall still touched ufw")
	}

	if _, ok := host.files[SSHHardeningPath]; !ok {
		t.Error("--skip-firewall must not skip the rest of hardening")
	}
}

func TestFirewalldWritesRulesOfflineBeforeStarting(t *testing.T) {
	host := dnfHost()
	runPrepare(t, host, defaultOptions())

	var script string

	for _, c := range host.ran {
		if strings.Contains(c, "systemctl enable --now firewalld") {
			script = c
		}
	}

	offline := strings.Index(script, `FW="firewall-offline-cmd"`)
	add, start := strings.Index(script, "$FW --add-port=22/tcp"), strings.Index(script, "systemctl enable --now firewalld")

	if offline < 0 || add < offline || start < 0 || add > start {
		t.Fatalf("SSH must be allowed offline before firewalld starts:\n%s", script)
	}
}

func TestAutoUpdatesAreSecurityOnly(t *testing.T) {
	host := aptHost()
	runPrepare(t, host, defaultOptions())

	if got := string(host.files[AutoUpgradesPath]); !strings.Contains(got, `Unattended-Upgrade "1"`) {
		t.Errorf("unattended upgrades not enabled:\n%s", got)
	}

	d := dnfHost()
	runPrepare(t, d, defaultOptions())

	if !ranContaining(d, "upgrade_type = security") || !ranContaining(d, "dnf-automatic.timer") {
		t.Errorf("dnf-automatic not configured for security updates; ran=%v", d.ran)
	}
}

func TestParseSSHPorts(t *testing.T) {
	got := parseSSHPorts("port 22\nport 2222\nport 22\naddressfamily any\nport x\n")
	if !slices.Equal(got, []int{22, 2222}) {
		t.Errorf("ports = %v", got)
	}
}
