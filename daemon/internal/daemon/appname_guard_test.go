package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// unsafeAppNames returns the values that must never reach a filesystem or
// systemd call. filepath.Join CLEANS its result, so "../../../etc" under
// the apps dir resolves to "/etc" — the guard, not Join, is what stops an arbitrary
// os.RemoveAll.
func unsafeAppNames() []string {
	return []string{
		"../../etc",
		"../../../etc",
		"..",
		"a/b",
		"foo bar",
		"",
		"My-App",
		"my_app",
		"ab",
	}
}

func TestFilepathJoinIsNotASecurityBoundary(t *testing.T) {
	// Pin the premise the guard exists for: this is why validation must happen
	// before the path is built, not after.
	got := filepath.Join(string(filepath.Separator), "opt", "nextdeploy", "apps", "..", "..", "..", "etc")
	if got != string(filepath.Separator)+"etc" {
		t.Fatalf("filepath.Join escaped to %q, expected /etc — premise changed", got)
	}
}

func TestHandleDestroyRejectsUnsafeAppName(t *testing.T) {
	// Deliberately a zero-value handler: every dependency is nil, so if the
	// guard ever stops being the first thing in the function, the handler
	// panics instead of quietly proceeding. The guard's *position* is part of
	// what's under test, not just its presence.
	handler := new(CommandHandler)

	for _, bad := range unsafeAppNames() {
		resp := handler.handleDestroy(map[string]any{"appName": bad})
		if resp.Success {
			t.Errorf("destroy accepted unsafe appName %q", bad)
		}
	}
}

func TestHandleStopAppRejectsUnsafeAppName(t *testing.T) {
	handler := new(CommandHandler)

	for _, bad := range unsafeAppNames() {
		resp := handler.handleStopApp(map[string]any{"appName": bad})
		if resp.Success {
			t.Errorf("stop accepted unsafe appName %q", bad)
		}
	}
}

func TestHandleDestroyLeavesDiskUntouched(t *testing.T) {
	// A traversal name aimed at a real tree must not delete any of it.
	victim := t.TempDir()
	canary := filepath.Join(victim, "canary")

	err := os.WriteFile(canary, []byte("do not delete"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	handler := new(CommandHandler)

	// Relative hops from the apps dir back to the root, then into the temp tree.
	depth := strings.Count(strings.Trim(handler.dirs().apps, "/"), "/") + 1
	traversal := strings.Repeat("../", depth) + strings.TrimPrefix(victim, "/")

	if resp := handler.handleDestroy(map[string]any{"appName": traversal}); resp.Success {
		t.Fatalf("destroy accepted traversal appName %q", traversal)
	}

	_, statErr := os.Stat(canary)
	if statErr != nil {
		t.Fatalf("canary was removed: %v", statErr)
	}
}

func TestHandleDestroyRejectsMissingAppName(t *testing.T) {
	handler := new(CommandHandler)
	if resp := handler.handleDestroy(map[string]any{}); resp.Success {
		t.Error("destroy accepted a missing appName")
	}

	if resp := handler.handleStopApp(map[string]any{}); resp.Success {
		t.Error("stop accepted a missing appName")
	}
}
