package cloudflare

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// errPhase3EnterpriseOnlyPurge mimics the Cloudflare error returned when a
// scoped purge is attempted on a non-Enterprise zone.
var errPhase3EnterpriseOnlyPurge = errors.New("cloudflare code 1107: enterprise only")

func TestBuildCachePurgeBody_Modes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		purgeCfg *config.CFCachePurge
		wantMode string
		wantFrag string
	}{
		{
			name:     "nil config purges everything",
			purgeCfg: nil,
			wantMode: "everything",
			wantFrag: `"purge_everything":true`,
		},
		{
			name:     "hosts derives apex and www",
			purgeCfg: &config.CFCachePurge{Strategy: "hosts", Hosts: nil, Prefixes: nil, Tags: nil},
			wantMode: "hosts",
			wantFrag: `"hosts":["example.com","www.example.com"]`,
		},
		{
			name: "prefixes",
			purgeCfg: &config.CFCachePurge{
				Strategy: "prefixes", Hosts: nil, Prefixes: []string{"example.com/blog"}, Tags: nil,
			},
			wantMode: "prefixes",
			wantFrag: `"prefixes":["example.com/blog"]`,
		},
		{
			name:     "tags",
			purgeCfg: &config.CFCachePurge{Strategy: "tags", Hosts: nil, Prefixes: nil, Tags: []string{"posts"}},
			wantMode: "tags",
			wantFrag: `"tags":["posts"]`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			body, mode := buildCachePurgeBody(testCase.purgeCfg, "example.com")
			if mode != testCase.wantMode {
				t.Fatalf("mode = %q, want %q", mode, testCase.wantMode)
			}

			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal purge body: %v", err)
			}

			if !strings.Contains(string(raw), testCase.wantFrag) {
				t.Fatalf("expected %s, got %s", testCase.wantFrag, raw)
			}
		})
	}
}

func TestIsScopedPurgeUnsupported_Error1107(t *testing.T) {
	t.Parallel()

	if !isScopedPurgeUnsupported(errPhase3EnterpriseOnlyPurge) {
		t.Fatal("expected error 1107 to trigger fallback")
	}

	if isScopedPurgeUnsupported(nil) {
		t.Fatal("nil error must not trigger fallback")
	}
}

func TestBuildWorkersAssetsMetadataAndHash(t *testing.T) {
	dir := t.TempDir()

	assetPath := filepath.Join(dir, "app.js")

	err := os.WriteFile(assetPath, []byte("console.log('hi');"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	assetHash, assetSize, err := hashAssetForWorkers(assetPath)
	if err != nil {
		t.Fatal(err)
	}

	if len(assetHash) != 32 || assetSize != 18 {
		t.Fatalf("got hash len=%d size=%d, want 32 and 18", len(assetHash), assetSize)
	}

	meta := buildWorkersAssetsMetadata("jwt-tok", &config.CFStaticAssets{
		Mode:             "workers_assets",
		Binding:          "",
		NotFoundHandling: "none",
		RunWorkerFirst:   []string{"/api/*"},
	}, "")

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}

	got := string(raw)
	for _, frag := range []string{`"jwt":"jwt-tok"`, `"not_found_handling":"none"`, `"run_worker_first":["/api/*"]`, `"html_handling":"none"`} {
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
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := pickNewestVersion(testCase.versions, testCase.numbers)
			if err != nil || got != testCase.want {
				t.Fatalf("pickNewestVersion = %q, %v; want %q", got, err, testCase.want)
			}
		})
	}

	_, err := pickNewestVersion([]workers.DeploymentVersion{{VersionID: "x"}}, map[string]float64{})
	if err == nil {
		t.Fatal("expected an error when a version number is unknown")
	}
}
