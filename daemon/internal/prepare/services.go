package prepare

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

// Paths for the edge (Caddy) and control-plane (nextdeployd) layers. Same rule
// as the constants in plan.go: the daemon assumes these at runtime, so they are
// named once and shared rather than spelled out per step.
const (
	CaddyfilePath  = "/etc/caddy/Caddyfile"
	CaddyUnitPath  = "/etc/systemd/system/caddy.service"
	DaemonConfDir  = "/etc/nextdeployd"
	DaemonConfPath = DaemonConfDir + "/config.json"
	DaemonUnitPath = "/etc/systemd/system/nextdeployd.service"
	DaemonSockDir  = "/run/nextdeployd"
	DaemonSockPath = DaemonSockDir + "/nextdeployd.sock"
)

const (
	// defaultSocketWaitTimeout bounds the wait for the daemon to bind its
	// socket after start.
	defaultSocketWaitTimeout = 30 * time.Second
	// defaultSocketPollInterval is how often the wait checks for the socket.
	defaultSocketPollInterval = 250 * time.Millisecond
	// secretBytes is the HMAC secret's length before hex encoding (256 bits).
	secretBytes = 32
)

var (
	// errCaddyNotOnPath means the Caddy installer ran but left no caddy binary.
	errCaddyNotOnPath = errors.New("caddy is still not on PATH after installation")
	// errNoCaddyUser means there is no caddy account to grant group access to.
	errNoCaddyUser = errors.New("the caddy user does not exist")
	// errSocketTimeout means the daemon started but never bound its socket.
	errSocketTimeout = errors.New("nextdeployd did not create its control socket")
)

// socketWait is how long, and how often, prepare waits for the daemon's
// socket. A value rather than a package variable so tests can shorten it
// without mutating shared state.
type socketWait struct {
	timeout time.Duration
	poll    time.Duration
}

func defaultSocketWait() socketWait {
	return socketWait{timeout: defaultSocketWaitTimeout, poll: defaultSocketPollInterval}
}

// archScript maps uname -m onto the release-artifact arch names, and is
// prepended to any script that downloads a binary.
const archScript = `ARCH="$(uname -m)"
case "$ARCH" in
  x86_64)        ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "unsupported architecture: $ARCH" >&2; exit 1 ;;
esac
`

// fetchScript picks whichever downloader the host has. Same reasoning as the
// CLI's bootstrap script: requiring a specific one reintroduces the dependency
// this path exists to remove.
const fetchScript = `if command -v curl >/dev/null 2>&1; then
  FETCH_OUT="curl -fsSL --retry 3 --retry-delay 2 -o"
elif command -v wget >/dev/null 2>&1; then
  FETCH_OUT="wget -qO"
else
  echo "neither curl nor wget is available on this host" >&2; exit 1
fi
`

// dopplerScript installs the Doppler CLI with Doppler's installer.
//
// The installer is saved to a private temp directory and run from there, not
// piped into sh: a pipe runs whatever arrived, so a download cut off halfway
// runs half a script as root. Doppler publishes no checksum or signature for
// the installer itself, so this cannot verify it; the installer does verify
// the CLI it downloads with gpgv. Which install method replaces this is an
// open decision (D-DOPPLER).
const dopplerScript = `set -e
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
if command -v curl >/dev/null 2>&1; then
  curl -fsSL --tlsv1.2 --proto "=https" --retry 3 -o "$TMP/install.sh" https://cli.doppler.com/install.sh
elif command -v wget >/dev/null 2>&1; then
  wget -t 3 -qO "$TMP/install.sh" https://cli.doppler.com/install.sh
else
  echo "neither curl nor wget is available — cannot install Doppler" >&2; exit 1
fi
sh "$TMP/install.sh"
`

// dopplerStep installs the Doppler CLI.
//
// The daemon only emits `doppler run -- <cmd>` when a deploy actually carries
// a Doppler token, so a host that never uses Doppler runs fine without it.
// Failing the whole prepare because cli.doppler.com was unreachable would
// punish every non-Doppler user.
func dopplerStep() Step {
	return Step{
		Name: "Install Doppler CLI",
		Done: func(host Host) bool { return host.Exists(BinDir + "/doppler") },
		Apply: func(host Host) error {
			err := runScript(host, "install Doppler CLI", dopplerScript)
			if err != nil {
				return err
			}

			return linkIntoBinDir(host, "doppler")
		},
		Optional: true,
	}
}

