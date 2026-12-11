package prepare

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// These tests drive single steps and helpers against the fake, one failure at
// a time. The whole-plan tests prove the happy path converges; these prove
// each failure is reported with its cause intact and enough context to act on.

// applyErr runs step.Apply on host.
func applyErr(t *testing.T, host *fakeHost, step Step) error {
	t.Helper()

	return step.Apply(host)
}

// wantInjected asserts err wraps errInjected and mentions context.
func wantInjected(t *testing.T, err error, context string) {
	t.Helper()

	if !errors.Is(err, errInjected) {
		t.Fatalf("error %v does not wrap the injected failure", err)
	}

	if !strings.Contains(err.Error(), context) {
		t.Errorf("error %q should mention %q", err, context)
	}
}

func TestInstallCmd(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		manager PackageManager
		want    string
	}{
		{PkgApt, "DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=30 " +
			"-o Acquire::https::Timeout=30 install -y -qq curl tar"},
		{PkgDnf, "dnf install -y -q --setopt=retries=3 --setopt=timeout=30 curl tar"},
		{PkgYum, "yum install -y -q --setopt=retries=3 --setopt=timeout=30 curl tar"},
	} {
		got, err := installCmd(testCase.manager, "curl", "tar")
		if err != nil || got != testCase.want {
			t.Errorf("installCmd(%q) = %q, %v; want %q", testCase.manager, got, err, testCase.want)
		}
	}

	_, err := installCmd(PackageManager("pacman"), "curl")
	if !errors.Is(err, errNoPackageManager) || !strings.Contains(err.Error(), "pacman") {
		t.Errorf("an unrecognized manager = %v, want errNoPackageManager naming it", err)
	}
}

func TestRefreshIndexStep(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		manager PackageManager
		want    string
	}{
		{PkgApt, aptGet + " update -qq"},
		{PkgDnf, "dnf clean all -q"},
		{PkgYum, "yum clean all -q"},
	} {
		host := newFakeHost()

		err := applyErr(t, host, refreshIndexStep(testCase.manager))
		if err != nil || len(host.commandsMatching(testCase.want)) != 1 {
			t.Errorf("%s: err=%v ran=%v; want %q", testCase.manager, err, host.ran, testCase.want)
		}
	}

	for _, manager := range []PackageManager{PkgUnknown, "pacman"} {
		err := applyErr(t, newFakeHost(), refreshIndexStep(manager))
		if !errors.Is(err, errNoPackageManager) {
			t.Errorf("refresh with %q = %v, want errNoPackageManager", manager, err)
		}
	}

	host := newFakeHost()
	host.failCmd[" update -qq"] = errInjected
	wantInjected(t, applyErr(t, host, refreshIndexStep(PkgApt)), "refresh package index")

	// A stalled mirror must not end the run: apt keeps its old index.
	if !refreshIndexStep(PkgApt).Optional {
		t.Error("a failed index refresh should warn, not fail prepare")
	}
}

func TestHelpersWrapWithContext(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failPath["/x/file"] = errInjected
	host.failPath["/x/dir"] = errInjected
	host.failCmd["false"] = errInjected

	wantInjected(t, writeFile(host, "/x/file", "data", configFilePerm), "write /x/file")
	wantInjected(t, mkdirAll(host, "/x/dir", publicDirPerm), "mkdir /x/dir")
	wantInjected(t, runCmd(host, "do the thing", "false"), "do the thing")
	wantInjected(t, runScript(host, "run the script", "false"), "run the script")
	wantInjected(t, installPackages(host, PkgApt, "false"), "install false")

	err := installPackages(host, PkgUnknown, "curl")
	if !errors.Is(err, errNoPackageManager) {
		t.Errorf("installPackages without a manager = %v", err)
	}
}

func TestFileHelpers(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.files["/a"] = []byte("want")
	host.bins["curl"] = "/usr/bin/curl"

	if !fileHasContent(host, "/a", "want") || fileHasContent(host, "/a", "other") || fileHasContent(host, "/b", "") {
		t.Error("fileHasContent should be true only for an existing file with exactly that content")
	}

	if !allExist(host, "/a") || allExist(host, "/a", "/b") {
		t.Error("allExist should need every path")
	}

	if !allOnPath(host, "curl") || allOnPath(host, "curl", "tar") {
		t.Error("allOnPath should need every binary")
	}

	if got := dirOf("relative"); got != "/" {
		t.Errorf("dirOf(relative) = %q, want /", got)
	}

	if got := dirOf("/etc/fail2ban/jail.d/caddy.conf"); got != "/etc/fail2ban/jail.d" {
		t.Errorf("dirOf = %q", got)
	}
}

