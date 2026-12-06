package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSanitizeAppName(t *testing.T) {
	valid := []string{"app", "my-app", "app123"}
	for _, name := range valid {
		err := sanitizeAppName(name)
		if err != nil {
			t.Errorf("expected %q valid, got %v", name, err)
		}
	}

	// Path traversal / separators / directive-ish characters must be rejected
	// before appName reaches filepath.Join(configDir, name+".caddy").
	// Uppercase, underscores and 1–2 char names are rejected too: sanitizeAppName
	// now shares one rule with the CLI and the daemon's validateAppName, so a
	// fragment can't be written under a name that ship would refuse.
	invalid := []string{
		"", "../etc/cron.d/x", "a/b", "a.b", "a b", "a;b", "..", "app$",
		"my_app", "App123", "a",
	}
	for _, name := range invalid {
		err := sanitizeAppName(name)
		if err == nil {
			t.Errorf("expected %q to be rejected", name)
		}
	}
}

// TestCaddyPreCommitValidation verifies a malformed fragment is trapped before
// it ever lands in the live import dir. Requires the caddy binary; skipped when
// it (or the coraza module the real Caddyfile expects) is unavailable.
func TestCaddyPreCommitValidation(t *testing.T) {
	if _, err := exec.LookPath("caddy"); err != nil {
		t.Skip("caddy binary not available; skipping pre-commit validation test")
	}

	prodDir := t.TempDir()
	cm := &CaddyManager{configDir: prodDir}

	badFragment := []byte(`example.com {
	reverse_proxy localhost:3000 {
		this_is_not_a_real_caddy_directive_xyz
	}
}
`)
	err := cm.commitFragmentSafely("broken-app", badFragment)
	if err == nil {
		t.Fatal("expected validation to reject the malformed fragment, but it passed")
	}

	if _, err := os.Stat(filepath.Join(prodDir, "broken-app.caddy")); !os.IsNotExist(err) {
		t.Error("malformed fragment leaked into the live config directory")
	}

	goodFragment := []byte(`example.com {
	reverse_proxy localhost:3000
}
`)
	err = cm.commitFragmentSafely("good-app", goodFragment)
	if err != nil {
		t.Fatalf("expected valid fragment to commit, got %v", err)
	}

	if _, err := os.Stat(filepath.Join(prodDir, "good-app.caddy")); err != nil {
		t.Errorf("valid fragment was not committed to the live dir: %v", err)
	}
}
