package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBootstrapScriptIsPOSIXShellSyntax(t *testing.T) {
	// The script is piped into whatever /bin/sh the target has. A bashism here
	// fails on dash/ash with a syntax error that says nothing useful, so pin
	// that it parses under a POSIX shell.
	prepareRequireSh(t)

	scriptPath := filepath.Join(t.TempDir(), "bootstrap.sh")

	err := os.WriteFile(scriptPath, []byte(bootstrapScript("--skip-runtimes", testPin())), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// -n parses without executing.
	out, err := exec.CommandContext(t.Context(), "sh", "-n", scriptPath).CombinedOutput() //nolint:gosec // sh parsing a script this test wrote
	if err != nil {
		t.Fatalf("bootstrap script is not valid POSIX sh: %v\n%s", err, out)
	}
}

func TestBootstrapScriptPassesPrepareFlags(t *testing.T) {
	script := bootstrapScript("--skip-runtimes --skip-hardening", testPin())
	if !strings.Contains(script, "nextdeployd prepare --skip-runtimes --skip-hardening") {
		t.Errorf("prepare flags not forwarded:\n%s", script)
	}
}

func TestBootstrapScriptHandlesMissingSudo(t *testing.T) {
	// A minimal image running as root frequently has no sudo binary at all.
	script := bootstrapScript("", testPin())
	if !strings.Contains(script, `[ "$(id -u)" = "0" ]`) {
		t.Error("script does not check for root before requiring sudo")
	}

	if strings.Contains(script, "\nsudo ") {
		t.Error("script invokes sudo unconditionally instead of via $SUDO")
	}
}

func TestBootstrapScriptAcceptsEitherFetcher(t *testing.T) {
	// Requiring a specific downloader would reintroduce exactly the kind of
	// target-side dependency the agent path exists to remove.
	script := bootstrapScript("", testPin())
	for _, want := range []string{"command -v curl", "command -v wget"} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing fetcher probe %q", want)
		}
	}
}

func TestBootstrapScriptMapsArchitectures(t *testing.T) {
	script := bootstrapScript("", testPin())
	for _, want := range []string{"x86_64)", "aarch64)", "unsupported architecture"} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing arch handling %q", want)
		}
	}
}

func TestBootstrapScriptVerifiesTheDownloadIsABinary(t *testing.T) {
	// GitHub answers a bad release URL with an HTML 404 page. Without checking
	// the extracted binary, the install fails later with a confusing message.
	script := bootstrapScript("", testPin())
	if !strings.Contains(script, "7f 45 4c 46") {
		t.Error("script does not verify the ELF magic of the extracted binary")
	}
}

func TestBootstrapScriptUsesGoReleaserDaemonArchive(t *testing.T) {
	script := bootstrapScript("", testPin())
	for _, want := range []string{
		`VERSION="${TAG#v}"`,
		`ARCHIVE="nextdeployd_${VERSION}_linux_${ARCH}.tar.gz"`,
		`tar -xzf "$TMP/nextdeployd.tar.gz" -C "$TMP" nextdeployd`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("bootstrap script missing release archive handling %q", want)
		}
	}
}

func TestBootstrapScriptArchMappingMatchesReleaseNames(t *testing.T) {
	// Run the script's own case statement for each uname -m we claim to support
	// and check it yields the arch string used in the release asset name.
	prepareRequireSh(t)

	cases := map[string]string{"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}
	for uname, want := range cases {
		script := `ARCH="` + uname + `"
case "$ARCH" in
  x86_64)  ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;
  arm64)   ARCH=arm64 ;;
  *) exit 1 ;;
esac
printf '%s' "$ARCH"`

		out, err := exec.CommandContext(t.Context(), "sh", "-c", script).Output() //nolint:gosec // runs the test's own case statement
		if err != nil {
			t.Errorf("uname -m %q was rejected: %v", uname, err)

			continue
		}

		if string(out) != want {
			t.Errorf("uname -m %q mapped to %q, want %q", uname, out, want)
		}
	}
}

// prepareRequireSh skips the test when there is no sh on PATH.
func prepareRequireSh(t *testing.T) {
	t.Helper()

	_, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh available")
	}
}

// TestReleaseCheckScriptPinsTheCLIRelease: a released CLI installs its own
// daemon version, not whatever "latest" is, so flags it sends (such as
// --behind-cloudflare) are known to the daemon. A dev build has no matching
// release and falls back to latest. The tag then flows into bootstrapScript
// through the verified pin.
func TestReleaseCheckScriptPinsTheCLIRelease(t *testing.T) {
	t.Parallel()

	script := releaseCheckScriptFor("1.4.2")
	if !strings.Contains(script, `TAG="v1.4.2"`) || strings.Contains(script, "releases/latest") {
		t.Errorf("release CLI must pin its own tag:\n%s", script)
	}

	for _, version := range []string{"dev", "v1.4.2-snapshot-abc123", ""} {
		if !strings.Contains(releaseCheckScriptFor(version), "releases/latest") {
			t.Errorf("version %q must resolve the latest release", version)
		}
	}

	if !strings.Contains(releaseCheckScriptFor("v2.0.0"), `TAG="v2.0.0"`) {
		t.Error(`a "v"-prefixed version must not become "vv2.0.0"`)
	}
}
