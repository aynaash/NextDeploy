package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareRunPlaybookWriteFailures(t *testing.T) {
	t.Run("inventory", func(t *testing.T) {
		var (
			out  bytes.Buffer
			logs bytes.Buffer
		)

		missing := filepath.Join(t.TempDir(), "missing")

		err := prepareRunPlaybook(context.Background(), rootTestLogger(&logs), &out, missing, "prod",
			prepareTestServer(), newPrepareOptions())
		if rootTestExitCode(err) != 1 || !strings.Contains(logs.String(), "Failed to write Ansible inventory") {
			t.Errorf("err = %v, logs = %q", err, logs.String())
		}
	})

	t.Run("playbook", func(t *testing.T) {
		var (
			out  bytes.Buffer
			logs bytes.Buffer
		)

		tmpDir := t.TempDir()

		// prepare.yml is a directory, so the playbook can't be written.
		err := os.Mkdir(filepath.Join(tmpDir, "prepare.yml"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = prepareRunPlaybook(context.Background(), rootTestLogger(&logs), &out, tmpDir, "prod",
			prepareTestServer(), newPrepareOptions())
		if rootTestExitCode(err) != 1 || !strings.Contains(logs.String(), "Failed to write playbook") {
			t.Errorf("err = %v, logs = %q", err, logs.String())
		}
	})
}

func TestCreateAppDirectoryTempDirFailure(t *testing.T) {
	bin := prepareFakeBinDir(t)
	prepareFakeTool(t, bin, prepareAnsible, "exit 0")

	// The OS temp dir doesn't exist, so no work dir can be made.
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))

	var out bytes.Buffer

	err := CreateAppDirectory(context.Background(), "prod", prepareTestServer(), &out)
	if err == nil || !strings.Contains(err.Error(), "failed to create temp dir") {
		t.Errorf("err = %v", err)
	}
}

func TestResolveTargetServersRejectsInvalidServer(t *testing.T) {
	chdirWithNextDeployYAML(t, "target_type: vps\napp:\n  name: shop\nservers:\n  - name: prod\n")

	var err error

	captureCmdStreams(t, func() { _, err = resolveTargetServers(newPrepareOptions()) })

	if err == nil || !strings.Contains(err.Error(), "invalid server config") {
		t.Errorf("err = %v", err)
	}
}
