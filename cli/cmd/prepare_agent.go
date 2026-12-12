package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/palette"
	"github.com/aynaash/nextdeploy/v3/shared/updater"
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

// releaseAPIURL is where a development build of the CLI resolves the daemon
// release from. A released CLI installs its own version instead.
const releaseAPIURL = "https://api.github.com/repos/aynaash/nextdeploy/releases/latest"

// releaseDownloadURL is the root of every release's assets.
const releaseDownloadURL = "https://github.com/aynaash/nextdeploy/releases/download"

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

// releaseCheckScript is the first of the two scripts prepare runs on the
// target. It picks the release (the CLI's own, or the latest for a
// development build; see releaseCheckScriptFor) and prints the release's checksums.txt and
// checksums.txt.minisig, length-prefixed so the CLI gets them byte for byte.
// The CLI verifies the signature with the key built into it and only then
// trusts a hash: the target has no minisign, and needs none.
func releaseCheckScript() string {
	return releaseCheckScriptFor(shared.Version)
}

// releaseVersionPattern matches a released CLI version ("1.4.2" or
// "v1.4.2"), not "dev" or a snapshot build.
var releaseVersionPattern = regexp.MustCompile(`^v?\d+\.\d+\.\d+$`)

// bootstrapResolveLatest sets TAG to the latest release, for a CLI that is
// not a release itself.
const bootstrapResolveLatest = `
TAG="$($FETCH ` + releaseAPIURL + ` | grep '"tag_name"' | head -1 | sed 's/.*"tag_name": *"\([^"]*\)".*/\1/')"
if [ -z "$TAG" ]; then
  echo "could not resolve the latest nextdeploy release tag (no network, or GitHub rate limit)" >&2
  exit 1
fi
echo "This CLI is a development build; installing the latest release (${TAG})." >&2
`

// releaseCheckScriptFor is releaseCheckScript for a CLI of version
// cliVersion. A released CLI installs its own daemon version, not whatever
// "latest" is, so the flags it sends (such as --behind-cloudflare) are ones
// its daemon knows. A development build has no matching release and takes
// the latest.
func releaseCheckScriptFor(cliVersion string) string {
	resolveTag := bootstrapResolveLatest
	if releaseVersionPattern.MatchString(cliVersion) {
		resolveTag = "TAG=\"v" + strings.TrimPrefix(cliVersion, "v") + "\"\n"
	}

	return prepareBootstrapDetect + `
# ` + releaseCheckMarker + `: resolve the release and print its checksums for the CLI to verify.
` + resolveTag + `
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
BASE="` + releaseDownloadURL + `/${TAG}"
if ! $FETCH_OUT "$TMP/sums" "$BASE/checksums.txt"; then
  echo "could not download checksums.txt for nextdeploy ${TAG}" >&2
  exit 1
fi

emit() {
  printf '` + releaseFileMarker + ` %s %s\n' "$1" "$(wc -c < "$2" | tr -d ' ')"
  cat "$2"
  printf '\n` + releaseEndMarker + `\n'
}

printf '` + releaseTagMarker + ` %s\n' "$TAG"
emit checksums.txt "$TMP/sums"
if $FETCH_OUT "$TMP/sig" "$BASE/checksums.txt.minisig" 2>/dev/null; then
  emit checksums.txt.minisig "$TMP/sig"
fi
`
}

