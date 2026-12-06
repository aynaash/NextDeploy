package prepare

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))

	return hex.EncodeToString(sum[:])
}

// TestShellScriptBytesAreUnchanged pins the exact bytes of every shell script
// that was restructured in Go (split across literals for the line limit, or
// moved out of a closure into a constant). The hashes were taken from the
// scripts as they were before the restructuring: if one of these fails, the
// script a root shell runs has changed, which must be deliberate.
func TestShellScriptBytesAreUnchanged(t *testing.T) {
	t.Parallel()

	script := func(manager PackageManager) string {
		out, err := caddyInstallScript(manager)
		if err != nil {
			t.Fatalf("caddyInstallScript(%q): %v", manager, err)
		}

		return out
	}

	for _, testCase := range []struct {
		name, script, want string
	}{
		{"caddy apt", script(PkgApt), "a7528ad7c5636f88b2250594d26067638ead44567d73aa03287b781b9c58580c"},
		{"caddy dnf", script(PkgDnf), "d300e70fd7a31413e33eb3328225c8b73cfea2f49d256182399e11a0368a2ed1"},
		{"caddy yum", script(PkgYum), "52524e17a7bf70454597ec2df9cb486302d17ffbf97cbd0e077685e45fa7da26"},
		{"coraza", corazaScript, "9d4a81de6be98c4dff41c70d76092b615b8a32a43f6def0dd7068bb094210138"},
		{"doppler", dopplerScript, "abb8281c4239fd736d6c35f97d73d70dc2a191b418030c3917eda3244e3d6c61"},
		{"dnf-automatic sed", dnfAutomaticSed, "51c8af298f4bc244248a4a9e71e9dc96c6edcf31867384687a73b0f33e9b4bc5"},
	} {
		if got := sha256Hex(testCase.script); got != testCase.want {
			t.Errorf("%s script changed (sha256 %s):\n%s", testCase.name, got, testCase.script)
		}
	}
}

func TestCaddyInstallScriptUnrecognizedManager(t *testing.T) {
	t.Parallel()

	_, err := caddyInstallScript(PackageManager("pacman"))
	if !errors.Is(err, errNoPackageManager) || !strings.Contains(err.Error(), "pacman") {
		t.Errorf("unrecognized manager = %v, want errNoPackageManager naming it", err)
	}
}

func TestDopplerStepFailure(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd["cli.doppler.com"] = errInjected
	wantInjected(t, applyErr(t, host, dopplerStep()), "install Doppler CLI")
}

func TestCaddyInstallStepFailures(t *testing.T) {
	t.Parallel()

	err := applyErr(t, newFakeHost(), caddyInstallStep(PkgUnknown))
	if !errors.Is(err, errNoPackageManager) {
		t.Errorf("no manager = %v", err)
	}

	host := newFakeHost()
	host.failCmd["dl.cloudsmith.io"] = errInjected
	wantInjected(t, applyErr(t, host, caddyInstallStep(PkgApt)), "install Caddy")

	// The installer "succeeds" but no caddy appears.
	err = applyErr(t, newFakeHost(), caddyInstallStep(PkgApt))
	if !errors.Is(err, errCaddyNotOnPath) {
		t.Errorf("installer without a binary = %v, want errCaddyNotOnPath", err)
	}
}

func TestCaddyGroupStep(t *testing.T) {
	t.Parallel()

	err := applyErr(t, newFakeHost(), caddyGroupStep())
	if !errors.Is(err, errNoCaddyUser) || !strings.Contains(err.Error(), ServiceGroup) {
		t.Errorf("no caddy user = %v, want errNoCaddyUser naming the group", err)
	}

	host := newFakeHost()
	host.users[caddyAccount] = true
	host.failCmd["usermod"] = errInjected
	wantInjected(t, applyErr(t, host, caddyGroupStep()), "add caddy to the "+ServiceGroup+" group")
}

