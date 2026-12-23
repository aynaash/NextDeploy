package cloudflare

import (
	"context"
	"crypto/md5" // #nosec G501 — asserting the S3 ETag scheme, not security.
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

const providerTestBucket = "assets-bucket"

var (
	errProviderTestClose      = errors.New("close failed")
	errProviderTestPrior      = errors.New("prior")
	errProviderTestR2Gate     = errors.New("api error 10042")
	errProviderTestR2Internal = errors.New("R2 500 InternalError")
)

// providerFailingCloser is an io.Closer whose Close always fails.
type providerFailingCloser struct{}

func (providerFailingCloser) Close() error { return errProviderTestClose }

// providerOKCloser is an io.Closer whose Close always succeeds.
type providerOKCloser struct{}

func (providerOKCloser) Close() error { return nil }

// providerWriteAsset writes body under dir/name and returns an S3Asset for it.
func providerWriteAsset(t *testing.T, dir, key, body string) packaging.S3Asset {
	t.Helper()

	path := filepath.Join(dir, filepath.FromSlash(key))

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	err = os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatalf("write asset: %v", err)
	}

	return packaging.S3Asset{LocalPath: path, S3Key: key, CacheControl: "", ContentType: "text/plain"}
}

func TestProviderJoinProviderCloseErr(t *testing.T) {
	clean := joinProviderCloseErr(nil, providerOKCloser{}, "f")
	if clean != nil {
		t.Fatalf("clean close: got %v", clean)
	}

	kept := joinProviderCloseErr(errProviderTestPrior, providerOKCloser{}, "f")
	if !errors.Is(kept, errProviderTestPrior) || kept.Error() != errProviderTestPrior.Error() {
		t.Fatalf("clean close must return the prior error unchanged, got %v", kept)
	}

	got := joinProviderCloseErr(errProviderTestPrior, providerFailingCloser{}, "f")
	if !errors.Is(got, errProviderTestPrior) || !errors.Is(got, errProviderTestClose) || !strings.Contains(got.Error(), "close f") {
		t.Fatalf("failed close: got %v", got)
	}
}

func TestProviderFileDigests(t *testing.T) {
	dir := t.TempDir()
	asset := providerWriteAsset(t, dir, "a.txt", "hello")

	md5Sum := md5.Sum([]byte("hello")) // #nosec G401 — asserting the ETag scheme.

	gotMD5, err := md5OfFile(asset.LocalPath)
	if err != nil || gotMD5 != hex.EncodeToString(md5Sum[:]) {
		t.Fatalf("md5OfFile = %q, %v", gotMD5, err)
	}

	gotSHA, err := sha256OfFile(asset.LocalPath)
	if err != nil || gotSHA != sha256.Sum256([]byte("hello")) {
		t.Fatalf("sha256OfFile = %x, %v", gotSHA, err)
	}

	missing := filepath.Join(dir, "missing")

	_, err = md5OfFile(missing)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("md5OfFile(missing) err = %v", err)
	}

	_, err = sha256OfFile(missing)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sha256OfFile(missing) err = %v", err)
	}

	_, err = md5OfFile(dir)
	if err == nil {
		t.Fatal("md5OfFile(directory) must fail on read")
	}

	_, err = sha256OfFile(dir)
	if err == nil {
		t.Fatal("sha256OfFile(directory) must fail on read")
	}
}

func TestProviderWriteAssetFingerprint_MissingFile(t *testing.T) {
	asset := packaging.S3Asset{
		LocalPath: filepath.Join(t.TempDir(), "gone"), S3Key: "gone", CacheControl: "", ContentType: "",
	}

	err := writeAssetFingerprint(sha256.New(), asset)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "hash ") {
		t.Fatalf("err = %v", err)
	}

	_, err = assetVersionForAssets([]packaging.S3Asset{asset})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("assetVersionForAssets err = %v", err)
	}
}

