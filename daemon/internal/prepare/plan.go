package prepare

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Paths and identities the daemon assumes at runtime. Changing one here without
// changing the daemon is how a "successful" prepare produces a server the
// daemon can't use, so they are named once and shared.
const (
	AppRoot    = "/opt/nextdeploy"
	AppsDir    = AppRoot + "/apps"
	UploadsDir = AppRoot + "/uploads"
	TmpDir     = AppRoot + "/tmp"

	ServiceUser  = "nextdeploy"
	ServiceGroup = "nextdeploy"

	CaddyLogDir      = "/var/log/caddy"
	CaddyFragmentDir = "/etc/caddy/nextdeploy.d"
	DaemonLogDir     = "/var/log/nextdeployd"

	// BinDir is where systemd ExecStart lines look for runtimes. Units do not
	// inherit a login PATH, so resolveBinary hard-codes this prefix — every
	// runtime we install has to be reachable here.
	BinDir = "/usr/local/bin"

	// NodeMajor is the Node major installed from NodeSource. Pinned so a
	// re-prepare six months from now provisions the same runtime.
	NodeMajor = "22"
)

// File modes prepare provisions with. Named once so a reviewer can see every
// permission the host ends up with in one place.
const (
	// privateDirPerm keeps app trees and daemon config out of other users'
	// reach; Caddy gets in through group membership.
	privateDirPerm os.FileMode = 0o750
	// publicDirPerm is for system config and log directories other daemons
	// (sshd, fail2ban, Caddy) must traverse.
	publicDirPerm os.FileMode = 0o755
	// configFilePerm is world-readable config with nothing secret in it.
	configFilePerm os.FileMode = 0o644
	// secretFilePerm is for the HMAC secret: root only.
	secretFilePerm os.FileMode = 0o600
)

// caddyAccount is the user and group Caddy runs as, from the package or from
// ensureCaddyService on the static fallback.
const caddyAccount = "caddy"

// fail2banClient is the binary whose presence means fail2ban is installed.
const fail2banClient = "fail2ban-client"

// errNoPackageManager is returned wherever prepare needs apt, dnf or yum and
// the host has none of them.
var errNoPackageManager = errors.New("no supported package manager (apt/dnf/yum) on this host")

// errNotOnPath means an installer reported success but its binary can't be
// found, so it can't be linked where systemd units look.
var errNotOnPath = errors.New("installed but not on PATH")

// errNodeTooOld means the node the units run is older than NodeMajor.
var errNodeTooOld = errors.New("node is older than the pinned Node.js major")

// errFail2banMissing means the jails can't be installed because fail2ban
// itself isn't there.
var errFail2banMissing = errors.New("fail2ban is not installed — ban-on-abuse is off")

// Options tunes what a run provisions.
type Options struct {
	// SkipRuntimes leaves Node/Corepack alone. Useful when the host is
	// managed separately and prepare should only own the NextDeploy layer.
	SkipRuntimes bool
	// SkipHardening leaves fail2ban, logrotate, SSH, the firewall and
	// automatic updates alone.
	SkipHardening bool
	// SkipFirewall keeps the rest of hardening but leaves the firewall alone
	// (hosts that serve other things, or are firewalled by the provider).
	SkipFirewall bool
	// WebAccess is app.behind_cloudflare. With WebAccessCloudflare the
	// firewall admits 80 and 443 from Cloudflare's ranges only, and fail2ban
	// bans at the Caddy layer by client_ip, since a firewall ban would only
	// ever see Cloudflare. WebAccessProxies does the same for a provider load
	// balancer (ingress.type: external) with TrustedProxies. WebAccessKeep
	// keeps the host's current mode.
	WebAccess WebAccess
	// TrustedProxies are the load balancer's CIDRs for WebAccessProxies
	// (ingress.trusted_proxies).
	TrustedProxies []string
}

// PackageManager identifies the host's package manager.
type PackageManager string

const (
	PkgApt     PackageManager = "apt"
	PkgDnf     PackageManager = "dnf"
	PkgYum     PackageManager = "yum"
	PkgUnknown PackageManager = ""
)

// aptGetBinary is the executable that marks an apt host. PkgApt names the
// family; the binary prepare runs is apt-get.
const aptGetBinary = "apt-get"

