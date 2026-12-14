package cloudflare

import (
	"slices"
	"strings"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v3/internal/packaging"
)

// P2's dnsRecordFQDN regression case lives in cloudflare_dns_test.go's
// TestDNSRecordFQDN (the "api.staging" row).

// P3 — only CNAME is single-valued.
func TestIsSingleValued(t *testing.T) {
	if !isSingleValued("CNAME") {
		t.Error("CNAME should be single-valued")
	}

	for _, rt := range []string{"A", "AAAA", "TXT", "MX"} {
		if isSingleValued(rt) {
			t.Errorf("%s should be multi-valued", rt)
		}
	}
}

// P1 — sqlQuote produces an escaped single-quoted literal.
func TestSQLQuote(t *testing.T) {
	if got := sqlQuote("0003_add_users.sql"); got != "'0003_add_users.sql'" {
		t.Errorf("sqlQuote = %q", got)
	}

	if got := sqlQuote("o'brien.sql"); got != "'o''brien.sql'" {
		t.Errorf("sqlQuote escape = %q", got)
	}
}

// D2 — pickActiveVersion selects the highest-percentage version.
func TestPickActiveVersion(t *testing.T) {
	versions := []workers.DeploymentVersion{
		{VersionID: "v-canary", Percentage: 10},
		{VersionID: "v-active", Percentage: 90},
	}
	if got := pickActiveVersion(versions); got != "v-active" {
		t.Errorf("pickActiveVersion = %q, want v-active", got)
	}
	// Single version → that one.
	if got := pickActiveVersion([]workers.DeploymentVersion{{VersionID: "only", Percentage: 100}}); got != "only" {
		t.Errorf("pickActiveVersion single = %q, want only", got)
	}
}

// fixesTestAsset returns a packaged asset with only its S3 key set.
func fixesTestAsset(key string) packaging.S3Asset {
	return packaging.S3Asset{LocalPath: "", S3Key: key, CacheControl: "", ContentType: ""}
}

// D1 — partitionAssets separates immutable hashed chunks from mutable assets.
func TestPartitionAssets(t *testing.T) {
	assets := []packaging.S3Asset{
		fixesTestAsset("index.html"),
		fixesTestAsset("_next/static/chunks/main-abc123.js"),
		fixesTestAsset("about.rsc"),
		fixesTestAsset("_next/static/css/app-def456.css"),
		fixesTestAsset("favicon.ico"),
	}

	immutable, mutable := partitionAssets(assets)
	if len(immutable) != 2 {
		t.Fatalf("expected 2 immutable, got %d: %+v", len(immutable), immutable)
	}

	for _, a := range immutable {
		if !strings.HasPrefix(a.S3Key, "_next/static/") {
			t.Errorf("immutable partition has non-hashed key %q", a.S3Key)
		}
	}

	if len(mutable) != 3 {
		t.Fatalf("expected 3 mutable, got %d: %+v", len(mutable), mutable)
	}

	for _, a := range mutable {
		if strings.HasPrefix(a.S3Key, "_next/static/") {
			t.Errorf("mutable partition leaked a hashed chunk %q (reintroduces the race)", a.S3Key)
		}
	}
}

// P6 — buildScriptMetadata rejects a secret that collides with the auto ASSETS binding.
func TestBuildScriptMetadata_RejectsDuplicateBindingName(t *testing.T) {
	secrets := map[string]string{defaultR2AssetsBindingName: "shadow"}

	_, err := buildScriptMetadata(nil, "my-bucket", noResolver, secrets)
	if err == nil || !strings.Contains(err.Error(), defaultR2AssetsBindingName) {
		t.Fatalf("expected duplicate-name error naming %q, got %v", defaultR2AssetsBindingName, err)
	}
}

// The packager's isr-tag-map.json (for AWS's revalidator) was uploaded on
// Cloudflare too, under the release prefix the Worker serves public files
// from: /isr-tag-map.json listed every tag and the routes behind it.
func TestWorkerAssets_DropsTheISRTagMap(t *testing.T) {
	assets := []packaging.S3Asset{
		fixesTestAsset("index.html"),
		fixesTestAsset("isr-tag-map.json"),
		fixesTestAsset("/isr-tag-map.json"),
		fixesTestAsset("docs/isr-tag-map.json"),
		fixesTestAsset("_next/static/chunks/main-abc123.js"),
	}

	got := workerAssets(assets)

	keys := make([]string, 0, len(got))
	for _, a := range got {
		keys = append(keys, a.S3Key)
	}

	want := []string{"index.html", "docs/isr-tag-map.json", "_next/static/chunks/main-abc123.js"}
	if !slices.Equal(keys, want) {
		t.Errorf("workerAssets keys = %v, want %v", keys, want)
	}
}