func TestProviderVersionMutableForRelease(t *testing.T) {
	dir := t.TempDir()
	mutable := []packaging.S3Asset{providerWriteAsset(t, dir, "index.html", "<h1>hi</h1>")}

	provider, _ := newProviderTestProvider(t, nil)

	t.Run("nil meta is unchanged", func(t *testing.T) {
		got, err := provider.versionMutableForRelease(mutable, nil)
		if err != nil || got[0].S3Key != "index.html" {
			t.Fatalf("got %+v, %v", got, err)
		}
	})

	t.Run("static export is unchanged", func(t *testing.T) {
		meta := new(nextcore.NextCorePayload)
		meta.OutputMode = nextcore.OutputModeExport

		got, err := provider.versionMutableForRelease(mutable, meta)
		if err != nil || got[0].S3Key != "index.html" || meta.AssetVersion != "" {
			t.Fatalf("got %+v, %v, version %q", got, err, meta.AssetVersion)
		}
	})

	t.Run("server build is versioned", func(t *testing.T) {
		meta := new(nextcore.NextCorePayload)
		meta.OutputMode = nextcore.OutputModeStandalone

		got, err := provider.versionMutableForRelease(mutable, meta)
		if err != nil {
			t.Fatal(err)
		}

		want := mutableAssetPrefix + meta.AssetVersion + "/index.html"
		if meta.AssetVersion == "" || got[0].S3Key != want {
			t.Fatalf("key = %q, want %q", got[0].S3Key, want)
		}
	})

	t.Run("unreadable asset fails", func(t *testing.T) {
		meta := new(nextcore.NextCorePayload)
		meta.OutputMode = nextcore.OutputModeStandalone
		gone := []packaging.S3Asset{{
			LocalPath: filepath.Join(dir, "gone"), S3Key: "gone", CacheControl: "", ContentType: "",
		}}

		_, err := provider.versionMutableForRelease(gone, meta)
		if err == nil || !strings.Contains(err.Error(), "fingerprint mutable assets") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProviderUploadBatchSkipsUnchangedAndReportsErrors(t *testing.T) {
	dir := t.TempDir()
	assets := []packaging.S3Asset{
		providerWriteAsset(t, dir, "a.txt", "aaa"),
		providerWriteAsset(t, dir, "b.txt", "bbb"),
	}
	assets[1].CacheControl = "public, max-age=60"

	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	uploaded, skipped, err := provider.uploadBatch(t.Context(), providerTestBucket, assets)
	if err != nil || uploaded != 2 || skipped != 0 {
		t.Fatalf("first batch = %d uploaded, %d skipped, %v", uploaded, skipped, err)
	}

	uploaded, skipped, err = provider.uploadBatch(t.Context(), providerTestBucket, assets)
	if err != nil || uploaded != 0 || skipped != 2 {
		t.Fatalf("second batch = %d uploaded, %d skipped, %v", uploaded, skipped, err)
	}

	body, ok := fake.get(providerTestBucket + "/b.txt")
	if !ok || string(body) != "bbb" {
		t.Fatalf("stored b.txt = %q, %v", body, ok)
	}

	missing := []packaging.S3Asset{{
		LocalPath: filepath.Join(dir, "missing"), S3Key: "missing", CacheControl: "", ContentType: "",
	}}

	_, _, err = provider.uploadBatch(t.Context(), providerTestBucket, missing)
	if err == nil || !strings.Contains(err.Error(), "upload missing") {
		t.Fatalf("missing asset err = %v", err)
	}
}

func TestProviderPutToR2Failure(t *testing.T) {
	dir := t.TempDir()
	asset := providerWriteAsset(t, dir, "a.txt", "aaa")

	fake, client := newProviderFakeR2(t)
	fake.failPuts = true

	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	didUpload, err := provider.uploadToR2IfChanged(t.Context(), providerTestBucket, asset)
	if err == nil || didUpload || !strings.Contains(err.Error(), "put object a.txt") {
		t.Fatalf("didUpload=%v err=%v", didUpload, err)
	}

	asset.LocalPath = filepath.Join(dir, "missing")

	err = provider.putToR2(t.Context(), providerTestBucket, asset)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file err = %v", err)
	}
}

func TestProviderUploadAssetPhases(t *testing.T) {
	dir := t.TempDir()
	immutable := []packaging.S3Asset{providerWriteAsset(t, dir, "_next/static/a.js", "js")}
	mutable := []packaging.S3Asset{providerWriteAsset(t, dir, "index.html", "html")}

	fake, client := newProviderFakeR2(t)
	provider, logs := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	// Two assets, then the sync manifest.
	err := provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil || fake.putCount() != 3 || !strings.Contains(logs.String(), "2 uploaded to") {
		t.Fatalf("err=%v puts=%d logs:\n%s", err, fake.putCount(), logs.String())
	}

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, mutable)
	if err != nil || !strings.Contains(logs.String(), "0 uploaded, 2 skipped") {
		t.Fatalf("err=%v logs:\n%s", err, logs.String())
	}

	fake.failPuts = true
	changed := []packaging.S3Asset{providerWriteAsset(t, dir, "_next/static/b.js", "new")}

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, changed, mutable)
	if err == nil || !strings.Contains(err.Error(), "upload immutable assets") {
		t.Fatalf("immutable failure err = %v", err)
	}

	changedMutable := []packaging.S3Asset{providerWriteAsset(t, dir, "about.html", "new")}

	err = provider.uploadAssetPhases(t.Context(), providerTestBucket, immutable, changedMutable)
	if err == nil || !strings.Contains(err.Error(), "upload mutable assets") {
		t.Fatalf("mutable failure err = %v", err)
	}
}