// aptGet is how prepare runs apt-get: non-interactive, and with network
// limits. apt's defaults retry nothing and let a stalled mirror hold a
// connection for minutes; three retries with a 30 s per-connection timeout
// turn a flaky mirror into a short delay and a dead one into an error the
// command timeout never has to wait for.
const aptGet = "DEBIAN_FRONTEND=noninteractive apt-get " +
	"-o Acquire::Retries=3 -o Acquire::http::Timeout=30 -o Acquire::https::Timeout=30"

// rpmNetworkOptions are dnf's and yum's equivalent of aptGet's network
// limits: three retries, a 30 s timeout per connection.
const rpmNetworkOptions = "--setopt=retries=3 --setopt=timeout=30"

// DetectPackageManager picks the host's package manager, preferring dnf over
// yum (dnf is yum's successor and present alongside it on modern RHEL).
func DetectPackageManager(host Host) PackageManager {
	for _, candidate := range []struct {
		bin     string
		manager PackageManager
	}{
		{aptGetBinary, PkgApt},
		{string(PkgDnf), PkgDnf},
		{string(PkgYum), PkgYum},
	} {
		if _, ok := host.LookPath(candidate.bin); ok {
			return candidate.manager
		}
	}

	return PkgUnknown
}

// installCmd renders the non-interactive install invocation for manager.
func installCmd(manager PackageManager, pkgs ...string) (string, error) {
	list := strings.Join(pkgs, " ")

	switch manager {
	case PkgApt:
		return aptGet + " install -y -qq " + list, nil
	case PkgDnf:
		return "dnf install -y -q " + rpmNetworkOptions + " " + list, nil
	case PkgYum:
		return "yum install -y -q " + rpmNetworkOptions + " " + list, nil
	case PkgUnknown:
		return "", fmt.Errorf("%w — install %s manually", errNoPackageManager, list)
	default:
		return "", fmt.Errorf("%w (unrecognized %q) — install %s manually", errNoPackageManager, string(manager), list)
	}
}

// installPackages installs pkgs with the host's package manager.
func installPackages(host Host, manager PackageManager, pkgs ...string) error {
	cmd, err := installCmd(manager, pkgs...)
	if err != nil {
		return err
	}

	return runScript(host, "install "+strings.Join(pkgs, " "), cmd)
}

// runCmd runs a command whose output prepare doesn't need, and wraps any
// failure with what the command was for.
func runCmd(host Host, what, name string, args ...string) error {
	_, err := host.Run(name, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	return nil
}

// runScript is runCmd for shell scripts.
func runScript(host Host, what, script string) error {
	_, err := host.RunShell(script)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}

	return nil
}

// writeFile writes content to path and names the path on failure.
func writeFile(host Host, path, content string, perm os.FileMode) error {
	err := host.WriteFile(path, []byte(content), perm)
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}

	return nil
}

// mkdirAll creates path and names it on failure.
func mkdirAll(host Host, path string, perm os.FileMode) error {
	err := host.MkdirAll(path, perm)
	if err != nil {
		return fmt.Errorf("mkdir %s: %w", path, err)
	}

	return nil
}

// fileHasContent reports whether path exists with exactly want in it.
func fileHasContent(host Host, path, want string) bool {
	got, err := host.ReadFile(path)

	return err == nil && string(got) == want
}

// allExist reports whether every path exists.
func allExist(host Host, paths ...string) bool {
	for _, path := range paths {
		if !host.Exists(path) {
			return false
		}
	}

	return true
}

// allOnPath reports whether every binary resolves on PATH.
func allOnPath(host Host, names ...string) bool {
	for _, name := range names {
		if _, ok := host.LookPath(name); !ok {
			return false
		}
	}

	return true
}

// Plan builds the ordered provisioning steps for this host.
//
// Order matters and encodes real dependencies: the group must exist before the
// user that joins it, the user before the directories it owns, Node before the
// Corepack shims that Node provides.
func Plan(host Host, opts Options) []Step {
	manager := DetectPackageManager(host)

	return buildPlan(manager, resolveOptions(host, manager, opts), defaultSocketWait())
}

// resolveOptions replaces WebAccessKeep with the host's current mode.
func resolveOptions(host Host, manager PackageManager, opts Options) Options {
	// --skip-firewall means the firewall is not ours to read either: the
	// fail2ban jail alone then says which mode the host is in.
	probe := manager
	if opts.SkipFirewall {
		probe = PkgUnknown
	}

	web := resolveWebPolicy(host, probe, webPolicyOf(opts))
	opts.WebAccess, opts.TrustedProxies = web.access, web.proxies

	return opts
}

