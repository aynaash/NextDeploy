package cmd

import (
	"slices"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
)

func TestVersionCommandPrintsVersion(t *testing.T) {
	cmd := newVersionCmd()

	var err error

	stdout, _ := captureCmdStreams(t, func() { err = cmd.RunE(cmd, nil) })
	wantExitCode(t, err, 0)

	if stdout != "nextdeploy "+shared.Version+"\n" {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestInitCommandFlags(t *testing.T) {
	cmd := newInitCmd()
	for _, name := range []string{"target", "platform", "mode", "db"} {
		if cmd.Flags().Lookup(name) == nil {
			t.Errorf("init flag --%s missing", name)
		}
	}

	if PackageManager("pnpm").String() != "pnpm" {
		t.Error("PackageManager.String must return the manager name")
	}
}

func TestDocfactsExposeTheRealTree(t *testing.T) {
	root := RootCommand()
	if root.Name() != cliName {
		t.Errorf("RootCommand().Name() = %q, want %q", root.Name(), cliName)
	}

	names := MCPToolNames()
	if len(names) == 0 || !slices.Contains(names, mcpToolSecurityCheck) {
		t.Errorf("MCPToolNames() = %v", names)
	}
}
