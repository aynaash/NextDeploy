package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/updater"
)

var errUpgradeTestLatest = errors.New("github: rate limited")

// upgradeTestNoNetwork are steps that fail the test when any is reached.
func upgradeTestNoNetwork(t *testing.T) upgradeDaemonSteps {
	t.Helper()

	var calls []string

	return upgradeDaemonSteps{
		latest: func() (updater.Release, error) {
			t.Error("unexpected release lookup")

			return updater.Release{}, errUpgradeTestLatest
		},
		fetch: upgradeTestFetchers(&calls, errUpgradeTestDownload, nil),
		install: func(*shared.Logger, upgradeBinaries, string, string) error {
			t.Error("unexpected install")

			return errUpgradeTestInstall
		},
	}
}

// upgradeTestSteps reports release v1.3.0, records the fetch steps in
// fetched and the installs in installed, and fails the install on failOn.
// Every server is amd64 except web-03, which is arm64.
func upgradeTestSteps(fetched, installed *[]string, failOn string) upgradeDaemonSteps {
	return upgradeDaemonSteps{
		latest: func() (updater.Release, error) {
			return updater.Release{TagName: "v1.3.0", HTMLURL: ""}, nil
		},
		fetch: upgradeTestFetchers(fetched, nil, nil),
		install: func(_ *shared.Logger, binaries upgradeBinaries, tag, target string) error {
			goarch := "amd64"
			if target == "web-03" {
				goarch = "arm64"
			}

			newBin, err := binaries(goarch)
			if err != nil {
				return err
			}

			*installed = append(*installed,
				target+" "+filepath.Base(filepath.Dir(newBin))+"/"+filepath.Base(newBin)+" "+tag)
			if target == failOn {
				return exitWith(1)
			}

			return nil
		},
	}
}

func TestDefaultUpgradeDaemonStepsUseTheVerifiedDownload(t *testing.T) {
	t.Parallel()

	steps := defaultUpgradeDaemonSteps()

	same := func(a, b any) bool { return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer() }

	if !same(steps.latest, updater.LatestRelease) || !same(steps.install, upgradeInstallDaemon) {
		t.Error("latest and install must be the real release lookup and SSH install")
	}

	// The checksums.txt-verified download, never the unchecked one.
	if !same(steps.fetch.download, updater.DownloadVerifiedForCLI) ||
		!same(steps.fetch.extract, updater.ExtractBinaryForCLI) {
		t.Error("fetch must download verified and extract with shared/updater")
	}
}

// TestRunUpgradeDaemonAllUpgradesEveryServerOnce downloads each arch once and
// installs on each server by its label, in config order, with the binary
// built for that server's architecture.
func TestRunUpgradeDaemonAllUpgradesEveryServerOnce(t *testing.T) {
	rootTestProject(t, fleetTestYAML)

	var (
		fetched, installed []string
		err                error
	)

	stdout, _ := rootTestCaptureOutput(t, func() {
		err = runUpgradeDaemon(upgradeDaemonOptions{server: "", all: true}, upgradeTestSteps(&fetched, &installed, ""))
	})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"web-01 amd64/nextdeployd v1.3.0", "web-02 amd64/nextdeployd v1.3.0", "web-03 arm64/nextdeployd v1.3.0",
	}
	if !reflect.DeepEqual(installed, want) {
		t.Errorf("installed = %q, want %q", installed, want)
	}

	// amd64 is fetched once for two servers, then arm64 once.
	if len(fetched) != 4 || !strings.HasPrefix(fetched[0], "download|v1.3.0|nextdeployd_1.3.0_linux_amd64") ||
		!strings.HasPrefix(fetched[2], "download|v1.3.0|nextdeployd_1.3.0_linux_arm64") {
		t.Errorf("one download and one extract per arch, got %q", fetched)
	}

	if !strings.Contains(stdout, "Latest version: v1.3.0") {
		t.Errorf("stdout = %q", stdout)
	}
}