// buildPlan is Plan with the package manager and the socket wait injected, so
// tests can drive every branch without paying the production timeouts.
func buildPlan(manager PackageManager, opts Options, wait socketWait) []Step {
	steps := []Step{
		refreshIndexStep(manager),
		basePackagesStep(manager),
		serviceGroupStep(),
		serviceUserStep(),
		appTreeStep(),
		timeSyncStep(manager),
	}

	if !opts.SkipRuntimes {
		steps = append(steps, runtimeSteps(manager)...)
		steps = append(steps, dopplerStep())
	}

	// Edge before control plane before hardening. The daemon unit is ordered
	// After=caddy.service, and the hardening steps chown /var/log/caddy to the
	// caddy user — which only exists once Caddy is installed.
	steps = append(steps, caddySteps(manager)...)
	steps = append(steps, daemonSteps(wait)...)

	if !opts.SkipHardening {
		steps = append(steps, hardeningSteps(manager, webPolicyOf(opts))...)
		steps = append(steps, securitySteps(manager)...)

		if !opts.SkipFirewall {
			steps = append(steps, firewallStep(manager, webPolicyOf(opts)))
		}
	}

	steps = append(append(steps, geoSteps()...), clockSyncedStep())
	// Last: snapshot the freshly provisioned host as the security baseline.
	steps = append(steps, baselineStep())

	return steps
}

// refreshIndexStep refreshes the package index. It is optional: apt keeps
// the index it had when an update fails, so a mirror that is slow or down
// (the simulator met one trickling an index at 20 KB/s) costs a warning and
// the index timeout, not the whole run. A package missing from the old index
// still fails its own install step, with its own error.
func refreshIndexStep(manager PackageManager) Step {
	return Step{
		Name: "Refresh package index",
		Done: nil,
		Apply: func(host Host) error {
			switch manager {
			case PkgApt:
				return runScript(host, "refresh package index", aptGet+" update -qq")
			case PkgDnf, PkgYum:
				// dnf/yum refresh on demand; an explicit clean is enough.
				return runScript(host, "clean package cache", string(manager)+" clean all -q")
			case PkgUnknown:
				return errNoPackageManager
			default:
				return fmt.Errorf("%w (unrecognized %q)", errNoPackageManager, string(manager))
			}
		},
		Optional: true,
	}
}

// caBundlePaths are where ca-certificates puts the system trust bundle: the
// Debian/Ubuntu path, then the RHEL family's.
func caBundlePaths() []string {
	return []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt"}
}

// basePackagesInstalled reports whether everything basePackagesStep installs
// is present. It checks all four packages, not just the first two: a host
// prepared before unzip joined the list had curl and tar, so a Done that only
// looked at those skipped the step forever and unzip never arrived.
func basePackagesInstalled(host Host) bool {
	return allOnPath(host, "curl", "tar", "unzip") &&
		slices.ContainsFunc(caBundlePaths(), host.Exists)
}

func basePackagesStep(manager PackageManager) Step {
	return Step{
		Name: "Install base packages (curl, tar, ca-certificates, unzip)",
		Done: basePackagesInstalled,
		Apply: func(host Host) error {
			return installPackages(host, manager, "curl", "tar", "ca-certificates", "unzip")
		},
		Optional: false,
	}
}

func serviceGroupStep() Step {
	return Step{
		Name: "Create " + ServiceGroup + " group",
		Done: func(host Host) bool { return host.GroupExists(ServiceGroup) },
		Apply: func(host Host) error {
			return runCmd(host, "create "+ServiceGroup+" group", "groupadd", "--system", ServiceGroup)
		},
		Optional: false,
	}
}

func serviceUserStep() Step {
	return Step{
		Name: "Create " + ServiceUser + " system user",
		Done: func(host Host) bool { return host.UserExists(ServiceUser) },
		Apply: func(host Host) error {
			return runCmd(host, "create "+ServiceUser+" user", "useradd", "--system", "--gid", ServiceGroup,
				"--shell", "/sbin/nologin", "--no-create-home", ServiceUser)
		},
		Optional: false,
	}
}

// appTreeDirs is the directory tree the daemon deploys into, parents first.
func appTreeDirs() []string {
	return []string{AppRoot, AppsDir, UploadsDir, TmpDir}
}

func appTreeStep() Step {
	return Step{
		Name: "Create " + AppRoot + " directory tree",
		Done: func(host Host) bool { return allExist(host, appTreeDirs()...) },
		Apply: func(host Host) error {
			for _, dir := range appTreeDirs() {
				err := mkdirAll(host, dir, privateDirPerm)
				if err != nil {
					return err
				}

				err = host.Chown(dir, ServiceUser, ServiceGroup)
				if err != nil {
					return fmt.Errorf("chown %s: %w", dir, err)
				}
			}

			return nil
		},
		Optional: false,
	}
}

