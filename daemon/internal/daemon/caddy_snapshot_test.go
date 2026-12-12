package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// handWrittenCaddyfile is a main Caddyfile the deploy has to converge: it
// has no generated global block and no fragment import yet.
const handWrittenCaddyfile = "# hand-written main Caddyfile\n"

// flowRejectSandboxValidate makes the fake `caddy validate` reject the
// sandbox pre-flight of a new fragment (`validate --config X --adapter
// caddyfile`) while the live config still validates.
const flowRejectSandboxValidate = "if [ \"$1\" = validate ] && [ \"$4\" = --adapter ]; then exit 1; fi\n"

func rollBackOneRelease(t *testing.T, handler *CommandHandler) string {
	t.Helper()

	writeFlowReleases(t, handler, "1764700000-aaaaaaa", "1764700100-bbbbbbb")

	resp := handler.handleRollback(map[string]any{"appName": commandHandlerTestApp})
	if resp.Success {
		t.Fatal("the rollback activation was expected to fail")
	}

	return resp.Message
}

// TestFailedActivationRestoresTheMainCaddyfile is finding 3: the activation
// rewrote the main Caddyfile's global options before taking any snapshot,
// and a failed activation restored only the app's fragment, leaving the
// old release served under the candidate's global options.
func TestFailedActivationRestoresTheMainCaddyfile(t *testing.T) {
	handler := newFlowSandbox(t)
	useFlowSystemd(t, handler, nil)

	mainPath := handler.caddyManager.mainCaddyfile
	writeCommandHandlerFile(t, mainPath, handWrittenCaddyfile)

	// The live config never validates: the new fragment is committed, then
	// the activation fails and rolls Caddy back.
	installFlowCaddyTools(t, mainPath, 0)

	msg := rollBackOneRelease(t, handler)
	if !strings.Contains(msg, "Caddy validation failed") {
		t.Fatalf("activation failed for another reason: %s", msg)
	}

	if got := readCommandHandlerFile(t, mainPath); got != handWrittenCaddyfile {
		t.Errorf("main Caddyfile after a failed activation =\n%s\nwant it restored to\n%s", got, handWrittenCaddyfile)
	}
}

// TestFailedActivationRestoresTheDNSToken is finding 6: GenerateConfig
// removed the app's DNS-01 token (the candidate has no dns_provider), then
// the new fragment failed its pre-flight. The previous release's fragment
// still names the token file, which was gone.
func TestFailedActivationRestoresTheDNSToken(t *testing.T) {
	handler := newFlowSandbox(t)
	useFlowSystemd(t, handler, nil)

	handler.caddyManager.dnsTokenDir = filepath.Join(t.TempDir(), "dns")
	handler.caddyManager.lookupCaddyGID = func() (int, error) { return os.Getgid(), nil }

	tokenPath := handler.caddyManager.dnsTokenPath(commandHandlerTestApp)
	writeCommandHandlerFile(t, tokenPath, "previous-token\n")

	mainPath := handler.caddyManager.mainCaddyfile
	writeCommandHandlerFile(t, mainPath, handWrittenCaddyfile)

	installFlowCaddyScript(t, "", 0, flowRejectSandboxValidate)

	msg := rollBackOneRelease(t, handler)
	if !strings.Contains(msg, "failed to configure Caddy") {
		t.Fatalf("activation failed for another reason: %s", msg)
	}

	if !commandHandlerPathExists(tokenPath) {
		t.Fatal("the previous release's DNS token was deleted by the failed activation")
	}

	if got := readCommandHandlerFile(t, tokenPath); got != "previous-token\n" {
		t.Errorf("token = %q, want the previous token", got)
	}

	if got := readCommandHandlerFile(t, mainPath); got != handWrittenCaddyfile {
		t.Errorf("main Caddyfile was not restored after a failed pre-flight:\n%s", got)
	}
}

// Another app's deploy changed the main Caddyfile after this activation
// did: restoring would undo that deploy, so it is left alone.
func TestRestoreMainCaddyfileKeepsAnotherDeploysChange(t *testing.T) {
	manager := newCaddyManagerAt(filepath.Join(t.TempDir(), "fragments"))
	manager.mainCaddyfile = filepath.Join(t.TempDir(), "Caddyfile")
	manager.lockPath = testCaddyLockPath(t)

	writeCommandHandlerFile(t, manager.mainCaddyfile, "other deploy\n")

	err := manager.RestoreMainCaddyfile([]byte("before\n"), []byte("ours\n"))
	if err != nil {
		t.Fatal(err)
	}

	if got := readCommandHandlerFile(t, manager.mainCaddyfile); got != "other deploy\n" {
		t.Errorf("main Caddyfile = %q, want the other deploy's change kept", got)
	}

	writeCommandHandlerFile(t, manager.mainCaddyfile, "ours\n")

	err = manager.RestoreMainCaddyfile([]byte("before\n"), []byte("ours\n"))
	if err != nil || readCommandHandlerFile(t, manager.mainCaddyfile) != "before\n" {
		t.Errorf("restore over our own write: %v", err)
	}

	// Already as before: nothing to do.
	err = manager.RestoreMainCaddyfile([]byte("before\n"), []byte("ours\n"))
	if err != nil {
		t.Error(err)
	}

	err = os.Remove(manager.mainCaddyfile)
	if err != nil {
		t.Fatal(err)
	}

	err = manager.RestoreMainCaddyfile([]byte("before\n"), []byte("ours\n"))
	if !errors.Is(err, errMainCaddyfileMissing) {
		t.Errorf("restore of a vanished file = %v", err)
	}
}

func TestRestoreDNSToken(t *testing.T) {
	manager := newCaddyManagerAt(filepath.Join(t.TempDir(), "fragments"))
	manager.dnsTokenDir = t.TempDir()
	manager.lookupCaddyGID = func() (int, error) { return os.Getgid(), nil }

	path := manager.dnsTokenPath(commandHandlerTestApp)

	err := manager.RestoreDNSToken(commandHandlerTestApp, []byte("tok\n"))
	if err != nil || readCommandHandlerFile(t, path) != "tok\n" {
		t.Fatalf("restore a deleted token: %v", err)
	}

	// Unchanged: no group lookup needed.
	manager.lookupCaddyGID = func() (int, error) { return 0, errInjectedDNS }

	err = manager.RestoreDNSToken(commandHandlerTestApp, []byte("tok\n"))
	if err != nil {
		t.Errorf("restore an untouched token: %v", err)
	}

	err = manager.RestoreDNSToken(commandHandlerTestApp, []byte("other\n"))
	if !errors.Is(err, errInjectedDNS) {
		t.Errorf("restore without the caddy group = %v", err)
	}

	err = manager.DeleteDNSToken(commandHandlerTestApp)
	if err != nil || commandHandlerPathExists(path) {
		t.Errorf("restore 'no token': %v", err)
	}

	err = manager.RestoreDNSToken("../bad", nil)
	if err == nil {
		t.Error("a bad app name was accepted")
	}

	err = manager.DeleteDNSToken("../bad")
	if err == nil {
		t.Error("a bad app name was accepted")
	}

	_, _, err = manager.ReadDNSToken("../bad")
	if err == nil {
		t.Error("a bad app name was read")
	}
}