func TestProviderEnsureR2Client(t *testing.T) {
	t.Run("existing client is kept", func(t *testing.T) {
		_, client := newProviderFakeR2(t)
		provider, _ := newProviderTestProvider(t, nil)
		provider.r2s3 = client

		err := provider.ensureR2Client(t.Context(), providerTestBucket)
		if err != nil || provider.r2s3 != client {
			t.Fatalf("err=%v", err)
		}
	})

	t.Run("derived from api token", func(t *testing.T) {
		provider, logs := newProviderTestProvider(t, nil)
		provider.apiToken = "token-value"
		provider.apiTokenID = "token-id"

		err := provider.ensureR2Client(t.Context(), providerTestBucket)
		if err != nil || provider.r2s3 == nil || !strings.Contains(logs.String(), "zero-config") {
			t.Fatalf("err=%v client=%v logs:\n%s", err, provider.r2s3, logs.String())
		}
	})

	t.Run("no credentials", func(t *testing.T) {
		provider, _ := newProviderTestProvider(t, nil)

		err := provider.ensureR2Client(t.Context(), providerTestBucket)
		if !errors.Is(err, errCFR2NoCredentials) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("parent key mints temp creds", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, providerMintRoute(providerCFOK(map[string]any{
			"accessKeyId": "tmp-akid", "secretAccessKey": "tmp-secret", "sessionToken": "tmp-session",
		})))
		provider, logs := newProviderTestProvider(t, srv)
		provider.r2ParentKeyID = "parent-key-0123456789"

		err := provider.ensureR2Client(t.Context(), providerTestBucket)
		if err != nil || provider.r2s3 == nil {
			t.Fatalf("err=%v", err)
		}

		if !strings.Contains(logs.String(), "parent: parent-k…") || strings.Contains(logs.String(), "0123456789") {
			t.Fatalf("parent key must be logged truncated; logs:\n%s", logs.String())
		}
	})

	t.Run("parent key mint failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, nil)
		provider, _ := newProviderTestProvider(t, srv)
		provider.r2ParentKeyID = "pk"

		err := provider.ensureR2Client(t.Context(), providerTestBucket)
		if err == nil || !strings.Contains(err.Error(), "R2 temp credential minting failed") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestProviderEnsureR2BucketExists(t *testing.T) {
	bucketPath := "GET /accounts/" + providerTestAccountID + "/r2/buckets/" + providerTestBucket
	createPath := "POST /accounts/" + providerTestAccountID + "/r2/buckets"

	tests := []struct {
		name       string
		getReply   providerFakeReply
		newReply   providerFakeReply
		wantCreate bool
		wantErr    error
		wantMsg    string
	}{
		{
			name: "exists", getReply: providerCFOK(map[string]any{"name": providerTestBucket}),
			newReply: providerFakeReply{status: 0, body: nil}, wantCreate: false, wantErr: nil, wantMsg: "",
		},
		{
			name:       "missing is created",
			getReply:   providerCFError(http.StatusNotFound, 10006, "not found"),
			newReply:   providerCFOK(map[string]any{"name": providerTestBucket}),
			wantCreate: true,
			wantErr:    nil,
			wantMsg:    "",
		},
		{
			name:       "create failure is wrapped",
			getReply:   providerCFError(http.StatusNotFound, 10006, "not found"),
			newReply:   providerCFError(http.StatusForbidden, 10000, "denied"),
			wantCreate: true,
			wantErr:    nil,
			wantMsg:    "create bucket " + providerTestBucket,
		},
		{
			name:       "create hits R2 enablement gate",
			getReply:   providerCFError(http.StatusNotFound, 10006, "not found"),
			newReply:   providerCFError(http.StatusForbidden, 10042, "Please enable R2"),
			wantCreate: true,
			wantErr:    errCFR2NotEnabled,
			wantMsg:    "",
		},
		{
			name:       "get hits R2 enablement gate",
			getReply:   providerCFError(http.StatusForbidden, 10042, "Please enable R2"),
			newReply:   providerFakeReply{status: 0, body: nil},
			wantCreate: false,
			wantErr:    errCFR2NotEnabled,
			wantMsg:    "",
		},
		{
			name:       "other get error",
			getReply:   providerCFError(http.StatusInternalServerError, 10001, "boom"),
			newReply:   providerFakeReply{status: 0, body: nil},
			wantCreate: false,
			wantErr:    nil,
			wantMsg:    "get bucket",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
				bucketPath: providerStatic(testCase.getReply),
				createPath: providerStatic(testCase.newReply),
			})
			provider, _ := newProviderTestProvider(t, srv)

			err := provider.ensureR2BucketExists(t.Context(), providerTestBucket)

			if fake.called(createPath) != testCase.wantCreate {
				t.Fatalf("create called = %v, want %v", fake.called(createPath), testCase.wantCreate)
			}

			switch {
			case testCase.wantErr != nil:
				if !errors.Is(err, testCase.wantErr) {
					t.Fatalf("err = %v, want %v", err, testCase.wantErr)
				}
			case testCase.wantMsg != "":
				if err == nil || !strings.Contains(err.Error(), testCase.wantMsg) {
					t.Fatalf("err = %v, want %q", err, testCase.wantMsg)
				}
			default:
				if err != nil {
					t.Fatalf("err = %v", err)
				}
			}
		})
	}
}