// GeoDBPath / GeoCronPath: the country database `nextdeployd traffic` reads
// and the monthly job that refreshes it.
const (
	GeoDBPath   = "/var/lib/nextdeploy/geo/dbip-country-lite.mmdb"
	GeoCronPath = "/etc/cron.d/nextdeploy-geoip"
)

// geoSteps install the DB-IP Lite country database (CC BY 4.0, no account
// needed) so `nextdeploy logs traffic` can show countries for traffic that
// doesn't come through Cloudflare. Optional: without it, countries fall back
// to Cloudflare's header or show as unknown — nothing else depends on it.
func geoSteps() []Step {
	return []Step{
		{
			Name: "Install GeoIP country database (DB-IP Lite)",
			Done: func(host Host) bool { return host.Exists(GeoDBPath) },
			Apply: func(host Host) error {
				return runCmd(host, "download GeoIP database",
					BinDir+"/nextdeployd", "geoip", "update", "--path="+GeoDBPath)
			},
			Optional: true,
		},
		{
			Name: "Schedule monthly GeoIP refresh",
			Done: func(host Host) bool { return fileHasContent(host, GeoCronPath, geoCron) },
			Apply: func(host Host) error {
				return writeFile(host, GeoCronPath, geoCron, configFilePerm)
			},
			Optional: true,
		},
	}
}

// runtimeSteps installs the JS runtimes the daemon can emit an ExecStart for.
//
// The daemon supports npm/yarn/pnpm and will happily write
// ExecStart=/usr/local/bin/pnpm for a pnpm app. If pnpm isn't here, that app
// ships "successfully" and then fails at unit start. A support matrix in one
// component and a provisioning list in another that disagree is a latent
// outage — this function IS the provisioning half of that matrix.
func runtimeSteps(manager PackageManager) []Step {
	return []Step{nodeStep(manager), corepackStep()}
}

func nodeStep(manager PackageManager) Step {
	return Step{
		Name: "Install Node.js " + NodeMajor + " (NodeSource, signed repo, pinned key)",
		// Any node used to count, so a host with Node 16 or 18 skipped the
		// step. A newer major than NodeMajor is kept, not downgraded.
		Done: func(host Host) bool { return nodeMeetsPin(installedNodeVersion(host)) },
		Apply: func(host Host) error {
			err := installNodeSourceKey(host, manager)
			if err != nil {
				return err
			}

			err = runScript(host, "install Node.js "+NodeMajor, nodeInstallScript(manager))
			if err != nil {
				return err
			}

			err = linkIntoBinDir(host, "node", "npm", "npx")
			if err != nil {
				return err
			}

			// apt-get update only warns when the NodeSource repo cannot be
			// fetched, and the install then takes the distro's older nodejs;
			// an older node already in BinDir is not replaced either.
			version := installedNodeVersion(host)
			if !nodeMeetsPin(version) {
				return fmt.Errorf("%w: the units would run %q, need %s or newer", errNodeTooOld, version, NodeMajor)
			}

			return nil
		},
		Optional: false,
	}
}

// corepackScript enables the pnpm and yarn shims.
//
// Corepack is Node's built-in package-manager manager. The shim reads the
// app's own "packageManager" field and fetches that exact version on first
// run, so the version follows the app rather than being pinned to whatever
// the host installed.
const corepackScript = "set -e\n" +
	"corepack enable\n" +
	"corepack prepare pnpm@latest --activate\n" +
	"corepack prepare yarn@stable --activate\n"

func corepackStep() Step {
	return Step{
		Name: "Enable Corepack shims (pnpm, yarn)",
		Done: func(host Host) bool { return allExist(host, BinDir+"/pnpm", BinDir+"/yarn") },
		Apply: func(host Host) error {
			err := runScript(host, "enable Corepack", corepackScript)
			if err != nil {
				return err
			}

			return linkIntoBinDir(host, "pnpm", "yarn")
		},
		Optional: false,
	}
}

// installedNodeVersion is `node --version` for the node the units run:
// BinDir/node when it exists, else node on PATH (linkIntoBinDir links it
// there). It is "" when there is none or it does not run.
func installedNodeVersion(host Host) string {
	node := BinDir + "/node"
	if !host.Exists(node) {
		if _, ok := host.LookPath("node"); !ok {
			return ""
		}

		node = "node"
	}

	out, err := host.Run(node, "--version")
	if err != nil {
		return ""
	}

	return strings.TrimSpace(out)
}

