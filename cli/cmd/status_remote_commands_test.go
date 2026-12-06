package cmd

import (
	"context"
	"testing"

	"github.com/spf13/cobra"
)

// remoteCommandCase is one command whose RunE runs with the production
// dependencies in an empty project: each must fail on the missing
// nextdeploy.yml before it touches SSH or a cloud API.
type remoteCommandCase struct {
	name     string
	build    func() *cobra.Command
	path     []string
	args     []string
	flags    map[string]string
	wantCode int
}

func remoteCommandCases() []remoteCommandCase {
	noFlags := map[string]string{}
	yes := map[string]string{"yes": "true"}

	return []remoteCommandCase{
		{name: "status", build: newStatusCmd, path: nil, args: nil, flags: noFlags, wantCode: 1},
		{name: "apply", build: newApplyCmd, path: nil, args: nil, flags: yes, wantCode: 1},
		{name: "destroy", build: newDestroyCmd, path: nil, args: nil, flags: yes, wantCode: 1},
		{name: "rollback", build: newRollbackCmd, path: nil, args: nil, flags: noFlags, wantCode: 1},
		{name: "promote", build: newPromoteCmd, path: nil, args: nil, flags: noFlags, wantCode: 1},
		{name: "security check", build: newSecurityCmd, path: []string{cmdCheck}, args: nil, flags: noFlags, wantCode: 1},
		{name: "logs traffic", build: newLogsTrafficCmd, path: nil, args: nil, flags: noFlags, wantCode: 1},
		{name: "prepare", build: newPrepareCmd, path: nil, args: nil, flags: noFlags, wantCode: 1},
		{name: "secrets list", build: newSecretsCmd, path: []string{"list"}, args: nil, flags: noFlags, wantCode: 1},
		{
			name: "secrets load", build: newSecretsCmd, path: []string{"load"}, args: []string{"missing.env"},
			flags: noFlags, wantCode: 1,
		},
		{name: "secrets load default", build: newSecretsCmd, path: []string{"load"}, args: nil, flags: noFlags, wantCode: 1},
		{name: "secrets sync", build: newSecretsCmd, path: []string{"sync"}, args: nil, flags: noFlags, wantCode: 1},
		{name: "secrets prune", build: newSecretsCmd, path: []string{"prune"}, args: nil, flags: noFlags, wantCode: 1},
		{name: "creds set", build: newCredsCmd, path: []string{"set"}, args: nil, flags: noFlags, wantCode: credsExitUsage},
		{
			name: "creds clear", build: newCredsCmd, path: []string{"clear"}, args: nil, flags: noFlags,
			wantCode: credsExitUsage,
		},
		{name: "creds list", build: newCredsCmd, path: []string{credsListUse}, args: nil, flags: noFlags, wantCode: 0},
		{name: "trace status", build: newTraceCmd, path: []string{cmdStatus}, args: nil, flags: noFlags, wantCode: 0},
		{
			name: "trace checkpoint", build: newTraceCmd, path: []string{"checkpoint"}, args: []string{"goal"},
			flags: noFlags, wantCode: 0,
		},
		{name: "trace takeover", build: newTraceCmd, path: []string{traceTakeoverName}, args: nil, flags: noFlags, wantCode: 0},
		{name: "takeover alias", build: newTraceTakeoverAliasCmd, path: nil, args: nil, flags: noFlags, wantCode: 0},
		{name: "trace resume", build: newTraceCmd, path: []string{"resume"}, args: nil, flags: noFlags, wantCode: 1},
	}
}

// remoteCommandFind returns the subcommand at path under root.
func remoteCommandFind(t *testing.T, root *cobra.Command, path []string) *cobra.Command {
	t.Helper()

	if len(path) == 0 {
		return root
	}

	sub, _, err := root.Find(path)
	if err != nil {
		t.Fatal(err)
	}

	return sub
}

func TestRemoteCommandsFailSafelyWithoutConfig(t *testing.T) {
	for _, testCase := range remoteCommandCases() {
		t.Run(testCase.name, func(t *testing.T) {
			chdirWithNextDeployYAML(t, "")

			cmd := remoteCommandFind(t, testCase.build(), testCase.path)
			cmd.SetContext(context.Background())

			for name, value := range testCase.flags {
				err := cmd.Flags().Set(name, value)
				if err != nil {
					t.Fatal(err)
				}
			}

			var err error

			captureCmdStreams(t, func() { err = cmd.RunE(cmd, testCase.args) })

			wantExitCode(t, err, testCase.wantCode)
		})
	}
}

func TestTraceUICommandUsesPortFlag(t *testing.T) {
	chdirWithNextDeployYAML(t, "")

	cmd := remoteCommandFind(t, newTraceCmd(), []string{"ui"})

	// Port -1 can't be listened on, so the server fails at once.
	err := cmd.Flags().Set("port", "-1")
	if err != nil {
		t.Fatal(err)
	}

	stdout, _ := captureCmdStreams(t, func() { err = cmd.RunE(cmd, nil) })
	wantExitCode(t, err, 1)

	if stdout == "" {
		t.Error("the UI command should say where it starts")
	}
}