// caddyAptScript installs Caddy from its signed apt repository.
const caddyAptScript = `set -e
` + aptGet + ` install -y -qq debian-keyring debian-archive-keyring apt-transport-https gnupg
curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/gpg.key' \
  | gpg --batch --yes --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt' \
  > /etc/apt/sources.list.d/caddy-stable.list
` + aptGet + ` update -qq
` + aptGet + ` install -y -qq caddy
`

// caddyRPMScript installs Caddy with mgr (dnf or yum): COPR first, then the
// static release.
//
// The static release is checked against the sha512 in the release's
// checksums file before it is installed, and downloaded into a private mktemp
// directory, not a fixed /tmp path another user could plant first. The
// checksums file comes from the same release, so this catches a corrupt or
// swapped tarball but not a compromised release; that needs the cosign
// signature Caddy also publishes, and cosign on the host. The two long download lines are split across Go string
// literals only to fit the line limit; the script bytes are unchanged.
func caddyRPMScript(mgr string) string {
	return `set -e
` + archScript + fetchScript + `
# Try COPR first — it gives us the caddy user and a unit file for free.
if [ "` + mgr + `" = "dnf" ]; then
  dnf install -y -q ` + rpmNetworkOptions + ` 'dnf-command(copr)' >/dev/null 2>&1 || true
else
  yum install -y -q ` + rpmNetworkOptions + ` yum-plugin-copr >/dev/null 2>&1 || true
fi
` + mgr + ` copr enable -y @caddy/caddy >/dev/null 2>&1 || true
` + mgr + ` install -y -q ` + rpmNetworkOptions + ` caddy >/dev/null 2>&1 || true

if command -v caddy >/dev/null 2>&1; then
  exit 0
fi

# Fallback: the official static release tarball, checked against the sha512
# the release publishes before it is installed.
echo "COPR unavailable — falling back to the static Caddy release"
VER="$(curl -fsSL --retry 3 https://api.github.com/repos/caddyserver/caddy/releases/latest 2>/dev/null \
  | grep '"tag_name"' | head -1 | sed 's/.*"v\([^"]*\)".*/\1/')"
[ -z "$VER" ] && { echo "could not resolve the latest Caddy release" >&2; exit 1; }
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
REL="https://github.com/caddyserver/caddy/releases/download/v${VER}"
TARBALL="caddy_${VER}_linux_${ARCH}.tar.gz"
$FETCH_OUT "$TMP/$TARBALL" "$REL/$TARBALL"
$FETCH_OUT "$TMP/checksums.txt" "$REL/caddy_${VER}_checksums.txt"
awk -v f="$TARBALL" '$2 == f' "$TMP/checksums.txt" > "$TMP/expected.txt"
[ -s "$TMP/expected.txt" ] || { echo "Caddy $VER publishes no sha512 for $TARBALL" >&2; exit 1; }
(cd "$TMP" && sha512sum -c --status expected.txt) || ` +
		`{ echo "Caddy $VER tarball does not match its published sha512" >&2; exit 1; }
tar -xzf "$TMP/$TARBALL" --no-same-owner -C "$TMP" caddy
install -m 0755 "$TMP/caddy" /usr/local/bin/caddy
`
}

// caddyInstallScript renders the package-manager-specific install.
//
// The rpm path degrades through COPR to a static binary because COPR is not
// available on every RHEL derivative and a hard failure there would strand the
// host with no web server at all.
func caddyInstallScript(manager PackageManager) (string, error) {
	switch manager {
	case PkgApt:
		return caddyAptScript, nil
	case PkgDnf, PkgYum:
		return caddyRPMScript(string(manager)), nil
	case PkgUnknown:
		return "", fmt.Errorf("%w — install Caddy manually", errNoPackageManager)
	default:
		return "", fmt.Errorf("%w (unrecognized %q) — install Caddy manually", errNoPackageManager, string(manager))
	}
}