// nodeMeetsPin reports whether version ("v22.12.0") is NodeMajor or newer.
func nodeMeetsPin(version string) bool {
	major, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), ".")

	got, err := strconv.Atoi(major)
	if err != nil {
		return false
	}

	want, err := strconv.Atoi(NodeMajor)

	return err == nil && got >= want
}

// linkIntoBinDir symlinks each named binary into BinDir. systemd ExecStart
// needs an absolute path (units don't inherit a login PATH), which is why the
// daemon's resolveBinary hard-codes /usr/local/bin — so whatever a package
// manager or installer put elsewhere has to be reachable there.
func linkIntoBinDir(host Host, names ...string) error {
	for _, name := range names {
		target := BinDir + "/" + name
		if host.Exists(target) {
			continue
		}

		src, ok := host.LookPath(name)
		if !ok {
			return fmt.Errorf("%s %w — cannot link into %s", name, errNotOnPath, BinDir)
		}

		if src == target {
			continue
		}

		_, err := host.Run("ln", "-sf", src, target)
		if err != nil {
			return fmt.Errorf("link %s -> %s: %w", src, target, err)
		}
	}

	return nil
}

// hardeningSteps provisions the ops safety net: log rotation and the fail2ban
// jails, including one that actually reads the WAF's audit log.
func hardeningSteps(manager PackageManager, web webPolicy) []Step {
	return []Step{
		fail2banInstallStep(manager),
		caddyLogDirStep(),
		logrotateStep(CaddyLogDir, "/etc/logrotate.d/caddy", logrotateCaddy),
		logrotateStep(DaemonLogDir, "/etc/logrotate.d/nextdeployd", logrotateNextdeployd),
		fail2banJailsStep(web),
	}
}

// fail2banInstallStep installs fail2ban. The jail step needs it to already be
// here. It used to only check for it and warn, which meant the ban-on-abuse
// layer was silently off on every host that didn't happen to ship it.
//
// On apt it installs nftables with it. Debian 12 and Ubuntu 24.04 set
// "banaction = nftables" in jail.d/defaults-debian.conf, but their fail2ban
// package only recommends nftables, and iptables (which ufw pulls in)
// satisfies that recommendation, so nft is often missing. Without it every
// firewall ban fails with "nft: not found" in fail2ban.log: off Cloudflare the
// jails ban no one, and a host leaving Cloudflare mode loses every ban it had,
// since fail2ban moves them from Caddy's ban list to the firewall on restart
// (found by the simulator, test/sim S6). Caddy-layer bans need no firewall
// tool, but a host can switch modes at any time, so nft is installed either
// way.
func fail2banInstallStep(manager PackageManager) Step {
	packages, tools := fail2banPackages(manager)

	return Step{
		Name: "Install " + strings.Join(packages, " and "),
		Done: func(host Host) bool { return allOnPath(host, tools...) },
		Apply: func(host Host) error {
			return installPackages(host, manager, packages...)
		},
		// A host that can't reach its package mirror still serves traffic.
		Optional: true,
	}
}

// fail2banPackage is fail2ban's package and systemd unit.
const fail2banPackage = "fail2ban"

// nftBinary is the tool Debian's and Ubuntu's default fail2ban banaction runs.
const nftBinary = "nft"

// fail2banPackages are the packages fail2banInstallStep installs on manager,
// and the binaries whose presence means they are installed. On dnf and yum
// the fail2ban package brings fail2ban-firewalld, whose banaction drives
// firewalld, which the firewall step installs.
func fail2banPackages(manager PackageManager) (packages, tools []string) {
	if manager == PkgApt {
		return []string{fail2banPackage, "nftables"}, []string{fail2banClient, nftBinary}
	}

	return []string{fail2banPackage}, []string{fail2banClient}
}

// caddyLogFiles are the logs Caddy and Coraza append to.
func caddyLogFiles() []string {
	return []string{"access.log", "audit.log", "debug.log"}
}

func caddyLogDirStep() Step {
	return Step{
		Name: "Create " + CaddyLogDir + " and Caddy fragment dir",
		Done: nil,
		Apply: func(host Host) error {
			err := ensureCaddyLogDir(host)
			if err != nil {
				return err
			}

			for _, name := range caddyLogFiles() {
				err = ensureCaddyLogFile(host, CaddyLogDir+"/"+name)
				if err != nil {
					return err
				}
			}

			return nil
		},
		Optional: false,
	}
}

