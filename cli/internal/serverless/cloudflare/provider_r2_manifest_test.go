package cloudflare

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v3/internal/packaging"
)

const manifestTestObject = providerTestBucket + "/" + r2SyncManifestKey

// manifestTestAssets writes immutable chunks and mutable pages under dir.
func manifestTestAssets(t *testing.T, dir string, chunks, pages int) (immutable, mutable []packaging.S3Asset) {
	t.Helper()

	for i := range chunks {
		immutable = append(immutable, providerWriteAsset(t, dir, fmt.Sprintf("_next/static/c%d.js", i), fmt.Sprint("chunk", i)))
	}

	for i := range pages {
		mutable = append(mutable, providerWriteAsset(t, dir, fmt.Sprintf("p%d.html", i), fmt.Sprint("page", i)))
	}

	return immutable, mutable
}

// storedManifest decodes the manifest the fake bucket holds.
func storedManifest(t *testing.T, fake *providerFakeR2) (r2SyncManifest, bool) {
	t.Helper()

	var manifest r2SyncManifest

	body, ok := fake.get(manifestTestObject)
	if !ok {
		return manifest, false
	}

	err := json.Unmarshal(body, &manifest)
	if err != nil {
		t.Fatalf("stored manifest is not JSON: %v", err)
	}

	return manifest, true
}

// TestR2SyncManifest_UnchangedRedeployMakesNoPerObjectCalls is #179: the
// second ship of the same build reads one manifest and sends no HEAD or PUT.
func TestR2SyncManifest_UnchangedRedeployMakesNoPerObjectCalls(t *testing.T) {
	t.Parallel()

	immutable, mutable := manifestTestAssets(t, t.TempDir(), 40, 25)

	fake, client := newProviderFakeR2(t)
	provider, logs := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	manifest, ok := storedManifest(t, fake)
	if !ok || len(manifest.Objects) != 65 || manifest.Format != r2SyncManifestFormat || manifest.VerifiedAt.IsZero() {
		t.Fatalf("first deploy manifest = %+v, stored %v", manifest, ok)
	}

	if !strings.Contains(logs.String(), "checking every object (no sync manifest") {
		t.Errorf("first deploy must say why it checks every object; logs:\n%s", logs)
	}

	fake.resetCounts()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	if fake.headCount() != 0 || fake.putCount() != 0 {
		t.Errorf("unchanged redeploy: %d HEADs, %d PUTs; want 0 and 0", fake.headCount(), fake.putCount())
	}

	if !strings.Contains(logs.String(), "0 uploaded, 65 skipped (unchanged since the last deploy's sync manifest)") {
		t.Errorf("logs:\n%s", logs)
	}
}

func TestR2SyncManifest_UploadsOnlyTheDiff(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	immutable, mutable := manifestTestAssets(t, dir, 10, 5)

	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	before, _ := storedManifest(t, fake)

	mutable[2] = providerWriteAsset(t, dir, "p2.html", "edited")
	added := providerWriteAsset(t, dir, "_next/static/new.js", "new chunk")

	fake.resetCounts()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, append(immutable, added), mutable)
	if err != nil {
		t.Fatal(err)
	}

	// Two assets plus the rewritten manifest; nothing HEAD-checked.
	if fake.headCount() != 0 || fake.putCount() != 3 {
		t.Errorf("diff deploy: %d HEADs, %d PUTs; want 0 and 3", fake.headCount(), fake.putCount())
	}

	if body, _ := fake.get(providerTestBucket + "/p2.html"); string(body) != "edited" {
		t.Errorf("p2.html = %q", body)
	}

	after, ok := storedManifest(t, fake)
	if !ok || len(after.Objects) != 16 || after.Objects["p2.html"] == before.Objects["p2.html"] {
		t.Errorf("manifest after diff = %+v", after)
	}

	if !after.VerifiedAt.Equal(before.VerifiedAt) {
		t.Errorf("a diff must keep the last full-check date: %v -> %v", before.VerifiedAt, after.VerifiedAt)
	}
}

