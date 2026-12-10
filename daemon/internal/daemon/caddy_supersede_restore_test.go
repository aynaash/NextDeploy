package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	// supersededTestApp is the other app whose fragment claims the domain
	// the shipped app takes over.
	supersededTestApp = "old-app"
	// supersededTestFragment is its fragment.
	supersededTestFragment = "example.com {\n\troot * /old\n}\n"
)

// D12: GenerateConfig removed the other app's fragment before the sandbox
// validation. When validation then failed, the new fragment was not
// committed but the other app had already lost its routing.
func TestGenerateConfigKeepsSupersededFragmentWhenValidationFails(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	oldPath := filepath.Join(manager.configDir, supersededTestApp+".caddy")
	writeCaddyTestFile(t, oldPath, supersededTestFragment)
	// An unrelated fragment the fake caddy rejects fails the sandbox.
	writeCaddyTestFile(t, filepath.Join(manager.configDir, "broken-app.caddy"),
		"broken.example {\n\t"+caddyTestBrokenMarker+"\n}\n")

	err := manager.GenerateConfig(testAppSite("new-app", filepath.Join(t.TempDir(), "r1"), ".next"))
	if err == nil || !strings.Contains(err.Error(), "pre-flight") {
		t.Fatalf("GenerateConfig = %v, want a pre-flight failure", err)
	}

	// The superseded app is not blamed: it was left out of the sandbox.
	if errors.Is(err, errCaddySiteAddressClaimed) {
		t.Errorf("the superseded app was blamed for the failure: %v", err)
	}

	if got := readCaddyTestFile(t, oldPath); got != supersededTestFragment {
		t.Errorf("other app's fragment after a failed commit = %q, want it untouched", got)
	}

	if manager.hasSuperseded("new-app") {
		t.Error("a failed commit recorded a superseded fragment")
	}
}

// The sandbox validates the config the live dir will hold: without the
// fragment being superseded, so a broken one there cannot block the ship.
func TestGenerateConfigValidatesWithoutTheSupersededFragment(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	broken := "example.com {\n\t" + caddyTestBrokenMarker + "\n}\n"
	writeCaddyTestFile(t, filepath.Join(manager.configDir, supersededTestApp+".caddy"), broken)

	err := manager.GenerateConfig(testAppSite("new-app", filepath.Join(t.TempDir(), "r1"), ".next"))
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	if exists(filepath.Join(manager.configDir, supersededTestApp+".caddy")) {
		t.Error("the superseded fragment is still live")
	}

	got := manager.forgetSuperseded("new-app")
	if len(got) != 1 || got[0].app != supersededTestApp || string(got[0].content) != broken {
		t.Errorf("superseded record = %+v, want old-app's fragment", got)
	}
}

// D12: the ship committed, superseding the other app, then the activation
// failed. Rolling back must give the other app its routing back.
func TestFailedActivationRestoresSupersededFragment(t *testing.T) {
	handler := newFlowSandbox(t)
	useFlowSystemd(t, handler, nil)

	mainPath := handler.caddyManager.mainCaddyfile
	writeCommandHandlerFile(t, mainPath, handWrittenCaddyfile)

	other := flowDomain + " {\n\treverse_proxy 127.0.0.1:3999\n}\n"
	otherPath := filepath.Join(handler.caddyManager.configDir, supersededTestApp+".caddy")
	writeCommandHandlerFile(t, otherPath, other)

	// The live config never validates: the new fragment is committed (and
	// old-app superseded), then the activation fails and rolls Caddy back.
	installFlowCaddyTools(t, mainPath, 0)

	msg := rollBackOneRelease(t, handler)
	if !strings.Contains(msg, "Caddy validation failed") {
		t.Fatalf("activation failed for another reason: %s", msg)
	}

	if !commandHandlerPathExists(otherPath) {
		t.Fatal("the failed activation left the superseded app without its fragment")
	}

	if got := readCommandHandlerFile(t, otherPath); got != other {
		t.Errorf("restored fragment = %q, want %q", got, other)
	}

	if commandHandlerPathExists(filepath.Join(handler.caddyManager.configDir, commandHandlerTestApp+".caddy")) {
		t.Error("the candidate fragment is still live next to the restored one")
	}
}

