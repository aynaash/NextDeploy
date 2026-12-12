package prepare

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestGatherSSHFactsWithoutSSHD: with no sshd on the host there is nothing to
// harden, so prepare must not interrogate sshd_config or authorized_keys and
// must report sshd as unavailable with root as the connecting user.
func TestGatherSSHFactsWithoutSSHD(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.files["/root/.ssh/authorized_keys"] = []byte("ssh-ed25519 AAAAC3Nza operator@laptop\n")

	facts := gatherSSHFacts(host)

	want := sshFacts{
		connectingUser: rootUser,
		connectingKeys: false,
		rootKeys:       false,
		includeDropIns: false,
		sshdAvailable:  false,
	}
	if facts != want {
		t.Errorf("facts = %+v, want %+v", facts, want)
	}

	if len(host.ran) != 0 {
		t.Errorf("no sshd: ran %q, want no commands", host.ran)
	}
}

// TestNodeStepFailsWhenNodeIsNotOnPath: the installer "succeeds" but no node
// binary appears, so the step must fail naming the missing binary instead of
// going on to check a version that isn't there.
func TestNodeStepFailsWhenNodeIsNotOnPath(t *testing.T) {
	t.Parallel()

	host := newFakeHost()

	err := applyErr(t, host, nodeStep(PkgApt))
	if !errors.Is(err, errNotOnPath) {
		t.Fatalf("node missing after install = %v, want errNotOnPath", err)
	}

	if !strings.Contains(err.Error(), "node "+errNotOnPath.Error()) {
		t.Errorf("error %q should name node", err)
	}

	if got := host.commandsMatching("--version"); len(got) != 0 {
		t.Errorf("checked a version after the link failed: %q", got)
	}
}

// TestEnableAutoUpdatesAptInstallFailure: on apt without unattended-upgrades,
// a failed install is reported and the config file is not written.
func TestEnableAutoUpdatesAptInstallFailure(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd[aptGet+" install -y unattended-upgrades"] = errInjected

	wantInjected(t, enableAutoUpdates(host, PkgApt), "install unattended-upgrades")

	if _, ok := host.files[AutoUpgradesPath]; ok {
		t.Errorf("wrote %s although the install failed", AutoUpgradesPath)
	}
}

// TestFirewallStepNameUnknownAccess: an access mode the switch does not name
// falls back to the open-firewall step name.
func TestFirewallStepNameUnknownAccess(t *testing.T) {
	t.Parallel()

	if got := firewallStepName(WebAccessProxies + 1); got != firewallStepOpen {
		t.Errorf("firewallStepName(out of range) = %q, want %q", got, firewallStepOpen)
	}
}

// TestUFWEnabledStatusFailure: when `ufw status` fails the firewall does not
// count as enabled, and the added rules are never queried.
func TestUFWEnabledStatusFailure(t *testing.T) {
	t.Parallel()

	host := aptHost()
	host.bins["ufw"] = "/usr/sbin/ufw"
	host.outputs["ufw show added"] = ufwAddedOpen
	host.failCmd["ufw status"] = errInjected

	if firewallEnabled(host, PkgApt, webOf(WebAccessAnywhere)) {
		t.Error("ufw status failing should not count as enabled")
	}

	if got := host.commandsMatching("ufw show added"); len(got) != 0 {
		t.Errorf("queried added rules after ufw status failed: %q", got)
	}
}

// TestEnableUFWInstallFailure: on a host without ufw, a failed install stops
// the step before any rule is touched.
func TestEnableUFWInstallFailure(t *testing.T) {
	t.Parallel()

	host := aptHost()
	host.failCmd[aptGet+" install -y ufw"] = errInjected

	wantInjected(t, enableFirewall(host, PkgApt, webOf(WebAccessAnywhere)), "install ufw")

	if got := host.commandsMatching("ufw show added"); len(got) != 0 {
		t.Errorf("queried ufw after its install failed: %q", got)
	}
}

// TestInstallVerifiedCaddyTempDirFailure: when no private download directory
// can be made, the error says so and nothing is downloaded. It sets TMPDIR,
// so it cannot run in parallel.
func TestInstallVerifiedCaddyTempDirFailure(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

	host := newFakeHost()

	err := installVerifiedCaddy(host, testCaddyBuild(), "/usr/bin/caddy")
	if err == nil || !strings.Contains(err.Error(), "create a private download directory") {
		t.Fatalf("err = %v, want the download-directory failure", err)
	}

	if len(host.ran) != 0 {
		t.Errorf("ran %q although there was nowhere to download to", host.ran)
	}
}

// TestTimeSyncStepWithoutPackageManager: with no package manager prepare
// can't install timesyncd, so it only tries to enable a unit that may already
// be installed, and reports that attempt's failure.
func TestTimeSyncStepWithoutPackageManager(t *testing.T) {
	t.Parallel()

	host := newUnitsHost(newFakeHost())

	err := timeSyncStep(PkgUnknown).Apply(host)
	if err != nil {
		t.Fatalf("Apply = %v", err)
	}

	want := []string{"systemctl enable --now " + timesyncdUnit}
	if len(host.ran) != 1 || host.ran[0] != want[0] {
		t.Errorf("ran %q, want exactly %q (no install fallback)", host.ran, want)
	}

	failing := newUnitsHost(newFakeHost())
	failing.failCmd["systemctl enable --now"] = errInjected
	wantInjected(t, timeSyncStep(PkgUnknown).Apply(failing), "enable "+timesyncdUnit)
}

// TestClockSyncedStepApplyWhenSynced: the clock synced by the time Apply runs
// (a time daemon the plan just started caught up) is not a warning.
func TestClockSyncedStepApplyWhenSynced(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.outputs["timedatectl show --property=NTPSynchronized"] = "yes\n"

	err := clockSyncedStep().Apply(host)
	if err != nil {
		t.Errorf("synchronized clock: Apply = %v, want nil", err)
	}
}
