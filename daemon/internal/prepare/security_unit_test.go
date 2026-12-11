package prepare

import (
	"errors"
	"strings"
	"testing"
)

// errRmFailed is the drop-in removal failing, e.g. on a read-only /etc.
var errRmFailed = errors.New("rm: read-only file system")

// keyedFacts is an sshd host where the connecting user has a key.
func keyedFacts(user string) sshFacts {
	return sshFacts{
		connectingUser: user,
		connectingKeys: true,
		rootKeys:       true,
		includeDropIns: true,
		sshdAvailable:  true,
	}
}

func TestDesiredSSHHardening(t *testing.T) {
	t.Parallel()

	noSSHD := keyedFacts(rootUser)
	noSSHD.sshdAvailable = false

	noInclude := keyedFacts(rootUser)
	noInclude.includeDropIns = false

	if desiredSSHHardening(noSSHD) != "" || desiredSSHHardening(noInclude) != "" {
		t.Error("without sshd or the drop-in Include nothing can be changed safely")
	}

	passwordRoot := keyedFacts(rootUser)
	passwordRoot.connectingKeys = false
	passwordRoot.rootKeys = false

	got := desiredSSHHardening(passwordRoot)
	if strings.Contains(got, "PasswordAuthentication no") || strings.Contains(got, "PermitRootLogin") {
		t.Errorf("root logging in by password would be locked out:\n%s", got)
	}

	if !strings.Contains(got, "root has no authorized SSH key yet") {
		t.Errorf("the drop-in should say why passwords stay on:\n%s", got)
	}
}

func TestSudoUser(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name, out string
		fail      bool
		want      string
	}{
		{"sudo user", "deploy\n", false, "deploy"},
		{"root directly", "", false, rootUser},
		{"shell fails", "", true, rootUser},
	} {
		host := newFakeHost()
		host.outputs["SUDO_USER"] = testCase.out

		if testCase.fail {
			host.failCmd["SUDO_USER"] = errInjected
		}

		if got := sudoUser(host); got != testCase.want {
			t.Errorf("%s: sudoUser = %q, want %q", testCase.name, got, testCase.want)
		}
	}
}

