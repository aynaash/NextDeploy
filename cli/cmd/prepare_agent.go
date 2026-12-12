package cmd

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/palette"
)

// The agent path provisions the server with nextdeployd itself instead of
// Ansible.
//
// Ansible needs a Python interpreter on the managed host — not because the
// provisioning needs one, but because Ansible ships Python modules there and
// executes them. On a small server that is real overhead, and a Python version
// mismatch between the control node and the target fails the run with an error
// that reads like a NextDeploy bug. nextdeployd is a static Go binary: the only
// thing this path needs on the target is a shell and curl (or wget).

// releaseAPIURL is where a dev build of the CLI resolves the daemon release
// from. A released CLI installs its own version instead.
const releaseAPIURL = "https://api.github.com/repos/aynaash/nextdeploy/releases/latest"

// releaseVersionPattern matches a released CLI version ("1.4.2" or "v1.4.2"),
// not "dev" or a snapshot build.
var releaseVersionPattern = regexp.MustCompile(`^v?\d+\.\d+\.\d+$`)

// bootstrapResolveLatest sets TAG to the latest release, for a CLI that is
// not a release itself.
const bootstrapResolveLatest = `
TAG="$($FETCH ` + releaseAPIURL + ` | grep '"tag_name"' | head -1 | sed 's/.*"tag_name": *"\([^"]*\)".*/\1/')"
if [ -z "$TAG" ]; then
  echo "could not resolve the latest nextdeploy release tag (no network, or GitHub rate limit)" >&2
  exit 1
fi
echo "This CLI is a development build; installing the latest release (${TAG})."
`

// bootstrapVerifyChecksum checks the downloaded archive ($DL) against the
// release's checksums.txt ($SUMS) before anything is extracted or installed
// as root. It needs $ARCHIVE (the asset name) and $URL (for the message).
const bootstrapVerifyChecksum = `EXPECTED="$(awk -v a="$ARCHIVE" '$2 == a { print $1; exit }' "$SUMS")"
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL="$(sha256sum "$DL" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL="$(shasum -a 256 "$DL" | awk '{ print $1 }')"
else
  echo "neither sha256sum nor shasum is available to verify the download" >&2
  exit 1
fi
if [ -z "$EXPECTED" ] || [ "$EXPECTED" != "$ACTUAL" ]; then
  echo "checksum mismatch for $ARCHIVE (URL: $URL); refusing to install it" >&2
  rm -f "$DL" "$SUMS"
  exit 1
fi
rm -f "$SUMS"
`

// prepareBootstrapDetect is the start of bootstrapScript: it works out how
// to escalate (sudo or not), the target's architecture, and which fetcher to
// use.
const prepareBootstrapDetect = `set -eu

# A minimal image running as root often has no sudo at all, so don't assume it.
if [ "$(id -u)" = "0" ]; then
  SUDO=""
elif command -v sudo >/dev/null 2>&1; then
  SUDO="sudo"
else
  echo "not root and sudo is unavailable — nextdeployd prepare needs to write to /opt, /etc and /usr/local" >&2
  exit 1
fi

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64)  ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;
  arm64)   ARCH=arm64 ;;
  *) echo "unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

# curl or wget — a minimal image may have only one, and requiring a specific
# fetcher would reintroduce exactly the kind of dependency this path removes.
if command -v curl >/dev/null 2>&1; then
  FETCH="curl -fsSL --retry 3 --retry-delay 2"
  FETCH_OUT="curl -fsSL --retry 3 --retry-delay 2 -o"
elif command -v wget >/dev/null 2>&1; then
  FETCH="wget -qO-"
  FETCH_OUT="wget -qO"
else
  echo "neither curl nor wget is available on this host — install one and re-run" >&2
  exit 1
fi
`

// bootstrapScript installs nextdeployd on the target and runs `prepare`.
//
// Written as POSIX sh (not bash) with no here-doc trickery so it survives being
// passed through an SSH command line on a minimal image. Every step is
// re-runnable: an already-current binary is reused rather than re-downloaded.
func bootstrapScript(prepareArgs string) string {
	return bootstrapScriptFor(shared.Version, prepareArgs)
}

// bootstrapScriptFor is bootstrapScript for a CLI at cliVersion. A released
// CLI installs the daemon release with the same version, so every flag it
// sends is one that daemon knows; a dev build installs the latest release.
// Either way the archive is checked against the release's checksums.txt.
func bootstrapScriptFor(cliVersion, prepareArgs string) string {
	resolveTag := bootstrapResolveLatest
	if releaseVersionPattern.MatchString(cliVersion) {
		resolveTag = "\nTAG=\"v" + strings.TrimPrefix(cliVersion, "v") + "\"\n"
	}

	return prepareBootstrapDetect + resolveTag + `
VERSION="${TAG#v}"
ARCHIVE="nextdeployd_${VERSION}_linux_${ARCH}.tar.gz"
RELEASE_URL="https://github.com/aynaash/nextdeploy/releases/download/${TAG}"
URL="${RELEASE_URL}/${ARCHIVE}"
DL=/tmp/nextdeployd.tar.gz
SUMS=/tmp/nextdeployd-checksums.txt
echo "Fetching nextdeployd ${TAG} for linux/${ARCH}..."
$FETCH_OUT "$DL" "$URL"
$FETCH_OUT "$SUMS" "${RELEASE_URL}/checksums.txt"
` + bootstrapVerifyChecksum + `

# Release assets are GoReleaser archives (the daemon binary plus LICENSE and
# README.md), not raw executables.
if ! tar -tzf /tmp/nextdeployd.tar.gz >/dev/null 2>&1; then
  echo "downloaded file is not a valid tar.gz archive (URL: $URL)" >&2
  rm -f /tmp/nextdeployd.tar.gz
  exit 1
fi
if ! tar -xzf /tmp/nextdeployd.tar.gz -C /tmp nextdeployd; then
  echo "could not extract nextdeployd from release archive" >&2
  rm -f /tmp/nextdeployd.tar.gz /tmp/nextdeployd
  exit 1
fi
rm -f /tmp/nextdeployd.tar.gz

if ! head -c 4 /tmp/nextdeployd | od -An -tx1 | grep -q '7f 45 4c 46'; then
  echo "extracted nextdeployd is not an ELF binary (URL: $URL)" >&2
  rm -f /tmp/nextdeployd
  exit 1
fi

$SUDO install -m 0755 /tmp/nextdeployd /usr/local/bin/nextdeployd
rm -f /tmp/nextdeployd
echo "Installed: $(/usr/local/bin/nextdeployd version)"

$SUDO /usr/local/bin/nextdeployd prepare ` + prepareArgs + `
`
}

