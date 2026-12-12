package prepare

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
)

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))

	return hex.EncodeToString(sum[:])
}

// TestShellScriptBytesAreUnchanged pins the exact bytes of every shell script
// that was restructured in Go (split across literals for the line limit, or
// moved out of a closure into a constant). The hashes were taken from the
// scripts as they were before the restructuring: if one of these fails, the
// script a root shell runs has changed, which must be deliberate. The Caddy
// scripts were re-pinned when every package-manager call gained its network
// retry and timeout options (aptGet, rpmNetworkOptions). The Coraza script
// is gone: prepare now installs the release's signed Caddy build in Go.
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
		{"caddy apt", script(PkgApt), "5566a06ea5bb02d3ee1f425d245b40162726039b4e307a0b9090ffaff1495382"},
		{"caddy dnf", script(PkgDnf), "d62dc79eb063539f8bf3db1fd18704cb6b006b4b182c97773c359b88eb867ade"},
		{"caddy yum", script(PkgYum), "e370263913b31e57edfff91f08ea24414fcf664901f6c9266e2086ddb700ba71"},
		{"doppler", dopplerScript, "be11f5a5bb43f5e3dbbcb6496eabae121ff7b17c4dea1645d6b93deed193dad1"},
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

// A running Caddy keeps the groups it started with, so adding the group must
// restart it (not reload: a reload keeps the process), or every
// /_next/static file 403s until the next restart.
func TestCaddyGroupStepRestartsARunningCaddy(t *testing.T) {
	t.Parallel()

	const restart = "systemctl restart caddy"

	host := newFakeHost()
	host.users[caddyAccount] = true

	err := applyErr(t, host, caddyGroupStep())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}

	if got := host.commandsMatching(restart); len(got) != 1 {
		t.Errorf("running Caddy restarted %d times after usermod, want 1: %v", len(got), host.ran)
	}

	if got := host.commandsMatching("reload"); len(got) != 0 {
		t.Errorf("reloaded Caddy, which keeps its old groups: %v", got)
	}

	// Caddy not running: the later start step starts it with the new groups.
	host = newFakeHost()
	host.users[caddyAccount] = true
	host.failCmd["systemctl is-active --quiet caddy"] = errInjected

	err = applyErr(t, host, caddyGroupStep())
	if err != nil || len(host.commandsMatching(restart)) != 0 {
		t.Errorf("stopped Caddy: err %v, commands %v; want no restart", err, host.ran)
	}

	// A failed restart is the step's failure: Caddy would keep 403ing assets.
	host = newFakeHost()
	host.users[caddyAccount] = true
	host.failCmd[restart] = errInjected
	wantInjected(t, applyErr(t, host, caddyGroupStep()), "restart Caddy")

	// Already a member: Done, so nothing runs and Caddy is not restarted.
	host = newFakeHost()
	host.users[caddyAccount] = true
	host.memberships[caddyAccount] = []string{ServiceGroup}

	if !caddyGroupStep().Done(host) {
		t.Error("caddy already in the group should be Done")
	}
}

func TestCorazaStep(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.bins[caddyAccount] = "/usr/bin/caddy"
	host.failCmd["fetch-release"] = errInjected
	wantInjected(t, applyErr(t, host, corazaStep(testCaddyBuild())), "Coraza")

	if len(host.commandsMatching("try-restart")) != 0 || len(host.commandsMatching("install -m 0755")) != 0 {
		t.Errorf("installed or restarted Caddy after a failed fetch: %v", host.ran)
	}

	// A failed try-restart is not the step's failure: the start step later
	// checks is-active and reports it.
	host = newFakeHost()
	host.bins[caddyAccount] = "/usr/bin/caddy"
	host.failCmd["try-restart"] = errInjected

	err := applyErr(t, host, corazaStep(testCaddyBuild()))
	if err != nil {
		t.Errorf("a failed best-effort restart failed the step: %v", err)
	}

	if len(host.commandsMatching("systemctl try-restart caddy")) != 1 {
		t.Errorf("Caddy was not restarted after the module install: %v", host.ran)
	}

	// No caddy on PATH: nothing to replace.
	host = newFakeHost()

	err = applyErr(t, host, corazaStep(testCaddyBuild()))
	if !errors.Is(err, errCaddyNotOnPath) {
		t.Errorf("without caddy err = %v, want errCaddyNotOnPath", err)
	}
}