// TestR2SyncManifest_FallsBackToPerObjectCheck covers every manifest the
// diff must not trust.
func TestR2SyncManifest_FallsBackToPerObjectCheck(t *testing.T) {
	t.Parallel()

	stale := r2SyncManifest{
		Format: r2SyncManifestFormat, VerifiedAt: time.Now().Add(-r2SyncVerifyInterval - time.Hour),
		Objects: map[string]string{},
	}

	staleBody, marshalErr := json.Marshal(stale)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}

	cases := map[string]struct {
		body   string
		reason string
	}{
		"corrupt":      {body: "{not json", reason: "the sync manifest is corrupt"},
		"no objects":   {body: `{"format":1,"verified_at":"2026-12-01T00:00:00Z"}`, reason: "corrupt"},
		"other format": {body: `{"format":99,"objects":{}}`, reason: "format 99, not 1"},
		"stale":        {body: string(staleBody), reason: "last full check"},
	}

	for name, fallback := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			immutable, mutable := manifestTestAssets(t, t.TempDir(), 3, 2)

			fake, client := newProviderFakeR2(t)
			provider, logs := newProviderTestProvider(t, nil)
			provider.r2s3 = client

			fake.put(manifestTestObject, []byte(fallback.body))

			err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
			if err != nil {
				t.Fatal(err)
			}

			if fake.headCount() != 5 || !strings.Contains(logs.String(), fallback.reason) {
				t.Errorf("%d HEADs (want 5); logs:\n%s", fake.headCount(), logs)
			}

			manifest, ok := storedManifest(t, fake)
			if !ok || len(manifest.Objects) != 5 || time.Since(manifest.VerifiedAt) > time.Minute {
				t.Errorf("rewritten manifest = %+v, %v", manifest, ok)
			}
		})
	}
}

// TestR2SyncManifest_OutOfBandDelete documents the tradeoff: the diff trusts
// the manifest, so an object deleted outside NextDeploy stays missing until
// --full-sync (or the periodic full check) HEADs it and puts it back.
func TestR2SyncManifest_OutOfBandDelete(t *testing.T) {
	t.Parallel()

	immutable, mutable := manifestTestAssets(t, t.TempDir(), 2, 2)

	fake, client := newProviderFakeR2(t)
	provider, logs := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	fake.mu.Lock()
	delete(fake.objects, providerTestBucket+"/p1.html")
	fake.mu.Unlock()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := fake.get(providerTestBucket + "/p1.html"); ok {
		t.Fatal("the diff is expected not to notice an out-of-band delete")
	}

	provider.SetFullAssetSync(true)

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	if body, ok := fake.get(providerTestBucket + "/p1.html"); !ok || string(body) != "page1" {
		t.Errorf("--full-sync must restore p1.html, got %q, %v", body, ok)
	}

	if !strings.Contains(logs.String(), "checking every object (--full-sync)") {
		t.Errorf("logs:\n%s", logs)
	}
}

// TestR2SyncManifest_FailedUploadLeavesNoManifest: the manifest is removed
// before the first PUT, so a half-finished ship can't make the next one skip
// a key whose upload never landed.
func TestR2SyncManifest_FailedUploadLeavesNoManifest(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	immutable, mutable := manifestTestAssets(t, dir, 2, 2)

	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	mutable[0] = providerWriteAsset(t, dir, "p0.html", "changed")
	fake.failPuts = true

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err == nil || !strings.Contains(err.Error(), "upload mutable assets") {
		t.Fatalf("err = %v", err)
	}

	if _, ok := fake.get(manifestTestObject); ok {
		t.Fatal("a failed ship must not leave a sync manifest behind")
	}

	fake.failPuts = false
	fake.resetCounts()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil || fake.headCount() != 4 {
		t.Fatalf("after a failure every object is checked: err=%v HEADs=%d", err, fake.headCount())
	}
}

// TestR2SyncManifest_PrunedReleaseIsReuploaded: the manifest lists only the
// last build, so a build whose release prefix was pruned is uploaded again.
func TestR2SyncManifest_PrunedReleaseIsReuploaded(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	_, pagesA := manifestTestAssets(t, dir, 0, 2)
	pageB := providerWriteAsset(t, t.TempDir(), "p0.html", "build b")

	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	ship := func(version string, pages []packaging.S3Asset) {
		t.Helper()

		err := provider.uploadAssetPhases(t.Context(), providerTestBucket, nil, versionMutableAssets(pages, version))
		if err != nil {
			t.Fatal(err)
		}

		provider.pruneOldR2Releases(t.Context(), providerTestBucket, version, 1)
	}

	ship("va", pagesA)
	ship("vb", []packaging.S3Asset{pageB})

	if _, ok := fake.get(providerTestBucket + "/" + mutableAssetPrefix + "va/p0.html"); ok {
		t.Fatal("retain=1 must prune release va")
	}

	ship("va", pagesA)

	for _, key := range []string{"va/p0.html", "va/p1.html"} {
		if _, ok := fake.get(providerTestBucket + "/" + mutableAssetPrefix + key); !ok {
			t.Errorf("redeploying va must re-upload pruned %s", key)
		}
	}
}