// bootstrapScript installs nextdeployd on the target and runs `prepare`.
//
// It installs exactly the release pin names, and only an archive whose
// sha256 matches the one the CLI took from the release's verified
// checksums.txt. Written as POSIX sh (not bash) with no here-doc trickery so
// it survives being passed through an SSH command line on a minimal image.
// It downloads into a private mktemp directory, not a fixed /tmp path
// another user could plant first.
func bootstrapScript(prepareArgs string, pin releasePin) string {
	return prepareBootstrapDetect + `
TAG="` + pin.tag + `"
case "$ARCH" in
  amd64) WANT="` + pin.sums["amd64"] + `" ;;
  arm64) WANT="` + pin.sums["arm64"] + `" ;;
  *) WANT="" ;;
esac
if [ -z "$WANT" ]; then
  echo "nextdeploy ${TAG} lists no nextdeployd archive for linux/${ARCH} in its checksums.txt" >&2
  exit 1
fi

VERSION="${TAG#v}"
ARCHIVE="nextdeployd_${VERSION}_linux_${ARCH}.tar.gz"
URL="` + releaseDownloadURL + `/${TAG}/${ARCHIVE}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
echo "Fetching nextdeployd ${TAG} for linux/${ARCH}..."
$FETCH_OUT "$TMP/nextdeployd.tar.gz" "$URL"

if command -v sha256sum >/dev/null 2>&1; then
  GOT="$(sha256sum "$TMP/nextdeployd.tar.gz" | cut -d' ' -f1)"
elif command -v shasum >/dev/null 2>&1; then
  GOT="$(shasum -a 256 "$TMP/nextdeployd.tar.gz" | cut -d' ' -f1)"
elif command -v openssl >/dev/null 2>&1; then
  GOT="$(openssl dgst -sha256 -r "$TMP/nextdeployd.tar.gz" | cut -d' ' -f1)"
else
  echo "no sha256sum, shasum or openssl on this host — cannot verify nextdeployd" >&2
  exit 1
fi
if [ "$GOT" != "$WANT" ]; then
  echo "nextdeployd ${TAG} does not match the sha256 in its verified checksums.txt; not installing it" >&2
  echo "  want ${WANT}, got ${GOT} (URL: $URL)" >&2
  exit 1
fi
echo "nextdeployd ${TAG} archive verified (sha256 ${GOT})"

# Release assets are GoReleaser archives (the daemon binary plus LICENSE and
# README.md), not raw executables.
if ! tar -xzf "$TMP/nextdeployd.tar.gz" -C "$TMP" nextdeployd; then
  echo "could not extract nextdeployd from release archive" >&2
  exit 1
fi

if ! head -c 4 "$TMP/nextdeployd" | od -An -tx1 | grep -q '7f 45 4c 46'; then
  echo "extracted nextdeployd is not an ELF binary (URL: $URL)" >&2
  exit 1
fi

$SUDO install -m 0755 "$TMP/nextdeployd" /usr/local/bin/nextdeployd
echo "Installed: $(/usr/local/bin/nextdeployd version)"

$SUDO /usr/local/bin/nextdeployd prepare ` + prepareArgs + `
`
}

// Markers in releaseCheckScript's output.
const (
	releaseCheckMarker = "ND-RELEASE-CHECK"
	releaseTagMarker   = "ND-TAG"
	releaseFileMarker  = "ND-FILE"
	releaseEndMarker   = "ND-END"
	checksumsFile      = "checksums.txt"
	signatureFile      = "checksums.txt.minisig"
	daemonArchiveBase  = "nextdeployd"
)

