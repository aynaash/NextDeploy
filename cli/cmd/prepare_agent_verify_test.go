package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

const testReleaseTag = "v2.2.0"

var errTestVerify = errors.New("signature does not verify")

// testDaemonArchive stands in for a nextdeployd release archive.
func testDaemonArchive() []byte { return []byte("nextdeployd archive bytes") }

func sha256Of(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// testChecksums is a checksums.txt listing testDaemonArchive for amd64.
func testChecksums() string {
	return sha256Of(testDaemonArchive()) + "  nextdeployd_2.2.0_linux_amd64.tar.gz\n" +
		strings.Repeat("b", 64) + "  nextdeploy_2.2.0_linux_amd64.tar.gz\n"
}

// testPin is the pin pinRelease makes from testChecksums.
func testPin() releasePin {
	return releasePin{tag: testReleaseTag, sums: map[string]string{"amd64": sha256Of(testDaemonArchive())}}
}

// releaseFile is one length-prefixed file as releaseCheckScript prints it.
func releaseFile(name, body string) string {
	return releaseFileMarker + " " + name + " " + strconv.Itoa(len(body)) + "\n" + body + "\n" + releaseEndMarker + "\n"
}

// unsignedReleaseCheck is what releaseCheckScript prints for the test
// release when it has no signature file.
func unsignedReleaseCheck() string {
	return releaseTagMarker + " " + testReleaseTag + "\n" + releaseFile(checksumsFile, testChecksums())
}

// signedReleaseCheck adds a signature file (one no real key made).
func signedReleaseCheck() string {
	return unsignedReleaseCheck() + releaseFile(signatureFile, "untrusted comment: test\nSIG\n")
}

// acceptChecksums parses checksums without checking the signature: the
// stand-in for updater.VerifyReleaseChecksums in tests that are not about
// signatures.
func acceptChecksums(_ string, checksums, _ []byte, _ io.Writer) (map[string]string, error) {
	sums := map[string]string{}

	for line := range strings.SplitSeq(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 {
			sums[fields[1]] = fields[0]
		}
	}

	return sums, nil
}

func TestDefaultDepsVerifyWithTheUpdater(t *testing.T) {
	got := reflect.ValueOf(defaultRemoteCommandDeps().verifyChecksums).Pointer()
	if got != reflect.ValueOf(updater.VerifyReleaseChecksums).Pointer() {
		t.Fatal("prepare does not verify release checksums with updater.VerifyReleaseChecksums")
	}
}

func TestParseReleaseCheck(t *testing.T) {
	check, err := parseReleaseCheck("noise\n" + signedReleaseCheck())
	if err != nil {
		t.Fatal(err)
	}

	if check.tag != testReleaseTag || string(check.checksums) != testChecksums() ||
		string(check.signature) != "untrusted comment: test\nSIG\n" {
		t.Fatalf("check = %+v", check)
	}

	unsigned, err := parseReleaseCheck(unsignedReleaseCheck())
	if err != nil || unsigned.signature != nil {
		t.Fatalf("unsigned check = %+v, %v", unsigned, err)
	}

	for name, out := range map[string]string{
		"empty":                "",
		"no checksums":         releaseTagMarker + " v2.2.0\n",
		"unsafe tag":           releaseTagMarker + " v2.2.0;reboot\n" + releaseFile(checksumsFile, "x"),
		"short body":           releaseTagMarker + " v2.2.0\n" + releaseFileMarker + " checksums.txt 999\nabc\n",
		"bad length":           releaseTagMarker + " v2.2.0\n" + releaseFileMarker + " checksums.txt x\nabc\n",
		"no end marker":        releaseTagMarker + " v2.2.0\n" + releaseFileMarker + " checksums.txt 3\nabcdef\n",
		"only an unknown file": releaseTagMarker + " v2.2.0\n" + releaseFile("other", "x"),
	} {
		_, parseErr := parseReleaseCheck(out)
		if !errors.Is(parseErr, errReleaseCheck) {
			t.Errorf("%s: err = %v, want errReleaseCheck", name, parseErr)
		}
	}
}

func TestPinRelease(t *testing.T) {
	check := releaseCheck{tag: testReleaseTag, checksums: []byte(testChecksums()), signature: []byte("sig")}

	pin, err := pinRelease(check, acceptChecksums, io.Discard)
	if err != nil || !reflect.DeepEqual(pin, testPin()) {
		t.Fatalf("pin = %+v, %v", pin, err)
	}

	failing := func(string, []byte, []byte, io.Writer) (map[string]string, error) { return nil, errTestVerify }

	_, err = pinRelease(check, failing, io.Discard)
	if !errors.Is(err, errTestVerify) || !strings.Contains(err.Error(), "verify nextdeploy v2.2.0") {
		t.Fatalf("verifier failure err = %v", err)
	}

	check.checksums = []byte("cccc  nextdeploy_2.2.0_linux_amd64.tar.gz\nnothex  nextdeployd_2.2.0_linux_arm64.tar.gz\n")

	_, err = pinRelease(check, acceptChecksums, io.Discard)
	if !errors.Is(err, errDaemonNotListed) {
		t.Fatalf("no daemon archive err = %v", err)
	}
}

// TestRunPrepareAgentRefusesUnverifiedRelease uses the real verifier: the
// test release is v2.2.0 and has no signature this binary trusts, so
// nothing is installed.
func TestRunPrepareAgentRefusesUnverifiedRelease(t *testing.T) {
	for name, reply := range map[string]string{"unsigned": unsignedReleaseCheck(), "signed by another key": signedReleaseCheck()} {
		session := newFakeSSHSession()
		session.replies[releaseCheckMarker] = reply

		var out bytes.Buffer

		err := runPrepareAgent(context.Background(), "prod", prepareTestServer(), &out, noAgentFlags(),
			func(string) (sshDeploySession, error) { return session, nil }, updater.VerifyReleaseChecksums)
		if err == nil || !strings.Contains(err.Error(), "verify nextdeploy v2.2.0") {
			t.Errorf("%s: err = %v", name, err)
		}

		if len(session.commands) != 1 {
			t.Errorf("%s: ran the install script after a failed verification: %d commands", name, len(session.commands))
		}
	}
}

func TestRunPrepareAgentStopsOnABadReleaseCheck(t *testing.T) {
	session := newFakeSSHSession()
	session.replies[releaseCheckMarker] = "garbage"

	err := runPrepareAgent(context.Background(), "prod", prepareTestServer(), io.Discard, noAgentFlags(),
		func(string) (sshDeploySession, error) { return session, nil }, acceptChecksums)
	if !errors.Is(err, errReleaseCheck) {
		t.Fatalf("err = %v", err)
	}

	session = newFakeSSHSession()
	session.failOn[releaseCheckMarker] = errRemoteTestExec

	err = runPrepareAgent(context.Background(), "prod", prepareTestServer(), io.Discard, noAgentFlags(),
		func(string) (sshDeploySession, error) { return session, nil }, acceptChecksums)
	if !errors.Is(err, errRemoteTestExec) || !strings.Contains(err.Error(), "check the nextdeploy release") {
		t.Fatalf("err = %v", err)
	}
}

// fakeFetchBin writes a curl that serves the test release: the latest-release
// JSON on stdout, and files for -o from dir (a missing one fails like curl
// -f on a 404). uname reports x86_64; id reports root.
func fakeFetchBin(t *testing.T, dir string) string {
	t.Helper()

	bin := t.TempDir()
	scripts := map[string]string{
		"curl": `#!/bin/sh
out=""
url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
if [ -z "$out" ]; then
  printf '{"tag_name": "` + testReleaseTag + `"}\n'
  exit 0
fi
src="` + dir + `/$(basename "$url")"
[ -f "$src" ] || exit 22
cp "$src" "$out"
`,
		"uname": "#!/bin/sh\necho x86_64\n",
		"id":    "#!/bin/sh\necho 0\n",
	}

	for name, body := range scripts {
		err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o700) //nolint:gosec // G306: a test's executable fake.
		if err != nil {
			t.Fatal(err)
		}
	}

	return bin
}

