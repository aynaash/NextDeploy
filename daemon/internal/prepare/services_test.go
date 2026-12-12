package prepare

import (
	"bytes"
	"errors"
	"io"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// dnfHost is a plausible bare RHEL-family box.
func dnfHost() *fakeHost {
	host := newFakeHost()
	host.bins["dnf"] = "/usr/bin/dnf"
	host.bins["sh"] = "/bin/sh"
	withSSHD(host)

	return host
}

// TestPrepareProvisionsTheEdgeAndControlPlane is the regression test for the
// gap this file closes: the plan installed runtimes and directories but neither
// Caddy nor the daemon, so `nextdeploy ship` got all the way to the Caddy stage
// of activateRelease before discovering the host was never fully provisioned.
func TestPrepareProvisionsTheEdgeAndControlPlane(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed on a bare host:\n%s", report.Summary())
	}

	if _, ok := host.LookPath("caddy"); !ok {
		t.Error("Caddy was never installed — every deploy would fail at the Caddy stage")
	}

	if _, ok := host.files[CaddyfilePath]; !ok {
		t.Errorf("%s was not seeded — Caddy has nothing valid to start against", CaddyfilePath)
	}

	if !host.dirs[CaddyFragmentDir] {
		t.Errorf("%s was not created — the import directive would dangle", CaddyFragmentDir)
	}

	for _, path := range []string{
		CaddyLogDir,
		CaddyLogDir + "/access.log",
		CaddyLogDir + "/audit.log",
		CaddyLogDir + "/debug.log",
	} {
		if !host.Exists(path) {
			t.Errorf("%s was not created for Caddy", path)
		}

		if got := host.owners[path]; got != "caddy:caddy" {
			t.Errorf("%s owned by %q, want caddy:caddy", path, got)
		}
	}

	if _, ok := host.files[DaemonConfPath]; !ok {
		t.Errorf("%s was not written — the daemon would have no HMAC secret", DaemonConfPath)
	}

	if _, ok := host.files[DaemonUnitPath]; !ok {
		t.Errorf("%s was not written — nextdeployd would never run as a service", DaemonUnitPath)
	}
}

func TestPrepareRepairsCaddyLogOwnershipOnRerun(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything
	host.dirs[CaddyLogDir] = true
	host.dirs[CaddyFragmentDir] = true
	host.files[CaddyLogDir+"/access.log"] = []byte("existing access log")
	host.files[CaddyLogDir+"/audit.log"] = []byte("existing audit log")
	host.files[CaddyLogDir+"/debug.log"] = []byte("existing debug log")
	host.owners[CaddyLogDir] = "root:root"
	host.owners[CaddyLogDir+"/access.log"] = "root:root"
	host.owners[CaddyLogDir+"/audit.log"] = "root:root"
	host.owners[CaddyLogDir+"/debug.log"] = "root:root"

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	for _, path := range []string{
		CaddyLogDir,
		CaddyLogDir + "/access.log",
		CaddyLogDir + "/audit.log",
		CaddyLogDir + "/debug.log",
	} {
		if got := host.owners[path]; got != "caddy:caddy" {
			t.Errorf("%s owned by %q after prepare, want caddy:caddy", path, got)
		}
	}

	if got := string(host.files[CaddyLogDir+"/access.log"]); got != "existing access log" {
		t.Errorf("prepare overwrote existing access log: %q", got)
	}

	if got := string(host.files[CaddyLogDir+"/debug.log"]); got != "existing debug log" {
		t.Errorf("prepare overwrote existing debug log: %q", got)
	}
}

func TestCaddyIsGrantedAccessToTheAppTree(t *testing.T) {
	// /opt/nextdeploy and /opt/nextdeploy/apps are 0750 nextdeploy:nextdeploy
	// (plan.go), so `other` cannot traverse them. Caddy serves /_next/static/*
	// straight out of apps/<app>/shared_static — without group membership every
	// hashed asset 403s and the app loads with no JS or CSS, while the deploy
	// reports success.
	host := aptHost()
	host.onRun = installEverything

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if !host.UserInGroup("caddy", ServiceGroup) {
		t.Fatalf("caddy was not added to the %s group — static assets would 403", ServiceGroup)
	}
}

func TestCaddyGroupMembershipIsAppliedOnAHostThatAlreadyHasCaddy(t *testing.T) {
	// The install step is skipped when caddy is already present, so this must
	// not be a side effect of installing — an upgraded host needs it too.
	host := aptHost()
	host.onRun = installEverything
	host.bins["caddy"] = "/usr/bin/caddy"
	host.users["caddy"] = true
	host.groups["caddy"] = true
	host.files["/lib/systemd/system/caddy.service"] = []byte("packaged unit")

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if len(host.commandsMatching("dl.cloudsmith.io")) != 0 {
		t.Error("reinstalled Caddy on a host that already had it")
	}

	if !host.UserInGroup("caddy", ServiceGroup) {
		t.Errorf("caddy was not added to the %s group on an already-installed host", ServiceGroup)
	}
}

