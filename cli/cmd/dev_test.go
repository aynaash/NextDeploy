package cmd

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"
)

func TestWriteDevBridgeFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.NextDeployConfig{
		App: config.AppConfig{Name: "Shop", Environment: "staging"},
		Serverless: &config.ServerlessConfig{
			Provider: "cloudflare",
			Cloudflare: &config.CloudflareConfig{
				CompatibilityDate: "2026-05-01",
				Placement:         &config.CFPlacement{Mode: "smart"},
				Bindings: &config.CFBindings{
					D1:        []config.CFD1Binding{{Name: "DB", Ref: "shop-db"}},
					KV:        []config.CFKVBinding{{Name: "CACHE", Ref: "shop-cache"}},
					R2:        []config.CFR2Binding{{Name: "UPLOADS", Bucket: "shop-uploads"}},
					PlainText: []config.CFPlainTextBinding{{Name: "APP_MODE", Value: "local"}},
				},
			},
		},
	}

	wranglerPath, preloadPath, err := writeDevBridgeFiles(dir, cfg)
	if err != nil {
		t.Fatalf("writeDevBridgeFiles: %v", err)
	}

	raw, err := os.ReadFile(wranglerPath)
	if err != nil {
		t.Fatalf("read wranglerPath: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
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

	preloadRaw, err := os.ReadFile(preloadPath)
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
