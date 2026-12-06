package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPreparePlaybookIsEmbedded is the regression test for the lost
// //go:embed directive: without it preparePlaybookYAML was empty and
// `prepare` wrote a blank playbook to the temp dir and ran it.
func TestPreparePlaybookIsEmbedded(t *testing.T) {
	onDisk, err := os.ReadFile(filepath.Join("ansible", "playbooks", "prepare.yml"))
	if err != nil {
		t.Fatal(err)
	}

	if preparePlaybookYAML == "" {
		t.Fatal("preparePlaybookYAML is empty: the //go:embed directive is missing")
	}

	if preparePlaybookYAML != string(onDisk) {
		t.Error("embedded playbook differs from ansible/playbooks/prepare.yml")
	}

	if !strings.Contains(preparePlaybookYAML, "hosts:") {
		t.Error("embedded playbook does not look like an Ansible playbook")
	}
}