func TestSeededCaddyfileMatchesWhatTheDaemonExpects(t *testing.T) {
	// The daemon's EnsureMainCaddyfile converges on this exact shape, and every
	// generated fragment needs `order coraza_waf first` to parse. If the seed
	// disagrees, Caddy fails to start before the first deploy ever runs.
	host := aptHost()

	host.onRun = installEverything
	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	body := string(host.files[CaddyfilePath])
	for _, want := range []string{"order coraza_waf first", "import " + CaddyFragmentDir + "/*.caddy"} {
		if !strings.Contains(body, want) {
			t.Errorf("seeded Caddyfile missing %q:\n%s", want, body)
		}
	}
}

func TestCaddyfileSeedDoesNotClobberAnExistingValidFile(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything
	custom := "{\n\torder coraza_waf first\n}\n\nimport " + CaddyFragmentDir + "/*.caddy\n# operator's note\n"
	host.files[CaddyfilePath] = []byte(custom)

	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	got := string(host.files[CaddyfilePath])
	// The legacy global block is upgraded in place (real client IP behind
	// Cloudflare) but the operator's own lines must survive.
	for _, want := range []string{"# operator's note", caddy.GlobalOptionsMarker, "import " + CaddyFragmentDir + "/*.caddy"} {
		if !strings.Contains(got, want) {
			t.Errorf("upgraded Caddyfile missing %q:\n%s", want, got)
		}
	}

	// Second run: already current, so it must be left byte-for-byte alone.
	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare re-run failed:\n%s", report.Summary())
	}

	if again := string(host.files[CaddyfilePath]); again != got {
		t.Errorf("prepare rewrote an up-to-date Caddyfile:\n%s", again)
	}
}

func TestCorazaModuleIsInstalledWhenMissingAndSkippedWhenPresent(t *testing.T) {
	t.Run("missing: installs the release's Caddy build", func(t *testing.T) {
		host := aptHost()

		host.onRun = installEverything // list-modules reports nothing until the fetch.
		if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
			t.Fatalf("prepare failed:\n%s", report.Summary())
		}

		got := host.commandsMatching("fetch-release ")
		if len(got) == 0 {
			t.Fatal("Coraza module was never fetched — every generated fragment would fail to parse")
		}

		want := updater.CaddyArchiveName(shared.Version, runtime.GOARCH)
		if got[0] != "fetch-release "+shared.Version+" "+want {
			t.Errorf("fetched %q, want this daemon's own release asset %s", got[0], want)
		}

		installs := host.commandsMatching("install -m 0755 ")
		if len(installs) != 1 || !strings.HasSuffix(installs[0], " /usr/bin/caddy") {
			t.Errorf("verified Caddy not installed over /usr/bin/caddy: %v", installs)
		}
	})

	t.Run("present: does not rebuild", func(t *testing.T) {
		host := aptHost()
		host.onRun = installEverything
		host.outputs["caddy list-modules"] = "http.handlers.waf\ndns.providers.cloudflare\n"

		if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
			t.Fatalf("prepare failed:\n%s", report.Summary())
		}

		if got := host.commandsMatching("fetch-release "); len(got) != 0 {
			t.Errorf("refetched the plugin build on a host that already has it: %v", got)
		}
	})
}

