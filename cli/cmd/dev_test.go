package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

func TestWriteDevBridgeFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := devTestConfig()

	wranglerPath, preloadPath, err := writeDevBridgeFiles(dir, cfg)
	if err != nil {
		t.Fatalf("writeDevBridgeFiles: %v", err)
	}

	raw, err := os.ReadFile(filepath.Clean(wranglerPath))
	if err != nil {
		t.Fatalf("read wranglerPath: %v", err)
	}

	var parsed map[string]any

	err = json.Unmarshal(raw, &parsed)
	if err != nil {
		t.Fatalf("unmarshal dev-wrangler.json: %v", err)
	}

	if parsed["name"] != "shop-staging" {
		t.Errorf("worker name = %v, want shop-staging", parsed["name"])
	}

	if _, ok := parsed["d1_databases"]; !ok {
		t.Error("expected d1_databases in dev-wrangler.json")
	}

	if _, ok := parsed["kv_namespaces"]; !ok {
		t.Error("expected kv_namespaces in dev-wrangler.json")
	}

	if _, ok := parsed["r2_buckets"]; !ok {
		t.Error("expected r2_buckets in dev-wrangler.json")
	}

	preloadRaw, err := os.ReadFile(filepath.Clean(preloadPath))
	if err != nil {
		t.Fatalf("read preloadPath: %v", err)
	}

	if !strings.Contains(string(preloadRaw), "__nextdeployEnv") {
		t.Error("preload hook must populate globalThis.__nextdeployEnv")
	}

	if !strings.Contains(string(preloadRaw), `Symbol.for("__cloudflare-context__")`) {
		t.Error(`preload hook must populate globalThis[Symbol.for("__cloudflare-context__")]`)
	}
}

// devTestConfig is a Cloudflare config with one binding of each kind the
// test checks. Built with new() so only the fields under test are set.
func devTestConfig() *config.NextDeployConfig {
	database := new(config.CFD1Binding)
	database.Name, database.Ref = "DB", "shop-db"

	cache := new(config.CFKVBinding)
	cache.Name, cache.Ref = "CACHE", "shop-cache"

	uploads := new(config.CFR2Binding)
	uploads.Name, uploads.Bucket = "UPLOADS", "shop-uploads"

	bindings := new(config.CFBindings)
	bindings.D1 = []config.CFD1Binding{*database}
	bindings.KV = []config.CFKVBinding{*cache}
	bindings.R2 = []config.CFR2Binding{*uploads}
	bindings.PlainText = []config.CFPlainTextBinding{{Name: "APP_MODE", Value: "local"}}

	cloudflare := new(config.CloudflareConfig)
	cloudflare.CompatibilityDate = "2026-05-01"
	cloudflare.Placement = &config.CFPlacement{Mode: "smart"}
	cloudflare.Bindings = bindings

	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "Shop"
	cfg.App.Environment = "staging"
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Provider = providerCloudflare
	cfg.Serverless.Cloudflare = cloudflare

	return cfg
}