// runPrepareAgent provisions serverName by installing nextdeployd there and
// running its prepare subcommand. Returns an error rather than exiting so the
// caller owns the exit path.
func runPrepareAgent(
	ctx context.Context,
	serverName string,
	serverCfg *config.ServerConfig,
	out io.Writer,
	opts agentOptions,
	openSSH func(target string) (sshDeploySession, error),
) error {
	prepareNoteWrite(palette.Amber.New().Fprintf(out,
		"\n Preparing server: %s (%s) — agent mode, no Python/Ansible required\n\n",
		serverName, serverCfg.Host))

	// Dial only this server: with --all, runPrepareAgent runs once per server,
	// and dialing every server each time let one dead node block the rest.
	srv, err := openSSH(serverName)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", serverName, err)
	}
	defer func() { prepareLogIgnored("close SSH connection", srv.CloseSSHConnection()) }()

	// The SSH client is keyed by the config name, which is empty for an
	// unnamed server (serverName is then its host).
	clientKey, err := srv.Target()
	if err != nil {
		return fmt.Errorf("connect to %s: %w", serverName, err)
	}

	script := bootstrapScript(strings.Join(daemonPrepareArgs(opts), " "))

	// Stream so the operator watches each step land, and so a hang is visible
	// rather than looking like a silent stall.
	_, err = srv.ExecuteCommand(ctx, clientKey, script, out)
	if err != nil {
		return fmt.Errorf("prepare on %s: %w", serverName, err)
	}

	return nil
}

// daemonPrepareArgs turns opts into `nextdeployd prepare` flags.
func daemonPrepareArgs(opts agentOptions) []string {
	var args []string

	if opts.SkipRuntimes {
		args = append(args, "--skip-runtimes")
	}

	if opts.SkipHardening {
		args = append(args, "--skip-hardening")
	}

	if opts.SkipFirewall {
		args = append(args, "--skip-firewall")
	}

	// Always explicit: nextdeployd treats a missing flag as "keep the host's
	// current mode" (what a CLI from before the flag sends), so only an
	// explicit =false can switch a locked host back to open. Both paths
	// install this CLI's own nextdeployd release first, so the flag is known.
	args = append(args, "--behind-cloudflare="+strconv.FormatBool(opts.BehindCloudflare))

	// Only for ingress.type: external, so every other prepare sends exactly
	// what it sent before. Without it the daemon follows --behind-cloudflare,
	// which converges a host away from a load balancer it was locked to.
	if len(opts.TrustedProxies) > 0 {
		args = append(args, "--trusted-proxies="+strings.Join(opts.TrustedProxies, ","))
	}

	return args
}

// hardenAfterPlaybookScript runs the installed daemon's own prepare after the
// Ansible playbook, as root, without re-installing runtimes.
func hardenAfterPlaybookScript(opts agentOptions) string {
	opts.SkipRuntimes = true

	return `if [ "$(id -u)" = "0" ]; then SUDO=""; else SUDO="sudo"; fi
$SUDO /usr/local/bin/nextdeployd prepare ` + strings.Join(daemonPrepareArgs(opts), " ") + "\n"
}

// agentOptions mirrors the daemon's prepare flags so the CLI can pass them on.
type agentOptions struct {
	SkipRuntimes  bool
	SkipHardening bool
	SkipFirewall  bool
	// BehindCloudflare is app.behind_cloudflare from nextdeploy.yml.
	BehindCloudflare bool
	// TrustedProxies is ingress.trusted_proxies (ingress.type: external):
	// the firewall admits 80/443 from these only, and fail2ban never bans
	// them.
	TrustedProxies []string
	// Domain is app.domain, named in the reminder to proxy its DNS when
	// prepare locks the server to Cloudflare.
	Domain string
}

// legacyAnsibleNotice is printed when the operator opts back into the playbook,
// so the Python requirement is a stated choice rather than a surprise.
func legacyAnsibleNotice(out io.Writer) {
	prepareNoteWrite(palette.Warn.New().Fprintln(out,
		"Using the legacy Ansible path. It requires ansible-playbook locally AND a Python\n"+
			"interpreter on the target. The default agent path (`nextdeploy prepare`) needs\n"+
			"neither — it runs the same provisioning from the nextdeployd static binary."))
}