// caddySteps provisions the edge: Caddy itself, the Coraza WAF module every
// generated fragment depends on, a valid main Caddyfile, and a running service.
//
// This is the half of the deploy path the runtime steps don't cover. Without
// it, `nextdeploy ship` gets all the way to the Caddy stage of activateRelease
// and fails there — after the release is unpacked and the unit is running,
// which is the most confusing possible place to discover the host was never
// fully provisioned.
func caddySteps(manager PackageManager) []Step {
	return []Step{
		caddyInstallStep(manager),
		caddyGroupStep(),
		corazaStep(thisCaddyBuild()),
		caddyfileStep(),
		caddyServiceStep(),
	}
}

func caddyInstallStep(manager PackageManager) Step {
	return Step{
		Name: "Install Caddy",
		Done: func(host Host) bool { return allOnPath(host, caddyAccount) },
		Apply: func(host Host) error {
			script, err := caddyInstallScript(manager)
			if err != nil {
				return err
			}

			err = runScript(host, "install Caddy", script)
			if err != nil {
				return err
			}

			if !allOnPath(host, caddyAccount) {
				return errCaddyNotOnPath
			}

			return ensureCaddyService(host)
		},
		Optional: false,
	}
}

// caddyGroupStep adds caddy to the service group.
//
// Caddy serves /_next/static/* straight from
// /opt/nextdeploy/apps/<app>/shared_static, but every directory on the way in
// is 0750 nextdeploy:nextdeploy. Without this membership the caddy user cannot
// even traverse /opt/nextdeploy, so every hashed asset 403s and the app loads
// without its JS or CSS while the deploy reports success.
//
// The playbook does this in its first phase with ignore_errors, because Caddy
// might not be installed yet. Running it here instead — right after the
// install step — means the account exists and a failure is real.
//
// A process keeps the groups it started with. The Caddy package starts Caddy
// on install, so on a fresh host Caddy is already running when usermod adds
// the group, and that Caddy still cannot read shared_static: every
// /_next/static file 403s until something restarts it (found by the
// simulator, test/sim). So when this step changed the membership and Caddy is
// running, it restarts Caddy. A restart, not a reload: a reload keeps the same
// process and with it the old groups. Done skips the whole step once caddy is
// a member, so a re-run never restarts it.
func caddyGroupStep() Step {
	return Step{
		Name: "Add caddy to the " + ServiceGroup + " group",
		Done: func(host Host) bool { return host.UserInGroup(caddyAccount, ServiceGroup) },
		Apply: func(host Host) error {
			if !host.UserExists(caddyAccount) {
				return fmt.Errorf("%w — cannot grant it %s group access", errNoCaddyUser, ServiceGroup)
			}

			err := runCmd(host, "add caddy to the "+ServiceGroup+" group",
				"usermod", "-aG", ServiceGroup, caddyAccount)
			if err != nil {
				return err
			}

			if !unitActive(host, caddyAccount) {
				return nil
			}

			return runCmd(host, "restart Caddy so it picks up the "+ServiceGroup+" group",
				"systemctl", "restart", caddyAccount)
		},
		Optional: false,
	}
}

// The Caddy build with the Coraza WAF and the DNS provider modules.
//
// Every release ships it as a caddy-coraza_<version>_linux_<arch>.tar.gz
// asset, built in the release workflow with xcaddy at the versions pinned in
// shared/config/versions.go (tools/caddybuild) and listed in the release's
// signed checksums.txt. Prepare installs the build from the release matching
// this nextdeployd, after FetchReleaseAsset has verified the signature and
// the archive's sha256: root never runs a binary nobody signed.
//
// It used to install caddyserver.com's download API output, which builds on
// request and publishes no checksum or signature, so the only check was that
// the download was an ELF binary.

// errNoCaddyBuild means this nextdeployd cannot name a release to take the
// Caddy build from, or that release has no verified Caddy build.
var errNoCaddyBuild = errors.New("no verified Caddy build with the Coraza WAF for this nextdeployd")

// caddyBuildFix is what the operator can do about errNoCaddyBuild.
const caddyBuildFix = "every NextDeploy release from " + updater.FirstSignedVersion +
	" ships a signed Caddy build; run `nextdeploy upgrade-daemon` (or re-run `nextdeploy prepare`) " +
	"to install a current nextdeployd, or put a Caddy with " + config.CorazaCaddyModule +
	" and the DNS provider modules on PATH yourself"