// runScript runs script under sh with the fakes first on PATH.
func runScript(t *testing.T, bin, script string) (string, error) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "sh", "-c", script) //nolint:gosec // G204: the scripts under test.

	cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin:/usr/sbin:/sbin")

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return stdout.String() + stderr.String(), fmt.Errorf("run script: %w", err)
	}

	return stdout.String() + stderr.String(), nil
}

// TestReleaseCheckScriptRoundTrip runs the real release check script against
// a fake release and parses what it prints: the bytes the CLI verifies must
// be exactly the bytes of the files, trailing newline or not.
func TestReleaseCheckScriptRoundTrip(t *testing.T) {
	prepareRequireSh(t)

	for name, sums := range map[string]string{"newline": testChecksums(), "no trailing newline": "abc  x.tar.gz"} {
		files := t.TempDir()
		writeReleaseFile(t, filepath.Join(files, checksumsFile), sums)
		writeReleaseFile(t, filepath.Join(files, signatureFile), "untrusted comment: s\nSIG")

		cmd := exec.CommandContext(t.Context(), "sh", "-c", releaseCheckScript()) //nolint:gosec // G204: the script under test.
		cmd.Env = append(os.Environ(), "PATH="+fakeFetchBin(t, files)+":/usr/bin:/bin")

		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		check, err := parseReleaseCheck(string(out))
		if err != nil || check.tag != testReleaseTag || string(check.checksums) != sums ||
			string(check.signature) != "untrusted comment: s\nSIG" {
			t.Fatalf("%s: check = %+v, %v\n%s", name, check, err, out)
		}
	}

	// No signature file on the release: nothing printed for it.
	files := t.TempDir()
	writeReleaseFile(t, filepath.Join(files, checksumsFile), testChecksums())

	out, err := runScript(t, fakeFetchBin(t, files), releaseCheckScript())
	if err != nil {
		t.Fatal(err)
	}

	check, err := parseReleaseCheck(out)
	if err != nil || check.signature != nil {
		t.Fatalf("unsigned release check = %+v, %v", check, err)
	}
}

