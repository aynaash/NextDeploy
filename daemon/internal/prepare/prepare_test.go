package prepare

import (
	"io"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/traffic"
)

// installEverything models a host where each installer actually works: the
// command lands the binaries it claims to. Used to reach a "fully provisioned"
// state so the idempotency tests have something to converge on.
func installEverything(host *fakeHost, cmd string) {
	switch {
	case strings.HasPrefix(cmd, "touch "):
		for path := range strings.FieldsSeq(strings.TrimPrefix(cmd, "touch ")) {
			if _, ok := host.files[path]; !ok {
				host.files[path] = nil
			}
		}
	case strings.Contains(cmd, "nextdeployd security-check --init-baseline"):
		host.files[SecurityBaseline] = []byte("{}")
	case strings.Contains(cmd, " install -y unattended-upgrades"):
		host.bins["unattended-upgrade"] = "/usr/bin/unattended-upgrade"
	case strings.Contains(cmd, " install -y ufw"):
		host.bins["ufw"] = "/usr/sbin/ufw"
		host.outputs["ufw show added"] = "Added user rules (see 'ufw status' for running firewall):\n"
	case strings.Contains(cmd, "ufw --force enable"):
		host.outputs["ufw status"] = "Status: active\n\nTo Action From\n22/tcp ALLOW Anywhere\n80/tcp ALLOW Anywhere\n443/tcp ALLOW Anywhere\n443/udp ALLOW Anywhere\n"
		host.outputs["ufw show added"] = ufwAddedOpen
	case strings.Contains(cmd, "dnf install -y "+rpmNetworkOptions+" dnf-automatic"):
		host.files[DnfAutomaticConf] = []byte("[commands]\nupgrade_type = security\napply_updates = yes\n")
	case strings.Contains(cmd, "systemctl enable --now firewalld"):
		host.outputs["firewall-cmd --list-services"] = "dhcpv6-client ssh http https"
		host.outputs["firewall-cmd --list-ports"] = "443/udp"
	case strings.Contains(cmd, "nextdeployd geoip update"):
		host.files[GeoDBPath] = []byte("mmdb")
	case strings.Contains(cmd, "nodesource"):
		host.bins["node"] = "/usr/bin/node"
		host.outputs["node --version"] = "v" + NodeMajor + ".12.0\n"
		host.bins["npm"] = "/usr/bin/npm"
		host.bins["npx"] = "/usr/bin/npx"
		host.bins["corepack"] = "/usr/bin/corepack"
	case strings.Contains(cmd, "corepack enable"):
		host.bins["pnpm"] = "/usr/bin/pnpm"
		host.bins["yarn"] = "/usr/bin/yarn"
	case strings.Contains(cmd, "cli.doppler.com"):
		host.bins["doppler"] = "/usr/bin/doppler"
	case strings.Contains(cmd, "dl.cloudsmith.io"), strings.Contains(cmd, "copr enable"):
		host.bins["caddy"] = "/usr/bin/caddy"
		host.files["/lib/systemd/system/caddy.service"] = []byte("packaged unit")
	case strings.Contains(cmd, "caddyserver.com/api/download"):
		// The replacement binary is the one that reports the module.
		host.outputs["caddy list-modules"] = "http.handlers.waf\ndns.providers.cloudflare\n"
	case strings.Contains(cmd, aptGet+" install"):
		for _, b := range []string{"curl", "tar", "unzip"} {
			host.bins[b] = "/usr/bin/" + b
		}

		host.files[caBundlePaths()[0]] = []byte("ca-certificates bundle")

		if strings.Contains(cmd, "fail2ban") {
			host.bins["fail2ban-client"] = "/usr/bin/fail2ban-client"
		}

		if strings.Contains(cmd, "nftables") {
			host.bins["nft"] = "/usr/sbin/nft"
		}
	default:
		// No installer side effect modeled for this command.
	}
	// systemd starting the daemon is what materializes the control socket.
	if strings.Contains(cmd, "enable --now nextdeployd") {
		host.files[DaemonSockPath] = []byte("socket")
	}
	// `ln -sf <src> /usr/local/bin/<name>` materializes the link.
	if strings.HasPrefix(cmd, "ln -sf ") {
		parts := strings.Fields(cmd)
		if len(parts) == 4 {
			host.files[parts[3]] = []byte("symlink")
		}
	}
	// Both invocations put the account name last. Read it rather than assuming
	// the service account — prepare also creates the `caddy` user on the
	// static-fallback path.
	if strings.HasPrefix(cmd, "groupadd ") {
		f := strings.Fields(cmd)
		host.groups[f[len(f)-1]] = true
	}

	if strings.HasPrefix(cmd, "useradd ") {
		f := strings.Fields(cmd)
		host.users[f[len(f)-1]] = true
	}
	// usermod -aG <group> <user>.
	if strings.HasPrefix(cmd, "usermod -aG ") {
		f := strings.Fields(cmd)
		if len(f) == 4 {
			host.memberships[f[3]] = append(host.memberships[f[3]], f[2])
		}
	}
}

