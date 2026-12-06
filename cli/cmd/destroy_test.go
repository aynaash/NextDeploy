package cmd

import (
	"strings"
	"testing"
)

func TestDestroyBlocked(t *testing.T) {
	blocked, reason := destroyGuard{protected: true, force: false}.check()
	if !blocked {
		t.Fatal("deletion_protection without --force must block destroy")
	}

	if !strings.Contains(reason, "--force") || !strings.Contains(reason, "deletion_protection") {
		t.Errorf("reason should explain the override: %q", reason)
	}

	blocked, _ = destroyGuard{protected: true, force: true}.check()
	if blocked {
		t.Error("--force must override deletion_protection")
	}

	blocked, _ = destroyGuard{protected: false, force: false}.check()
	if blocked {
		t.Error("unprotected app should not be blocked")
	}

	blocked, _ = destroyGuard{protected: false, force: true}.check()
	if blocked {
		t.Error("unprotected app should not be blocked even with force")
	}
}