func TestHasAuthorizedKeys(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name, passwd, keys string
		failGetent         bool
		want               bool
	}{
		{"key", "deploy:x:1000:1000::/home/deploy:/bin/bash", "ssh-ed25519 AAAA me\n", false, true},
		{"only comments", "deploy:x:1000:1000::/home/deploy:/bin/bash", "# none yet\n\n", false, false},
		{"no file", "deploy:x:1000:1000::/home/nobody:/bin/bash", "", false, false},
		{"empty home", "deploy:x:1000:1000:::/bin/bash", "", false, false},
		{"short line", "deploy:x", "", false, false},
		{"no such user", "", "", true, false},
	} {
		host := newFakeHost()
		host.outputs["getent passwd deploy"] = testCase.passwd

		if testCase.failGetent {
			host.failCmd["getent"] = errInjected
		}

		if testCase.keys != "" {
			host.files["/home/deploy/.ssh/authorized_keys"] = []byte(testCase.keys)
		}

		if got := hasAuthorizedKeys(host, "deploy"); got != testCase.want {
			t.Errorf("%s: hasAuthorizedKeys = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestParseSSHPortsRejectsOutOfRange(t *testing.T) {
	t.Parallel()

	got := parseSSHPorts("port 0\nport 65536\nport 65535\nPort 2200\nport 1 2\n")
	if len(got) != 2 || got[0] != 65535 || got[1] != 2200 {
		t.Errorf("ports = %v, want [65535 2200]", got)
	}
}

func TestSSHPorts(t *testing.T) {
	t.Parallel()

	_, err := sshPorts(newFakeHost())
	if !errors.Is(err, errSSHDNotFound) {
		t.Errorf("no sshd = %v, want errSSHDNotFound", err)
	}

	host := aptHost()
	host.outputs["sshd -T"] = "passwordauthentication yes\n"

	_, err = sshPorts(host)
	if !errors.Is(err, errNoSSHPort) {
		t.Errorf("no port line = %v, want errNoSSHPort", err)
	}

	host = aptHost()
	host.failCmd["sshd -T"] = errInjected
	_, err = sshPorts(host)
	wantInjected(t, err, "sshd -T failed")
}

func TestFirewallSatisfiedPredicates(t *testing.T) {
	t.Parallel()

	active := "Status: active\n22/tcp ALLOW\n80/tcp ALLOW\n443/tcp ALLOW\n"
	open := ufwWebRules(WebAccessAnywhere, cloudflareRanges())

	if !ufwSatisfied(active, []int{22}, ufwAddedOpen, open) {
		t.Error("ufw with ssh, http and https open should be satisfied")
	}

	if ufwSatisfied("Status: inactive\n", []int{22}, ufwAddedOpen, open) ||
		ufwSatisfied(active, []int{2222}, ufwAddedOpen, open) {
		t.Error("inactive ufw, or a missing ssh port, is not satisfied")
	}

	if ufwSatisfied(active, []int{22}, ufwAddedOpen, ufwWebRules(WebAccessCloudflare, cloudflareRanges())) {
		t.Error("open web rules do not satisfy behind_cloudflare")
	}

	for _, testCase := range []struct {
		name, ports, services string
		ssh                   []int
		want                  bool
	}{
		{"ssh service on 22", "", "ssh http https", []int{22}, true},
		{"custom port listed", "2222/tcp", "http https", []int{2222}, true},
		{"custom port missing", "", "ssh http https", []int{2222}, false},
	} {
		if got := firewalldSSHSatisfied(testCase.ports, testCase.services, testCase.ssh); got != testCase.want {
			t.Errorf("%s: firewalldSSHSatisfied = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestApplySSHHardeningRefusals(t *testing.T) {
	t.Parallel()

	noSSHD := keyedFacts(rootUser)
	noSSHD.sshdAvailable = false

	err := applySSHHardening(newFakeHost(), noSSHD)
	if !errors.Is(err, errSSHDNotInstalled) {
		t.Errorf("no sshd = %v", err)
	}

	noInclude := keyedFacts(rootUser)
	noInclude.includeDropIns = false

	err = applySSHHardening(newFakeHost(), noInclude)
	if !errors.Is(err, errNoSSHDInclude) || !strings.Contains(err.Error(), "Include /etc/ssh/sshd_config.d/*.conf") {
		t.Errorf("no Include = %v, want errNoSSHDInclude with the fix", err)
	}
}

func TestApplySSHHardeningFailures(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failPath[sshdDropInDir] = errInjected
	wantInjected(t, applySSHHardening(host, keyedFacts(rootUser)), "mkdir "+sshdDropInDir)

	host = newFakeHost()
	host.failPath[SSHHardeningPath] = errInjected
	wantInjected(t, applySSHHardening(host, keyedFacts(rootUser)), "write "+SSHHardeningPath)

	host = newFakeHost()
	host.failCmd["try-reload-or-restart"] = errInjected
	wantInjected(t, applySSHHardening(host, keyedFacts(rootUser)), "reload sshd")

	err := applySSHHardening(newFakeHost(), keyedFacts("deploy"))
	if err != nil {
		t.Errorf("a keyed non-root user should harden cleanly: %v", err)
	}
}

func TestValidateSSHDConfigReverts(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd["sshd -t"] = errInjected

	err := validateSSHDConfig(host)
	if !errors.Is(err, errSSHDRejected) || !errors.Is(err, errInjected) || !strings.Contains(err.Error(), "reverted") {
		t.Errorf("rejected config = %v, want errSSHDRejected saying it reverted", err)
	}

	if len(host.commandsMatching("rm -f "+SSHHardeningPath)) != 1 {
		t.Errorf("the rejected drop-in was not removed: %v", host.ran)
	}
}

// TestValidateSSHDConfigReportsAFailedRevert is the regression test for the
// revert's own failure being ignored. The old code discarded rm's error and
// always said "reverted", so an invalid drop-in could stay on disk — and break
// the next sshd restart — while the operator was told it had been removed.
func TestValidateSSHDConfigReportsAFailedRevert(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd["sshd -t"] = errInjected
	host.failCmd["rm -f"] = errRmFailed

	err := validateSSHDConfig(host)
	if !errors.Is(err, errSSHDRejected) || !errors.Is(err, errRmFailed) {
		t.Fatalf("failed revert = %v, want both the rejection and rm's error", err)
	}

	if strings.Contains(err.Error(), "reverted") {
		t.Errorf("claimed the change was reverted when rm failed: %v", err)
	}

	if !strings.Contains(err.Error(), "delete "+SSHHardeningPath+" by hand") {
		t.Errorf("error should tell the operator to delete the file: %v", err)
	}
}

func TestEnableAutoUpdates(t *testing.T) {
	t.Parallel()

	for _, manager := range []PackageManager{PkgYum, PkgUnknown, "pacman"} {
		err := enableAutoUpdates(newFakeHost(), manager)
		if !errors.Is(err, errAutoUpdates) {
			t.Errorf("%q: %v, want errAutoUpdates", manager, err)
		}
	}

	host := newFakeHost()
	host.bins["unattended-upgrade"] = "/usr/bin/unattended-upgrade"

	err := enableAutoUpdates(host, PkgApt)
	if err != nil || len(host.ran) != 0 || string(host.files[AutoUpgradesPath]) != autoUpgrades {
		t.Errorf("apt with unattended-upgrades present: err=%v ran=%v", err, host.ran)
	}

	for _, testCase := range []struct {
		frag, context string
	}{
		{"dnf install -y " + rpmNetworkOptions + " dnf-automatic", "install dnf-automatic"},
		{"sed -i", "configure dnf-automatic"},
		{"dnf-automatic.timer", "enable dnf-automatic"},
	} {
		host = newFakeHost()
		host.failCmd[testCase.frag] = errInjected
		wantInjected(t, enableAutoUpdates(host, PkgDnf), testCase.context)
	}
}

func TestDNFAutomaticEnabled(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	if dnfAutomaticEnabled(host) {
		t.Error("no automatic.conf is not enabled")
	}

	host.files[DnfAutomaticConf] = []byte("upgrade_type = default\napply_updates = no\n")
	if dnfAutomaticEnabled(host) {
		t.Error("a non-security config is not enabled")
	}

	host.files[DnfAutomaticConf] = []byte("upgrade_type = security\napply_updates = yes\n")
	if !dnfAutomaticEnabled(host) {
		t.Error("a security config with the timer enabled should be enabled")
	}

	host.failCmd["is-enabled"] = errInjected
	if dnfAutomaticEnabled(host) {
		t.Error("a disabled timer is not enabled")
	}

	if autoUpdatesEnabled(host, PkgYum) || autoUpdatesEnabled(host, PkgUnknown) {
		t.Error("managers without a managed updater are never enabled")
	}
}

func TestFirewallEnabled(t *testing.T) {
	t.Parallel()

	if firewallEnabled(newFakeHost(), PkgApt, webOf(WebAccessAnywhere)) {
		t.Error("without sshd the SSH port is unknown, so the firewall can't be satisfied")
	}

	if firewallEnabled(aptHost(), PkgUnknown, webOf(WebAccessAnywhere)) {
		t.Error("no package manager means no managed firewall")
	}

	host := dnfHost()
	host.outputs["firewall-cmd --list-ports"] = "443/udp"
	host.outputs["firewall-cmd --list-services"] = "ssh http https"

	if !firewallEnabled(host, PkgDnf, webOf(WebAccessAnywhere)) {
		t.Error("firewalld admitting ssh, http and https should be satisfied")
	}

	for _, frag := range []string{"--state", "--list-ports", "--list-services"} {
		failing := dnfHost()
		failing.outputs["firewall-cmd --list-services"] = "ssh http https"
		failing.failCmd[frag] = errInjected

		if firewallEnabled(failing, PkgYum, webOf(WebAccessAnywhere)) {
			t.Errorf("firewall-cmd %s failing should not count as satisfied", frag)
		}
	}
}

func TestEnableFirewall(t *testing.T) {
	t.Parallel()

	err := enableFirewall(newFakeHost(), PkgApt, webOf(WebAccessAnywhere))
	if !errors.Is(err, errSSHDNotFound) || !strings.Contains(err.Error(), "could lock you out") {
		t.Errorf("unknown SSH port = %v", err)
	}

	for _, manager := range []PackageManager{PkgUnknown, "pacman"} {
		err = enableFirewall(aptHost(), manager, webOf(WebAccessAnywhere))
		if !errors.Is(err, errNoFirewall) {
			t.Errorf("%q: %v, want errNoFirewall", manager, err)
		}
	}

	host := aptHost()
	host.bins["ufw"] = "/usr/sbin/ufw"
	host.outputs["ufw show added"] = ufwAddedOpen
	host.failCmd["ufw --force enable"] = errInjected
	wantInjected(t, enableFirewall(host, PkgApt, webOf(WebAccessAnywhere)), "enable ufw")

	if len(host.commandsMatching(aptGet+" install -y ufw")) != 0 {
		t.Error("reinstalled ufw on a host that has it")
	}
}

func TestEnableFirewalld(t *testing.T) {
	t.Parallel()

	// Install fails and firewall-cmd isn't there: nothing to enable.
	host := dnfHost()
	host.failCmd["install -y "+rpmNetworkOptions+" firewalld"] = errInjected
	wantInjected(t, enableFirewalld(host, PkgDnf, []int{22}, webOf(WebAccessAnywhere)), "install firewalld")

	// Install fails but firewalld is already present: carry on.
	host = dnfHost()
	host.bins["firewall-cmd"] = "/usr/bin/firewall-cmd"
	host.failCmd["install -y "+rpmNetworkOptions+" firewalld"] = errInjected

	err := enableFirewalld(host, PkgDnf, []int{22}, webOf(WebAccessAnywhere))
	if err != nil {
		t.Errorf("an existing firewalld should be used when the install fails: %v", err)
	}

	host = dnfHost()
	host.failCmd["firewall-cmd --reload"] = errInjected
	wantInjected(t, enableFirewalld(host, PkgYum, []int{22}, webOf(WebAccessAnywhere)), "enable firewalld")
}

func TestFirewallScripts(t *testing.T) {
	t.Parallel()

	ufw := ufwScript([]int{22, 2222}, ufwWebRules(WebAccessAnywhere, cloudflareRanges()), nil)
	for _, want := range []string{"ufw allow 22/tcp", "ufw allow 2222/tcp", "ufw allow 443/udp"} {
		if !strings.Contains(ufw, want) {
			t.Errorf("ufw script missing %q:\n%s", want, ufw)
		}
	}

	firewalld := firewalldScript([]int{2222}, webOf(WebAccessAnywhere))
	for _, want := range []string{`FW="firewall-offline-cmd"`, `FW="firewall-cmd --permanent"`, "$FW --add-port=2222/tcp"} {
		if !strings.Contains(firewalld, want) {
			t.Errorf("firewalld script missing %q:\n%s", want, firewalld)
		}
	}
}

func TestBaselineStepFailure(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd["--init-baseline"] = errInjected
	wantInjected(t, applyErr(t, host, baselineStep()), "record security baseline")
}