func TestDetectPackageManager(t *testing.T) {
	cases := []struct {
		name string
		bins []string
		want PackageManager
	}{
		{"debian", []string{"apt-get"}, PkgApt},
		{"fedora", []string{"dnf"}, PkgDnf},
		{"centos7", []string{"yum"}, PkgYum},
		// dnf is yum's successor and ships alongside it; prefer dnf.
		{"rhel8 has both", []string{"yum", "dnf"}, PkgDnf},
		{"nothing", nil, PkgUnknown},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			host := newFakeHost()
			for _, bin := range testCase.bins {
				host.bins[bin] = "/usr/bin/" + bin
			}

			if got := DetectPackageManager(host); got != testCase.want {
				t.Errorf("DetectPackageManager = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestInstallCmdUnknownManagerNamesThePackages(t *testing.T) {
	_, err := installCmd(PkgUnknown, "curl", "tar")
	if err == nil {
		t.Fatal("want an error with no package manager")
	}
	// The error has to tell the operator what to install by hand.
	for _, want := range []string{"curl", "tar", "apt/dnf/yum"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error missing %q: %v", want, err)
		}
	}
}

func TestPrepareProvisionsABareHost(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed on a bare host:\n%s", report.Summary())
	}

	// The identities and paths the daemon assumes at runtime must all exist.
	if !host.groups[ServiceGroup] || !host.users[ServiceUser] {
		t.Error("service user/group were not created")
	}

	for _, dir := range []string{AppRoot, AppsDir, UploadsDir, TmpDir} {
		if !host.dirs[dir] {
			t.Errorf("directory %s was not created", dir)
		}

		if got := host.owners[dir]; got != ServiceUser+":"+ServiceGroup {
			t.Errorf("%s owned by %q, want %s:%s", dir, got, ServiceUser, ServiceGroup)
		}
	}
}

func TestPrepareInstallsEveryPackageManagerTheDaemonCanEmit(t *testing.T) {
	// The daemon writes ExecStart=/usr/local/bin/<pm> for whichever manager the
	// app declares. If one is missing, that app ships "successfully" and then
	// fails at unit start — the exact bug this closes. This test is the
	// provisioning half of the support matrix; it fails if they drift apart.
	host := aptHost()
	host.onRun = installEverything

	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	for _, pm := range []string{"node", "npm", "pnpm", "yarn"} {
		if !host.Exists(BinDir + "/" + pm) {
			t.Errorf("%s is not at %s/%s — an app using it would ship then fail to start", pm, BinDir, pm)
		}
	}

	if host.Exists(BinDir+"/bun") || len(host.commandsMatching("bun.sh/install")) > 0 {
		t.Error("prepare should not install Bun on the server")
	}
}

func TestPrepareIsIdempotent(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything

	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("first run failed:\n%s", report.Summary())
	}

	firstRunCommands := len(host.ran)

	host.ran = nil

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("second run failed:\n%s", report.Summary())
	}

	// Most steps with a Done predicate should be skipped. The package index
	// refresh and Caddy log ownership reconciliation intentionally run each time.
	tally := report.Counts()
	if tally.Skipped == 0 {
		t.Fatal("second run skipped nothing — check-before-change is not working")
	}

	if tally.OK > 2 {
		t.Errorf("second run re-applied %d steps, want at most 2 (index refresh and Caddy log reconciliation):\n%s", tally.OK, report.Summary())
	}

	if len(host.ran) >= firstRunCommands {
		t.Errorf("second run issued %d commands vs %d on a bare host — not converging", len(host.ran), firstRunCommands)
	}
}