func TestCorazaStep(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd["caddyserver.com/api/download"] = errInjected
	wantInjected(t, applyErr(t, host, corazaStep()), "Coraza")

	if len(host.commandsMatching("try-restart")) != 0 {
		t.Error("restarted Caddy after a failed module install")
	}

	// A failed try-restart is not the step's failure: the start step later
	// checks is-active and reports it.
	host = newFakeHost()
	host.failCmd["try-restart"] = errInjected

	err := applyErr(t, host, corazaStep())
	if err != nil {
		t.Errorf("a failed best-effort restart failed the step: %v", err)
	}

	if len(host.commandsMatching("systemctl try-restart caddy")) != 1 {
		t.Errorf("Caddy was not restarted after the module install: %v", host.ran)
	}
}

func TestHasCorazaModule(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name    string
		modules string
		fail    bool
		want    bool
	}{
		{"module id", "http.handlers.waf\n", false, true},
		{"directive", "Coraza_WAF\n", false, true},
		{"absent", "http.handlers.file_server\n", false, false},
		{"list fails", "", true, false},
	} {
		host := newFakeHost()
		host.outputs["caddy list-modules"] = testCase.modules

		if testCase.fail {
			host.failCmd["caddy list-modules"] = errInjected
		}

		if got := hasCorazaModule(host); got != testCase.want {
			t.Errorf("%s: hasCorazaModule = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestDesiredCaddyfile(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	if got := desiredCaddyfile(host); got != mainCaddyfile() {
		t.Error("no Caddyfile should be seeded with mainCaddyfile")
	}

	// Not a NextDeploy Caddyfile (no import of the fragment dir): replaced.
	host.files[CaddyfilePath] = []byte("example.com {\n\trespond \"hi\"\n}\n")
	if got := desiredCaddyfile(host); got != mainCaddyfile() {
		t.Errorf("a foreign Caddyfile should be replaced with the seed, got:\n%s", got)
	}

	if caddyfileSeeded(host) {
		t.Error("a foreign Caddyfile is not seeded")
	}

	host.files[CaddyfilePath] = []byte(mainCaddyfile())
	if !caddyfileSeeded(host) {
		t.Error("the seed itself should count as seeded")
	}
}

func TestCaddyfileStepFailures(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failPath[CaddyFragmentDir] = errInjected
	wantInjected(t, applyErr(t, host, caddyfileStep()), "mkdir "+CaddyFragmentDir)

	host = newFakeHost()
	host.failPath[CaddyfilePath] = errInjected
	wantInjected(t, applyErr(t, host, caddyfileStep()), "write "+CaddyfilePath)
}

func TestCaddyServiceStep(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	if !caddyServiceStep().Done(host) {
		t.Error("is-active succeeding should count as running")
	}

	err := applyErr(t, host, caddyServiceStep())
	if err != nil || len(host.commandsMatching("systemctl enable --now caddy")) != 1 {
		t.Errorf("err=%v ran=%v; want caddy enabled", err, host.ran)
	}

	host = newFakeHost()
	host.failCmd["daemon-reload"] = errInjected
	wantInjected(t, applyErr(t, host, caddyServiceStep()), "reload systemd")

	if caddyServiceStep().Done(&failingRunHost{fakeHost: newFakeHost()}) {
		t.Error("is-active failing should not count as running")
	}

	host = newFakeHost()
	host.failCmd["enable --now caddy"] = errInjected
	wantInjected(t, applyErr(t, host, caddyServiceStep()), "enable and start Caddy")
}

// failingRunHost fails every Run, as on a host where systemctl is broken.
type failingRunHost struct {
	*fakeHost
}

func (*failingRunHost) Run(string, ...string) (string, error) { return "", errInjected }

func TestEnsureCaddyServiceFailures(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		frag, context string
	}{
		{"groupadd", "create caddy group"},
		{"useradd", "create caddy user"},
		{"daemon-reload", "reload systemd"},
	} {
		host := newFakeHost()
		host.onRun = installEverything
		host.failCmd[testCase.frag] = errInjected
		wantInjected(t, ensureCaddyService(host), testCase.context)
	}

	host := newFakeHost()
	host.failPath[CaddyUnitPath] = errInjected
	host.groups[caddyAccount] = true
	host.users[caddyAccount] = true
	wantInjected(t, ensureCaddyService(host), "write "+CaddyUnitPath)
}