func TestProviderR2NotEnabledError(t *testing.T) {
	err := r2NotEnabledError("acct-9")
	if !errors.Is(err, errCFR2NotEnabled) {
		t.Fatalf("err = %v", err)
	}

	msg := err.Error()
	if !strings.HasPrefix(msg, "R2 is not enabled on your Cloudflare account yet.\n\n") ||
		!strings.HasSuffix(msg, "https://dash.cloudflare.com/acct-9/r2/overview") {
		t.Fatalf("message = %q", msg)
	}

	if !isR2NotEnabled(errProviderTestR2Gate) || isR2NotEnabled(nil) {
		t.Fatal("isR2NotEnabled must match code 10042 only")
	}
}

func TestProviderNextR2ReleaseIndex(t *testing.T) {
	tests := []struct {
		name      string
		versions  []string
		current   string
		retain    int
		wantKeep  []string
		wantPrune []string
	}{
		{name: "empty index", versions: nil, current: "v3", retain: 2, wantKeep: []string{"v3"}, wantPrune: nil},
		{
			name: "current moves to front without duplicates", versions: []string{"v2", "v3", "", "v1"},
			current: "v3", retain: 5, wantKeep: []string{"v3", "v2", "v1"}, wantPrune: nil,
		},
		{
			name: "overflow is pruned", versions: []string{"v3", "v2", "v1"},
			current: "v4", retain: 2, wantKeep: []string{"v4", "v3"}, wantPrune: []string{"v2", "v1"},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			keep, prune := nextR2ReleaseIndex(testCase.versions, testCase.current, testCase.retain)
			if !slices.Equal(keep, testCase.wantKeep) || !slices.Equal(prune, testCase.wantPrune) {
				t.Fatalf("keep=%v prune=%v, want keep=%v prune=%v", keep, prune, testCase.wantKeep, testCase.wantPrune)
			}
		})
	}
}

