package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/aynaash/nextdeploy/v3/internal/packaging"
)

// The R2 sync manifest lets a redeploy skip the per-object HEAD check.
//
// After every successful asset upload, ship writes one object listing each
// key it just synced with the content MD5 R2 reports as its ETag. The next
// ship reads that single object, compares it with the local hashes and PUTs
// only the keys that are new or changed, so an unchanged build of 650 assets
// costs one GET instead of 650 HEADs.
//
// The manifest describes exactly the last synced build, never a union of
// builds: release pruning deletes old `_nextdeploy/releases/<version>/`
// prefixes, so an older build's keys may be gone. The current build's
// version is never pruned, so every key the manifest lists was in R2 when it
// was written. Anything that removes or rewrites an object outside ship (a
// dashboard delete, `rclone`, a bucket lifecycle rule) is invisible to the
// manifest; `ship --full-sync`, and a full check at least every
// r2SyncVerifyInterval, HEAD every object again and repair such drift.
const (
	// r2SyncManifestKey is under "_nextdeploy/", which the Worker never serves.
	r2SyncManifestKey = "_nextdeploy/sync-manifest.json"

	// r2SyncManifestFormat is bumped when the manifest's meaning changes, so an
	// older or newer CLI's manifest falls back to the per-object check.
	r2SyncManifestFormat = 1

	// r2SyncVerifyInterval is how long a manifest is trusted before ship
	// checks every object again.
	r2SyncVerifyInterval = 7 * 24 * time.Hour
)

// r2SyncManifest is the stored manifest: key → content MD5 (hex, as R2's
// ETag for a single-part upload).
type r2SyncManifest struct {
	Format int `json:"format"`
	// VerifiedAt is when a full per-object check last confirmed R2 held
	// every listed object.
	VerifiedAt time.Time         `json:"verified_at"`
	Objects    map[string]string `json:"objects"`
}

// r2SyncPlan is how one ship syncs its assets: against the previous
// manifest (previous != nil), or by checking every object (fullReason set).
type r2SyncPlan struct {
	local      map[string]string
	previous   map[string]string
	verifiedAt time.Time
	fullReason string
}

// full reports whether every object is HEAD-checked.
func (plan *r2SyncPlan) full() bool {
	return plan.previous == nil
}

// unchanged reports whether the previous manifest already lists key with
// the local content.
func (plan *r2SyncPlan) unchanged(key string) bool {
	prev, ok := plan.previous[key]

	return ok && prev == plan.local[key]
}

// rewritesManifest reports whether this sync stores a manifest different
// from the previous one: after a full check, or when the build added,
// changed or dropped any key.
func (plan *r2SyncPlan) rewritesManifest() bool {
	return plan.full() || !maps.Equal(plan.previous, plan.local)
}

// next is the manifest to write once every upload succeeded. A full check
// re-dates VerifiedAt; a diff carries the previous date forward.
func (plan *r2SyncPlan) next(now time.Time) r2SyncManifest {
	verifiedAt := plan.verifiedAt
	if plan.full() {
		verifiedAt = now.UTC()
	}

	return r2SyncManifest{Format: r2SyncManifestFormat, VerifiedAt: verifiedAt, Objects: maps.Clone(plan.local)}
}

// planR2Sync hashes the assets and decides how to sync them: by diff against
// a usable manifest, or by checking every object when there is none, it is
// unreadable or from another format, it is older than r2SyncVerifyInterval,
// or --full-sync asked for it.
func (p *CloudflareProvider) planR2Sync(
	ctx context.Context, bucket string, assets []packaging.S3Asset, now time.Time,
) (*r2SyncPlan, error) {
	local := make(map[string]string, len(assets))

	for _, asset := range assets {
		sum, err := md5OfFile(asset.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("upload %s: hash %s: %w", asset.S3Key, asset.LocalPath, err)
		}

		local[asset.S3Key] = sum
	}

	plan := &r2SyncPlan{local: local, previous: nil, verifiedAt: time.Time{}, fullReason: ""}

	if p.fullAssetSync {
		plan.fullReason = "--full-sync"

		return plan, nil
	}

	manifest, reason := p.readR2SyncManifest(ctx, bucket)

	switch {
	case reason != "":
		plan.fullReason = reason
	case now.Sub(manifest.VerifiedAt) > r2SyncVerifyInterval:
		plan.fullReason = fmt.Sprintf("last full check %s, over %s ago",
			manifest.VerifiedAt.Format(time.DateOnly), r2SyncVerifyInterval)
	default:
		plan.previous = manifest.Objects
		plan.verifiedAt = manifest.VerifiedAt
	}

	return plan, nil
}

