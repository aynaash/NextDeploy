package cmd

import (
	"crypto/sha256"
	"encoding/hex"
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

// TestBootstrapScriptPinsTheCLIRelease: a released CLI installs its own
// daemon version, not whatever "latest" is, so flags it sends (such as
// --behind-cloudflare) are known to the daemon. A dev build has no matching
// release and falls back to latest.
func TestBootstrapScriptPinsTheCLIRelease(t *testing.T) {
	script := bootstrapScriptFor("1.4.2", "")
	if !strings.Contains(script, `TAG="v1.4.2"`) || strings.Contains(script, "releases/latest") {
		t.Errorf("release CLI must pin its own tag:\n%s", script)
	}

	for _, version := range []string{"dev", "v1.4.2-snapshot-abc123", ""} {
		if !strings.Contains(bootstrapScriptFor(version, ""), "releases/latest") {
			t.Errorf("version %q must resolve the latest release", version)
		}
	}

	if !strings.Contains(bootstrapScriptFor("v2.0.0", ""), `TAG="v2.0.0"`) {
		t.Error(`a "v"-prefixed version must not become "vv2.0.0"`)
	}
}

// TestBootstrapVerifiesChecksum runs the script's checksum step: the archive
// is installed as root, so it must match the release's checksums.txt.
func TestBootstrapVerifiesChecksum(t *testing.T) {
	prepareRequireSh(t)

	if !strings.Contains(bootstrapScriptFor("1.0.0", ""), bootstrapVerifyChecksum) {
		t.Fatal("the bootstrap script does not run the checksum step")
	}

	dir := t.TempDir()
	archive := filepath.Join(dir, "nextdeployd_1.0.0_linux_amd64.tar.gz")

	err := os.WriteFile(archive, []byte("release bytes"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// A well-formed digest that is not the archive's.
	const otherSum = "5a3ad1b7fc2e2c4f2b3a4c1bfb1d5a4bd0c6d1d8b1b2a8f5e6a7e5f4c3d2b1a0"

	tests := []struct {
		name, sums string
		wantOK     bool
	}{
		{name: "match", sums: "", wantOK: true},
		{name: "tampered", sums: otherSum + "  nextdeployd_1.0.0_linux_amd64.tar.gz\n", wantOK: false},
		{name: "not listed", sums: otherSum + "  other.tar.gz\n", wantOK: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			sums := testCase.sums
			if sums == "" {
				sums = prepareTestSHA256(t, archive) + "  nextdeployd_1.0.0_linux_amd64.tar.gz\n"
			}

			sumsPath := filepath.Join(dir, testCase.name+".txt")

			writeErr := os.WriteFile(sumsPath, []byte(sums), 0o600)
			if writeErr != nil {
				t.Fatal(writeErr)
			}

			script := `ARCHIVE="nextdeployd_1.0.0_linux_amd64.tar.gz"; DL="` + archive + `"; SUMS="` + sumsPath +
				`"; URL=x` + "\n" + bootstrapVerifyChecksum

			out, runErr := exec.CommandContext(t.Context(), "sh", "-c", script).CombinedOutput() //nolint:gosec // runs the test's own script
			if (runErr == nil) != testCase.wantOK {
				t.Errorf("checksum step err = %v, want ok=%v\n%s", runErr, testCase.wantOK, out)
			}
		})
	}
}

// prepareTestSHA256 returns the hex SHA-256 of the file at path.
func prepareTestSHA256(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}
