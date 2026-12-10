package prepare

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"testing"
)

// pipeToShell matches a download piped straight into a shell: `| sh`,
// `| bash -`, `| sudo sh`.
var pipeToShell = regexp.MustCompile(`\|\s*(sudo\s+)?(ba)?sh\b`)

// downloadScripts is every script prepare runs as root that downloads
// something from the internet.
func downloadScripts(t *testing.T) map[string]string {
	t.Helper()

	scripts := map[string]string{
		"doppler":  dopplerScript,
		"coraza":   corazaScript,
		"node apt": nodeInstallScript(PkgApt),
		"node dnf": nodeInstallScript(PkgDnf),
		"node yum": nodeInstallScript(PkgYum),
	}

	for _, manager := range []PackageManager{PkgApt, PkgDnf, PkgYum} {
		script, err := caddyInstallScript(manager)
		if err != nil {
			t.Fatal(err)
		}

		scripts["caddy "+string(manager)] = script
	}

	return scripts
}

func TestProvisioningScriptsNeverPipeToShell(t *testing.T) {
	t.Parallel()

	for name, script := range downloadScripts(t) {
		if match := pipeToShell.FindString(script); match != "" {
			t.Errorf("%s pipes a download into a shell as root (%q):\n%s", name, match, script)
		}
		// A fixed /tmp path is one another local user can create first.
		if strings.Contains(script, "/tmp/") {
			t.Errorf("%s writes to a fixed /tmp path, not a mktemp -d directory:\n%s", name, script)
		}
	}
}

func TestCaddyStaticFallbackVerifiesChecksum(t *testing.T) {
	t.Parallel()

	script := caddyRPMScript("dnf")

	for _, want := range []string{
		`TMP="$(mktemp -d)"`,
		`"$REL/caddy_${VER}_checksums.txt"`,
		`[ -s "$TMP/expected.txt" ] ||`,
		"sha512sum -c --status expected.txt) ||",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("Caddy fallback lacks %q:\n%s", want, script)
		}
	}
	// The check must come before the binary is installed.
	if strings.Index(script, "sha512sum -c") > strings.Index(script, "install -m 0755") {
		t.Error("Caddy fallback installs the binary before checking its sha512")
	}
}

func TestDopplerInstallerRunsFromFile(t *testing.T) {
	t.Parallel()

	if !strings.Contains(dopplerScript, `-o "$TMP/install.sh" https://cli.doppler.com/install.sh`) ||
		!strings.Contains(dopplerScript, `sh "$TMP/install.sh"`) {
		t.Errorf("Doppler installer is not saved and run from a private temp dir:\n%s", dopplerScript)
	}
}

func TestNodeInstallUsesPinnedKey(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		manager           PackageManager
		keyPath, repoLine string
	}{
		{PkgApt, nodeSourceDebKeyPath, "Signed-By: " + nodeSourceDebKeyPath},
		{PkgDnf, nodeSourceRPMKeyPath, "gpgkey=file://" + nodeSourceRPMKeyPath},
	} {
		script := nodeInstallScript(testCase.manager)
		if !strings.Contains(script, testCase.repoLine) {
			t.Errorf("%s: repo does not point at the pinned key (%q):\n%s", testCase.manager, testCase.repoLine, script)
		}

		if strings.Contains(script, "setup_") || strings.Contains(script, "gpgkey/") {
			t.Errorf("%s: script still fetches NodeSource's setup script or key:\n%s", testCase.manager, script)
		}

		host := newFakeHost()
		host.onRun = installEverything

		err := nodeStep(testCase.manager).Apply(host)
		if err != nil {
			t.Fatal(err)
		}

		key, _ := nodeSourceKey(testCase.manager)
		if got := string(host.files[testCase.keyPath]); got != string(key) || !host.dirs[parentDir(testCase.keyPath)] {
			t.Errorf("%s: pinned key not installed at %s", testCase.manager, testCase.keyPath)
		}
	}
}

// parentDir is the directory part of an absolute path.
func parentDir(path string) string { return path[:strings.LastIndex(path, "/")] }

// TestNodeSourceKeysPinned fails when either embedded key file changes, so a
// replacement is a reviewed change: check the new key's fingerprint against
// the ones in nodesource.go before updating these.
func TestNodeSourceKeysPinned(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		key  []byte
		want string
	}{
		"deb": {nodeSourceDebKey, "b42e0321dabdc24e892115da705cf061167eac12a317f23d329862d0aa0a271d"},
		"rpm": {nodeSourceRPMKey, "cfb2b38ceed5893e02d77a9fb3755f70eeea40e5740505fd02307f0814bc3519"},
	} {
		sum := sha256.Sum256(testCase.key)
		if got := hex.EncodeToString(sum[:]); got != testCase.want {
			t.Errorf("%s NodeSource key changed (sha256 %s)", name, got)
		}
	}
}

func TestNodeStepKeyWriteFailure(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.failPath[nodeSourceDebKeyPath] = errInjected
	wantInjected(t, applyErr(t, host, nodeStep(PkgApt)), nodeSourceDebKeyPath)

	host = newFakeHost()
	host.failPath["/etc/pki/rpm-gpg"] = errInjected
	wantInjected(t, applyErr(t, host, nodeStep(PkgDnf)), "/etc/pki/rpm-gpg")

	if len(host.commandsMatching("nodesource")) != 0 {
		t.Error("node install ran although its key could not be written")
	}
}
