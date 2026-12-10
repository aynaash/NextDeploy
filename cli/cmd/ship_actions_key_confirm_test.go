package cmd

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/buildflow"
)

// TestConfirmActionsKeyOnlyClaimsAPinnedBuild is finding 9's report half:
// ship said the key was pinned before the build, then shipped a reused
// build made without it. The claim now waits for the build.
func TestConfirmActionsKeyOnlyClaimsAPinnedBuild(t *testing.T) {
	cases := []struct {
		name, source, wantSource, wantLog string
		pinned                            bool
	}{
		{"built with the key", actionsKeyFromServer, actionsKeyFromServer, "made with the pinned key", true},
		{"built without it", actionsKeyGenerated, actionsKeyNone, "was not made with the pinned key", false},
		{"from the environment", actionsKeyFromEnv, actionsKeyNone, "ship --force", false},
		{"no key", actionsKeyNone, actionsKeyNone, "", false},
		{"serverless", "", "", "", false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			run, logBuf, _ := shipTestRunWith(shipTestJSONOptions())
			run.rep.ActionsKey = testCase.source

			result := new(buildflow.Result)
			result.ActionsKeyPinned = testCase.pinned

			run.confirmActionsKey(result)

			if run.rep.ActionsKey != testCase.wantSource {
				t.Errorf("actions_key = %q, want %q", run.rep.ActionsKey, testCase.wantSource)
			}

			log := logBuf.String()
			if testCase.wantLog == "" && strings.Contains(log, "Server Actions") {
				t.Errorf("unexpected log:\n%s", log)
			}

			if !strings.Contains(log, testCase.wantLog) {
				t.Errorf("log lacks %q:\n%s", testCase.wantLog, log)
			}
		})
	}
}