var (
	// errReleaseCheck is releaseCheckScript output the CLI cannot read.
	errReleaseCheck = errors.New("unexpected release check output from the server")
	// errBadFileLength and errNoEndMarker are a malformed file section.
	errBadFileLength = errors.New("bad file length")
	errNoEndMarker   = errors.New("missing end marker")
	// errDaemonNotListed means the verified checksums.txt names no
	// nextdeployd archive at all.
	errDaemonNotListed = errors.New("the release's checksums.txt lists no nextdeployd archive")
	// releaseTagPattern is a release tag safe to put in a shell script.
	releaseTagPattern = regexp.MustCompile(`^v\d+\.\d+\.\d+[0-9A-Za-z.+-]*$`)
	// sha256Pattern is a hex SHA-256, as checksums.txt lists it.
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// releaseCheck is what releaseCheckScript printed: the release tag, its
// checksums.txt, and its checksums.txt.minisig (nil when it has none).
type releaseCheck struct {
	tag       string
	checksums []byte
	signature []byte
}

// parseReleaseCheck reads releaseCheckScript's output.
func parseReleaseCheck(out string) (releaseCheck, error) {
	check := releaseCheck{tag: "", checksums: nil, signature: nil}

	rest := out
	for rest != "" {
		line, after, _ := strings.Cut(rest, "\n")
		fields := strings.Fields(line)

		switch {
		case len(fields) == 2 && fields[0] == releaseTagMarker:
			check.tag = fields[1]
			rest = after
		case len(fields) == 3 && fields[0] == releaseFileMarker:
			body, remaining, err := cutFile(after, fields[2])
			if err != nil {
				return check, fmt.Errorf("%w: %s: %w", errReleaseCheck, fields[1], err)
			}

			check.store(fields[1], body)

			rest = remaining
		default:
			rest = after
		}
	}

	if !releaseTagPattern.MatchString(check.tag) || check.checksums == nil {
		return check, fmt.Errorf("%w: no valid release tag and checksums.txt", errReleaseCheck)
	}

	return check, nil
}

// store keeps a file the release check printed.
func (c *releaseCheck) store(name string, body []byte) {
	switch name {
	case checksumsFile:
		c.checksums = body
	case signatureFile:
		c.signature = body
	default:
	}
}

// cutFile takes size bytes off the front of rest, then the end marker.
func cutFile(rest, size string) (body []byte, remaining string, err error) {
	length, err := strconv.Atoi(size)
	if err != nil || length < 0 || length > len(rest) {
		return nil, "", fmt.Errorf("%w %q", errBadFileLength, size)
	}

	end := "\n" + releaseEndMarker + "\n"
	if !strings.HasPrefix(rest[length:], end) {
		return nil, "", errNoEndMarker
	}

	return []byte(rest[:length]), rest[length+len(end):], nil
}

// releasePin is the release the bootstrap installs and the sha256 of its
// nextdeployd archive per architecture, from the verified checksums.txt.
type releasePin struct {
	tag  string
	sums map[string]string
}

// checksumVerifier checks a release's checksums.txt against its signature
// and returns the parsed checksums: updater.VerifyReleaseChecksums.
type checksumVerifier func(tag string, checksums, sig []byte, warn io.Writer) (map[string]string, error)

// pinRelease verifies check with verify and pins the nextdeployd archives.
func pinRelease(check releaseCheck, verify checksumVerifier, out io.Writer) (releasePin, error) {
	sums, err := verify(check.tag, check.checksums, check.signature, out)
	if err != nil {
		return releasePin{tag: "", sums: nil}, fmt.Errorf("verify nextdeploy %s: %w", check.tag, err)
	}

	pin := releasePin{tag: check.tag, sums: map[string]string{}}

	for _, arch := range []string{"amd64", "arm64"} {
		sum := sums[updater.ReleaseArchiveName(check.tag, daemonArchiveBase, "linux", arch)]
		if sha256Pattern.MatchString(sum) {
			pin.sums[arch] = sum
		}
	}

	if len(pin.sums) == 0 {
		return pin, fmt.Errorf("%w (release %s)", errDaemonNotListed, check.tag)
	}

	return pin, nil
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
	verify checksumVerifier,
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

	pin, err := verifiedRelease(ctx, srv, clientKey, verify, out)
	if err != nil {
		return fmt.Errorf("prepare %s: %w", serverName, err)
	}

	script := bootstrapScript(strings.Join(agentArgs(opts), " "), pin)

	// Stream so the operator watches each step land, and so a hang is visible
	// rather than looking like a silent stall.
	_, err = srv.ExecuteCommand(ctx, clientKey, script, out)
	if err != nil {
		return fmt.Errorf("prepare on %s: %w", serverName, err)
	}

	return nil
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

// agentArgs are the nextdeployd prepare flags for opts.
func agentArgs(opts agentOptions) []string {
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
// Ansible playbook, as root, without re-installing runtimes, so a host
// prepared with --ansible gets the same hardening as the default path.
func hardenAfterPlaybookScript(opts agentOptions) string {
	opts.SkipRuntimes = true

	return `if [ "$(id -u)" = "0" ]; then SUDO=""; else SUDO="sudo"; fi
$SUDO /usr/local/bin/nextdeployd prepare ` + strings.Join(agentArgs(opts), " ") + "\n"
}

// verifiedRelease learns from the target which release it will fetch and
// that release's checksums, and verifies them here, where the release key
// is. The bootstrap then installs only an archive matching a verified hash.
func verifiedRelease(
	ctx context.Context, srv sshDeploySession, clientKey string, verify checksumVerifier, out io.Writer,
) (releasePin, error) {
	checkOut, err := srv.ExecuteCommand(ctx, clientKey, releaseCheckScript(), nil)
	if err != nil {
		return releasePin{tag: "", sums: nil}, fmt.Errorf("check the nextdeploy release: %w", err)
	}

	check, err := parseReleaseCheck(checkOut)
	if err != nil {
		return releasePin{tag: "", sums: nil}, err
	}

	pin, err := pinRelease(check, verify, out)
	if err != nil {
		return pin, err
	}

	if check.signature != nil {
		prepareNoteWrite(fmt.Fprintf(out, " nextdeploy %s: checksums.txt signature verified\n", pin.tag))
	}

	return pin, nil
}
