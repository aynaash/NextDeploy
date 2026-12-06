package cloudflare

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/internal/packaging"
)

// bundleSum mirrors how DeployCompute fingerprints the worker bundle (SHA-256
// of its bytes) so the tests feed computeDeployHash the same shape prod does.
func bundleSum(s string) [32]byte { return sha256.Sum256([]byte(s)) }

// computeDeployHash determinism — same inputs in any order produce the same
// digest. If this breaks, every redeploy will look "changed" and re-upload
// for no reason, defeating the whole point.
func TestComputeDeployHash_Deterministic(t *testing.T) {
	bytes1 := bundleSum("worker bundle")
	meta1 := workers.ScriptUpdateParamsMetadata{
		MainModule: cloudflare.F("worker.mjs"),
	}

	secrets1 := map[string]string{
		"DATABASE_URL": "postgres://db.internal/app",
		"API_KEY":      "sk-live-xxx",
	}

	firstHash := computeDeployHash(bytes1, &meta1, secrets1)

	// Same secrets, different map iteration order. Go map iteration is
	// randomized so this isn't a synthetic test — re-running with a fresh
	// map literally does iterate in different orders.
	secrets2 := map[string]string{
		"API_KEY":      "sk-live-xxx",
		"DATABASE_URL": "postgres://db.internal/app",
	}
	secondHash := computeDeployHash(bytes1, &meta1, secrets2)

	if firstHash != secondHash {
		t.Fatalf("hash not deterministic across map ordering:\n  a=%s\n  b=%s", firstHash, secondHash)
	}
}

func TestVersionMutableAssets(t *testing.T) {
	input := []packaging.S3Asset{
		fixesTestAsset("index.html"),
		fixesTestAsset("/nested/page.rsc"),
	}

	got := versionMutableAssets(input, "version-hash")
	if got[0].S3Key != "_nextdeploy/releases/version-hash/index.html" {
		t.Fatalf("first asset key = %q", got[0].S3Key)
	}

	if got[1].S3Key != "_nextdeploy/releases/version-hash/nested/page.rsc" {
		t.Fatalf("second asset key = %q", got[1].S3Key)
	}

	if input[0].S3Key != "index.html" {
		t.Fatal("versionMutableAssets mutated its input")
	}
}

func TestAssetVersionForAssets(t *testing.T) {
	dir := t.TempDir()
	index := filepath.Join(dir, "index.html")
	about := filepath.Join(dir, "about.html")

	err := os.WriteFile(index, []byte("<h1>Home</h1>"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(about, []byte("<h1>About</h1>"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	assets := []packaging.S3Asset{
		{LocalPath: index, S3Key: "index.html", CacheControl: "", ContentType: ""},
		{LocalPath: about, S3Key: "about.html", CacheControl: "", ContentType: ""},
	}

	version, err := assetVersionForAssets(assets)
	if err != nil {
		t.Fatal(err)
	}

	reversedVersion, err := assetVersionForAssets([]packaging.S3Asset{assets[1], assets[0]})
	if err != nil {
		t.Fatal(err)
	}

	if version == "" || version != reversedVersion {
		t.Fatalf("asset version should be stable regardless of input order: %q, %q", version, reversedVersion)
	}

	err = os.WriteFile(index, []byte("<h1>Updated</h1>"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	updatedVersion, err := assetVersionForAssets(assets)
	if err != nil {
		t.Fatal(err)
	}

	if updatedVersion == version {
		t.Fatal("changed asset content must get a different version")
	}
}

// computeDeployHash sensitivity — the three inputs must each independently
// flip the hash, otherwise we'd skip uploads when we shouldn't.
func TestComputeDeployHash_DetectsEachInputChange(t *testing.T) {
	base := bundleSum("worker bundle")
	meta := workers.ScriptUpdateParamsMetadata{MainModule: cloudflare.F("worker.mjs")}
	secrets := map[string]string{"K": "v"}

	original := computeDeployHash(base, &meta, secrets)

	bundleChanged := computeDeployHash(bundleSum("worker bundle v2"), &meta, secrets)
	if bundleChanged == original {
		t.Error("bundle change didn't flip hash — would cause stale-code skips")
	}

	metaChanged := computeDeployHash(base, &workers.ScriptUpdateParamsMetadata{
		MainModule: cloudflare.F("other.mjs"),
	}, secrets)
	if metaChanged == original {
		t.Error("metadata change didn't flip hash — would cause binding-drift skips")
	}

	secretsChanged := computeDeployHash(base, &meta, map[string]string{"K": "v2"})
	if secretsChanged == original {
		t.Error("secret change didn't flip hash — would cause stale-secret skips")
	}

	secretAdded := computeDeployHash(base, &meta, map[string]string{"K": "v", "X": "y"})
	if secretAdded == original {
		t.Error("adding a secret didn't flip hash")
	}

	secretRemoved := computeDeployHash(base, &meta, map[string]string{})
	if secretRemoved == original {
		t.Error("removing all secrets didn't flip hash")
	}
}

// md5OfFile contract: identical bytes → identical digest, independent of
// file path. R2 ETag matching depends on this.
func TestMd5OfFile_StableAcrossPaths(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "a.bin")

	pathB := filepath.Join(dir, "subdir", "b.bin")

	err := os.MkdirAll(filepath.Dir(pathB), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	content := []byte("the same bytes")

	err = os.WriteFile(pathA, content, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(pathB, content, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	hashA, err := md5OfFile(pathA)
	if err != nil {
		t.Fatal(err)
	}

	hashB, err := md5OfFile(pathB)
	if err != nil {
		t.Fatal(err)
	}

	if hashA != hashB {
		t.Errorf("identical bytes hashed differently: %s vs %s", hashA, hashB)
	}

	// Sanity: a known-content's md5 matches the documented value.
	// Empty file → md5("") = d41d8cd98f00b204e9800998ecf8427e.
	empty := filepath.Join(dir, "empty.bin")

	err = os.WriteFile(empty, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	hempty, err := md5OfFile(empty)
	if err != nil {
		t.Fatal(err)
	}

	if hempty != "d41d8cd98f00b204e9800998ecf8427e" {
		t.Errorf("empty-file md5 = %s, want d41d8cd98f00b204e9800998ecf8427e", hempty)
	}
}

func TestLooksLikeCloudflareAccountID(t *testing.T) {
	cases := map[string]bool{
		"a7a222ece3a9a56fa8e88a442f2ab46b":  true,  // real-shape (32 hex).
		"A7A222ECE3A9A56FA8E88A442F2AB46B":  false, // upper case rejected.
		"YOUR_CLOUDFLARE_ACCOUNT_ID":        false, // placeholder.
		"":                                  false,
		"a7a222ece3a9a56fa8e88a442f2ab46":   false, // 31 chars.
		"a7a222ece3a9a56fa8e88a442f2ab46bb": false, // 33 chars.
		"a7a222ece3a9a56fa8e88a442f2ab46g":  false, // non-hex char.
	}
	for in, want := range cases {
		if got := looksLikeCloudflareAccountID(in); got != want {
			t.Errorf("looksLikeCloudflareAccountID(%q) = %v, want %v", in, got, want)
		}
	}
}
