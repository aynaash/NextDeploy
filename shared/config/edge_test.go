package config

import (
	"path/filepath"
	"testing"
)

func TestLoadReadsHSTSAndBehindCloudflare(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\n  behind_cloudflare: true\n  hsts:\n    include_subdomains: true\n    preload: true\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatal(err)
	}

	if !cfg.App.BehindCloudflare || cfg.App.HSTS == nil || !cfg.App.HSTS.IncludeSubdomains || !cfg.App.HSTS.Preload {
		t.Fatalf("app = %+v", cfg.App)
	}
}

func TestLoadRejectsUnknownHSTSKey(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\n  hsts:\n    subdomains: true\n")

	_, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err == nil {
		t.Fatal("a typo in app.hsts must not load silently")
	}
}
