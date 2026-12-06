package cloudflare

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/secrets"
	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	cfStateKeyEnv    = "NEXTDEPLOY_CF_STATE_KEY"
	cfStateObjectDir = "_nextdeploy/state/"

	// cfStateKeyMinBytes is the minimum length of NEXTDEPLOY_CF_STATE_KEY.
	cfStateKeyMinBytes = 32

	// stateSyncMaxAttempts bounds the optimistic-concurrency retry loop.
	stateSyncMaxAttempts = 5
	// stateSyncBackoffBase is the first retry delay; it doubles per attempt.
	stateSyncBackoffBase = 50 * time.Millisecond
	// stateSyncBackoffMaxShift caps the doubling at base << 5 (1.6s).
	stateSyncBackoffMaxShift = 5
	// stateSyncJitterDivisor adds up to delay/2 of random jitter.
	stateSyncJitterDivisor = 2
)

var (
	// errCFStateKeyTooShort must match cfStateKeyMinBytes.
	errCFStateKeyTooShort = errors.New("must contain at least 32 bytes")
	errStateSyncExhausted = errors.New("remote state synchronization exhausted retries")
	errRemoteStateNoETag  = errors.New("R2 state object has no ETag; refusing an unconditional overwrite")
)

// stateSyncPutError marks a failed conditional write of the remote manifest.
// It is the only failure syncRemoteState retries: another writer may have
// updated the object between our read and our write.
type stateSyncPutError struct {
	err error
}

func (e *stateSyncPutError) Error() string { return "write remote state: " + e.err.Error() }

func (e *stateSyncPutError) Unwrap() error { return e.err }

func (*CloudflareProvider) remoteStateEnabled() bool {
	return os.Getenv(cfStateKeyEnv) != ""
}

func (p *CloudflareProvider) cfStateEncryptionKey() ([]byte, error) {
	masterKey := os.Getenv(cfStateKeyEnv)
	if masterKey == "" {
		masterKey = p.apiToken
	} else {
		if len(masterKey) < cfStateKeyMinBytes {
			return nil, fmt.Errorf("%s %w", cfStateKeyEnv, errCFStateKeyTooShort)
		}

		sensitive.Register(masterKey)
	}

	key, err := secrets.DeriveKey(masterKey)
	if err != nil {
		return nil, fmt.Errorf("derive state encryption key: %w", err)
	}

	return key, nil
}

func (p *CloudflareProvider) cfStateObjectKey(cfg *config.NextDeployConfig) string {
	return cfStateObjectDir + sanitizeCFName(cfg.App.Name) + "/" + filepath.Base(p.cfStatePath())
}

// SyncResourceState pulls the encrypted resource manifest from R2 and merges
// it with local state. Remote sync is enabled by setting NEXTDEPLOY_CF_STATE_KEY
// to the same secret on each developer machine and CI runner.
func (p *CloudflareProvider) SyncResourceState(ctx context.Context, cfg *config.NextDeployConfig) error {
	if !p.remoteStateEnabled() {
		return nil
	}

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		return err
	}

	bucket := p.getBucketName(cfg)

	err = p.ensureR2Client(ctx, bucket)
	if err != nil {
		return fmt.Errorf("initialize R2 state sync: %w", err)
	}

	err = p.syncRemoteState(ctx, bucket, p.cfStateObjectKey(cfg), key)
	if err != nil {
		return fmt.Errorf("sync encrypted resource state: %w", err)
	}

	return nil
}

func (p *CloudflareProvider) syncRemoteState(ctx context.Context, bucket, objectKey string, key []byte) error {
	local, err := p.loadResourceManifest(p.cfStatePath(), key)
	if err != nil {
		return fmt.Errorf("load local state: %w", err)
	}

	for attempt := range stateSyncMaxAttempts {
		remote, etag, loadErr := p.loadRemoteResourceManifest(ctx, bucket, objectKey, key)
		if loadErr != nil {
			return loadErr
		}

		merged, saveErr := p.mergeAndSaveLocalState(local, remote, key)
		if saveErr != nil {
			return saveErr
		}

		local = merged
		if sameResourceManifest(merged, remote) {
			return nil
		}

		err = p.pushRemoteState(ctx, bucket, objectKey, key, merged, etag)

		var putErr *stateSyncPutError
		if !errors.As(err, &putErr) {
			return err
		}

		if attempt == stateSyncMaxAttempts-1 {
			return fmt.Errorf("write remote state after %d concurrent update retries: %w",
				stateSyncMaxAttempts, putErr.err)
		}

		err = waitStateSyncBackoff(ctx, attempt)
		if err != nil {
			return err
		}
	}

	return errStateSyncExhausted
}

