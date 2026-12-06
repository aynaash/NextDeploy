package cicd

import "strings"

// Shell fragments shared by the GitHub and GitLab renderers.
//
// The workflows embed shell scripts, so everything here is data: the bytes a
// renderer emits must not change when the Go around them is restructured. The
// golden files in testdata pin the exact output.

// dopplerInstallURL is the Doppler CLI installer.
const dopplerInstallURL = "https://cli.doppler.com/install.sh"

// dopplerFetch downloads the Doppler installer to stdout, curl first and wget
// as a fallback. Callers pipe it into `sh` (GitLab, root) or `sudo sh` (GitHub).
const dopplerFetch = `(curl -Ls --tlsv1.2 --proto "=https" --retry 3 ` + dopplerInstallURL +
	` || wget -t 3 -qO- ` + dopplerInstallURL + `)`

// awkPickArchive prints the checksums.txt line for $ARCHIVE and fails when
// the release does not list it.
const awkPickArchive = `'$2 == archive { print; found=1 } END { if (!found) exit 1 }'`

// verifyChecksumCmd checks the downloaded CLI archive against the release's
// published checksums.
const verifyChecksumCmd = `(cd "$TMP_DIR" && awk -v archive="$ARCHIVE" ` + awkPickArchive +
	` checksums.txt | sha256sum --check --status)`

// The nextdeploy.yml probes the runtime detection falls back to when the CLI
// cannot name the target.
const (
	grepCloudflareProvider = `grep -qE '^[[:space:]]*provider:[[:space:]]*["'\'']?cloudflare["'\'']?' nextdeploy.yml`
	grepAWSProvider        = `grep -qE '^[[:space:]]*provider:[[:space:]]*["'\'']?aws["'\'']?' nextdeploy.yml`
	grepVPSTarget          = `grep -qE '^[[:space:]]*(target_type|target):[[:space:]]*["'\'']?vps["'\'']?' nextdeploy.yml`
	grepServerBlock        = `grep -qE '^[[:space:]]*(deployment|server|servers):' nextdeploy.yml`
	grepNoProvider         = `! grep -qE '^[[:space:]]*provider:' nextdeploy.yml`
)

// shellIndentStep is how far a nested shell block is indented.
const shellIndentStep = "  "

// detectTargetScript resolves the deployment type into the shell variable
// typeVar: the generation-time NEXTDEPLOY_TARGET_TYPE first, then
// `nextdeploy target`, then nextdeploy.yml probes. errorPrefix is put before
// the failure message (GitHub uses "::error::" to annotate the run). Every
// line starts with pad.
func detectTargetScript(pad, typeVar, errorPrefix string) string {
	unresolved := pad + `if [ -z "$` + typeVar + `" ] || [ "$` + typeVar + `" = "auto" ]; then` + "\n"

	return pad + typeVar + `="${NEXTDEPLOY_TARGET_TYPE:-}"` + "\n" +
		unresolved +
		askCLIForTargetScript(pad+shellIndentStep, typeVar) +
		pad + "fi\n" +
		unresolved +
		guessTargetScript(pad+shellIndentStep, typeVar, errorPrefix) +
		pad + "fi\n"
}

// askCLIForTargetScript sets typeVar from `nextdeploy target` when the CLI
// is on PATH.
func askCLIForTargetScript(pad, typeVar string) string {
	return pad + "if command -v nextdeploy >/dev/null 2>&1; then\n" +
		pad + shellIndentStep + typeVar + "=$(nextdeploy target 2>/dev/null || true)\n" +
		pad + "fi\n"
}

// guessTargetScript sets typeVar from nextdeploy.yml, or fails the job when
// the file names no recognizable target.
func guessTargetScript(pad, typeVar, errorPrefix string) string {
	inner := pad + shellIndentStep
	vpsTest := strings.Join([]string{grepVPSTarget, grepServerBlock, grepNoProvider}, " || ")

	return pad + "if " + grepCloudflareProvider + "; then\n" +
		inner + typeVar + "=" + TargetCloudflare + "\n" +
		pad + "elif " + grepAWSProvider + "; then\n" +
		inner + typeVar + "=" + TargetAWS + "\n" +
		pad + "elif " + vpsTest + "; then\n" +
		inner + typeVar + "=" + TargetVPS + "\n" +
		pad + "else\n" +
		inner + `echo "` + errorPrefix + `Could not determine deployment type from nextdeploy.yml"; exit 1` + "\n" +
		pad + "fi\n"
}

// indentLines puts pad before every non-empty line of script. Empty lines
// stay empty so YAML block scalars carry no trailing whitespace.
func indentLines(script, pad string) string {
	lines := strings.SplitAfter(script, "\n")

	var out strings.Builder

	for _, line := range lines {
		if line != "" && line != "\n" {
			out.WriteString(pad)
		}

		out.WriteString(line)
	}

	return out.String()
}