func TestProviderPruneOldR2Releases(t *testing.T) {
	fake, client := newProviderFakeR2(t)
	provider, logs := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	index, err := json.Marshal([]string{"v2", "v1"})
	if err != nil {
		t.Fatal(err)
	}

	fake.put(providerTestBucket+"/"+r2ReleasesIndexKey, index)
	fake.put(providerTestBucket+"/"+mutableAssetPrefix+"v1/index.html", []byte("old"))
	fake.put(providerTestBucket+"/"+r2CacheReleasePrefix+"v1/page", []byte("old cache"))
	fake.put(providerTestBucket+"/"+mutableAssetPrefix+"v2/index.html", []byte("kept"))

	provider.pruneOldR2Releases(t.Context(), providerTestBucket, "v3", 2)

	keys := fake.keys()
	for _, gone := range []string{"v1/index.html", "v1/page"} {
		for _, key := range keys {
			if strings.HasSuffix(key, gone) {
				t.Fatalf("%s must be pruned; keys=%v", gone, keys)
			}
		}
	}

	if !slices.Contains(keys, providerTestBucket+"/"+mutableAssetPrefix+"v2/index.html") {
		t.Fatalf("v2 must be retained; keys=%v", keys)
	}

	stored, _ := fake.get(providerTestBucket + "/" + r2ReleasesIndexKey)
	if string(stored) != `["v3","v2"]` {
		t.Fatalf("index = %s", stored)
	}

	if !strings.Contains(logs.String(), "pruned 1 old release") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

func TestProviderPruneOldR2Releases_GuardsAndCorruptIndex(t *testing.T) {
	provider, _ := newProviderTestProvider(t, nil)
	provider.pruneOldR2Releases(t.Context(), providerTestBucket, "v1", 2) // nil client: no-op, no panic.

	fake, client := newProviderFakeR2(t)
	provider.r2s3 = client

	provider.pruneOldR2Releases(t.Context(), "", "v1", 2)
	provider.pruneOldR2Releases(t.Context(), providerTestBucket, "", 2)
	provider.pruneOldR2Releases(t.Context(), providerTestBucket, "v1", 0)

	if len(fake.keys()) != 0 {
		t.Fatalf("guards must not write; keys=%v", fake.keys())
	}

	fake.put(providerTestBucket+"/"+r2ReleasesIndexKey, []byte("{not json"))
	provider.pruneOldR2Releases(t.Context(), providerTestBucket, "v9", 2)

	stored, _ := fake.get(providerTestBucket + "/" + r2ReleasesIndexKey)
	if string(stored) != `["v9"]` {
		t.Fatalf("corrupt index must be rebuilt, got %s", stored)
	}
}

func TestProviderWriteR2ReleaseIndex_PutFailureIsLogged(t *testing.T) {
	fake, client := newProviderFakeR2(t)
	fake.failPuts = true

	provider, logs := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	provider.writeR2ReleaseIndex(t.Context(), providerTestBucket, []string{"v1"})

	if !strings.Contains(logs.String(), "could not update release index") {
		t.Fatalf("logs:\n%s", logs.String())
	}
}

func TestProviderCommitPendingReleasePrunes(t *testing.T) {
	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client
	provider.pendingRelease = &pendingR2Release{bucket: providerTestBucket, version: "v1"}

	provider.commitPendingRelease(t.Context())

	if provider.pendingRelease != nil {
		t.Fatal("pending release must be consumed")
	}

	stored, ok := fake.get(providerTestBucket + "/" + r2ReleasesIndexKey)
	if !ok || string(stored) != `["v1"]` {
		t.Fatalf("index = %s, %v", stored, ok)
	}
}

// Canaries leave the stable version on an older release, so they must not
// push it out of the retention window; the next full ship prunes.
func TestProviderCommitPendingRelease_CanaryPrunesNothing(t *testing.T) {
	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	stable := providerTestBucket + "/" + mutableAssetPrefix + "stable/index.html"
	fake.put(stable, []byte("live"))
	fake.put(providerTestBucket+"/"+r2ReleasesIndexKey, []byte(`["stable"]`))

	ship := func(version string, canaryPercent int) bool {
		provider.canaryPercent = canaryPercent
		provider.pendingRelease = &pendingR2Release{bucket: providerTestBucket, version: version}
		provider.commitPendingRelease(t.Context())

		return slices.Contains(fake.keys(), stable)
	}

	for _, version := range []string{"c1", "c2", "c3", "c4", "c5", "c6"} {
		if !ship(version, 10) {
			t.Fatalf("canary %s pruned the stable release", version)
		}
	}

	if ship("full", 0) {
		t.Fatal("a full ship must prune the backlog")
	}
}

// providerEnvBucketKey is the fake-CF route key for the env asset bucket.
func providerEnvBucketKey(t *testing.T, cfg *config.NextDeployConfig) string {
	t.Helper()

	probe, _ := newProviderTestProvider(t, nil)

	return "GET /accounts/" + providerTestAccountID + "/r2/buckets/" + probe.getBucketName(cfg)
}

func TestProviderDeployStatic_R2TwoPhase(t *testing.T) {
	dir := t.TempDir()
	pkg := new(packaging.PackageResult)
	pkg.S3Assets = []packaging.S3Asset{
		providerWriteAsset(t, dir, "_next/static/chunk.js", "chunk"),
		providerWriteAsset(t, dir, "index.html", "<h1>v1</h1>"),
	}

	cfg := newProviderTestConfig("")
	_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerEnvBucketKey(t, cfg): providerStatic(providerCFOK(map[string]any{"name": "b"})),
	})
	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, srv)
	provider.r2s3 = client
	bucket := provider.getBucketName(cfg)

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeStandalone

	err := provider.DeployStatic(t.Context(), pkg, cfg, meta)
	if err != nil {
		t.Fatalf("DeployStatic: %v", err)
	}

	if meta.AssetVersion == "" || provider.pendingRelease == nil || provider.pendingRelease.version != meta.AssetVersion {
		t.Fatalf("pending release = %+v, version %q", provider.pendingRelease, meta.AssetVersion)
	}

	if _, ok := fake.get(bucket + "/_next/static/chunk.js"); !ok {
		t.Fatalf("immutable chunk must keep its key; keys=%v", fake.keys())
	}

	if _, ok := fake.get(bucket + "/" + mutableAssetPrefix + meta.AssetVersion + "/index.html"); !ok {
		t.Fatalf("mutable asset must be versioned; keys=%v", fake.keys())
	}
}