func TestPrepareStopsAtFirstRequiredFailure(t *testing.T) {
	// Later steps assume earlier ones landed (the user must exist before its
	// directories are chowned), so pressing on would turn one clear error into
	// a cascade of confusing ones.
	host := aptHost()
	host.onRun = installEverything
	host.failCmd["groupadd"] = errInjected

	report := Run(host, defaultOptions(), io.Discard)
	if !report.Failed() {
		t.Fatal("a failed groupadd should fail the run")
	}

	if len(host.commandsMatching("useradd")) != 0 {
		t.Error("run continued to useradd after the group step failed")
	}

	last := report.Results[len(report.Results)-1]
	if last.Status != StatusFailed || !strings.Contains(last.Name, "group") {
		t.Errorf("last result should be the failed group step, got %+v", last)
	}
}

func TestPrepareOptionalFailureWarnsButContinues(t *testing.T) {
	// Doppler is only needed by deployments that use Doppler-managed secrets.
	host := aptHost()
	host.onRun = installEverything
	host.failCmd["cli.doppler.com"] = errInjected

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("an optional step failure must not fail the run:\n%s", report.Summary())
	}

	warned := report.Counts().Warned
	if warned != 1 {
		t.Errorf("warned = %d, want 1", warned)
	}
	// And the steps after it still ran.
	if !host.dirs[CaddyLogDir] {
		t.Error("run did not continue past the optional failure")
	}
}

func TestPrepareWritesHardeningConfigs(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything
	host.bins["fail2ban-client"] = "/usr/bin/fail2ban-client"

	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if _, ok := host.files["/etc/logrotate.d/caddy"]; !ok {
		t.Error("no logrotate policy — Caddy/Coraza logs would grow unbounded")
	}

	nextdeploydLR, found := host.files["/etc/logrotate.d/nextdeployd"]
	if !found {
		t.Fatal("no logrotate policy — nextdeployd logs would grow unbounded")
	}

	if !strings.Contains(string(nextdeploydLR), "/var/log/nextdeployd/*.log") || !strings.Contains(string(nextdeploydLR), "copytruncate") {
		t.Errorf("unexpected nextdeployd logrotate policy:\n%s", nextdeploydLR)
	}
	// The WAF jail is the one that closes the detect→ban gap: Coraza writes to
	// audit.log, which the access-log jail never reads.
	waf, ok := host.files["/etc/fail2ban/jail.d/caddy-waf.conf"]
	if !ok {
		t.Fatal("no Coraza WAF jail — WAF blocks would never reach fail2ban")
	}

	if !strings.Contains(string(waf), "/var/log/caddy/audit.log") {
		t.Errorf("WAF jail does not read audit.log:\n%s", waf)
	}
}

func TestPrepareInstallsFail2banRatherThanWarningAboutIt(t *testing.T) {
	// Previously the jails step only checked for fail2ban and warned when it was
	// absent, so on any host that didn't ship it the ban-on-abuse layer was
	// quietly off while prepare reported success.
	host := aptHost()
	host.onRun = installEverything // fail2ban-client is NOT pre-seeded.

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if len(host.commandsMatching("fail2ban")) == 0 {
		t.Fatal("prepare never tried to install fail2ban")
	}

	if _, ok := host.files["/etc/fail2ban/jail.d/caddy-waf.conf"]; !ok {
		t.Error("jails were not installed after fail2ban was")
	}

	warned := report.Counts().Warned
	if warned != 0 {
		t.Errorf("a host where fail2ban installs cleanly should not warn:\n%s", report.Summary())
	}
}

// Debian 12 and Ubuntu 24.04 default fail2ban's banaction to nftables but
// don't always install nft. A host that already has fail2ban without nft
// must get nft, or every firewall ban fails ("nft: not found") and a host
// leaving Cloudflare mode loses its bans (test/sim S6).
func TestPrepareInstallsNftForFail2banFirewallBans(t *testing.T) {
	host := aptHost()
	host.onRun = installEverything
	host.bins["fail2ban-client"] = "/usr/bin/fail2ban-client"

	step := fail2banInstallStep(PkgApt)
	if step.Done(host) {
		t.Fatal("fail2ban without nft counted as installed: firewall bans would fail")
	}

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if len(host.commandsMatching(aptGet+" install -y -qq fail2ban nftables")) != 1 {
		t.Errorf("nftables not installed with fail2ban: %v", host.commandsMatching("fail2ban"))
	}

	if !step.Done(host) {
		t.Error("fail2ban and nft present should be Done")
	}

	// dnf's fail2ban bans through firewalld: no nft needed.
	packages, tools := fail2banPackages(PkgDnf)
	if strings.Join(packages, " ") != "fail2ban" || strings.Join(tools, " ") != fail2banClient {
		t.Errorf("dnf fail2ban packages = %v, tools = %v; want fail2ban alone", packages, tools)
	}
}

