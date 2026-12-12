package prepare

import (
	"errors"
	"fmt"
	"strings"
)

// Step names, also used by the tests to find them in the plan.
const (
	timeSyncStepName    = "Keep the clock in sync (NTP)"
	clockSyncedStepName = "Check the clock is synchronized"
	timesyncdUnit       = "systemd-timesyncd"
	chronyUnit          = "chronyd"
	chronyPackage       = "chrony"
)

// errClockNotSynced is the warning an unsynchronized clock gets.
var errClockNotSynced = errors.New("timedatectl reports the clock is not synchronized yet")

// timeDaemonUnits are the NTP clients prepare leaves alone when one is
// already running: starting a second one would fight it over the clock.
func timeDaemonUnits() []string {
	return []string{timesyncdUnit, chronyUnit, chronyPackage, "ntpd", "ntp", "ntpsec", "openntpd"}
}

// timeSyncStep keeps the clock synced. A server whose clock drifts stamps
// cache entries ('use cache' compares stored timestamps against now), TLS
// checks and logs wrong, so a host with no NTP client gets one: the one
// systemd ships on apt hosts, chrony (the distro default) on RHEL-family.
func timeSyncStep(manager PackageManager) Step {
	return Step{
		Name: timeSyncStepName,
		Done: func(host Host) bool {
			for _, unit := range timeDaemonUnits() {
				if unitActive(host, unit) {
					return true
				}
			}

			return false
		},
		Apply: func(host Host) error {
			unit, pkg := timesyncdUnit, timesyncdUnit
			if manager == PkgDnf || manager == PkgYum {
				unit, pkg = chronyUnit, chronyPackage
			}

			enable := "systemctl enable --now " + unit

			install, err := installCmd(manager, pkg)
			if err != nil {
				// No package manager: the unit may still be there.
				return runScript(host, "enable "+unit, enable)
			}

			// Enable it if it is installed, otherwise install it first.
			return runScript(host, "enable "+unit,
				enable+" 2>/dev/null || { "+install+" && "+enable+"; }")
		},
		// A host whose clock isn't synced still serves traffic.
		Optional: true,
	}
}

// clockSynced reports false only when timedatectl says the clock is not
// synchronized: a host without timedatectl gives no answer to warn about.
func clockSynced(host Host) bool {
	out, err := host.Run("timedatectl", "show", "--property=NTPSynchronized", "--value")
	if err != nil {
		return true
	}

	return strings.TrimSpace(out) != "no"
}

// clockSyncedStep warns when the clock is not synchronized. It runs late in
// the plan, so a time daemon the plan just started has had time to sync.
func clockSyncedStep() Step {
	return Step{
		Name: clockSyncedStepName,
		Done: clockSynced,
		Apply: func(host Host) error {
			if clockSynced(host) {
				return nil
			}

			return fmt.Errorf("%w: check `timedatectl timesync-status` and that UDP 123 out is allowed",
				errClockNotSynced)
		},
		Optional: true,
	}
}