func TestCorazaStepDoneNeedsTheDNSModules(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name, modules string
		want          bool
	}{
		{"coraza only (an older prepare)", "http.handlers.waf\n", false},
		{"coraza and cloudflare", "http.handlers.waf\ndns.providers.cloudflare\n", true},
		{"cloudflare only", "dns.providers.cloudflare\n", false},
	} {
		host := newFakeHost()
		host.outputs["caddy list-modules"] = testCase.modules

		if got := corazaStep(testCaddyBuild()).Done(host); got != testCase.want {
			t.Errorf("%s: Done = %v, want %v", testCase.name, got, testCase.want)
		}
	}

	host := newFakeHost()
	host.failCmd["caddy list-modules"] = errInjected

	if hasDNSModules(host) {
		t.Error("a failed list-modules counted as having the DNS modules")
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
	if caddyfileSeeded(host) {
		t.Error("the seed without its ban file is not seeded: Caddy rejects a missing import")
	}

	host.files[caddy.BanFilePath] = []byte(caddy.BanSnippet(nil))
	if !caddyfileSeeded(host) {
		t.Error("the seed itself should count as seeded")
	}
}

// TestDesiredCaddyfileAddsTheBanImport covers a host seeded before fail2ban
// banned in Caddy: it gains the ban import ahead of the fragments and keeps
// its Cloudflare trust and its own additions.
func TestDesiredCaddyfileAddsTheBanImport(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	old := caddy.GlobalOptionsFor(caddy.ClientIPCloudflare) + "\nexample.org {\n}\n" + caddyFragmentImport()
	host.files[CaddyfilePath] = []byte(old)
	host.files[caddy.BanFilePath] = []byte(caddy.BanSnippet(nil))

	if caddyfileSeeded(host) {
		t.Fatal("a Caddyfile without the ban import is not seeded")
	}

	want := caddy.GlobalOptionsFor(caddy.ClientIPCloudflare) + "\nexample.org {\n}\n" +
		caddyBanImport() + caddyFragmentImport()
	if got := desiredCaddyfile(host); got != want {
		t.Fatalf("desiredCaddyfile =\n%s\nwant\n%s", got, want)
	}
}

// TestCaddyfileStepWritesTheBanFile checks the seed step creates an empty
// ban file and never overwrites bans fail2ban wrote.
func TestCaddyfileStepWritesTheBanFile(t *testing.T) {
	t.Parallel()

	host := newFakeHost()

	err := caddyfileStep().Apply(host)
	if err != nil {
		t.Fatal(err)
	}

	if got := string(host.files[caddy.BanFilePath]); got != caddy.BanSnippet(nil) {
		t.Fatalf("ban file = %q, want the empty snippet", got)
	}

	if !caddyfileSeeded(host) {
		t.Error("after Apply the Caddyfile should be seeded")
	}

	bans := caddy.BanSnippet([]netip.Addr{netip.MustParseAddr("203.0.113.9")})
	host.files[caddy.BanFilePath] = []byte(bans)

	err = caddyfileStep().Apply(host)
	if err != nil {
		t.Fatal(err)
	}

	if got := string(host.files[caddy.BanFilePath]); got != bans {
		t.Fatalf("ban file = %q, want the existing bans kept", got)
	}

	host.failPath[caddy.BanFilePath] = errInjected
	delete(host.files, caddy.BanFilePath)
	wantInjected(t, caddyfileStep().Apply(host), "write "+caddy.BanFilePath)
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