// ensureCaddyLogDir creates the log and fragment directories and hands the log
// directory to the caddy user.
func ensureCaddyLogDir(host Host) error {
	for _, dir := range []string{CaddyLogDir, CaddyFragmentDir} {
		err := mkdirAll(host, dir, publicDirPerm)
		if err != nil {
			return err
		}
	}

	err := host.Chown(CaddyLogDir, caddyAccount, caddyAccount)
	if err != nil {
		return fmt.Errorf("set Caddy log directory ownership: %w", err)
	}

	return runCmd(host, "set Caddy log directory permissions", "chmod", "0755", CaddyLogDir)
}

// ensureCaddyLogFile creates one Caddy log owned by caddy, readable by all.
func ensureCaddyLogFile(host Host, path string) error {
	err := runCmd(host, "create Caddy log "+path, "touch", path)
	if err != nil {
		return err
	}

	err = host.Chown(path, caddyAccount, caddyAccount)
	if err != nil {
		return fmt.Errorf("set Caddy log ownership for %s: %w", path, err)
	}

	return runCmd(host, "set Caddy log permissions for "+path, "chmod", "0644", path)
}

// logrotateStep installs a logrotate policy for logDir at path.
func logrotateStep(logDir, path, policy string) Step {
	return Step{
		Name: "Install logrotate policy for " + logDir,
		// Content, not existence, like fail2banJailsInstalled: a host
		// prepared before a policy changed must get the new one on re-run.
		Done: func(host Host) bool { return fileHasContent(host, path, policy) },
		Apply: func(host Host) error {
			return writeFile(host, path, policy, configFilePerm)
		},
		Optional: false,
	}
}

// fail2banFile is one fail2ban filter or jail prepare owns.
type fail2banFile struct {
	path    string
	content string
}

// fail2banFiles are the filters, jails and the Caddy ban action. Behind
// Cloudflare or a load balancer the jails ban through the action instead of
// the firewall.
func fail2banFiles(web webPolicy) []fail2banFile {
	return []fail2banFile{
		{path: "/etc/fail2ban/filter.d/caddy-auth.conf", content: filterCaddyAuth},
		{path: "/etc/fail2ban/filter.d/caddy-waf.conf", content: filterCaddyWAF},
		{path: "/etc/fail2ban/action.d/" + caddyBanAction + ".conf", content: actionCaddyBan},
		{path: jailCaddyPath, content: jailCaddy(web)},
		{path: "/etc/fail2ban/jail.d/caddy-waf.conf", content: jailCaddyWAF(web)},
	}
}

// fail2banJailsInstalled compares content, not existence, for every file
// prepare owns: a host prepared before any filter or jail changed must get the
// new version on re-run (the client_ip fix was the first such change), and so
// must a host whose app.behind_cloudflare changed.
func fail2banJailsInstalled(host Host, web webPolicy) bool {
	for _, file := range fail2banFiles(web) {
		if !fileHasContent(host, file.path, file.content) {
			return false
		}
	}

	return true
}

// installFail2banJails writes every filter and jail, then restarts fail2ban
// so they take effect. On restart fail2ban flushes the bans of the old action
// and restores unexpired bans from its database through the new one, so a
// mode switch carries the bans over — in the firewall only if the
// banaction's tool exists, which is why fail2banInstallStep installs nft.
func installFail2banJails(host Host, web webPolicy) error {
	if _, ok := host.LookPath(fail2banClient); !ok {
		return errFail2banMissing
	}

	for _, file := range fail2banFiles(web) {
		err := mkdirAll(host, dirOf(file.path), publicDirPerm)
		if err != nil {
			return err
		}

		err = writeFile(host, file.path, file.content, configFilePerm)
		if err != nil {
			return err
		}
	}

	return runCmd(host, "restart fail2ban", "systemctl", "restart", fail2banPackage)
}

func fail2banJailsStep(web webPolicy) Step {
	return Step{
		Name:  "Install fail2ban filters and jails (access log + Coraza WAF)",
		Done:  func(host Host) bool { return fail2banJailsInstalled(host, web) },
		Apply: func(host Host) error { return installFail2banJails(host, web) },
		// A host without fail2ban still runs apps; warn, don't abort.
		Optional: true,
	}
}

func dirOf(path string) string {
	if i := strings.LastIndexByte(path, '/'); i > 0 {
		return path[:i]
	}

	return "/"
}