// mergeAndSaveLocalState merges remote into local. When the merge changed
// anything it is saved to the local state file first, so local progress
// survives a failed remote write. It returns the manifest that is now local.
func (p *CloudflareProvider) mergeAndSaveLocalState(
	local, remote *cfstate.Manifest,
	key []byte,
) (*cfstate.Manifest, error) {
	merged := mergeResourceManifests(local, remote)
	if sameResourceManifest(merged, local) {
		return local, nil
	}

	err := cfstate.Save(p.cfStatePath(), merged, key)
	if err != nil {
		return nil, fmt.Errorf("save merged local state: %w", err)
	}

	return merged, nil
}

// pushRemoteState writes merged to R2 conditionally on etag. A failed write
// comes back as *stateSyncPutError so the caller can retry.
func (p *CloudflareProvider) pushRemoteState(
	ctx context.Context,
	bucket, objectKey string,
	key []byte,
	merged *cfstate.Manifest,
	etag *string,
) error {
	data, err := cfstate.Encode(merged, key)
	if err != nil {
		return fmt.Errorf("encode merged state: %w", err)
	}

	_, err = p.r2s3.PutObject(ctx, remoteStatePutInput(bucket, objectKey, data, etag))
	if err != nil {
		return &stateSyncPutError{err: err}
	}

	p.log.Info("Sync encrypted resource state to r2 (%s)", objectKey)

	return nil
}

// remoteStatePutInput builds a conditional PutObject: If-Match the ETag we
// read, or If-None-Match "*" when the object did not exist, so a concurrent
// writer's update is never silently overwritten.
func remoteStatePutInput(bucket, objectKey string, data []byte, etag *string) *s3.PutObjectInput {
	input := &s3.PutObjectInput{
		Bucket:      awsv2.String(bucket),
		Key:         awsv2.String(objectKey),
		Body:        bytes.NewReader(data),
		ContentType: awsv2.String("application/octet-stream"),
	}
	if etag != nil {
		input.IfMatch = etag
	} else {
		input.IfNoneMatch = awsv2.String("*")
	}

	return input
}

// waitStateSyncBackoff sleeps for the attempt's backoff, or returns early when
// ctx is canceled.
func waitStateSyncBackoff(ctx context.Context, attempt int) error {
	timer := time.NewTimer(stateSyncBackoff(attempt))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("state sync canceled during retry backoff: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func stateSyncBackoff(attempt int) time.Duration {
	delay := stateSyncBackoffBase << min(attempt, stateSyncBackoffMaxShift)

	return delay + rand.N(delay/stateSyncJitterDivisor) //nolint:gosec // G404: retry jitter, not a security value.
}

func (p *CloudflareProvider) loadRemoteResourceManifest(
	ctx context.Context,
	bucket, objectKey string,
	key []byte,
) (manifest *cfstate.Manifest, etag *string, err error) {
	out, err := p.r2s3.GetObject(ctx, &s3.GetObjectInput{
		Bucket: awsv2.String(bucket),
		Key:    awsv2.String(objectKey),
	})
	if err != nil {
		if isMissingRemoteState(err) {
			return cfstate.New(), nil, nil
		}

		return nil, nil, fmt.Errorf("read R2 state object: %w", err)
	}

	defer func() {
		closeErr := out.Body.Close()
		if closeErr != nil && err == nil {
			manifest, etag, err = nil, nil, fmt.Errorf("close R2 state body: %w", closeErr)
		}
	}()

	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("read R2 state body: %w", err)
	}

	manifest, err = cfstate.Decode(data, key)
	if err != nil {
		return nil, nil, fmt.Errorf("decode R2 state object: %w", err)
	}

	if out.ETag == nil || *out.ETag == "" {
		return nil, nil, errRemoteStateNoETag
	}

	return manifest, awsv2.String(*out.ETag), nil
}

func isMissingRemoteState(err error) bool {
	var (
		noBucket *s3types.NoSuchBucket
		noKey    *s3types.NoSuchKey
	)
	if errors.As(err, &noBucket) || errors.As(err, &noKey) {
		return true
	}

	var apiErr smithy.APIError

	return errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NoSuchBucket" || apiErr.ErrorCode() == "NoSuchKey")
}

func (p *CloudflareProvider) loadResourceManifest(path string, key []byte) (*cfstate.Manifest, error) {
	manifest, err := cfstate.Load(path, key)
	if err == nil {
		return manifest, nil
	}

	if !p.remoteStateEnabled() {
		return p.recoverUnreadableState(path, err)
	}

	if p.apiToken == "" {
		return nil, fmt.Errorf("load state %s: %w", path, err)
	}

	return p.migrateLegacyTokenState(path, key, err)
}

