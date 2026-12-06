package cloudflare

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/shared/config"
)

func TestBuildCachePurgeBody_Modes(t *testing.T) {
	b1, m1 := buildCachePurgeBody(nil, "example.com")
	if m1 != "everything" {
		t.Fatalf("nil purgeCfg mode = %q, want everything", m1)
	}

	raw1, _ := json.Marshal(b1)
	if !strings.Contains(string(raw1), `"purge_everything":true`) {
		t.Fatalf("expected purge_everything, got %s", raw1)
	}

	b2, m2 := buildCachePurgeBody(&config.CFCachePurge{Strategy: "hosts"}, "example.com")
	if m2 != "hosts" {
		t.Fatalf("hosts mode = %q", m2)
	}

	raw2, _ := json.Marshal(b2)
	if !strings.Contains(string(raw2), `"hosts":["example.com","www.example.com"]`) {
		t.Fatalf("expected auto hosts, got %s", raw2)
	}

	b3, m3 := buildCachePurgeBody(&config.CFCachePurge{Strategy: "prefixes", Prefixes: []string{"example.com/blog"}}, "example.com")
	if m3 != "prefixes" {
		t.Fatalf("prefixes mode = %q", m3)
	}

	raw3, _ := json.Marshal(b3)
	if !strings.Contains(string(raw3), `"prefixes":["example.com/blog"]`) {
		t.Fatalf("expected prefixes, got %s", raw3)
	}

	b4, m4 := buildCachePurgeBody(&config.CFCachePurge{Strategy: "tags", Tags: []string{"posts"}}, "example.com")
	if m4 != "tags" {
		t.Fatalf("tags mode = %q", m4)
	}

	raw4, _ := json.Marshal(b4)
	if !strings.Contains(string(raw4), `"tags":["posts"]`) {
		t.Fatalf("expected tags, got %s", raw4)
	}

	if !isScopedPurgeUnsupported(errors.New("cloudflare code 1107: enterprise only")) {
		t.Fatal("expected error 1107 to trigger fallback")
	}
}

func TestBuildWorkersAssetsMetadataAndHash(t *testing.T) {
	dir := t.TempDir()

	assetPath := filepath.Join(dir, "app.js")
	if err := os.WriteFile(assetPath, []byte("console.log('hi');"), 0o600); err != nil {
		t.Fatal(err)
	}

	h, sz, err := hashAssetForWorkers(assetPath)
	if err != nil {
		t.Fatal(err)
	}

	if len(h) != 32 || sz != 18 {
		t.Fatalf("got hash len=%d size=%d, want 32 and 18", len(h), sz)
	}

	meta := buildWorkersAssetsMetadata("jwt-tok", &config.CFStaticAssets{
		Mode:             "workers_assets",
		NotFoundHandling: "none",
		RunWorkerFirst:   []string{"/api/*"},
	})

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}

	got := string(raw)
	for _, frag := range []string{`"jwt":"jwt-tok"`, `"not_found_handling":"none"`, `"run_worker_first":["/api/*"]`} {
		if !strings.Contains(got, frag) {
			t.Errorf("assets metadata missing %q\ngot: %s", frag, got)
		}
	}
}

func TestMeasureBundleSizesAndDiscoverWasm(t *testing.T) {
	dir := t.TempDir()

	bundle := filepath.Join(dir, "worker.mjs")
	err := os.WriteFile(bundle, []byte(strings.Repeat("export default {};\n", 200)), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	wasm := filepath.Join(dir, "resvg.wasm")
	err = os.WriteFile(wasm, []byte{0x00, 0x61, 0x73, 0x6d}, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	rawKB, gzKB := measureBundleSizes(bundle)
	if rawKB == 0 || gzKB == 0 || gzKB > rawKB {
		t.Fatalf("unexpected bundle sizes raw=%dKB gz=%dKB", rawKB, gzKB)
	}

	wasms := discoverCompanionWasmFiles(dir)
	if len(wasms) != 1 || filepath.Base(wasms[0]) != "resvg.wasm" {
		t.Fatalf("unexpected wasm discovery: %v", wasms)
	}
}

func TestPickNewestVersion(t *testing.T) {
	cases := []struct {
		name     string
		versions []workers.DeploymentVersion
		numbers  map[string]float64
		want     string
	}{
		{
			name:     "small canary",
			versions: []workers.DeploymentVersion{{VersionID: "v-stable", Percentage: 90}, {VersionID: "v-canary", Percentage: 10}},
			numbers:  map[string]float64{"v-stable": 7, "v-canary": 8},
			want:     "v-canary",
		},
		{
			// --canary 60: the new build holds the majority. Picking by lowest
			// percentage promoted the OLD version here.
			name:     "majority canary",
			versions: []workers.DeploymentVersion{{VersionID: "v-old", Percentage: 40}, {VersionID: "v-new", Percentage: 60}},
			numbers:  map[string]float64{"v-old": 3, "v-new": 4},
			want:     "v-new",
		},
		{
			name:     "even split",
			versions: []workers.DeploymentVersion{{VersionID: "v-b", Percentage: 50}, {VersionID: "v-a", Percentage: 50}},
			numbers:  map[string]float64{"v-a": 10, "v-b": 11},
			want:     "v-b",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pickNewestVersion(tc.versions, tc.numbers)
			if err != nil || got != tc.want {
				t.Fatalf("pickNewestVersion = %q, %v; want %q", got, err, tc.want)
			}
		})
	}

	if _, err := pickNewestVersion([]workers.DeploymentVersion{{VersionID: "x"}}, map[string]float64{}); err == nil {
		t.Fatal("expected an error when a version number is unknown")
	}
}
