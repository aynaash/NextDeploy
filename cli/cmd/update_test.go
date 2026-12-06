package cmd

import "testing"

func TestNewUpdateCmd(t *testing.T) {
	t.Parallel()

	cmd := newUpdateCmd()
	if cmd.Use != updateCmdName || cmd.RunE == nil {
		t.Errorf("update command = %+v", cmd)
	}

	found := false

	for _, sub := range cmd.Commands() {
		found = found || sub.Name() == "explain"
	}

	if !found {
		t.Error("update must have an explain subcommand")
	}
}