// TestRunUpgradeDaemonOneServerKeepsTheUsersChoice passes --server through
// unchanged (empty for the only server).
func TestRunUpgradeDaemonOneServerKeepsTheUsersChoice(t *testing.T) {
	rootTestProject(t, fleetTestYAML)

	var fetched, installed []string

	var err error

	rootTestCaptureOutput(t, func() {
		err = runUpgradeDaemon(upgradeDaemonOptions{server: "203.0.113.12", all: false},
			upgradeTestSteps(&fetched, &installed, ""))
	})

	if err != nil || len(installed) != 1 || installed[0] != "203.0.113.12 amd64/nextdeployd v1.3.0" {
		t.Errorf("err %v, installed %q", err, installed)
	}
}

// TestUpgradeDownloadAndInstallStopsAtTheFirstFailure leaves the servers
// after a failed one untouched and says how far it got.
func TestUpgradeDownloadAndInstallStopsAtTheFirstFailure(t *testing.T) {
	var (
		logs               bytes.Buffer
		fetched, installed []string
		err                error
	)

	rootTestCaptureOutput(t, func() {
		err = upgradeDownloadAndInstall(rootTestLogger(&logs), []string{"web-01", "web-02", "web-03"},
			upgradeTestSteps(&fetched, &installed, "web-02"))
	})

	if rootTestExitCode(err) != 1 || len(installed) != 2 {
		t.Errorf("err %v, installed %q", err, installed)
	}

	if !strings.Contains(logs.String(), "Stopped: 1 of 3 server(s) upgraded before web-02 failed") {
		t.Errorf("logs = %q", logs.String())
	}

	// One server: the install's own error is the whole story.
	logs.Reset()

	installed = nil

	rootTestCaptureOutput(t, func() {
		err = upgradeDownloadAndInstall(rootTestLogger(&logs), []string{"web-02"},
			upgradeTestSteps(&fetched, &installed, "web-02"))
	})

	if rootTestExitCode(err) != 1 || strings.Contains(logs.String(), "Stopped:") {
		t.Errorf("err %v, logs %q", err, logs.String())
	}
}

// TestUpgradeDownloadAndInstallFailures: no release or no verified download
// means no server is touched, and the download dir is removed.
func TestUpgradeDownloadAndInstallFailures(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	var (
		logs      bytes.Buffer
		installed []string
		err       error
	)

	steps := upgradeTestNoNetwork(t)
	steps.latest = func() (updater.Release, error) { return updater.Release{}, errUpgradeTestLatest }

	rootTestCaptureOutput(t, func() { err = upgradeDownloadAndInstall(rootTestLogger(&logs), []string{"web-01"}, steps) })

	if rootTestExitCode(err) != 1 || !strings.Contains(logs.String(), "Failed to fetch latest release: github: rate limited") {
		t.Errorf("latest: err %v, logs %q", err, logs.String())
	}

	steps = upgradeTestSteps(new([]string), &installed, "")
	steps.fetch = upgradeTestFetchers(new([]string), errUpgradeTestDownload, nil)

	rootTestCaptureOutput(t, func() { err = upgradeDownloadAndInstall(rootTestLogger(&logs), []string{"web-01"}, steps) })

	if rootTestExitCode(err) != 1 || len(installed) != 0 {
		t.Errorf("download: err %v, installed %q", err, installed)
	}

	left, readErr := os.ReadDir(tmp)
	if readErr != nil || len(left) != 0 {
		t.Errorf("download dir left behind: %v %v", left, readErr)
	}

	// No temp dir: stop before the download.
	t.Setenv("TMPDIR", filepath.Join(tmp, "missing"))

	steps = upgradeTestSteps(new([]string), &installed, "")

	rootTestCaptureOutput(t, func() { err = upgradeDownloadAndInstall(rootTestLogger(&logs), []string{"web-01"}, steps) })

	if rootTestExitCode(err) != 1 || !strings.Contains(logs.String(), "Failed to create temp dir") || len(installed) != 0 {
		t.Errorf("temp dir: err %v, logs %q", err, logs.String())
	}
}
