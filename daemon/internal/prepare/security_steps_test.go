package prepare

import (
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func runPrepare(t *testing.T, h *fakeHost, opts Options) *Report {
	t.Helper()

	h.onRun = installEverything

	report := Run(h, opts, io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	return report
}

func ranContaining(h *fakeHost, frag string) bool {
	return slices.ContainsFunc(h.ran, func(c string) bool { return strings.Contains(c, frag) })
}

func TestSSHHardeningWithKeysDisablesPasswords(t *testing.T) {
	h := aptHost()
	runPrepare(t, h, Options{})

	got := string(h.files[SSHHardeningPath])
	for _, want := range []string{"PasswordAuthentication no", "PermitRootLogin prohibit-password", "MaxAuthTries 4"} {
		if !strings.Contains(got, want) {
			t.Errorf("hardening missing %q:\n%s", want, got)
		}
	}

	if !ranContaining(h, "sshd -t") || !ranContaining(h, "try-reload-or-restart") {
		t.Errorf("config must be validated then reloaded; ran=%v", h.ran)
	}
}

func TestSSHHardeningNeverLocksOutAPasswordUser(t *testing.T) {
	h := aptHost()
	delete(h.files, "/root/.ssh/authorized_keys") // operator logs in as root with a password.
	report := runPrepare(t, h, Options{})

	got := string(h.files[SSHHardeningPath])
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
	h := aptHost()
	delete(h.files, "/root/.ssh/authorized_keys")
	h.outputs["SUDO_USER"] = "deploy"
	h.outputs["getent passwd deploy"] = "deploy:x:1000:1000::/home/deploy:/bin/bash"
	h.files["/home/deploy/.ssh/authorized_keys"] = []byte("ssh-ed25519 AAAA deploy@laptop\n")
	runPrepare(t, h, Options{})

	got := string(h.files[SSHHardeningPath])
	if !strings.Contains(got, "PasswordAuthentication no") || !strings.Contains(got, "PermitRootLogin prohibit-password") {
		t.Errorf("deploy has a key and isn't root — full hardening expected:\n%s", got)
	}
}

func TestSSHHardeningRevertsWhenSshdRejectsIt(t *testing.T) {
	h := aptHost()
	h.failCmd["sshd -t"] = errors.New("bad config")

	report := runPrepare(t, h, Options{})
	if !ranContaining(h, "rm -f "+SSHHardeningPath) {
		t.Errorf("invalid config was not removed; ran=%v", h.ran)
	}

	if ranContaining(h, "try-reload-or-restart") {
		t.Errorf("reloaded sshd with a config it rejected")
	}

	if !strings.Contains(report.Summary(), "reverted") {
		t.Errorf("summary should say it reverted:\n%s", report.Summary())
	}
}

func TestSSHHardeningLeavesHostsWithoutIncludeAlone(t *testing.T) {
	h := aptHost()
	h.failCmd["grep -Eqi"] = errors.New("exit 1")
	runPrepare(t, h, Options{})

	if _, ok := h.files[SSHHardeningPath]; ok {
		t.Errorf("wrote a drop-in sshd would never read")
	}
}

func TestFirewallAllowsTheRealSSHPortBeforeEnabling(t *testing.T) {
	h := aptHost()
	h.outputs["sshd -T"] = "port 2222\n"
	runPrepare(t, h, Options{})

	var script string

	for _, c := range h.ran {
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
	h := aptHost()
	h.failCmd["sshd -T"] = errors.New("sshd -T: permission denied")

	report := runPrepare(t, h, Options{})
	if ranContaining(h, "ufw --force enable") {
		t.Fatalf("enabled a firewall without knowing the SSH port")
	}

	if !strings.Contains(report.Summary(), "could lock you out") {
		t.Errorf("summary should explain the refusal:\n%s", report.Summary())
	}
}

func TestSkipFirewall(t *testing.T) {
	h := aptHost()
	runPrepare(t, h, Options{SkipFirewall: true})

	if ranContaining(h, "ufw") {
		t.Errorf("--skip-firewall still touched ufw")
	}

	if _, ok := h.files[SSHHardeningPath]; !ok {
		t.Errorf("--skip-firewall must not skip the rest of hardening")
	}
}

func TestFirewalldWritesRulesOfflineBeforeStarting(t *testing.T) {
	h := dnfHost()
	runPrepare(t, h, Options{})

	var script string

	for _, c := range h.ran {
		if strings.Contains(c, "systemctl enable --now firewalld") {
			script = c
		}
	}

	add, start := strings.Index(script, "firewall-offline-cmd --add-port=22/tcp"), strings.Index(script, "systemctl enable --now firewalld")
	if add < 0 || start < 0 || add > start {
		t.Fatalf("SSH must be allowed offline before firewalld starts:\n%s", script)
	}
}

func TestAutoUpdatesAreSecurityOnly(t *testing.T) {
	h := aptHost()
	runPrepare(t, h, Options{})

	if got := string(h.files[AutoUpgradesPath]); !strings.Contains(got, `Unattended-Upgrade "1"`) {
		t.Errorf("unattended upgrades not enabled:\n%s", got)
	}

	d := dnfHost()
	runPrepare(t, d, Options{})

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