func TestRestoreSupersededFragments(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	// Nothing recorded: nothing to do.
	err := manager.RestoreSupersededFragments("new-app")
	if err != nil {
		t.Fatal(err)
	}

	again := "example.com {\n\troot * /reshipped\n}\n"
	writeCaddyTestFile(t, filepath.Join(manager.configDir, "reshipped.caddy"), again)

	manager.recordSuperseded("new-app", []supersededFragment{
		{app: supersededTestApp, content: []byte(supersededTestFragment)},
		{app: "reshipped", content: []byte("example.com {\n}\n")},
		{app: "broken", content: []byte(caddyTestBrokenMarker)},
	})
	manager.recordSuperseded("new-app", nil)

	err = manager.RestoreSupersededFragments("new-app")
	if err == nil || !strings.Contains(err.Error(), `put back "broken"'s fragment`) {
		t.Fatalf("err = %v, want the broken fragment refused", err)
	}

	if got := readCaddyTestFile(t, filepath.Join(manager.configDir, supersededTestApp+".caddy")); got != supersededTestFragment {
		t.Errorf("restored fragment = %q", got)
	}

	if got := readCaddyTestFile(t, filepath.Join(manager.configDir, "reshipped.caddy")); got != again {
		t.Errorf("a fragment written again since was overwritten: %q", got)
	}

	if exists(filepath.Join(manager.configDir, "broken.caddy")) {
		t.Error("a fragment that fails validation was restored")
	}

	if manager.hasSuperseded("new-app") {
		t.Error("the record was not cleared")
	}
}

// When the candidate's previous fragment cannot be put back first, the
// superseded fragments stay out: both would claim one domain.
func TestRestoreSupersededFragmentsNeedsThePreviousFragmentBack(t *testing.T) {
	sbx := newSandbox(t)
	act := sbx.activation(t.TempDir())
	act.ctx.AppName = "../bad"

	sbx.ch.caddyManager.recordSuperseded("../bad", []supersededFragment{
		{app: supersededTestApp, content: []byte(supersededTestFragment)},
	})

	err := act.restoreSupersededFragments()
	if err == nil || !strings.Contains(err.Error(), "restore previous fragment first") {
		t.Fatalf("err = %v, want the previous fragment's failure", err)
	}

	if exists(filepath.Join(sbx.ch.caddyManager.configDir, supersededTestApp+".caddy")) {
		t.Error("the superseded fragment was restored next to the candidate")
	}

	if sbx.ch.caddyManager.hasSuperseded("../bad") {
		t.Error("the record was kept after giving up")
	}
}

func TestSupersedeFragmentsPutsBackOnFailure(t *testing.T) {
	manager := newCaddyManagerForTest(t)
	first := filepath.Join(manager.configDir, "first.caddy")
	writeCaddyTestFile(t, first, "a.example {\n}\n")

	// "missing" has no fragment: reading it fails after first is removed.
	_, err := manager.supersedeFragments([]string{"first", "missing"})
	if err == nil || !strings.Contains(err.Error(), "failed to remove stale caddy fragment") {
		t.Fatalf("err = %v, want the removal failure", err)
	}

	if got := readCaddyTestFile(t, first); got != "a.example {\n}\n" {
		t.Errorf("first fragment after a failed supersede = %q, want it put back", got)
	}
}

func TestCommitSupersedingPutsBackWhenInstallFails(t *testing.T) {
	installCaddyFakeTools(t, "0", "0")
	manager := newCaddyManagerForTest(t)

	oldPath := filepath.Join(manager.configDir, supersededTestApp+".caddy")
	writeCaddyTestFile(t, oldPath, supersededTestFragment)

	// A directory where the new fragment goes makes the rename fail.
	err := os.MkdirAll(filepath.Join(manager.configDir, "new-app.caddy", "x"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = manager.commitSuperseding(t.Context(), "new-app", []byte("example.com {\n}\n"))
	if err == nil || !strings.Contains(err.Error(), "failed to commit validated caddy fragment") {
		t.Fatalf("err = %v, want the install failure", err)
	}

	if got := readCaddyTestFile(t, oldPath); got != supersededTestFragment {
		t.Errorf("other app's fragment after a failed install = %q, want it put back", got)
	}
}
