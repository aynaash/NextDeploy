package config

import (
	"os"
	"path/filepath"
	"testing"
)

// benchFleetConfig is a three-server VPS fleet with ${VAR} placeholders, the
// shape every fleet command loads before it does anything else.
const benchFleetConfig = `version: "1.0"
target_type: vps

app:
  name: ${APP_NAME:-shop-web}
  environment: production
  port: 3000
  domain: ${APP_DOMAIN:-shop.example.com}
  gosidecar:
    enabled: true
    max_image_workers: 8

servers:
  - name: web-01
    host: ${WEB1_HOST:-203.0.113.10}
    port: 22
    username: deploy
    key_path: ~/.ssh/id_ed25519
  - name: web-02
    host: ${WEB2_HOST:-203.0.113.11}
    port: 22
    username: deploy
    key_path: ~/.ssh/id_ed25519
  - name: web-03
    host: ${WEB3_HOST}
    port: 22
    username: deploy
    key_path: ~/.ssh/id_ed25519

deployment:
  batch_size: 1
  on_failure: rollback_fleet
  health_path: /api/health
`

// BenchmarkLoadFromPath measures loading nextdeploy.yml: read, ${VAR}
// expansion, strict decode and every validator. Every CLI command pays it
// once before it starts.
func BenchmarkLoadFromPath(b *testing.B) {
	b.Setenv("WEB3_HOST", "203.0.113.12")

	path := filepath.Join(b.TempDir(), ConfigFile)

	err := os.WriteFile(path, []byte(benchFleetConfig), configFileMode)
	if err != nil {
		b.Fatal(err)
	}

	silenceStderr(b)

	b.SetBytes(int64(len(benchFleetConfig)))
	b.ReportAllocs()

	for b.Loop() {
		cfg, loadErr := LoadFromPath(path)
		if loadErr != nil {
			b.Fatal(loadErr)
		}

		if len(cfg.Servers) != 3 || cfg.Servers[2].Host != "203.0.113.12" {
			b.Fatalf("servers = %+v", cfg.Servers)
		}
	}
}

// BenchmarkExpandConfigEnv isolates the ${VAR} expansion over the same file.
func BenchmarkExpandConfigEnv(b *testing.B) {
	b.Setenv("WEB3_HOST", "203.0.113.12")

	raw := []byte(benchFleetConfig)

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()

	for b.Loop() {
		expandConfigEnv(raw)
	}
}

// silenceStderr points os.Stderr at /dev/null for the benchmark:
// LoadFromPath prints a success line on every call.
func silenceStderr(b *testing.B) {
	b.Helper()

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatal(err)
	}

	saved := os.Stderr
	os.Stderr = devNull

	b.Cleanup(func() {
		os.Stderr = saved

		closeErr := devNull.Close()
		if closeErr != nil {
			b.Errorf("close %s: %v", os.DevNull, closeErr)
		}
	})
}
