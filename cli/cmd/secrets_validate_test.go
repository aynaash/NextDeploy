package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cachehandler"
	"github.com/aynaash/nextdeploy/v2/cli/internal/fleet"
)

// actionsKeyFixture is a valid Server Actions key: base64 of 32 bytes.
const actionsKeyFixture = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

func TestCheckSecretValues(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		values map[string]string
		want   error
	}{
		{"other keys are not looked at", map[string]string{"API_KEY": "'quoted'", "X": ""}, nil},
		{"valid actions key", map[string]string{fleet.ActionsKeyEnv: actionsKeyFixture}, nil},
		{"short actions key", map[string]string{fleet.ActionsKeyEnv: "c2hvcnQ="}, fleet.ErrActionsKey},
		{"actions key not base64", map[string]string{fleet.ActionsKeyEnv: "not base64!"}, fleet.ErrActionsKey},
		{
			"quoted actions key",
			map[string]string{fleet.ActionsKeyEnv: `"` + actionsKeyFixture + `"`},
			errQuotedSecret,
		},
		{"valid redis URL", map[string]string{cachehandler.RedisURLEnv: "redis://:pw@10.0.0.5:6379/0"}, nil},
		{"rediss URL", map[string]string{cachehandler.RedisURLEnv: "rediss://cache.internal"}, nil},
		{"http URL", map[string]string{cachehandler.RedisURLEnv: "http://10.0.0.5"}, cachehandler.ErrRedisURL},
		{"quoted redis URL", map[string]string{cachehandler.RedisURLEnv: "'redis://10.0.0.5'"}, errQuotedSecret},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := checkSecretValues(test.values)
			if !errors.Is(err, test.want) || (test.want == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}

			for _, value := range test.values {
				if err != nil && len(value) > 8 && strings.Contains(err.Error(), value) {
					t.Errorf("the error repeats the value: %v", err)
				}
			}
		})
	}
}

func TestSecretArgValues(t *testing.T) {
	t.Parallel()

	got := secretArgValues([]string{"A=1", "broken", "B=x=y", "C="})
	if len(got) != 3 || got["A"] != "1" || got["B"] != "x=y" || got["C"] != "" {
		t.Errorf("secretArgValues = %v", got)
	}
}

func TestSecretsSetRefusesABadActionsKeyOnEveryTarget(t *testing.T) {
	secretsTestDir(t, remoteTestVPSYAML, "")

	session := newFakeSSHSession()

	var err error

	_, stderr := captureCmdStreams(t, func() {
		err = runSecretAction(secretsActionSet,
			[]string{"API_KEY=v", fleet.ActionsKeyEnv + "=too-short"}, "", sshDeps(t, session))
	})
	wantExitCode(t, err, 1)

	if len(session.commands) != 0 {
		t.Errorf("a refused set still ran %q", session.commands)
	}

	if !strings.Contains(stderr, fleet.ActionsKeyEnv) || !strings.Contains(stderr, "nothing was set") ||
		strings.Contains(stderr, "too-short") {
		t.Errorf("stderr = %s", stderr)
	}
}

func TestSecretsSyncRefusesABadRedisURL(t *testing.T) {
	secretsTestDir(t, remoteTestVPSYAML, cachehandler.RedisURLEnv+"=http://10.0.0.5:6379\n")

	session := newFakeSSHSession()

	var err error

	_, stderr := captureCmdStreams(t, func() { err = runSecretsSync("", secretsWriteOptions{replaceActionsKey: false}, sshDeps(t, session)) })
	wantExitCode(t, err, 1)

	if len(session.commands) != 0 || !strings.Contains(stderr, "nothing was synced") {
		t.Errorf("commands = %q, stderr = %s", session.commands, stderr)
	}
}