// readR2SyncManifest returns the stored manifest, or why it can't be used.
func (p *CloudflareProvider) readR2SyncManifest(
	ctx context.Context, bucket string,
) (manifest r2SyncManifest, unusable string) {
	obj, err := p.r2s3.GetObject(ctx, &s3.GetObjectInput{
		Bucket: awsv2.String(bucket),
		Key:    awsv2.String(r2SyncManifestKey),
	})
	if err != nil || obj == nil || obj.Body == nil {
		return manifest, "no sync manifest from an earlier deploy"
	}

	data, err := io.ReadAll(obj.Body)

	err = errors.Join(err, obj.Body.Close())
	if err != nil {
		return manifest, "the sync manifest could not be read"
	}

	err = json.Unmarshal(data, &manifest)
	if err != nil || manifest.Objects == nil {
		return manifest, "the sync manifest is corrupt"
	}

	if manifest.Format != r2SyncManifestFormat {
		return manifest, fmt.Sprintf("the sync manifest has format %d, not %d", manifest.Format, r2SyncManifestFormat)
	}

	return manifest, ""
}

// invalidateR2SyncManifest deletes the manifest before any object or the
// manifest itself changes. A ship that fails half-way, or whose manifest
// write fails, would otherwise leave a manifest that lists contents R2 no
// longer holds or an earlier build; with none, the next ship checks every
// object.
func (p *CloudflareProvider) invalidateR2SyncManifest(ctx context.Context, bucket string) error {
	out, err := p.r2s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: awsv2.String(bucket),
		Delete: &s3types.Delete{
			Objects: []s3types.ObjectIdentifier{{Key: awsv2.String(r2SyncManifestKey)}},
			Quiet:   awsv2.Bool(true),
		},
	})
	if err == nil {
		err = r2DeleteErrors(out.Errors)
	}

	if err != nil {
		return fmt.Errorf("remove the R2 sync manifest before uploading: %w", err)
	}

	return nil
}

// writeR2SyncManifest stores the manifest for the next ship. A failure is
// logged, not returned: the assets are already in place, and without a
// manifest the next ship only falls back to the per-object check.
func (p *CloudflareProvider) writeR2SyncManifest(ctx context.Context, bucket string, manifest r2SyncManifest) {
	// Encoding a string map and a clock or JSON-parsed time cannot fail; any
	// error takes the same not-written path as a failed PUT.
	payload, err := json.Marshal(manifest)
	if err == nil {
		_, err = p.r2s3.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      awsv2.String(bucket),
			Key:         awsv2.String(r2SyncManifestKey),
			Body:        bytes.NewReader(payload),
			ContentType: awsv2.String("application/json"),
		})
	}

	if err != nil {
		p.log.Warn("R2 sync: could not write the sync manifest to %s (non-fatal; "+
			"the next deploy checks every object): %v", bucket, err)
	}
}

// syncAssetWith returns the per-asset sync step for plan: skip what the
// manifest lists unchanged and PUT the rest, or HEAD-check every object.
func (p *CloudflareProvider) syncAssetWith(plan *r2SyncPlan) r2AssetSync {
	if plan.full() {
		return p.uploadToR2IfChanged
	}

	return func(ctx context.Context, bucket string, asset packaging.S3Asset) (bool, error) {
		if plan.unchanged(asset.S3Key) {
			return false, nil
		}

		err := p.putToR2(ctx, bucket, asset)
		if err != nil {
			return false, err
		}

		return true, nil
	}
}

// SetFullAssetSync makes the next DeployStatic HEAD-check every R2 object
// instead of trusting the sync manifest (`ship --full-sync`).
func (p *CloudflareProvider) SetFullAssetSync(full bool) {
	p.fullAssetSync = full
}