// TestBootstrapScriptInstallsOnlyTheVerifiedArchive runs the install script
// against a fake release: an archive whose sha256 is not the pinned one is
// refused before anything is extracted or installed.
func TestBootstrapScriptInstallsOnlyTheVerifiedArchive(t *testing.T) {
	prepareRequireSh(t)

	files := t.TempDir()
	writeReleaseFile(t, filepath.Join(files, "nextdeployd_2.2.0_linux_amd64.tar.gz"), "swapped archive")

	out, err := runScript(t, fakeFetchBin(t, files), bootstrapScript("", testPin()))
	if err == nil || !strings.Contains(out, "does not match the sha256 in its verified checksums.txt") ||
		strings.Contains(out, "Installed:") {
		t.Fatalf("swapped archive: err %v\n%s", err, out)
	}

	writeReleaseFile(t, filepath.Join(files, "nextdeployd_2.2.0_linux_amd64.tar.gz"), string(testDaemonArchive()))

	// The stand-in archive is not a real tar, so the script stops at
	// extraction, after the check and before anything is installed.
	out, err = runScript(t, fakeFetchBin(t, files), bootstrapScript("", testPin()))
	if err == nil || strings.Contains(out, "Installed:") || !strings.Contains(out, "nextdeployd v2.2.0 archive verified (sha256 "+sha256Of(testDaemonArchive())+")") {
		t.Fatalf("genuine archive was not verified:\n%s", out)
	}

	// No pinned sum for this architecture: refuse before downloading.
	pin := releasePin{tag: testReleaseTag, sums: map[string]string{"arm64": strings.Repeat("a", 64)}}

	out, err = runScript(t, fakeFetchBin(t, files), bootstrapScript("", pin))
	if err == nil || !strings.Contains(out, "lists no nextdeployd archive for linux/amd64") {
		t.Fatalf("unpinned arch: err %v\n%s", err, out)
	}
}

func writeReleaseFile(t *testing.T, path, body string) {
	t.Helper()

	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// noAgentFlags is a prepare with no flags.
func noAgentFlags() agentOptions {
	return agentOptions{
		SkipRuntimes: false, SkipHardening: false, SkipFirewall: false, BehindCloudflare: false,
		TrustedProxies: nil, Domain: "",
	}
}