func TestDaemonSecretIsRandomAndStable(t *testing.T) {
	hexRe := regexp.MustCompile(`"security_secret": "([0-9a-f]{64})"`)

	first := aptHost()

	first.onRun = installEverything
	if report := Run(first, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	firstSecret := hexRe.FindSubmatch(first.files[DaemonConfPath])
	if firstSecret == nil {
		t.Fatalf("no 32-byte hex secret in the daemon config:\n%s", first.files[DaemonConfPath])
	}

	// A second run must not churn the secret: the CLI subcommand and the running
	// daemon both read this file, and rotating it mid-life invalidates every
	// in-flight signed command.
	before := string(first.files[DaemonConfPath])
	if report := Run(first, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("second run failed:\n%s", report.Summary())
	}

	if got := string(first.files[DaemonConfPath]); got != before {
		t.Error("re-running prepare regenerated the HMAC secret")
	}

	// And two hosts must not get the same one.
	second := aptHost()

	second.onRun = installEverything
	if report := Run(second, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed on the second host:\n%s", report.Summary())
	}

	secondSecret := hexRe.FindSubmatch(second.files[DaemonConfPath])
	if secondSecret == nil {
		t.Fatal("no secret on the second host")
	}

	if bytes.Equal(firstSecret[1], secondSecret[1]) {
		t.Error("two hosts were provisioned with an identical HMAC secret")
	}
}

func TestDaemonUnitCarriesTheRuntimeDirectory(t *testing.T) {
	// RuntimeDirectory is what creates /run/nextdeployd before ExecStart. Without
	// it the daemon starts, fails to bind its socket in a directory that doesn't
	// exist, and every CLI command reports "is nextdeployd running?" against a
	// process that is running.
	for _, want := range []string{
		"RuntimeDirectory=nextdeployd",
		"RuntimeDirectoryGroup=" + ServiceGroup,
		"LogsDirectory=nextdeployd",
		"ExecStart=" + BinDir + "/nextdeployd --foreground=true",
	} {
		if !strings.Contains(daemonUnit, want) {
			t.Errorf("daemon unit missing %q", want)
		}
	}
}

func TestControlSocketGetsTheOwnershipTheCLIExpects(t *testing.T) {
	// 0660 root:nextdeploy IS the local authorization model — HandleCommand
	// skips the IP allow-list for unix peers precisely because these
	// permissions already gate them.
	host := aptHost()
	host.onRun = installEverything

	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if got := host.owners[DaemonSockPath]; got != "root:"+ServiceGroup {
		t.Errorf("socket owned by %q, want root:%s", got, ServiceGroup)
	}

	if len(host.commandsMatching("chmod 0660 "+DaemonSockPath)) == 0 {
		t.Errorf("socket was never chmod'd to 0660; commands were %v", host.ran)
	}
}

func TestPrepareFailsWhenTheDaemonNeverBindsItsSocket(t *testing.T) {
	// A host that finishes prepare without a listening daemon is the exact
	// silent-success this package exists to prevent.
	host := aptHost()
	host.onRun = func(hh *fakeHost, cmd string) {
		installEverything(hh, cmd)
		delete(hh.files, DaemonSockPath) // service "starts" but never listens.
	}

	wait := socketWait{timeout: 50 * time.Millisecond, poll: 5 * time.Millisecond}

	report := RunSteps(host, buildPlan(DetectPackageManager(host), defaultOptions(), wait), io.Discard)
	if !report.Failed() {
		t.Fatalf("a daemon that never bound its socket should fail the run:\n%s", report.Summary())
	}

	if !strings.Contains(report.Summary(), "journalctl -u nextdeployd") {
		t.Errorf("failure should point at the daemon's logs:\n%s", report.Summary())
	}
}

func TestStaticCaddyFallbackBackfillsUserAndUnit(t *testing.T) {
	// The COPR/apt packages ship a caddy user and a unit file. The static-binary
	// fallback does not, so prepare has to provide both or Caddy has nothing to
	// run under.
	host := dnfHost()
	host.onRun = func(hh *fakeHost, cmd string) {
		installEverything(hh, cmd)

		if strings.Contains(cmd, "copr enable") {
			// Model the fallback: the binary lands, the package does not.
			delete(hh.files, "/lib/systemd/system/caddy.service")
		}
	}

	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed on an rpm host:\n%s", report.Summary())
	}

	if !host.groups["caddy"] || !host.users["caddy"] {
		t.Error("static fallback did not create the caddy service account")
	}

	if _, ok := host.files[CaddyUnitPath]; !ok {
		t.Errorf("static fallback did not write %s", CaddyUnitPath)
	}
}

func TestPackagedCaddyUnitIsLeftAlone(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything

	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if _, ok := host.files[CaddyUnitPath]; ok {
		t.Errorf("prepare wrote %s over a packaged unit at /lib/systemd/system", CaddyUnitPath)
	}
}

func TestSkipRuntimesStillProvisionsTheEdgeAndControlPlane(t *testing.T) {
	// --skip-runtimes means "the host manages Node separately", not "skip
	// the parts of NextDeploy that make a deploy possible".
	host := aptHost()
	host.onRun = installEverything

	report := Run(host, Options{SkipRuntimes: true, SkipHardening: false, SkipFirewall: false, WebAccess: WebAccessKeep, TrustedProxies: nil}, io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if _, ok := host.files[DaemonUnitPath]; !ok {
		t.Error("SkipRuntimes skipped the daemon unit")
	}

	if _, ok := host.files[CaddyfilePath]; !ok {
		t.Error("SkipRuntimes skipped the Caddy seed")
	}

	if len(host.commandsMatching("cli.doppler.com")) != 0 {
		t.Error("SkipRuntimes should skip the Doppler CLI")
	}
}

func TestDopplerFailureDoesNotBlockTheDeploy(t *testing.T) {
	// Doppler is opt-in per deploy: the daemon only emits
	// `doppler run --` when a deploy carries a token.
	host := aptHost()
	host.onRun = installEverything
	host.failCmd["cli.doppler.com"] = errInjected

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("an unreachable Doppler installer must not fail the run:\n%s", report.Summary())
	}

	if _, ok := host.files[DaemonUnitPath]; !ok {
		t.Error("run did not continue past the optional Doppler failure")
	}
}

func TestCaddyInstallScriptRefusesAnUnknownPackageManager(t *testing.T) {
	_, err := caddyInstallScript(PkgUnknown)
	if !errors.Is(err, errNoPackageManager) {
		t.Fatalf("want errNoPackageManager with no package manager, got %v", err)
	}
}