func TestDaemonConfig(t *testing.T) {
	t.Parallel()

	if got := daemonConfig("abc"); got != "{\n  \"security_secret\": \"abc\"\n}\n" {
		t.Errorf("daemonConfig = %q", got)
	}

	host := newFakeHost()
	host.failPath[DaemonConfDir] = errInjected
	wantInjected(t, applyErr(t, host, daemonConfigStep()), "mkdir "+DaemonConfDir)

	host = newFakeHost()
	host.failPath[DaemonConfPath] = errInjected
	wantInjected(t, applyErr(t, host, daemonConfigStep()), "write "+DaemonConfPath)
}

func TestRandomHex(t *testing.T) {
	t.Parallel()

	first, err := randomHex(secretBytes)
	if err != nil || len(first) != 2*secretBytes {
		t.Fatalf("randomHex = %q, %v", first, err)
	}

	second, err := randomHex(secretBytes)
	if err != nil || second == first {
		t.Errorf("two secrets were equal or failed: %v", err)
	}
}

func TestDaemonUnitStepFailures(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failPath[DaemonUnitPath] = errInjected
	wantInjected(t, applyErr(t, host, daemonUnitStep()), "write "+DaemonUnitPath)

	host = newFakeHost()
	host.failCmd["daemon-reload"] = errInjected
	wantInjected(t, applyErr(t, host, daemonUnitStep()), "reload systemd")

	host = newFakeHost()
	host.failCmd["try-restart"] = errInjected

	err := applyErr(t, host, daemonUnitStep())
	if err != nil {
		t.Errorf("a failed best-effort restart failed the unit step: %v", err)
	}
}

func TestDaemonStartStepFailures(t *testing.T) {
	t.Parallel()

	fast := socketWait{timeout: 20 * time.Millisecond, poll: time.Millisecond}

	host := newFakeHost()
	host.failCmd["enable --now nextdeployd"] = errInjected
	wantInjected(t, applyErr(t, host, daemonStartStep(fast)), "enable and start nextdeployd")

	err := applyErr(t, newFakeHost(), daemonStartStep(fast))
	if !errors.Is(err, errSocketTimeout) || !strings.Contains(err.Error(), "journalctl -u nextdeployd") {
		t.Errorf("never-bound socket = %v, want errSocketTimeout pointing at the logs", err)
	}

	host = newFakeHost()
	host.onRun = installEverything
	chownFails := &chownFailHost{fakeHost: host, path: DaemonSockPath}
	wantInjected(t, daemonStartStep(fast).Apply(chownFails), "chown "+DaemonSockPath)

	host = newFakeHost()
	host.onRun = installEverything
	host.failCmd["chmod 0660"] = errInjected
	wantInjected(t, applyErr(t, host, daemonStartStep(fast)), "chmod "+DaemonSockPath)
}

func TestWaitForSocketReturnsAsSoonAsItAppears(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	appearing := &appearingHost{fakeHost: host, after: 3, checks: 0, path: DaemonSockPath}

	err := waitForSocket(appearing, DaemonSockPath, socketWait{timeout: time.Second, poll: time.Millisecond})
	if err != nil {
		t.Fatalf("socket appeared but wait failed: %v", err)
	}

	if appearing.checks != 3 {
		t.Errorf("checked %d times, want 3", appearing.checks)
	}
}

// appearingHost reports path as existing from the after-th check on, like a
// daemon that binds its socket a moment after systemd returns.
type appearingHost struct {
	*fakeHost

	after  int
	checks int
	path   string
}

func (host *appearingHost) Exists(path string) bool {
	if path != host.path {
		return host.fakeHost.Exists(path)
	}

	host.checks++

	return host.checks >= host.after
}