// TestR2SyncManifest_UnreadableManifestFallsBack: a manifest whose body
// breaks off half-way is not trusted; every object is checked again.
func TestR2SyncManifest_UnreadableManifestFallsBack(t *testing.T) {
	t.Parallel()

	immutable, mutable := manifestTestAssets(t, t.TempDir(), 3, 2)

	fake, client := newProviderFakeR2(t)
	provider, logs := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	fake.truncateGet = manifestTestObject
	fake.resetCounts()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	if fake.headCount() != 5 || !strings.Contains(logs.String(), "checking every object (the sync manifest could not be read)") {
		t.Errorf("%d HEADs (want 5); logs:\n%s", fake.headCount(), logs)
	}
}

// TestR2SyncManifest_UnhashableAssetChangesNothing: an asset that can't be
// read fails the ship before R2 is touched, so the stored manifest stays
// true.
func TestR2SyncManifest_UnhashableAssetChangesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	immutable, mutable := manifestTestAssets(t, dir, 2, 2)

	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	before, _ := storedManifest(t, fake)

	gone := mutable[1]

	err = os.Remove(gone.LocalPath)
	if err != nil {
		t.Fatal(err)
	}

	fake.resetCounts()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err == nil || !strings.Contains(err.Error(), "plan R2 asset sync: upload "+gone.S3Key+": hash") {
		t.Fatalf("err = %v", err)
	}

	after, ok := storedManifest(t, fake)
	if !ok || !maps.Equal(after.Objects, before.Objects) || fake.putCount() != 0 || fake.headCount() != 0 {
		t.Errorf("manifest %v -> %+v (stored %v); %d PUTs, %d HEADs", before, after, ok, fake.putCount(), fake.headCount())
	}
}

// TestR2SyncManifest_UndeletableManifestStopsTheUpload: if the manifest
// can't be removed first, no object changes, so it never lists stale
// contents.
func TestR2SyncManifest_UndeletableManifestStopsTheUpload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	immutable, mutable := manifestTestAssets(t, dir, 2, 2)

	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	mutable[0] = providerWriteAsset(t, dir, "p0.html", "changed")
	fake.denyDeletes = true
	fake.resetCounts()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err == nil || !strings.Contains(err.Error(), "remove the R2 sync manifest before uploading") {
		t.Fatalf("err = %v", err)
	}

	if body, _ := fake.get(providerTestBucket + "/p0.html"); fake.putCount() != 0 || string(body) != "page0" {
		t.Errorf("%d PUTs, p0.html = %q; nothing may change while the manifest stays", fake.putCount(), body)
	}
}

// TestR2SyncManifest_FailedManifestWriteIsNotFatal: the assets are in
// place, so a manifest PUT that fails only warns, and the next ship checks
// every object.
func TestR2SyncManifest_FailedManifestWriteIsNotFatal(t *testing.T) {
	t.Parallel()

	immutable, mutable := manifestTestAssets(t, t.TempDir(), 2, 2)

	fake, client := newProviderFakeR2(t)
	provider, logs := newProviderTestProvider(t, nil)
	provider.r2s3 = client
	fake.denyPut = manifestTestObject

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := fake.get(manifestTestObject); ok || !strings.Contains(logs.String(), "could not write the sync manifest") {
		t.Fatalf("stored %v; logs:\n%s", ok, logs)
	}

	fake.denyPut = ""
	fake.resetCounts()

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil || fake.headCount() != 4 {
		t.Fatalf("err=%v HEADs=%d; want every object checked", err, fake.headCount())
	}
}

// TestR2SyncManifest_FailedWriteAfterShrinkLeavesNoManifest: a build that
// only drops assets uploads nothing, but its manifest still changes. If
// writing it fails, the previous build's manifest must not survive: the
// manifest describes exactly the last synced build, never an earlier one.
func TestR2SyncManifest_FailedWriteAfterShrinkLeavesNoManifest(t *testing.T) {
	t.Parallel()

	immutable, mutable := manifestTestAssets(t, t.TempDir(), 3, 2)

	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil {
		t.Fatal(err)
	}

	fake.denyPut = manifestTestObject

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable[:1], mutable)
	if err != nil {
		t.Fatal(err)
	}

	if manifest, ok := storedManifest(t, fake); ok {
		t.Errorf("a manifest for the larger build survived: %d objects", len(manifest.Objects))
	}
}