// recoverUnreadableState handles a local state file that the token-derived
// key cannot decrypt. The key was derived from fallback p.apiToken; when the
// token is rotated (or the file is corrupt) decryption fails. Don't block
// ship/apply over it, but never silently discard the records either: move the
// unreadable file aside so the next save can't overwrite it, and let teardown
// refuse to report success while it exists (see unreadableStateBackups).
func (p *CloudflareProvider) recoverUnreadableState(path string, loadErr error) (*cfstate.Manifest, error) {
	backup, err := quarantineUnreadableState(path)
	if err != nil {
		return nil, errors.Join(loadErr, fmt.Errorf("could not preserve unreadable state file: %w", err))
	}

	p.log.Warn("Local Cloudflare state (%s) could not be decrypted with the current API token "+
		"(token rotated or file corrupt): %v. It was moved to %s and a fresh manifest is being used. "+
		"Resources recorded only in that file are no longer tracked: `nextdeploy destroy` will not "+
		"delete them. To recover, decrypt it with the previous token, or set %s for token-independent state.",
		path, loadErr, backup, cfStateKeyEnv)

	return cfstate.New(), nil
}

// migrateLegacyTokenState retries a failed load with the legacy API-token key
// and, on success, re-encrypts the file under the shared key.
func (p *CloudflareProvider) migrateLegacyTokenState(
	path string,
	key []byte,
	loadErr error,
) (*cfstate.Manifest, error) {
	legacyKey, err := secrets.DeriveKey(p.apiToken)
	if err != nil {
		return nil, fmt.Errorf("derive legacy state key: %w", err)
	}

	if bytes.Equal(key, legacyKey) {
		return nil, fmt.Errorf("load state %s: %w", path, loadErr)
	}

	legacy, err := cfstate.Load(path, legacyKey)
	if err != nil {
		return nil, errors.Join(loadErr, fmt.Errorf("load legacy token-encrypted state: %w", err))
	}

	err = cfstate.Save(path, legacy, key)
	if err != nil {
		return nil, fmt.Errorf("migrate local state to shared encryption key: %w", err)
	}

	p.log.Info("Migrated local Cloudflare state to shared encryption key")

	return legacy, nil
}

const unreadableStateSuffix = ".unreadable-"

// quarantineUnreadableState renames a state file that failed to decrypt to
// "<path>.unreadable-<UTC timestamp>" and returns the new path.
func quarantineUnreadableState(path string) (string, error) {
	backup := path + unreadableStateSuffix + time.Now().UTC().Format("20060102T150405.000000000Z")

	err := os.Rename(path, backup)
	if err != nil {
		return "", fmt.Errorf("quarantine state file: %w", err)
	}

	return backup, nil
}

// unreadableStateBackups lists quarantined state files for path, from this or
// any earlier run.
func unreadableStateBackups(path string) []string {
	matches, err := filepath.Glob(path + unreadableStateSuffix + "*")
	if err != nil {
		return nil
	}

	return matches
}

func mergeResourceManifests(local, remote *cfstate.Manifest) *cfstate.Manifest {
	merged := cfstate.New()
	if local.Version > merged.Version {
		merged.Version = local.Version
	}

	if remote.Version > merged.Version {
		merged.Version = remote.Version
	}

	for _, source := range []*cfstate.Manifest{remote, local} {
		records := source.AllRecords()
		for i := range records {
			record := &records[i]

			current, exists := merged.GetRaw(record.Kind, record.Name)
			if !exists || resourceRecordNewerOrEqual(record, &current) {
				merged.SetRecord(record)
			}
		}
	}

	return merged
}

// resourceRecordNewerOrEqual reports whether candidate's effective timestamp
// is at or after current's. RFC 3339 timestamps compare as times; anything
// unparsable falls back to a string comparison.
func resourceRecordNewerOrEqual(candidate, current *cfstate.Record) bool {
	candidateTS := candidate.EffectiveTimestamp()
	currentTS := current.EffectiveTimestamp()

	candidateTime, candidateErr := time.Parse(time.RFC3339Nano, candidateTS)
	currentTime, currentErr := time.Parse(time.RFC3339Nano, currentTS)

	if candidateErr == nil && currentErr == nil {
		return !candidateTime.Before(currentTime)
	}

	return candidateTS >= currentTS
}

// sameResourceManifest reports whether two manifests hold the same version
// and identical records.
func sameResourceManifest(left, right *cfstate.Manifest) bool {
	if left.Version != right.Version || len(left.Resources) != len(right.Resources) {
		return false
	}

	for key := range left.Resources {
		if right.Resources[key] != left.Resources[key] {
			return false
		}
	}

	return true
}

func stateRecordTimestamp() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