func TestProviderDeployStatic_Failures(t *testing.T) {
	cfg := newProviderTestConfig("")
	pkg := new(packaging.PackageResult)

	t.Run("bucket ensure failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerEnvBucketKey(t, cfg): providerStatic(providerCFError(http.StatusInternalServerError, 1, "boom")),
		})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.DeployStatic(t.Context(), pkg, cfg, nil)
		if err == nil || !strings.Contains(err.Error(), "failed to ensure R2 bucket") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("no R2 credentials", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerEnvBucketKey(t, cfg): providerStatic(providerCFOK(map[string]any{"name": "b"})),
		})
		provider, _ := newProviderTestProvider(t, srv)

		err := provider.DeployStatic(t.Context(), pkg, cfg, nil)
		if !errors.Is(err, errCFR2NoCredentials) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("mutable fingerprint failure", func(t *testing.T) {
		_, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
			providerEnvBucketKey(t, cfg): providerStatic(providerCFOK(map[string]any{"name": "b"})),
		})
		_, client := newProviderFakeR2(t)
		provider, _ := newProviderTestProvider(t, srv)
		provider.r2s3 = client

		broken := new(packaging.PackageResult)
		broken.S3Assets = []packaging.S3Asset{{
			LocalPath: filepath.Join(t.TempDir(), "gone.html"), S3Key: "gone.html", CacheControl: "", ContentType: "",
		}}
		meta := new(nextcore.NextCorePayload)
		meta.OutputMode = nextcore.OutputModeStandalone

		err := provider.DeployStatic(t.Context(), broken, cfg, meta)
		if err == nil || provider.pendingRelease != nil {
			t.Fatalf("err = %v, pending = %+v", err, provider.pendingRelease)
		}
	})
}

