package secrets

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGetAppName(t *testing.T) {
	mgr := newTestManager(t, "named-app")

	if got := mgr.GetAppName(); got != "named-app" {
		t.Fatalf("GetAppName = %q", got)
	}

	mgr.cfg.App.Name = ""

	if got := mgr.GetAppName(); got != defaultAppName {
		t.Fatalf("GetAppName(empty) = %q, want %q", got, defaultAppName)
	}

	mgr.cfg = nil

	if got := mgr.GetAppName(); got != defaultAppName {
		t.Fatalf("GetAppName(nil cfg) = %q, want %q", got, defaultAppName)
	}
}

func TestGetKey(t *testing.T) {
	mgr := newTestManager(t, "keyed-app")

	want := filepath.Join(os.Getenv("HOME"), ".nextdeploy", "keyed-app", masterKeyFile)
	if got := mgr.GetKey(); got != want {
		t.Fatalf("GetKey = %q, want %q", got, want)
	}

	mgr.cfg.App.Name = ""

	if got := mgr.GetKey(); got != noKeyPath {
		t.Fatalf("GetKey(empty name) = %q, want %q", got, noKeyPath)
	}
}