func TestAppTreeStepReportsChownFailure(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failPath[AppsDir] = errInjected

	err := applyErr(t, host, appTreeStep())
	wantInjected(t, err, "mkdir "+AppsDir)

	// failPath would fail the mkdir too, so fail only the chown.
	chownFails := &chownFailHost{fakeHost: newFakeHost(), path: AppRoot}

	err = appTreeStep().Apply(chownFails)
	wantInjected(t, err, "chown "+AppRoot)
}

// chownFailHost fails Chown for one path and is otherwise the fake.
type chownFailHost struct {
	*fakeHost

	path string
}

func (host *chownFailHost) Chown(path, owner, group string) error {
	if path == host.path {
		return errInjected
	}

	return host.fakeHost.Chown(path, owner, group)
}

func TestNodeInstallScriptBytes(t *testing.T) {
	t.Parallel()

	// The scripts are split across Go literals for the line limit; the bytes
	// sent to the shell must be exactly what they were.
	wantApt := "set -e\ncurl -fsSL --retry 3 --retry-delay 2 https://deb.nodesource.com/setup_22.x | bash -\n" +
		aptGet + " install -y -qq nodejs\n"
	if got := nodeInstallScript(PkgApt); got != wantApt {
		t.Errorf("apt script:\n%q\nwant:\n%q", got, wantApt)
	}

	wantDnf := "set -e\ncurl -fsSL --retry 3 --retry-delay 2 https://rpm.nodesource.com/setup_22.x | bash -\n" +
		"dnf install -y -q " + rpmNetworkOptions + " nodejs\n"
	if got := nodeInstallScript(PkgDnf); got != wantDnf {
		t.Errorf("dnf script:\n%q\nwant:\n%q", got, wantDnf)
	}
}

func TestRuntimeStepFailures(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failCmd["nodesource"] = errInjected
	wantInjected(t, applyErr(t, host, nodeStep(PkgApt)), "install Node.js 22")

	host = newFakeHost()
	host.failCmd["corepack enable"] = errInjected
	wantInjected(t, applyErr(t, host, corepackStep()), "enable Corepack")

	// The installer "succeeds" but leaves nothing on PATH.
	err := applyErr(t, newFakeHost(), corepackStep())
	if !errors.Is(err, errNotOnPath) {
		t.Errorf("corepack with no shims on PATH = %v, want errNotOnPath", err)
	}
}

func TestHasWorkingNode(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	if hasWorkingNode(host) {
		t.Error("no node on PATH should not count as working")
	}

	host.bins["node"] = "/usr/bin/node"
	if !hasWorkingNode(host) {
		t.Error("node on PATH that runs should count as working")
	}

	host.failCmd["node --version"] = errInjected
	if hasWorkingNode(host) {
		t.Error("node that fails --version should not count as working")
	}
}

func TestLinkIntoBinDirCases(t *testing.T) {
	t.Parallel()

	// Already resolving to the target: nothing to link.
	host := newFakeHost()
	host.bins["node"] = BinDir + "/node"

	err := linkIntoBinDir(host, "node")
	if err != nil || len(host.ran) != 0 {
		t.Errorf("binary already at the target: err=%v ran=%v", err, host.ran)
	}

	host = newFakeHost()
	host.bins["node"] = "/usr/bin/node"
	host.failCmd["ln -sf"] = errInjected
	wantInjected(t, linkIntoBinDir(host, "node"), "link /usr/bin/node -> "+BinDir+"/node")
}

func TestCaddyLogDirStepFailures(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failPath[CaddyFragmentDir] = errInjected
	wantInjected(t, applyErr(t, host, caddyLogDirStep()), "mkdir "+CaddyFragmentDir)

	chownFails := &chownFailHost{fakeHost: newFakeHost(), path: CaddyLogDir}
	err := caddyLogDirStep().Apply(chownFails)
	wantInjected(t, err, "set Caddy log directory ownership")

	host = newFakeHost()
	host.failCmd["chmod 0755"] = errInjected
	wantInjected(t, applyErr(t, host, caddyLogDirStep()), "set Caddy log directory permissions")

	host = newFakeHost()
	host.failCmd["touch"] = errInjected
	wantInjected(t, applyErr(t, host, caddyLogDirStep()), "create Caddy log "+CaddyLogDir+"/access.log")

	host = newFakeHost()
	host.onRun = installEverything
	chownFails = &chownFailHost{fakeHost: host, path: CaddyLogDir + "/access.log"}
	err = caddyLogDirStep().Apply(chownFails)
	wantInjected(t, err, "set Caddy log ownership for "+CaddyLogDir+"/access.log")

	host = newFakeHost()
	host.onRun = installEverything
	host.failCmd["chmod 0644"] = errInjected
	wantInjected(t, applyErr(t, host, caddyLogDirStep()), "set Caddy log permissions for")
}