func TestProviderDeployStatic_WorkersAssets(t *testing.T) {
	cfg := newProviderTestConfig("")
	cfBlock := newProviderTestCloudflareConfig(cfg)
	cfBlock.StaticAssets = new(config.CFStaticAssets)
	cfBlock.StaticAssets.Mode = "workers_assets"

	dir := t.TempDir()
	pkg := new(packaging.PackageResult)
	pkg.S3Assets = []packaging.S3Asset{providerWriteAsset(t, dir, "_next/static/a.js", "js")}

	probe, _ := newProviderTestProvider(t, nil)
	sessionKey := "POST /accounts/" + providerTestAccountID + "/workers/scripts/" +
		probe.getWorkerName(cfg) + "/assets-upload-session"
	bucketRoute := providerStatic(providerCFOK(map[string]any{"name": "b"}))

	fake, srv := newProviderFakeCF(t, map[string]providerFakeRoute{
		providerEnvBucketKey(t, cfg): bucketRoute,
		sessionKey:                   providerStatic(providerCFOK(map[string]any{"jwt": "completion-jwt", "buckets": []any{}})),
	})
	_, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, srv)
	provider.r2s3 = client

	err := provider.DeployStatic(t.Context(), pkg, cfg, nil)
	if err != nil {
		t.Fatalf("DeployStatic: %v", err)
	}

	if provider.assetsCompletionJWT != "completion-jwt" || !fake.called(sessionKey) {
		t.Fatalf("jwt = %q", provider.assetsCompletionJWT)
	}

	failing, failSrv := newProviderFakeCF(t, map[string]providerFakeRoute{providerEnvBucketKey(t, cfg): bucketRoute})
	provider, _ = newProviderTestProvider(t, failSrv)
	provider.r2s3 = client

	err = provider.DeployStatic(t.Context(), pkg, cfg, nil)
	if err == nil || !strings.Contains(err.Error(), "workers static assets upload failed") || !failing.called(sessionKey) {
		t.Fatalf("err = %v", err)
	}
}

func TestProviderDeleteR2Prefix(t *testing.T) {
	fake, client := newProviderFakeR2(t)
	provider, _ := newProviderTestProvider(t, nil)
	provider.r2s3 = client

	fake.put(providerTestBucket+"/keep/a", []byte("a"))
	fake.put(providerTestBucket+"/drop/a", []byte("a"))
	fake.put(providerTestBucket+"/drop/b", []byte("b"))

	provider.deleteR2Prefix(t.Context(), providerTestBucket, "drop/")
	provider.deleteR2Prefix(t.Context(), providerTestBucket, "nothing/")

	if got := fake.keys(); !slices.Equal(got, []string{providerTestBucket + "/keep/a"}) {
		t.Fatalf("keys = %v", got)
	}
}

func TestUploadAssetsWith_FailsFastOnError(t *testing.T) {
	assets := make([]packaging.S3Asset, 64)
	for i := range assets {
		assets[i] = packaging.S3Asset{
			LocalPath: "", S3Key: fmt.Sprintf("asset-%02d.js", i), CacheControl: "", ContentType: "",
		}
	}

	var attempts atomic.Int64

	_, _, err := uploadAssetsWith(t.Context(), providerTestBucket, assets, func(
		ctx context.Context, _ string, _ packaging.S3Asset,
	) (bool, error) {
		if attempts.Add(1) == 1 {
			return false, errProviderTestR2Internal
		}

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(2 * time.Second):
			return true, nil
		}
	})

	if !errors.Is(err, errProviderTestR2Internal) {
		t.Fatalf("err = %v, want %v", err, errProviderTestR2Internal)
	}

	if got := attempts.Load(); got >= int64(len(assets)) {
		t.Fatalf("uploadAssetsWith did not fail fast: ran %d of %d assets", got, len(assets))
	}
}

func TestUploadAssetsWith_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assets := []packaging.S3Asset{{LocalPath: "", S3Key: "a.js", CacheControl: "", ContentType: ""}}

	var called atomic.Int64

	_, _, err := uploadAssetsWith(ctx, providerTestBucket, assets, func(
		_ context.Context, _ string, _ packaging.S3Asset,
	) (bool, error) {
		called.Add(1)

		return true, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	if called.Load() != 0 {
		t.Fatalf("expected 0 syncAsset calls on canceled context, got %d", called.Load())
	}

	var uploaded, skipped atomic.Int64

	err = syncOneAsset(ctx, providerTestBucket, assets[0], func(
		_ context.Context, _ string, _ packaging.S3Asset,
	) (bool, error) {
		return true, nil
	}, &uploaded, &skipped)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("syncOneAsset err = %v, want context.Canceled", err)
	}
}
