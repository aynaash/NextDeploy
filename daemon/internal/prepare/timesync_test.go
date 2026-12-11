package prepare

import (
	"errors"
	"strings"
	"testing"
)

// unitsHost is a fakeHost whose `systemctl is-active` answers from a set,
// so a test can say exactly which time daemon is running.
type unitsHost struct {
	*fakeHost

	active map[string]bool
}

func (host *unitsHost) Run(name string, args ...string) (string, error) {
	const isActiveArgs = 3 // is-active --quiet <unit>.
	if name == "systemctl" && len(args) == isActiveArgs && args[0] == "is-active" {
		if host.active[args[2]] {
			return "", nil
		}

		return "", errInjected
	}

	return host.fakeHost.Run(name, args...)
}

func newUnitsHost(base *fakeHost, active ...string) *unitsHost {
	host := &unitsHost{fakeHost: base, active: map[string]bool{}}
	for _, unit := range active {
		host.active[unit] = true
	}

	return host
}

// TestTimeSyncStepKeepsAnExistingTimeDaemon: a host already running chrony
// or ntpd keeps it; prepare doesn't start a second daemon to fight it.
func TestTimeSyncStepKeepsAnExistingTimeDaemon(t *testing.T) {
	for _, unit := range []string{"chronyd", "chrony", "ntpd", "ntp", "ntpsec", "openntpd", "systemd-timesyncd"} {
		host := newUnitsHost(aptHost(), unit)
		if !timeSyncStep(PkgApt).Done(host) {
			t.Errorf("%s active: the step must count as done", unit)
		}
	}
}

// TestTimeSyncStepEnablesTimesyncd: with no time daemon, apt hosts get
// systemd-timesyncd (installed if missing), RHEL-family hosts chrony.
func TestTimeSyncStepEnablesTimesyncd(t *testing.T) {
	tests := []struct {
		name    string
		manager PackageManager
		want    []string
		notWant string
	}{
		{
			name: "apt", manager: PkgApt,
			want:    []string{"systemctl enable --now systemd-timesyncd", "install -y -qq systemd-timesyncd"},
			notWant: "chrony",
		},
		{
			name: "dnf", manager: PkgDnf,
			want:    []string{"systemctl enable --now chronyd", "dnf install -y -q"},
			notWant: "timesyncd",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			host := newUnitsHost(aptHost())
			step := timeSyncStep(testCase.manager)

			if step.Done(host) {
				t.Fatal("no time daemon active: the step must not count as done")
			}

			if !step.Optional {
				t.Error("a host without time sync still serves: the step must be optional")
			}

			err := step.Apply(host)
			if err != nil {
				t.Fatal(err)
			}

			script := strings.Join(host.ran, "\n")
			for _, want := range testCase.want {
				if !strings.Contains(script, want) {
					t.Errorf("script missing %q:\n%s", want, script)
				}
			}

			if strings.Contains(script, testCase.notWant) {
				t.Errorf("script must not mention %q:\n%s", testCase.notWant, script)
			}
		})
	}
}

// TestClockSyncedStepWarnsWhenUnsynchronized: timedatectl saying the clock
// isn't synchronized is a warning, never a failed prepare.
func TestClockSyncedStepWarnsWhenUnsynchronized(t *testing.T) {
	step := clockSyncedStep()
	if !step.Optional {
		t.Error("an unsynchronized clock must warn, not fail the prepare")
	}

	for answer, wantDone := range map[string]bool{"yes\n": true, "no\n": false} {
		host := aptHost()
		host.outputs["timedatectl show --property=NTPSynchronized --value"] = answer

		if step.Done(host) != wantDone {
			t.Errorf("NTPSynchronized=%q: done = %v, want %v", answer, !wantDone, wantDone)
		}

		if !wantDone {
			err := step.Apply(host)
			if !errors.Is(err, errClockNotSynced) {
				t.Errorf("Apply = %v, want errClockNotSynced", err)
			}
		}
	}

	// No timedatectl (not systemd): nothing to report on.
	host := aptHost()
	host.failCmd["timedatectl"] = errInjected

	if !step.Done(host) {
		t.Error("without timedatectl the step can't tell, so it must not warn")
	}
}

// TestPlanAlwaysSyncsTheClock: the clock matters with or without hardening
// (cache entries and TLS compare timestamps), so both steps are always there.
func TestPlanAlwaysSyncsTheClock(t *testing.T) {
	opts := defaultOptions()
	opts.SkipRuntimes, opts.SkipHardening = true, true

	plan := buildPlan(PkgApt, opts, defaultSocketWait())

	names := make([]string, 0, len(plan))
	for i := range plan {
		names = append(names, plan[i].Name)
	}

	joined := strings.Join(names, "\n")
	for _, want := range []string{timeSyncStepName, clockSyncedStepName} {
		if !strings.Contains(joined, want) {
			t.Errorf("plan missing %q:\n%s", want, joined)
		}
	}
}