// caddyBuild is where the Coraza step takes Caddy from: the release of
// version (this daemon's own, shared.Version) for goarch.
type caddyBuild struct {
	version string
	goarch  string
}

// thisCaddyBuild is the build matching the running nextdeployd.
func thisCaddyBuild() caddyBuild {
	return caddyBuild{version: shared.Version, goarch: runtime.GOARCH}
}

// installVerifiedCaddy downloads build's Caddy archive, verified against the
// release's signed checksums.txt, and installs its caddy over caddyBin.
func installVerifiedCaddy(host Host, build caddyBuild, caddyBin string) error {
	dir, err := os.MkdirTemp("", "nextdeploy-caddy-*")
	if err != nil {
		return fmt.Errorf("create a private download directory: %w", err)
	}
	defer removeAllBestEffort(dir)

	asset := updater.CaddyArchiveName(build.version, build.goarch)
	archive := filepath.Join(dir, asset)

	err = host.FetchReleaseAsset(build.version, asset, archive)
	if err != nil {
		return fmt.Errorf("%w: %w — %s", errNoCaddyBuild, err, caddyBuildFix)
	}

	binary := filepath.Join(dir, caddyAccount)

	err = updater.ExtractBinaryForCLI(archive, caddyAccount, binary)
	if err != nil {
		return fmt.Errorf("extract caddy from %s: %w", asset, err)
	}

	return runCmd(host, "install the verified Caddy build", "install", "-m", "0755", binary, caddyBin)
}

// removeAllBestEffort deletes a private temp directory. A leftover directory
// in /tmp is harmless, so a failure is not the step's failure.
func removeAllBestEffort(dir string) {
	//nolint:errcheck // best-effort cleanup of a private mktemp directory; nothing depends on it
	_ = os.RemoveAll(dir)
}

// hasCorazaModule matches either the module ID (http.handlers.waf) or the
// directive (coraza_waf), so this doesn't start silently rebuilding Caddy on
// every run if upstream renames one of them.
func hasCorazaModule(host Host) bool {
	out, err := host.RunShell("caddy list-modules 2>/dev/null")
	if err != nil {
		return false
	}

	lower := strings.ToLower(out)

	return strings.Contains(lower, "coraza") || strings.Contains(lower, "http.handlers.waf")
}

// hasDNSModules reports whether Caddy has every supported DNS provider's
// module. A Caddy built by an older prepare has Coraza only, so prepare
// downloads it again once.
func hasDNSModules(host Host) bool {
	out, err := host.RunShell("caddy list-modules 2>/dev/null")
	if err != nil {
		return false
	}

	for _, id := range caddy.DNSModuleIDs() {
		if !strings.Contains(out, id) {
			return false
		}
	}

	return true
}

func corazaStep(build caddyBuild) Step {
	return Step{
		Name: "Ensure Caddy has the Coraza WAF and DNS provider modules",
		Done: func(host Host) bool { return hasCorazaModule(host) && hasDNSModules(host) },
		Apply: func(host Host) error {
			caddyBin, ok := host.LookPath(caddyAccount)
			if !ok {
				return errCaddyNotOnPath
			}

			err := installVerifiedCaddy(host, build, caddyBin)
			if err != nil {
				return err
			}

			restartIfRunning(host, caddyAccount)

			return nil
		},
		Optional: false,
	}
}

// restartIfRunning asks systemd to restart unit only if it is already running;
// before the first start it is a no-op. Its outcome is deliberately not
// checked here: a later step checks `systemctl is-active` on the same unit and
// starts it, so a failed restart surfaces there with its own context.
func restartIfRunning(host Host, unit string) {
	//nolint:errcheck // best-effort; the later "start" step verifies the unit is active and reports failures
	_, _ = host.Run("systemctl", "try-restart", unit)
}

// caddyfileSeeded reports whether the main Caddyfile already has everything
// the generated fragments rely on.
func caddyfileSeeded(host Host) bool {
	data, err := host.ReadFile(CaddyfilePath)
	if err != nil {
		return false
	}

	body := string(data)

	return strings.Contains(body, "order coraza_waf") &&
		strings.Contains(body, caddy.GlobalOptionsMarker) &&
		strings.Contains(body, caddyBanImport()) &&
		strings.Contains(body, "import "+CaddyFragmentDir) &&
		host.Exists(caddy.BanFilePath)
}

