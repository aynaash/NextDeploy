package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFromPath_EnvExpansionAndStrictSchema(t *testing.T) {
	t.Setenv("ND_TEST_DOMAIN", "staging.example.com")
	t.Setenv("ND_TEST_COMPAT", "2026-05-01")

	dir := t.TempDir()
	path := filepath.Join(dir, "nextdeploy.yml")

	yml := `
app:
  name: fullstack-app
  domain: ${ND_TEST_DOMAIN}
serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "${ND_TEST_COMPAT}"
    compatibility_flags: ["${ND_TEST_FLAG:-nodejs_compat}"]
    placement: { mode: smart }
    extensions: ["cf-worker/index.ts"]
    resources:
      d1:
        - { name: app-db, binding: DB, migrations_dir: ./migrations }
      r2:
        - { name: app-media, binding: MEDIA_BUCKET }
      kv:
        - { name: app-rl, binding: RATE_LIMIT }
      queues:
        - { name: app-jobs, binding: JOBS_Q }
      vectorize:
        - { name: app-vec, binding: VEC, dimensions: 768, metric: cosine }
      dispatch_namespaces:
        - { name: app-tenants, binding: TENANTS }
    bindings:
      durable_objects:
        - { name: ROOM, class_name: RoomDO }
      kv:
        - { name: EXTRA_KV, id: "abc123" }
      vectorize:
        - { name: EXTRA_VEC, index_name: extra-idx }
`
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFromPath(path)
	if err != nil {
		t.Fatalf("LoadFromPath: %v", err)
	}

	if cfg.App.Domain.Name != "staging.example.com" {
		t.Errorf("domain = %q, want staging.example.com", cfg.App.Domain.Name)
	}

	cf := cfg.Serverless.Cloudflare
	if cf.CompatibilityDate != "2026-05-01" || len(cf.CompatibilityFlags) != 1 || cf.CompatibilityFlags[0] != "nodejs_compat" {
		t.Errorf("compat = %q %v", cf.CompatibilityDate, cf.CompatibilityFlags)
	}

	if len(cf.Bindings.D1) != 1 || cf.Bindings.D1[0].Name != "DB" || cf.Bindings.D1[0].Ref != "app-db" {
		t.Errorf("shorthand D1 binding failed: %+v", cf.Bindings.D1)
	}

	if len(cf.Bindings.R2) != 1 || cf.Bindings.R2[0].Name != "MEDIA_BUCKET" || cf.Bindings.R2[0].Bucket != "app-media" {
		t.Errorf("shorthand R2 binding failed: %+v", cf.Bindings.R2)
	}

	if len(cf.Bindings.Queues.Producers) != 1 || cf.Bindings.Queues.Producers[0].Name != "JOBS_Q" {
		t.Errorf("shorthand Queue binding failed: %+v", cf.Bindings.Queues)
	}

	if len(cf.Bindings.DispatchNamespaces) != 1 || cf.Bindings.DispatchNamespaces[0].Name != "TENANTS" {
		t.Errorf("shorthand DispatchNamespace binding failed: %+v", cf.Bindings.DispatchNamespaces)
	}

	if cf.Bindings.DurableObjects[0].ClassName != "RoomDO" {
		t.Errorf("class_name alias not normalized: %+v", cf.Bindings.DurableObjects[0])
	}

	if cf.Bindings.KV[0].NamespaceID != "abc123" {
		t.Errorf("kv id alias not normalized: %+v", cf.Bindings.KV[0])
	}

	if cf.Bindings.Vectorize[0].Index != "extra-idx" {
		t.Errorf("vectorize index_name alias not normalized: %+v", cf.Bindings.Vectorize[0])
	}
}

func TestLoadFromPath_RejectsUnknownField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nextdeploy.yml")

	yml := `
app:
  name: demo-app
serverless:
  provider: cloudflare
  cloudflare:
    bogus_unknown_key: true
`
	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := LoadFromPath(path)
	if err == nil || !strings.Contains(err.Error(), "bogus_unknown_key") {
		t.Fatalf("expected strict KnownFields error mentioning bogus_unknown_key, got %v", err)
	}
}

func TestLoadFromPath_RejectsDuplicateBindingsAndBadCompatDate(t *testing.T) {
	dir := t.TempDir()
	dupPath := filepath.Join(dir, "dup.yml")

	dupYml := `
app:
  name: demo-app
serverless:
  provider: cloudflare
  cloudflare:
    bindings:
      d1: [{ name: SHARED, id: "1" }]
      kv: [{ name: SHARED, namespace_id: "2" }]
`
	err := os.WriteFile(dupPath, []byte(dupYml), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := LoadFromPath(dupPath); err == nil || !strings.Contains(err.Error(), "duplicate Cloudflare Worker binding name") {
		t.Fatalf("expected duplicate binding error, got %v", err)
	}

	badDatePath := filepath.Join(dir, "baddate.yml")

	badDateYml := `
app:
  name: demo-app
serverless:
  provider: cloudflare
  cloudflare:
    compatibility_date: "05/01/2026"
`
	err = os.WriteFile(badDatePath, []byte(badDateYml), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := LoadFromPath(badDatePath); err == nil || !strings.Contains(err.Error(), "YYYY-MM-DD") {
		t.Fatalf("expected YYYY-MM-DD error, got %v", err)
	}
}
