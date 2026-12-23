package cloudflare

import (
	"bytes"
	"context"
	"crypto/md5" // #nosec G501 — R2 ETag is content MD5; not used for security
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/r2"
	"golang.org/x/sync/errgroup"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/cloudflare/adapter"
	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

const (
	r2ReleasesRetained = 5

	mutableAssetPrefix = "_nextdeploy/releases/"

	// immutableKeyPrefix marks content-hashed assets that are safe to upload before
	// any mutable HTML/RSC (see the two-phase upload in DeployStatic): new hashes
	// never collide with old ones and old ones are never deleted. The packager
	// emits these under _next/static/ with a "…, immutable" Cache-Control; the key
	// prefix is the authoritative signal — packaging.S3Asset has no Immutable field.
	immutableKeyPrefix = "_next/static/"

	r2ReleasesIndexKey = "_nextdeploy/releases/index.json"

	// r2CacheReleasePrefix holds per-build ISR cache objects pruned with releases.
	r2CacheReleasePrefix = "_nextdeploy/cache/"

	// cfR2UploadConcurrency bounds parallel R2 object uploads.
	cfR2UploadConcurrency = 8

	// r2ParentKeyLogPrefixLen is how much of the parent key id is logged.
	r2ParentKeyLogPrefixLen = 8

	// assetVersionLogPrefixLen is how much of an asset version hash is logged.
	assetVersionLogPrefixLen = 12
)

var (
	errCFR2NoCredentials = errors.New("R2 access needs credentials. The CLOUDFLARE_API_TOKEN you\n" +
		"provided didn't expose a token id — that's unexpected. Check that\n" +
		"the token has 'Workers R2 Storage: Edit' scope. As a fallback you\n" +
		"can export an explicit pair (R2_ACCESS_KEY_ID + R2_SECRET_ACCESS_KEY)\n" +
		"or just R2_PARENT_ACCESS_KEY_ID — see\n" +
		"https://dash.cloudflare.com/?to=/:account/r2/api-tokens",
	)
	errCFR2NotEnabled    = errors.New("R2 is not enabled on your Cloudflare account yet")
	errCFR2DeleteObjects = errors.New("R2 did not delete")
)

// pendingR2Release is an asset version uploaded by DeployStatic whose release
// bookkeeping (index.json + pruning) waits for a successful DeployCompute.
type pendingR2Release struct {
	bucket  string
	version string
}

// deployStaticToR2 uploads every packaged asset to the app's R2 bucket:
// immutable chunks first, then the release-versioned mutable assets.
func (p *CloudflareProvider) deployStaticToR2(
	ctx context.Context,
	pkg *packaging.PackageResult,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
) error {
	bucketName := p.getBucketName(cfg)

	err := p.ensureR2BucketExists(ctx, bucketName)
	if err != nil {
		return fmt.Errorf("failed to ensure R2 bucket: %w", err)
	}

	err = p.ensureR2Client(ctx, bucketName)
	if err != nil {
		return err
	}

	p.log.Info("Uploading %d static assets to R2 bucket %s...", len(pkg.S3Assets), bucketName)

	// Two-phase upload (D1): immutable content-hashed chunks first, so that by
	// the time any mutable HTML referencing them becomes visible in R2, every
	// chunk it points at already exists. uploadBatch waits internally, so
	// its return is a hard barrier between the phases. A failure in the
	// immutable phase aborts before any mutable key is touched.
	immutable, mutable := partitionAssets(workerAssets(pkg.S3Assets))

	mutable, err = p.versionMutableForRelease(mutable, meta)
	if err != nil {
		return err
	}

	err = p.uploadAssetPhases(ctx, bucketName, immutable, mutable)
	if err != nil {
		return err
	}

	// Don't record or prune releases yet: the Worker that references this
	// asset version isn't live until DeployCompute succeeds. Pruning here let
	// failed compute deploys use up retention slots until the live Worker's
	// own assets were deleted.
	if meta != nil && meta.AssetVersion != "" {
		p.pendingRelease = &pendingR2Release{bucket: bucketName, version: meta.AssetVersion}
	}

	return nil
}

// deployStaticViaWorkersAssets uploads, after DeployStatic has put the full
// asset set on R2, the subset Cloudflare may serve ahead of the Worker to
// Workers Static Assets (see edgeAssetPolicy). Workers Static Assets answers
// a matching path before the Worker, its guard, middleware or Next run, so
// nothing a request could need any of those for is ever uploaded there.
func (p *CloudflareProvider) deployStaticViaWorkersAssets(
	ctx context.Context,
	pkg *packaging.PackageResult,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
) error {
	if meta != nil && meta.OutputMode == nextcore.OutputModeExport {
		p.log.Info("Static export: no Worker to attach Workers Static Assets to; serving from R2 only.")

		return nil
	}

	guardPublic, guarded, err := adapter.GuardPublicPaths(cfg)
	if err != nil {
		return fmt.Errorf("workers static assets: %w", err)
	}

	policy := newEdgeAssetPolicy(meta, guardPublic, guarded)
	assets := policy.edgeAssets(workerAssets(pkg.S3Assets))

	if len(assets) == 0 {
		p.log.Info("Workers Static Assets: nothing is safe to serve ahead of the Worker; serving from R2 only.")

		return nil
	}

	workerName := p.getWorkerName(cfg)
	p.log.Info("Uploading %d of %d static assets via Workers Static Assets for %s "+
		"(_next/static and unguarded public files; pages stay behind the Worker)...",
		len(assets), len(pkg.S3Assets), workerName)

	jwt, err := p.uploadWorkersStaticAssets(ctx, workerName, assets)
	if err != nil {
		return fmt.Errorf("workers static assets upload failed: %w", err)
	}

	p.assetsCompletionJWT = jwt
	p.assetsBasePath = policy.basePath

	return nil
}

// versionMutableForRelease fingerprints the mutable assets of a non-export
// build, records the version on meta and moves them under the release prefix.
// Static exports and empty sets are returned unchanged.
func (p *CloudflareProvider) versionMutableForRelease(
	mutable []packaging.S3Asset,
	meta *nextcore.NextCorePayload,
) ([]packaging.S3Asset, error) {
	if meta == nil || meta.OutputMode == nextcore.OutputModeExport || len(mutable) == 0 {
		return mutable, nil
	}

	version, err := assetVersionForAssets(mutable)
	if err != nil {
		return nil, fmt.Errorf("fingerprint mutable assets: %w", err)
	}

	meta.AssetVersion = version
	versioned := versionMutableAssets(mutable, version)
	p.log.Info("Versioning %d mutable R2 assets for build %s", len(versioned), version[:assetVersionLogPrefixLen])

	return versioned, nil
}

// uploadAssetPhases uploads immutable chunks, then mutable assets, and logs a
// combined summary. The first batch fully completes before the second starts.
// With a usable sync manifest (provider_r2_manifest.go) only new or changed
// keys are sent; without one every object is HEAD-checked. A manifest that
// will change is removed before the first upload and rewritten only after
// both phases succeed, so a failed ship never leaves one that overstates R2
// or describes an earlier build.
func (p *CloudflareProvider) uploadAssetPhases(
	ctx context.Context,
	bucketName string,
	immutable, mutable []packaging.S3Asset,
) error {
	plan, err := p.beginR2Sync(ctx, bucketName, slices.Concat(immutable, mutable))
	if err != nil {
		return err
	}

	syncAsset := p.syncAssetWith(plan)

	upImm, skImm, err := uploadAssetsWith(ctx, bucketName, immutable, syncAsset)
	if err != nil {
		return fmt.Errorf("upload immutable assets: %w", err)
	}

	upMut, skMut, err := uploadAssetsWith(ctx, bucketName, mutable, syncAsset)
	if err != nil {
		return fmt.Errorf("upload mutable assets: %w", err)
	}

	if plan.rewritesManifest() {
		p.writeR2SyncManifest(ctx, bucketName, plan.next(time.Now()))
	}

	p.logR2SyncSummary(bucketName, plan, upImm+upMut, skImm+skMut)

	return nil
}

// beginR2Sync plans the sync and, when the manifest will be rewritten,
// removes it first: a failed upload or a failed manifest write then leaves
// none, never the previous build's.
func (p *CloudflareProvider) beginR2Sync(
	ctx context.Context, bucketName string, assets []packaging.S3Asset,
) (*r2SyncPlan, error) {
	plan, err := p.planR2Sync(ctx, bucketName, assets, time.Now())
	if err != nil {
		return nil, fmt.Errorf("plan R2 asset sync: %w", err)
	}

	if plan.full() {
		p.log.Info("R2 asset sync: checking every object (%s)", plan.fullReason)
	}

	if plan.rewritesManifest() {
		err = p.invalidateR2SyncManifest(ctx, bucketName)
		if err != nil {
			return nil, err
		}
	}

	return plan, nil
}

// logR2SyncSummary logs how many assets one sync uploaded and skipped.
func (p *CloudflareProvider) logR2SyncSummary(bucketName string, plan *r2SyncPlan, uploaded, skipped int64) {
	switch {
	case skipped > 0 && plan.full():
		p.log.Info("R2 asset sync: %d uploaded, %d skipped (content unchanged)", uploaded, skipped)
	case skipped > 0:
		p.log.Info("R2 asset sync: %d uploaded, %d skipped (unchanged since the last deploy's sync manifest)",
			uploaded, skipped)
	default:
		p.log.Info("R2 asset sync: %d uploaded to %s", uploaded, bucketName)
	}
}

// commitPendingRelease records the now-live asset version and prunes releases
// beyond the retention window. Called once the new Worker is serving.
//
// A canary prunes nothing: the version it is tested against keeps serving
// from an older release, which repeated canaries would push out of the
// window. The next full ship, which takes all traffic, prunes the backlog.
func (p *CloudflareProvider) commitPendingRelease(ctx context.Context) {
	rel := p.pendingRelease
	p.pendingRelease = nil

	if rel == nil {
		return
	}

	retain := r2ReleasesRetained
	if p.canaryPercent > 0 && p.canaryPercent < canaryPercentCeiling {
		retain = math.MaxInt
	}

	p.pruneOldR2Releases(ctx, rel.bucket, rel.version, retain)
}

func versionMutableAssets(assets []packaging.S3Asset, version string) []packaging.S3Asset {
	versioned := make([]packaging.S3Asset, len(assets))
	for i, asset := range assets {
		asset.S3Key = mutableAssetPrefix + version + "/" + strings.TrimLeft(asset.S3Key, "/")
		versioned[i] = asset
	}

	return versioned
}

func assetVersionForAssets(assets []packaging.S3Asset) (string, error) {
	ordered := append([]packaging.S3Asset(nil), assets...)
	slices.SortFunc(ordered, func(a, b packaging.S3Asset) int {
		return strings.Compare(a.S3Key, b.S3Key)
	})

	hash := sha256.New()
	for _, asset := range ordered {
		err := writeAssetFingerprint(hash, asset)
		if err != nil {
			return "", err
		}
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

// writeAssetFingerprint writes one asset's length-prefixed key and content
// digest into the running asset-version hash.
func writeAssetFingerprint(hash io.Writer, asset packaging.S3Asset) error {
	_, err := fmt.Fprintf(hash, "%d:", len(asset.S3Key))
	if err != nil {
		return fmt.Errorf("hash key length for %s: %w", asset.S3Key, err)
	}

	_, err = io.WriteString(hash, asset.S3Key)
	if err != nil {
		return fmt.Errorf("hash key %s: %w", asset.S3Key, err)
	}

	contentSum, err := sha256OfFile(asset.LocalPath)
	if err != nil {
		return fmt.Errorf("hash %s: %w", asset.LocalPath, err)
	}

	_, err = hash.Write(contentSum[:])
	if err != nil {
		return fmt.Errorf("hash content digest for %s: %w", asset.S3Key, err)
	}

	return nil
}

// isrTagMapKey is the packager's ISR tag map (tag -> paths). The AWS
// revalidator reads it from S3; a Worker reads tags from its bundled
// manifest.json and never from R2.
const isrTagMapKey = "isr-tag-map.json"

// workerAssets drops the packaged assets a Cloudflare deploy must not upload:
// the ISR tag map, which nothing on Cloudflare reads and which, uploaded,
// sat at a public path (/isr-tag-map.json) listing every tagged route.
func workerAssets(assets []packaging.S3Asset) []packaging.S3Asset {
	out := make([]packaging.S3Asset, 0, len(assets))
	for _, asset := range assets {
		if strings.TrimLeft(asset.S3Key, "/") == isrTagMapKey {
			continue
		}

		out = append(out, asset)
	}

	return out
}

// partitionAssets splits the packaged asset set into immutable content-hashed
// chunks (uploaded first) and mutable stable-key assets (prerendered HTML/RSC +
// public/, uploaded second, after the chunks they reference exist in R2).
func partitionAssets(assets []packaging.S3Asset) (immutable, mutable []packaging.S3Asset) {
	for _, a := range assets {
		if strings.HasPrefix(a.S3Key, immutableKeyPrefix) {
			immutable = append(immutable, a)
		} else {
			mutable = append(mutable, a)
		}
	}

	return immutable, mutable
}

// r2AssetSync syncs one asset and reports whether it was uploaded.
type r2AssetSync func(ctx context.Context, bucket string, asset packaging.S3Asset) (bool, error)

// uploadBatch uploads assets to R2 with bounded concurrency, HEAD-skipping
// objects whose content is unchanged.
func (p *CloudflareProvider) uploadBatch(
	ctx context.Context,
	bucket string,
	assets []packaging.S3Asset,
) (uploaded, skipped int64, err error) {
	return uploadAssetsWith(ctx, bucket, assets, p.uploadToR2IfChanged)
}

// uploadAssetsWith runs syncAsset over assets with bounded concurrency.
// Returns per-batch counts so the two-phase caller can log a combined
// summary. Wait() makes the return a hard barrier. On the first upload
// error, errgroup cancels batchCtx so in-flight retries and queued assets
// fail fast instead of hanging through every remaining object.
func uploadAssetsWith(
	ctx context.Context,
	bucket string,
	assets []packaging.S3Asset,
	syncAsset r2AssetSync,
) (uploaded, skipped int64, err error) {
	group, batchCtx := errgroup.WithContext(ctx)
	group.SetLimit(cfR2UploadConcurrency)

	var uploadedCount, skippedCount atomic.Int64

	for _, asset := range assets {
		if batchCtx.Err() != nil {
			break
		}

		group.Go(func() error {
			return syncOneAsset(batchCtx, bucket, asset, syncAsset, &uploadedCount, &skippedCount)
		})
	}

	err = group.Wait()
	if err != nil {
		return uploadedCount.Load(), skippedCount.Load(), err
	}

	return uploadedCount.Load(), skippedCount.Load(), ctx.Err()
}

// syncOneAsset runs syncAsset for a single object unless ctx is already done,
// updating the batch's uploaded/skipped counters.
func syncOneAsset(
	ctx context.Context,
	bucket string,
	asset packaging.S3Asset,
	syncAsset r2AssetSync,
	uploadedCount, skippedCount *atomic.Int64,
) error {
	ctxErr := ctx.Err()
	if ctxErr != nil {
		return fmt.Errorf("upload %s: %w", asset.S3Key, ctxErr)
	}

	didUpload, uploadErr := syncAsset(ctx, bucket, asset)
	if uploadErr != nil {
		return fmt.Errorf("upload %s: %w", asset.S3Key, uploadErr)
	}

	if didUpload {
		uploadedCount.Add(1)
	} else {
		skippedCount.Add(1)
	}

	return nil
}

// ensureR2Client lazily initializes the S3-compatible R2 client (p.r2s3) used
// for object uploads and teardown sweeps. Credential tiers: an explicit
// parent-key opt-in (R2_PARENT_ACCESS_KEY_ID) mints short-lived creds, otherwise
// creds are derived from the API token. No-op when already initialized.
func (p *CloudflareProvider) ensureR2Client(ctx context.Context, bucketName string) error {
	if p.r2s3 != nil {
		return nil
	}

	if p.r2ParentKeyID != "" {
		// Explicit opt-in wins: the user set R2_PARENT_ACCESS_KEY_ID because
		// their API token lacks R2 scope.
		p.log.Info("Minting short-lived R2 creds for bucket %s (parent: %s…)",
			bucketName, p.r2ParentKeyID[:min(r2ParentKeyLogPrefixLen, len(p.r2ParentKeyID))])

		creds, err := p.mintR2TempCreds(ctx, bucketName)
		if err != nil {
			return fmt.Errorf("R2 temp credential minting failed: %w", err)
		}

		p.r2s3 = p.guardR2(newR2S3Client(p.accountID, creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken))
	} else {
		// Tier 2: derive R2 creds from the API token. Default zero-config path.
		akid, secret, ok := deriveR2CredsFromAPIToken(p.apiTokenID, p.apiToken)
		if ok {
			sensitive.Register(secret)
			p.log.Info("Using R2 credentials derived from API token (zero-config path)")
			p.r2s3 = p.guardR2(newR2S3Client(p.accountID, akid, secret, ""))
		}
	}

	if p.r2s3 == nil {
		return errCFR2NoCredentials
	}

	return nil
}

// uploadToR2IfChanged HEADs the object first and skips the PUT when the
// remote ETag (R2 sets it to MD5 of the object body for non-multipart
// uploads) matches the local file's MD5. Returns (didUpload, err) so the
// caller can count uploaded vs. skipped.
//
// HeadObject costs one round trip but no body transfer; PUT pays the full
// transfer cost. For large asset sets that change rarely (the common case
// for /_next/static and /public), this turns N PUTs of N MB into N HEADs
// of zero bytes — the dominant savings on a redeploy.
func (p *CloudflareProvider) uploadToR2IfChanged(
	ctx context.Context,
	bucket string,
	asset packaging.S3Asset,
) (bool, error) {
	localETag, err := md5OfFile(asset.LocalPath)
	if err != nil {
		return false, fmt.Errorf("hash %s: %w", asset.LocalPath, err)
	}

	remoteETag, ok := p.headR2ETag(ctx, bucket, asset.S3Key)
	if ok && remoteETag == localETag {
		return false, nil
	}

	err = p.putToR2(ctx, bucket, asset)
	if err != nil {
		return false, err
	}

	return true, nil
}

// headR2ETag returns the remote ETag (with the surrounding quotes that S3
// returns trimmed off). Returns (_, false) on any error — including 404,
// permission errors, network errors — so callers fall through to PUT.
// Skipping a PUT we *should* have done just costs an extra round trip
// next time; doing one we shouldn't have wastes bandwidth. We err toward
// uploading.
func (p *CloudflareProvider) headR2ETag(ctx context.Context, bucket, key string) (string, bool) {
	out, err := p.r2s3.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: awsv2.String(bucket),
		Key:    awsv2.String(key),
	})
	if err != nil || out.ETag == nil {
		return "", false
	}

	return strings.Trim(*out.ETag, `"`), true
}

// joinProviderCloseErr closes closer and returns err unchanged when the close
// succeeds, or joined with the close failure otherwise. Used from a deferred
// func so a close error is never silently dropped:
//
//	defer func() { err = joinProviderCloseErr(err, file, path) }()
func joinProviderCloseErr(err error, closer io.Closer, path string) error {
	closeErr := closer.Close()
	if closeErr == nil {
		return err
	}

	return errors.Join(err, fmt.Errorf("close %s: %w", path, closeErr))
}

// md5OfFile streams a file through md5 and returns the lowercase hex
// digest. Used to compare against R2 ETags. md5 is not used for any
// security purpose here — R2's ETag scheme (S3-compatible) just happens
// to be the content MD5 for single-part uploads, so we have to match it.
func md5OfFile(path string) (digest string, err error) {
	file, err := os.Open(path) // #nosec G304 — caller-validated path
	if err != nil {
		return "", fmt.Errorf("md5: %w", err)
	}
	defer func() { err = joinProviderCloseErr(err, file, path) }()

	hasher := md5.New() // #nosec G401 — see comment on import

	_, err = io.Copy(hasher, file)
	if err != nil {
		return "", fmt.Errorf("md5 read %s: %w", path, err)
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// sha256OfFile streams a file through SHA-256 and returns the raw digest.
// Used to fingerprint the Worker bundle for the deploy-hash skip check
// without reading the (multi-MB) bundle into memory.
func sha256OfFile(path string) (sum [sha256.Size]byte, err error) {
	file, err := os.Open(path) // #nosec G304 — caller-validated path (packager output)
	if err != nil {
		return sum, fmt.Errorf("sha256: %w", err)
	}
	defer func() { err = joinProviderCloseErr(err, file, path) }()

	hasher := sha256.New()

	_, err = io.Copy(hasher, file)
	if err != nil {
		return sum, fmt.Errorf("sha256 read %s: %w", path, err)
	}

	copy(sum[:], hasher.Sum(nil))

	return sum, nil
}

func (p *CloudflareProvider) putToR2(ctx context.Context, bucket string, asset packaging.S3Asset) (err error) {
	file, err := os.Open(asset.LocalPath) // #nosec G304 — packager output path
	if err != nil {
		return fmt.Errorf("open asset: %w", err)
	}
	defer func() { err = joinProviderCloseErr(err, file, asset.LocalPath) }()

	input := &s3.PutObjectInput{
		Bucket:      awsv2.String(bucket),
		Key:         awsv2.String(asset.S3Key),
		Body:        file,
		ContentType: awsv2.String(asset.ContentType),
	}
	if asset.CacheControl != "" {
		input.CacheControl = awsv2.String(asset.CacheControl)
	}

	_, err = p.r2s3.PutObject(ctx, input)
	if err != nil {
		return fmt.Errorf("put object %s: %w", asset.S3Key, err)
	}

	return nil
}

// ensureR2BucketExists checks for the bucket and creates it on 404.
// Other API errors propagate, with one well-known case translated into
// a friendlier message: code 10042 ("Please enable R2 through the
// Cloudflare Dashboard") fires before R2 is opted in on the account
// and there is nothing the API token can do about it — the user has
// to click through the dashboard once to add a payment method and
// accept R2's terms. Same shape as AWS's S3 ToS gate.
func (p *CloudflareProvider) ensureR2BucketExists(ctx context.Context, name string) error {
	_, err := p.cf.R2.Buckets.Get(ctx, name, r2.BucketGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err == nil {
		return nil
	}

	if isR2NotEnabled(err) {
		return r2NotEnabledError(p.accountID)
	}

	var apiErr *cloudflare.Error
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		return fmt.Errorf("get bucket: %w", err)
	}

	_, err = p.cf.R2.Buckets.New(ctx, r2.BucketNewParams{
		AccountID: cloudflare.F(p.accountID),
		Name:      cloudflare.F(name),
	})
	if isR2NotEnabled(err) {
		return r2NotEnabledError(p.accountID)
	}

	if err != nil {
		return fmt.Errorf("create bucket %s: %w", name, err)
	}

	return nil
}

// isR2NotEnabled returns true when an error is CF code 10042, which
// means the account hasn't enabled R2 yet. The SDK doesn't expose error
// codes as constants; we string-match on the well-known number.
func isR2NotEnabled(err error) bool {
	return err != nil && strings.Contains(err.Error(), "10042")
}

// r2NotEnabledError returns a clear, actionable error for the one-time
// R2 enablement gate. Includes the dashboard URL so the user goes
// straight to the right page instead of digging through CF's nav.
func r2NotEnabledError(accountID string) error {
	return fmt.Errorf(
		"%w.\n\n"+
			"This is a one-time per-account step (free tier exists, but a payment\n"+
			"method must be on file). Open this URL, click 'Purchase R2 Plan',\n"+
			"add payment, accept terms — then re-run nextdeploy ship:\n\n"+
			"  https://dash.cloudflare.com/%s/r2/overview",
		errCFR2NotEnabled, accountID,
	)
}

// pruneOldR2Releases tracks deployed mutable asset versions in R2 and deletes
// old `_nextdeploy/releases/<old>/` and `_nextdeploy/cache/<old>/` prefixes
// beyond the `retain` most recent builds so R2 storage stays bounded.
func (p *CloudflareProvider) pruneOldR2Releases(ctx context.Context, bucket, currentVersion string, retain int) {
	if p.r2s3 == nil || bucket == "" || currentVersion == "" || retain <= 0 {
		return
	}

	keep, toPrune := nextR2ReleaseIndex(p.readR2ReleaseIndex(ctx, bucket), currentVersion, retain)

	for _, old := range toPrune {
		p.deleteR2Prefix(ctx, bucket, mutableAssetPrefix+old+"/")
		p.deleteR2Prefix(ctx, bucket, r2CacheReleasePrefix+old+"/")
	}

	if len(toPrune) > 0 {
		p.log.Info("R2 GC: pruned %d old release(s) from %s (retained latest %d)", len(toPrune), bucket, retain)
	}

	p.writeR2ReleaseIndex(ctx, bucket, keep)
}

// nextR2ReleaseIndex moves currentVersion to the front (most recent) without
// duplicates or empty entries, then splits off everything past retain.
func nextR2ReleaseIndex(versions []string, currentVersion string, retain int) (keep, toPrune []string) {
	keep = make([]string, 0, len(versions)+1)

	keep = append(keep, currentVersion)
	for _, version := range versions {
		if version != "" && version != currentVersion {
			keep = append(keep, version)
		}
	}

	if len(keep) > retain {
		toPrune = keep[retain:]
		keep = keep[:retain]
	}

	return keep, toPrune
}

// readR2ReleaseIndex returns the version list stored in the release index.
// A missing or unreadable index yields whatever could be decoded (often nil):
// garbage collection is best-effort and must never fail a deploy.
func (p *CloudflareProvider) readR2ReleaseIndex(ctx context.Context, bucket string) []string {
	obj, err := p.r2s3.GetObject(ctx, &s3.GetObjectInput{
		Bucket: awsv2.String(bucket),
		Key:    awsv2.String(r2ReleasesIndexKey),
	})
	if err != nil || obj == nil || obj.Body == nil {
		return nil
	}

	data, readErr := io.ReadAll(obj.Body)

	closeErr := obj.Body.Close()
	if closeErr != nil {
		p.log.Debug("R2 GC: closing release index body: %v", closeErr)
	}

	if readErr != nil {
		return nil
	}

	var versions []string

	decodeErr := json.Unmarshal(data, &versions)
	if decodeErr != nil {
		p.log.Debug("R2 GC: release index in %s is not a JSON string list (%v)", bucket, decodeErr)
	}

	return versions
}

// writeR2ReleaseIndex stores the retained version list. Failures are logged:
// the next deploy rebuilds the index from its own version.
func (p *CloudflareProvider) writeR2ReleaseIndex(ctx context.Context, bucket string, versions []string) {
	payload, err := json.Marshal(versions)
	if err != nil {
		p.log.Debug("R2 GC: encoding release index: %v", err)

		return
	}

	_, err = p.r2s3.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      awsv2.String(bucket),
		Key:         awsv2.String(r2ReleasesIndexKey),
		Body:        bytes.NewReader(payload),
		ContentType: awsv2.String("application/json"),
	})
	if err != nil {
		p.log.Warn("R2 GC: could not update release index in %s (non-fatal): %v", bucket, err)
	}
}

func (p *CloudflareProvider) deleteR2Prefix(ctx context.Context, bucket, prefix string) {
	paginator := s3.NewListObjectsV2Paginator(p.r2s3, &s3.ListObjectsV2Input{
		Bucket: awsv2.String(bucket),
		Prefix: awsv2.String(prefix),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil || len(page.Contents) == 0 {
			return
		}

		objs := make([]s3types.ObjectIdentifier, 0, len(page.Contents))
		for i := range page.Contents {
			if page.Contents[i].Key != nil {
				objs = append(objs, s3types.ObjectIdentifier{Key: page.Contents[i].Key})
			}
		}

		if len(objs) == 0 {
			continue
		}

		out, err := p.r2s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: awsv2.String(bucket),
			Delete: &s3types.Delete{Objects: objs, Quiet: awsv2.Bool(true)},
		})
		if err == nil {
			err = r2DeleteErrors(out.Errors)
		}

		if err != nil {
			p.log.Warn("R2 GC: deleting objects under %s in %s failed (non-fatal): %v", prefix, bucket, err)
		}
	}
}
