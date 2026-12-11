package cmd

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
)

// buildKeyRun loads the key the way `nextdeploy build` does, against
// sessions, with the key unset (and restored after the test).
func buildKeyRun(t *testing.T, yaml string, sessions map[string]*fakeSSHSession) (source, logs string) {
	t.Helper()
	chdirWithNextDeployYAML(t, yaml)
	t.Setenv(fleet.ActionsKeyEnv, "")

	cfg := loadTestConfig(t)

	var logBuf bytes.Buffer

	source, err := loadBuildActionsKey(t.Context(), cfg, rootTestLogger(&logBuf), fleetTestDeps(t, sessions).openSSH)
	if err != nil {
		t.Fatalf("loadBuildActionsKey = %v", err)
	}

	return source, logBuf.String()
}

// noWrites fails the test if anything but list and get ran.
func noWrites(t *testing.T, sessions map[string]*fakeSSHSession) {
	t.Helper()

	for name, session := range sessions {
		if len(session.stdins) > 0 {
			t.Errorf("%s: build wrote %q", name, session.stdins)
		}

		for _, command := range session.commands {
			if !strings.Contains(command, actionsKeyListCmd) && !strings.Contains(command, actionsKeyGetCmd) {
				t.Errorf("%s: build ran %q", name, command)
			}
		}
	}
}

func TestBuildUsesTheServersKeyReadOnly(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{"web-01": actionsKeyFixture, "web-02": "", "web-03": ""})

	source, log := buildKeyRun(t, fleetTestYAML, sessions)
	if source != actionsKeyFromServer || os.Getenv(fleet.ActionsKeyEnv) != actionsKeyFixture {
		t.Fatalf("source %q, env %q\nlog: %s", source, os.Getenv(fleet.ActionsKeyEnv), log)
	}

	noWrites(t, sessions)

	if strings.Contains(log, actionsKeyFixture) {
		t.Error("the key must never be logged")
	}
}

func TestBuildNeverGeneratesAKey(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{"web-01": ""})

	source, log := buildKeyRun(t, actionsKeyOneServerYAML, sessions)
	if source != actionsKeyNone || os.Getenv(fleet.ActionsKeyEnv) != "" || !strings.Contains(log, "none is pinned yet") {
		t.Fatalf("source %q\nlog: %s", source, log)
	}

	noWrites(t, sessions)
}

func TestBuildWarnsLoudlyWhenTheKeyCantBeRead(t *testing.T) {
	source, log := buildKeyRun(t, actionsKeyOneServerYAML, map[string]*fakeSSHSession{})
	if source != actionsKeyNone || !strings.Contains(log, "could not read it on web-01") ||
		!strings.Contains(log, "will differ from the deployed release") {
		t.Fatalf("source %q\nlog: %s", source, log)
	}
}

func TestBuildPicksNoneOfTwoKeys(t *testing.T) {
	sessions := actionsKeySessions(map[string]string{
		"web-01": actionsKeyFixture, "web-02": actionsKeyOtherFixture, "web-03": actionsKeyFixture,
	})

	source, log := buildKeyRun(t, fleetTestYAML, sessions)
	if source != actionsKeyNone || os.Getenv(fleet.ActionsKeyEnv) != "" || !strings.Contains(log, "different") {
		t.Fatalf("source %q\nlog: %s", source, log)
	}
}

func TestBuildKeyFromTheEnvironmentAndOffVPS(t *testing.T) {
	chdirWithNextDeployYAML(t, actionsKeyOneServerYAML)
	cfg := loadTestConfig(t)
	refuse := func(string) (sshDeploySession, error) {
		t.Fatal("no server may be contacted")

		return nil, errRemoteTestSSH
	}

	var logBuf bytes.Buffer

	t.Setenv(fleet.ActionsKeyEnv, actionsKeyFixture)

	source, err := loadBuildActionsKey(t.Context(), cfg, rootTestLogger(&logBuf), refuse)
	if err != nil || source != actionsKeyFromEnv {
		t.Errorf("env key: %q, %v", source, err)
	}

	t.Setenv(fleet.ActionsKeyEnv, "short")

	_, err = loadBuildActionsKey(t.Context(), cfg, rootTestLogger(&logBuf), refuse)
	if err == nil {
		t.Error("an invalid key in the environment must fail the build")
	}

	chdirWithNextDeployYAML(t, remoteTestCloudflareYAML)
	cfg = loadTestConfig(t)

	source, err = loadBuildActionsKey(t.Context(), cfg, rootTestLogger(&logBuf), refuse)
	if err != nil || source != "" {
		t.Errorf("serverless: %q, %v", source, err)
	}
}
