package prepare

import (
	"strings"
	"testing"
)

// nodeStep.Done was true whenever /usr/local/bin/node existed or any node
// ran, so a host with Node 16 or 18 skipped the step and NodeMajor was never
// applied.
func TestNodeStepDoneChecksTheMajor(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name    string
		binDir  bool
		version string
		want    bool
	}{
		{"distro node 18 in BinDir", true, "v18.19.0\n", false},
		{"node 16 on PATH", false, "v16.20.2\n", false},
		{"pinned major", true, "v" + NodeMajor + ".12.0\n", true},
		{"newer major is kept", false, "v24.1.0\n", true},
		{"unparsable version", true, "node\n", false},
	} {
		host := newFakeHost()
		host.bins["node"] = "/usr/bin/node"

		if testCase.binDir {
			host.files[BinDir+"/node"] = nil
		}

		host.outputs["node --version"] = testCase.version

		if got := nodeStep(PkgApt).Done(host); got != testCase.want {
			t.Errorf("%s: Done = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

// The install used to fall through to the distro's nodejs when the
// NodeSource repo could not be fetched (apt-get update only warns), and the
// step still reported success. Apply now checks what it installed.
func TestNodeStepApplyRejectsAnOlderNode(t *testing.T) {
	t.Parallel()

	host := newFakeHost()
	host.onRun = func(host *fakeHost, cmd string) {
		installEverything(host, cmd)

		if strings.Contains(cmd, "nodesource") {
			host.outputs["node --version"] = "v18.19.0\n"
		}
	}

	err := nodeStep(PkgApt).Apply(host)
	if err == nil || !strings.Contains(err.Error(), "v18.19.0") {
		t.Fatalf("Apply with Node 18 installed = %v, want an error naming the version", err)
	}
}
