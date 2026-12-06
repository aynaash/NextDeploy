package cloudflare

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/internal/packaging"
)

func atomicityAsset(key, cacheControl string) packaging.S3Asset {
	return packaging.S3Asset{LocalPath: "", S3Key: key, CacheControl: cacheControl, ContentType: ""}
}

// assertPartitionSplitsHashedAssets checks that partitionAssets puts exactly
// the hashed _next/static assets in the immutable half.
func assertPartitionSplitsHashedAssets(t *testing.T, assets []packaging.S3Asset, wantImmutable, wantMutable int) {
	t.Helper()

	immutable, mutable := partitionAssets(assets)

	if len(immutable) != wantImmutable {
		t.Fatalf("expected %d immutable assets, got %d: %+v", wantImmutable, len(immutable), immutable)
	}

	for _, asset := range immutable {
		if !strings.HasPrefix(asset.S3Key, "_next/static/") {
			t.Errorf("immutable partition contains non-hashed key %q", asset.S3Key)
		}
	}

	if len(mutable) != wantMutable {
		t.Fatalf("expected %d mutable assets, got %d: %+v", wantMutable, len(mutable), mutable)
	}

	for _, asset := range mutable {
		if strings.HasPrefix(asset.S3Key, "_next/static/") {
			t.Errorf("mutable partition contains hashed key %q (reintroduces the race)", asset.S3Key)
		}
	}
}

func TestPartitionSecrets(t *testing.T) {
	assertPartitionSplitsHashedAssets(t, []packaging.S3Asset{
		atomicityAsset("index.html", "public, max-age=0, must-revalidate"),
		atomicityAsset("_next/static/chunks/main-abcd12.js", "public, max-age=3153600, immutable"),
		atomicityAsset("about.rsc", "public, max-age=0, must-revalidate"),
		atomicityAsset("_next/static/css/app-def456.css", "public, max-age=3153600, immutable"),
		atomicityAsset("favicon.ico", "public, max-age=3600"),
	}, 2, 3)
}

func TestPartitionAssets_ImmutableSeperatedFromMutable(t *testing.T) {
	assertPartitionSplitsHashedAssets(t, []packaging.S3Asset{
		atomicityAsset("index.html", "public, max-age=0, must-revalidate"),
		atomicityAsset("_next/static/chunks/main-abc123.js", "public, max-age=31536000, immutable"),
		atomicityAsset("about.rsc", "public, max-age=0, must-revalidate"),
		atomicityAsset("_next/static/css/app-def456.css", "public, max-age=31536000, immutable"),
		atomicityAsset("favicon.ico", "public, max-age=3600"),
	}, 2, 3)
}

func TestPartitionAssets_Empty(t *testing.T) {
	assertPartitionSplitsHashedAssets(t, nil, 0, 0)
}