func TestPrepareWarnsWhenFail2banCannotBeInstalled(t *testing.T) {
	// An unreachable package mirror must not fail the run: the host still
	// serves traffic without fail2ban.
	host := aptHost()
	host.onRun = installEverything
	host.failCmd["fail2ban"] = errInjected

	report := Run(host, defaultOptions(), io.Discard)
	if report.Failed() {
		t.Fatalf("a failed fail2ban install must not fail the run:\n%s", report.Summary())
	}

	warned := report.Counts().Warned
	if warned == 0 {
		t.Error("a failed fail2ban install should warn, not pass silently")
	}
}

func TestPrepareSkipOptions(t *testing.T) {
	t.Run("skip runtimes", func(t *testing.T) {
		host := aptHost()
		host.onRun = installEverything
		Run(host, Options{SkipRuntimes: true, SkipHardening: false, SkipFirewall: false, WebAccess: WebAccessKeep, TrustedProxies: nil}, io.Discard)

		if len(host.commandsMatching("nodesource")) != 0 {
			t.Error("SkipRuntimes still installed Node")
		}

		if !host.dirs[CaddyLogDir] {
			t.Error("SkipRuntimes should not skip hardening")
		}
	})

	t.Run("skip hardening", func(t *testing.T) {
		host := aptHost()
		host.onRun = installEverything
		Run(host, Options{SkipRuntimes: false, SkipHardening: true, SkipFirewall: false, WebAccess: WebAccessKeep, TrustedProxies: nil}, io.Discard)

		if _, ok := host.files["/etc/logrotate.d/caddy"]; ok {
			t.Error("SkipHardening still wrote the logrotate policy")
		}

		if _, ok := host.files["/etc/logrotate.d/nextdeployd"]; ok {
			t.Error("SkipHardening still wrote the nextdeployd logrotate policy")
		}

		if len(host.commandsMatching("nodesource")) == 0 {
			t.Error("SkipHardening should not skip runtimes")
		}
	})
}

func TestPrepareOnHostWithNoPackageManager(t *testing.T) {
	host := newFakeHost() // no apt/dnf/yum.

	report := Run(host, defaultOptions(), io.Discard)
	if !report.Failed() {
		t.Fatal("a host with no package manager should fail, not silently half-provision")
	}

	if !strings.Contains(report.Summary(), "apt/dnf/yum") {
		t.Errorf("failure should name the supported managers:\n%s", report.Summary())
	}
}

func TestLinkIntoBinDirReportsMissingBinary(t *testing.T) {
	// A silent skip here would leave a systemd unit pointing at a path that
	// does not exist — the deferred failure this whole package exists to stop.
	host := newFakeHost()

	err := linkIntoBinDir(host, "pnpm")
	if err == nil {
		t.Fatal("linking a binary that isn't on PATH should error")
	}

	if !strings.Contains(err.Error(), BinDir) {
		t.Errorf("error should name the target dir: %v", err)
	}
}

func TestLinkIntoBinDirIsANoOpWhenAlreadyLinked(t *testing.T) {
	host := newFakeHost()

	host.files[BinDir+"/pnpm"] = []byte("symlink")

	err := linkIntoBinDir(host, "pnpm")
	if err != nil {
		t.Fatalf("already-linked should be a no-op, got %v", err)
	}

	if len(host.ran) != 0 {
		t.Errorf("already-linked issued commands: %v", host.ran)
	}
}

func TestGeoStepsInstallDatabaseAndCron(t *testing.T) {
	host := aptHost()

	host.onRun = installEverything
	if report := Run(host, defaultOptions(), io.Discard); report.Failed() {
		t.Fatalf("prepare failed:\n%s", report.Summary())
	}

	if string(host.files[GeoCronPath]) != geoCron {
		t.Error("geo cron not installed")
	}

	found := false

	for _, c := range host.ran {
		if strings.Contains(c, "nextdeployd geoip update --path="+GeoDBPath) {
			found = true
		}
	}

	if !found {
		t.Errorf("geoip update was never run; cmds=%v", host.ran)
	}

	if traffic.DefaultGeoDBPath != GeoDBPath {
		t.Errorf("prepare installs %s but traffic reads %s", GeoDBPath, traffic.DefaultGeoDBPath)
	}
}