// desiredCaddyfile returns what the main Caddyfile should become. An existing
// NextDeploy Caddyfile has its global block upgraded in place, keeping its
// Cloudflare trust and per-host additions, and gains the ban import; anything
// else is replaced with the seed.
func desiredCaddyfile(host Host) string {
	data, err := host.ReadFile(CaddyfilePath)
	if err != nil {
		return mainCaddyfile()
	}

	upgraded, _ := caddy.UpgradeGlobalOptions(string(data))
	if strings.Contains(upgraded, "order coraza_waf") &&
		strings.Contains(upgraded, caddy.GlobalOptionsMarker) &&
		strings.Contains(upgraded, caddyFragmentImport()) {
		return caddy.EnsureBanImport(upgraded, caddyBanImport(), caddyFragmentImport())
	}

	return mainCaddyfile()
}

// ensureBanFile writes an empty ban file when there is none, so the main
// Caddyfile's import of it is valid. Existing bans are left alone.
func ensureBanFile(host Host) error {
	if host.Exists(caddy.BanFilePath) {
		return nil
	}

	return writeFile(host, caddy.BanFilePath, caddy.BanSnippet(nil), configFilePerm)
}

func caddyfileStep() Step {
	return Step{
		Name: "Seed " + CaddyfilePath + " and " + CaddyFragmentDir,
		Done: caddyfileSeeded,
		Apply: func(host Host) error {
			// 0755 on the fragment dir matches what NewCaddyManager converges
			// to at deploy time; seeding it tighter just means the first
			// deploy widens it again.
			err := mkdirAll(host, CaddyFragmentDir, publicDirPerm)
			if err != nil {
				return err
			}

			err = ensureBanFile(host)
			if err != nil {
				return err
			}

			return writeFile(host, CaddyfilePath, desiredCaddyfile(host), configFilePerm)
		},
		Optional: false,
	}
}

// unitActive reports whether systemd says unit is running.
func unitActive(host Host, unit string) bool {
	_, err := host.Run("systemctl", "is-active", "--quiet", unit)

	return err == nil
}

func caddyServiceStep() Step {
	return Step{
		Name: "Enable and start Caddy",
		Done: func(host Host) bool { return unitActive(host, caddyAccount) },
		Apply: func(host Host) error {
			err := runCmd(host, "reload systemd", "systemctl", "daemon-reload")
			if err != nil {
				return err
			}

			return runCmd(host, "enable and start Caddy", "systemctl", "enable", "--now", caddyAccount)
		},
		Optional: false,
	}
}

// packagedCaddyUnits are where a Caddy package (or a previous run) leaves its
// systemd unit.
func packagedCaddyUnits() []string {
	return []string{
		CaddyUnitPath,
		"/lib/systemd/system/caddy.service",
		"/usr/lib/systemd/system/caddy.service",
	}
}

// ensureCaddyService backfills what a package install would have provided but
// the static-binary fallback does not: the service account Caddy drops to, and
// a unit to run it under. Both are no-ops when the package supplied them.
func ensureCaddyService(host Host) error {
	err := ensureCaddyAccount(host)
	if err != nil {
		return err
	}
	// Package units live under /lib or /usr/lib; only write ours if neither the
	// package nor a previous run left one.
	if slices.ContainsFunc(packagedCaddyUnits(), host.Exists) {
		return nil
	}

	err = writeFile(host, CaddyUnitPath, caddyUnit, configFilePerm)
	if err != nil {
		return err
	}

	return runCmd(host, "reload systemd", "systemctl", "daemon-reload")
}

// ensureCaddyAccount creates the caddy group and user if they are missing.
func ensureCaddyAccount(host Host) error {
	if !host.GroupExists(caddyAccount) {
		err := runCmd(host, "create caddy group", "groupadd", "--system", caddyAccount)
		if err != nil {
			return err
		}
	}

	if host.UserExists(caddyAccount) {
		return nil
	}

	return runCmd(host, "create caddy user", "useradd", "--system", "--gid", caddyAccount,
		"--shell", "/sbin/nologin", "--home-dir", "/var/lib/caddy",
		"--create-home", caddyAccount)
}