func TestFail2banJails(t *testing.T) {
	t.Parallel()

	err := installFail2banJails(newFakeHost(), webOf(WebAccessAnywhere))
	if !errors.Is(err, errFail2banMissing) {
		t.Errorf("jails without fail2ban = %v, want errFail2banMissing", err)
	}

	host := newFakeHost()
	host.bins[fail2banClient] = "/usr/bin/" + fail2banClient
	host.failPath["/etc/fail2ban/filter.d"] = errInjected
	wantInjected(t, installFail2banJails(host, webOf(WebAccessAnywhere)), "mkdir /etc/fail2ban/filter.d")

	host = newFakeHost()
	host.bins[fail2banClient] = "/usr/bin/" + fail2banClient
	host.failPath["/etc/fail2ban/jail.d/caddy.conf"] = errInjected
	wantInjected(t, installFail2banJails(host, webOf(WebAccessAnywhere)), "write /etc/fail2ban/jail.d/caddy.conf")

	host = newFakeHost()
	host.bins[fail2banClient] = "/usr/bin/" + fail2banClient
	host.failCmd["restart fail2ban"] = errInjected
	wantInjected(t, installFail2banJails(host, webOf(WebAccessAnywhere)), "restart fail2ban")

	// Installed, but the filter predates the client_ip fix: not satisfied.
	host = newFakeHost()
	for _, file := range fail2banFiles(webOf(WebAccessAnywhere)) {
		host.files[file.path] = []byte(file.content)
	}

	if !fail2banJailsInstalled(host, webOf(WebAccessAnywhere)) {
		t.Error("every jail file in place should be satisfied")
	}

	for _, file := range fail2banFiles(webOf(WebAccessAnywhere)) {
		original := host.files[file.path]

		host.files[file.path] = []byte("stale " + file.path)
		if fail2banJailsInstalled(host, webOf(WebAccessAnywhere)) {
			t.Errorf("a stale %s must be rewritten on re-run", file.path)
		}

		delete(host.files, file.path)

		if fail2banJailsInstalled(host, webOf(WebAccessAnywhere)) {
			t.Errorf("a missing %s must be written on re-run", file.path)
		}

		host.files[file.path] = original
	}
}

func TestBuildPlanSkipFlags(t *testing.T) {
	t.Parallel()

	names := func(steps []Step) string {
		out := make([]string, 0, len(steps))
		for _, step := range steps {
			out = append(out, step.Name)
		}

		return strings.Join(out, "\n")
	}

	full := names(buildPlan(PkgApt, defaultOptions(), defaultSocketWait()))
	noFirewall := names(buildPlan(PkgApt,
		Options{SkipRuntimes: false, SkipHardening: false, SkipFirewall: true, WebAccess: WebAccessKeep, TrustedProxies: nil}, defaultSocketWait()))
	noHardening := names(buildPlan(PkgApt,
		Options{SkipRuntimes: false, SkipHardening: true, SkipFirewall: false, WebAccess: WebAccessKeep, TrustedProxies: nil}, defaultSocketWait()))

	const firewall = "Enable firewall"
	if !strings.Contains(full, firewall) || strings.Contains(noFirewall, firewall) || strings.Contains(noHardening, firewall) {
		t.Error("the firewall step should only be in a plan that skips neither hardening nor the firewall")
	}

	// The firewall comes after the other security steps, as it always has.
	if strings.Index(full, firewall) < strings.Index(full, "Install automatic security updates") {
		t.Error("firewall step moved ahead of automatic updates")
	}

	if !strings.HasSuffix(full, "Record security baseline") {
		t.Error("the security baseline must be the last step")
	}
}

func TestDefaultSocketWait(t *testing.T) {
	t.Parallel()

	wait := defaultSocketWait()
	if wait.timeout != 30*time.Second || wait.poll != 250*time.Millisecond {
		t.Errorf("defaultSocketWait = %+v", wait)
	}
}