// daemonSteps brings up the control plane: the HMAC secret the command
// signature is verified against, the unit that runs nextdeployd, and a socket
// with the ownership the CLI expects.
//
// Everything else prepare does is inert without this. `nextdeployd ship` on the
// host is only a socket client — if no daemon is listening, a fully provisioned
// server still rejects every deploy with "is nextdeployd running?".
func daemonSteps(wait socketWait) []Step {
	return []Step{
		daemonConfigStep(),
		daemonUnitStep(),
		daemonStartStep(wait),
	}
}

// daemonConfig renders the daemon's config.json around secret.
func daemonConfig(secret string) string {
	return fmt.Sprintf("{\n  \"security_secret\": %q\n}\n", secret)
}

func daemonConfigStep() Step {
	return Step{
		Name: "Write " + DaemonConfPath + " with an HMAC secret",
		Done: func(host Host) bool { return host.Exists(DaemonConfPath) },
		Apply: func(host Host) error {
			// The daemon self-generates a secret on first start if this is
			// absent, but writing it here closes that window and pins the
			// file at 0600: the socket is group-readable so the nextdeploy
			// group can connect, and only root can read the secret needed
			// to sign a command.
			secret, err := randomHex(secretBytes)
			if err != nil {
				return err
			}

			err = mkdirAll(host, DaemonConfDir, privateDirPerm)
			if err != nil {
				return err
			}

			return writeFile(host, DaemonConfPath, daemonConfig(secret), secretFilePerm)
		},
		Optional: false,
	}
}

func daemonUnitStep() Step {
	return Step{
		Name: "Install the nextdeployd systemd unit",
		Done: func(host Host) bool { return fileHasContent(host, DaemonUnitPath, daemonUnit) },
		Apply: func(host Host) error {
			err := writeFile(host, DaemonUnitPath, daemonUnit, configFilePerm)
			if err != nil {
				return err
			}

			err = runCmd(host, "reload systemd", "systemctl", "daemon-reload")
			if err != nil {
				return err
			}
			// Pick up a changed unit if the daemon is already running;
			// no-op otherwise, so this is safe before the first start.
			restartIfRunning(host, "nextdeployd")

			return nil
		},
		Optional: false,
	}
}

func daemonStartStep(wait socketWait) Step {
	return Step{
		Name: "Start nextdeployd and secure its control socket",
		Done: func(host Host) bool {
			return host.Exists(DaemonSockPath) && unitActive(host, "nextdeployd")
		},
		Apply: func(host Host) error {
			err := runCmd(host, "enable and start nextdeployd", "systemctl", "enable", "--now", "nextdeployd")
			if err != nil {
				return err
			}

			err = waitForSocket(host, DaemonSockPath, wait)
			if err != nil {
				return err
			}

			return secureSocket(host, DaemonSockPath)
		},
		Optional: false,
	}
}

// secureSocket sets the control socket to 0660 root:nextdeploy. That is the
// whole local authorization model — HandleCommand skips the IP allow-list for
// unix peers precisely because these permissions already gate them.
func secureSocket(host Host, path string) error {
	err := host.Chown(path, "root", ServiceGroup)
	if err != nil {
		return fmt.Errorf("chown %s: %w", path, err)
	}

	return runCmd(host, "chmod "+path, "chmod", "0660", path)
}

// waitForSocket polls until the daemon has bound its socket. systemd returns
// from `enable --now` once the process is forked, not once it is listening, so
// without this the chown below races the bind and fails on a fast return.
func waitForSocket(host Host, path string, wait socketWait) error {
	deadline := time.Now().Add(wait.timeout)

	for {
		if host.Exists(path) {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("%w: %s not there after %s — check `journalctl -u nextdeployd`",
				errSocketTimeout, path, wait.timeout)
		}

		time.Sleep(wait.poll)
	}
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)

	_, err := rand.Read(buf)
	if err != nil {
		return "", fmt.Errorf("generate random secret: %w", err)
	}

	return hex.EncodeToString(buf), nil
}
