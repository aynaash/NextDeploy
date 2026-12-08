package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/smithy-go"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	s3UploadMaxAttempts = 4
	s3UploadBaseDelay   = 500 * time.Millisecond

	// s3NoLocationConstraintRegion is the one region where CreateBucket must
	// not send a LocationConstraint.
	s3NoLocationConstraintRegion = "us-east-1"

	// s3OACPolicySid identifies the statement updateS3BucketPolicyForOAC owns.
	s3OACPolicySid = "AllowCloudFrontServicePrincipal"
	// s3PolicyEffectAllow is the IAM policy effect that grants access.
	s3PolicyEffectAllow = "Allow"
	// s3PolicyLanguageVersion is the current IAM policy language version.
	s3PolicyLanguageVersion = "2012-10-17"
	// s3ActionGetObject is all CloudFront needs.
	s3ActionGetObject = "s3:GetObject"
	// s3StaticObjects are the objects CloudFront reads for an SSR app;
	// s3AllObjects for a static export.
	s3StaticObjects = "_next/static/*"
	s3AllObjects    = "*"

	// deploymentZipTimestampLayout is the UTC timestamp in deployment zip keys.
	deploymentZipTimestampLayout = "20060102T150405Z"
	// shortCommitLength is how many hex digits of a commit go into S3 keys.
	shortCommitLength = 7
	// deploymentManifestSchemaVersion is the manifest version we write.
	deploymentManifestSchemaVersion = 2

	formatBytesKiB = 1024
	formatBytesMiB = 1024 * formatBytesKiB
)

var (
	errNoLambdaDeploymentHistory  = errors.New("no deployment history available; ship your app first")
	errRollbackCommitNotInHistory = errors.New("not found in deployment history")
	errRollbackHistoryTooShort    = errors.New("not enough deployment history")
	// errS3BucketAlreadyGone marks a listing that found the bucket deleted.
	errS3BucketAlreadyGone = errors.New("s3 bucket no longer exists")
)

type s3ObjectUploader interface {
	UploadObject(
		ctx context.Context,
		input *transfermanager.UploadObjectInput,
		optFns ...func(*transfermanager.Options),
	) (*transfermanager.UploadObjectOutput, error)
}

// s3ObjectBatchDeleter is the S3 call emptyS3Bucket uses to delete objects.
type s3ObjectBatchDeleter interface {
	DeleteObjects(
		ctx context.Context, params *s3.DeleteObjectsInput, optFns ...func(*s3.Options),
	) (*s3.DeleteObjectsOutput, error)
}

// s3BucketEmptier is the slice of the S3 client emptyS3Bucket uses.
type s3BucketEmptier interface {
	s3.ListObjectVersionsAPIClient
	s3.ListObjectsV2APIClient
	s3ObjectBatchDeleter
}

// s3DeploymentStore is the slice of the S3 client that reads and writes the
// Lambda deployment zips and their history manifest.
type s3DeploymentStore interface {
	PutObject(
		ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options),
	) (*s3.PutObjectOutput, error)
	GetObject(
		ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options),
	) (*s3.GetObjectOutput, error)
}

// s3BucketPolicyEditor is the slice of the S3 client that edits bucket policy.
type s3BucketPolicyEditor interface {
	GetBucketPolicy(
		ctx context.Context, params *s3.GetBucketPolicyInput, optFns ...func(*s3.Options),
	) (*s3.GetBucketPolicyOutput, error)
	PutBucketPolicy(
		ctx context.Context, params *s3.PutBucketPolicyInput, optFns ...func(*s3.Options),
	) (*s3.PutBucketPolicyOutput, error)
}

func (p *AWSProvider) getS3BucketName(appCfg *cfgtypes.NextDeployConfig) string {
	name := fmt.Sprintf("nextdeploy-%s-%s-assets", appCfg.App.Name, appCfg.App.Environment)
	if p.accountID != "" {
		name = fmt.Sprintf("%s-%s", name, p.accountID)
	}

	return strings.ToLower(name)
}

// getDeployBucketName is the private bucket for deploy zips and their
// history: nextdeploy-<app>-<env>-deploys-<account>. CloudFront has no access
// to it (the zips are the app's server code).
func (p *AWSProvider) getDeployBucketName(appCfg *cfgtypes.NextDeployConfig) string {
	name := fmt.Sprintf("nextdeploy-%s-%s-deploys", appCfg.App.Name, appCfg.App.Environment)
	if p.accountID != "" {
		name = fmt.Sprintf("%s-%s", name, p.accountID)
	}

	return strings.ToLower(name)
}

func (p *AWSProvider) ensureBucketExists(ctx context.Context, client *s3.Client, bucketName, region string) error {
	_, err := client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(bucketName),
	})
	if err == nil {
		return nil // Bucket exists and we have access.
	}

	p.log.Info("S3 Bucket %s does not exist, creating in region %s...", bucketName, region)

	_, err = client.CreateBucket(ctx, newCreateBucketInput(bucketName, region))
	if err != nil {
		return fmt.Errorf("failed to create S3 bucket: %w", err)
	}

	p.log.Info("S3 Bucket %s created successfully.", bucketName)

	return nil
}

// newCreateBucketInput builds the CreateBucket request. S3 in us-east-1 does
// not accept a LocationConstraint; every other region requires one.
func newCreateBucketInput(bucketName, region string) *s3.CreateBucketInput {
	createInput := &s3.CreateBucketInput{
		Bucket: aws.String(bucketName),
	}

	if region != s3NoLocationConstraintRegion {
		createInput.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(region),
		}
	}

	return createInput
}

func (p *AWSProvider) uploadAssetWithRetry(
	ctx context.Context, uploader s3ObjectUploader, bucketName string, asset packaging.S3Asset,
) error {
	var lastErr error

	for attempt := 1; attempt <= s3UploadMaxAttempts; attempt++ {
		file, err := os.Open(asset.LocalPath)
		if err != nil {
			return fmt.Errorf("failed to open local asset %s: %w", asset.LocalPath, err)
		}

		_, err = uploader.UploadObject(ctx, &transfermanager.UploadObjectInput{
			Bucket:       aws.String(bucketName),
			Key:          aws.String(filepath.ToSlash(asset.S3Key)),
			Body:         file,
			ContentType:  aws.String(asset.ContentType),
			CacheControl: aws.String(asset.CacheControl),
		})

		closeErr := file.Close()
		if err == nil {
			if closeErr != nil {
				return fmt.Errorf("uploaded %s but failed to close local file: %w", asset.S3Key, closeErr)
			}

			return nil
		}

		if closeErr != nil {
			p.log.Warn("Failed to close local asset %s after upload attempt %d: %v", asset.LocalPath, attempt, closeErr)
		}

		lastErr = err

		if attempt == s3UploadMaxAttempts {
			break
		}

		delay := s3UploadBaseDelay * time.Duration(1<<(attempt-1))
		p.log.Warn("Failed to upload %s to S3 (attempt %d/%d): %v. Retrying in %s...",
			asset.S3Key, attempt, s3UploadMaxAttempts, err, delay)

		select {
		case <-ctx.Done():
			return fmt.Errorf("upload canceled for %s: %w", asset.S3Key, ctx.Err())
		case <-time.After(delay):
		}
	}

	return fmt.Errorf("failed to upload %s after %d attempts: %w", asset.S3Key, s3UploadMaxAttempts, lastErr)
}

// DeployStatic syncs the packaged static assets (public/, .next/static/) to
// the app's S3 bucket, creating the bucket first if needed. A single asset
// that fails to upload is logged and skipped rather than failing the deploy.
func (p *AWSProvider) DeployStatic(
	ctx context.Context,
	pkg *packaging.PackageResult,
	appCfg *cfgtypes.NextDeployConfig,
	_ *nextcore.NextCorePayload,
) error {
	bucketName := p.getS3BucketName(appCfg)
	p.log.Info("Syncing static assets to S3 Bucket (%s)...", bucketName)

	if bucketName == "" {
		p.log.Info("S3 Bucket not specified and auto-naming failed, skipping static sync.")

		return nil
	}

	client := s3.NewFromConfig(p.cfg)

	// Ensure bucket exists before uploading.
	err := p.ensureBucketExists(ctx, client, bucketName, appCfg.Serverless.Region)
	if err != nil {
		return fmt.Errorf("failed to ensure S3 bucket exists: %w", err)
	}

	p.uploadStaticAssets(ctx, transfermanager.New(client), bucketName, pkg.S3Assets)

	p.log.Info("Static assets successfully synced to S3.")

	return nil
}

// uploadStaticAssets uploads each asset with retries, logging failures.
func (p *AWSProvider) uploadStaticAssets(
	ctx context.Context, uploader s3ObjectUploader, bucketName string, assets []packaging.S3Asset,
) {
	for _, asset := range assets {
		p.logStaticAssetUpload(bucketName, asset)

		uploadErr := p.uploadAssetWithRetry(ctx, uploader, bucketName, asset)
		if uploadErr != nil {
			p.log.Warn("%v", uploadErr)
		}
	}
}

// logStaticAssetUpload prints the verbose per-asset upload line. Assets that
// cannot be stat'ed are skipped here; the upload itself reports the error.
func (p *AWSProvider) logStaticAssetUpload(bucketName string, asset packaging.S3Asset) {
	info, err := os.Stat(asset.LocalPath)
	if err != nil {
		return
	}

	p.verboseLog("  Uploading s3://%s/%s (%s, %s)",
		bucketName, filepath.ToSlash(asset.S3Key), asset.ContentType, formatBytes(info.Size()))
}

// emptyS3Bucket deletes all objects AND all versions/delete-markers so the
// bucket can subsequently be deleted even when versioning is enabled.
func (*AWSProvider) emptyS3Bucket(ctx context.Context, client *s3.Client, bucketName string) error {
	return emptyS3BucketWith(ctx, client, bucketName)
}

// emptyS3BucketWith does the work of emptyS3Bucket. A bucket that is already
// gone counts as empty.
func emptyS3BucketWith(ctx context.Context, client s3BucketEmptier, bucketName string) error {
	err := deleteAllS3ObjectVersions(ctx, client, bucketName)
	if err == nil {
		// Also sweep non-versioned objects (buckets without versioning).
		err = deleteAllS3CurrentObjects(ctx, client, bucketName)
	}

	if errors.Is(err, errS3BucketAlreadyGone) {
		return nil
	}

	return err
}

// deleteAllS3ObjectVersions deletes every object version and delete marker.
func deleteAllS3ObjectVersions(ctx context.Context, client s3BucketEmptier, bucketName string) error {
	pager := s3.NewListObjectVersionsPaginator(client, &s3.ListObjectVersionsInput{
		Bucket: aws.String(bucketName),
	})

	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return s3ListingError("list object versions", bucketName, err)
		}

		err = deleteS3ObjectBatch(ctx, client, bucketName, s3VersionIdentifiers(page))
		if err != nil {
			return err
		}
	}

	return nil
}

// deleteAllS3CurrentObjects deletes every current (unversioned) object.
func deleteAllS3CurrentObjects(ctx context.Context, client s3BucketEmptier, bucketName string) error {
	pager := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucketName),
	})

	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return s3ListingError("list objects", bucketName, err)
		}

		err = deleteS3ObjectBatch(ctx, client, bucketName, s3CurrentObjectIdentifiers(page))
		if err != nil {
			return err
		}
	}

	return nil
}

// s3ListingError turns NoSuchBucket into errS3BucketAlreadyGone and wraps
// anything else with the operation and bucket.
func s3ListingError(operation, bucketName string, err error) error {
	if isS3NoSuchBucket(err) {
		return errS3BucketAlreadyGone
	}

	return fmt.Errorf("%s in %s: %w", operation, bucketName, err)
}

// isS3NoSuchBucket reports whether err says the bucket does not exist. The
// SDK returns the typed *s3types.NoSuchBucket only for operations that model
// it (ListObjectsV2); DeleteBucket and ListObjectVersions return a generic
// API error with the code "NoSuchBucket", so the code is checked too.
func isS3NoSuchBucket(err error) bool {
	if _, ok := errors.AsType[*s3types.NoSuchBucket](err); ok {
		return true
	}

	apiErr, ok := errors.AsType[smithy.APIError](err)

	return ok && apiErr.ErrorCode() == "NoSuchBucket"
}

// s3VersionIdentifiers lists every version and delete marker on a page.
func s3VersionIdentifiers(page *s3.ListObjectVersionsOutput) []s3types.ObjectIdentifier {
	objects := make([]s3types.ObjectIdentifier, 0, len(page.Versions)+len(page.DeleteMarkers))

	for i := range page.Versions {
		objects = append(objects, s3types.ObjectIdentifier{
			Key:       page.Versions[i].Key,
			VersionId: page.Versions[i].VersionId,
		})
	}

	for i := range page.DeleteMarkers {
		objects = append(objects, s3types.ObjectIdentifier{
			Key:       page.DeleteMarkers[i].Key,
			VersionId: page.DeleteMarkers[i].VersionId,
		})
	}

	return objects
}

// s3CurrentObjectIdentifiers lists every object key on a ListObjectsV2 page.
func s3CurrentObjectIdentifiers(page *s3.ListObjectsV2Output) []s3types.ObjectIdentifier {
	objects := make([]s3types.ObjectIdentifier, 0, len(page.Contents))

	for i := range page.Contents {
		objects = append(objects, s3types.ObjectIdentifier{
			Key: page.Contents[i].Key,
		})
	}

	return objects
}

// deleteS3ObjectBatch deletes one page of objects; an empty page is a no-op.
func deleteS3ObjectBatch(
	ctx context.Context, client s3ObjectBatchDeleter, bucketName string, objects []s3types.ObjectIdentifier,
) error {
	if len(objects) == 0 {
		return nil
	}

	_, err := client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: aws.String(bucketName),
		Delete: &s3types.Delete{
			Objects: objects,
		},
	})
	if err != nil {
		return fmt.Errorf("delete %d objects from %s: %w", len(objects), bucketName, err)
	}

	return nil
}

// s3OACPolicyPrincipal, s3OACSourceArnCondition, s3OACPolicyCondition and
// s3OACPolicyStatement describe the bucket policy statement that lets one
// CloudFront distribution read the bucket. Fields are in alphabetical order
// so the JSON matches what encoding/json produced for the old map literal.
type s3OACPolicyPrincipal struct {
	Service string `json:"Service"`
}

type s3OACSourceArnCondition struct {
	SourceArn string `json:"AWS:SourceArn"`
}

type s3OACPolicyCondition struct {
	StringEquals s3OACSourceArnCondition `json:"StringEquals"`
}

type s3OACPolicyStatement struct {
	Action    []string             `json:"Action"`
	Condition s3OACPolicyCondition `json:"Condition"`
	Effect    string               `json:"Effect"`
	Principal s3OACPolicyPrincipal `json:"Principal"`
	Resource  []string             `json:"Resource"`
	Sid       string               `json:"Sid"`
}

// s3BucketPolicyDocument is a bucket policy. Statement holds both statements
// read back from S3 (as generic JSON) and our own s3OACPolicyStatement.
type s3BucketPolicyDocument struct {
	Statement []any  `json:"Statement"`
	Version   string `json:"Version"`
}

// newS3OACPolicyStatement builds the statement that grants one CloudFront
// distribution read access to bucketName.
//
// CloudFront reads only /_next/static/* from the bucket (the bucket also
// holds isr-tag-map.json, and once held deploy zips); a static export reads
// every object. No ListBucket: CloudFront does not need to list, and a
// missing key then answers 403 instead of revealing the bucket's contents.
func newS3OACPolicyStatement(bucketName, accountID, distributionID, objects string) *s3OACPolicyStatement {
	resource := fmt.Sprintf("arn:aws:s3:::%s/%s", bucketName, objects)

	return &s3OACPolicyStatement{
		Action: []string{s3ActionGetObject},
		Condition: s3OACPolicyCondition{
			StringEquals: s3OACSourceArnCondition{
				SourceArn: fmt.Sprintf("arn:aws:cloudfront::%s:distribution/%s", accountID, distributionID),
			},
		},
		Effect:    s3PolicyEffectAllow,
		Principal: s3OACPolicyPrincipal{Service: "cloudfront.amazonaws.com"},
		Resource:  []string{resource},
		Sid:       s3OACPolicySid,
	}
}

// updateS3BucketPolicyForOAC merges the CloudFront OAC statement into the
// existing S3 bucket policy rather than replacing it wholesale.
func (p *AWSProvider) updateS3BucketPolicyForOAC(
	ctx context.Context, bucketName, distributionID, objects string,
) error {
	return p.updateS3BucketPolicyForOACWith(ctx, s3.NewFromConfig(p.cfg), bucketName, distributionID, objects)
}

// updateS3BucketPolicyForOACWith does the work of updateS3BucketPolicyForOAC
// against any s3BucketPolicyEditor.
func (p *AWSProvider) updateS3BucketPolicyForOACWith(
	ctx context.Context, client s3BucketPolicyEditor, bucketName, distributionID, objects string,
) error {
	// Attempt to read existing policy. A missing or unreadable policy just
	// means there is nothing to keep.
	var existingPolicy string

	getPolicyOut, err := client.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{
		Bucket: aws.String(bucketName),
	})
	if err == nil {
		existingPolicy = aws.ToString(getPolicyOut.Policy)
	}

	policyJSON, err := mergeOACBucketPolicy(
		existingPolicy, newS3OACPolicyStatement(bucketName, p.accountID, distributionID, objects))
	if err != nil {
		return fmt.Errorf("failed to build S3 bucket policy for OAC: %w", err)
	}

	_, err = client.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{
		Bucket: aws.String(bucketName),
		Policy: aws.String(string(policyJSON)),
	})
	if err != nil {
		return fmt.Errorf("failed to update S3 bucket policy for OAC: %w", err)
	}

	p.log.Info("S3 Bucket Policy updated to allow CloudFront OAC access.")

	return nil
}

// mergeOACBucketPolicy returns existingPolicy with any previous OAC statement
// replaced by statement. An empty or unparsable existing policy is treated as
// having no statements.
func mergeOACBucketPolicy(existingPolicy string, statement *s3OACPolicyStatement) ([]byte, error) {
	statements := retainedBucketPolicyStatements(existingPolicy)
	statements = append(statements, statement)

	policyJSON, err := json.Marshal(s3BucketPolicyDocument{
		Statement: statements,
		Version:   s3PolicyLanguageVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("encode bucket policy: %w", err)
	}

	return policyJSON, nil
}

// retainedBucketPolicyStatements parses a bucket policy and returns every
// statement except our own OAC one, so re-runs don't accumulate duplicates.
func retainedBucketPolicyStatements(policy string) []any {
	var existing map[string]any

	err := json.Unmarshal([]byte(policy), &existing)
	if err != nil {
		return nil
	}

	stmts, ok := existing["Statement"].([]any)
	if !ok {
		return nil
	}

	var kept []any

	for _, stmt := range stmts {
		if isOACBucketPolicyStatement(stmt) {
			continue
		}

		kept = append(kept, stmt)
	}

	return kept
}

// isOACBucketPolicyStatement reports whether a parsed statement is the one
// updateS3BucketPolicyForOAC manages.
func isOACBucketPolicyStatement(stmt any) bool {
	fields, ok := stmt.(map[string]any)

	return ok && fields["Sid"] == s3OACPolicySid
}

func formatBytes(size int64) string {
	switch {
	case size >= formatBytesMiB:
		return fmt.Sprintf("%.1f MB", float64(size)/formatBytesMiB)
	case size >= formatBytesKiB:
		return fmt.Sprintf("%.1f KB", float64(size)/formatBytesKiB)
	default:
		return fmt.Sprintf("%d B", size)
	}
}

// DeploymentEntry records a single Lambda deployment with the git commit
// it was built from, so rollbacks can be addressed by commit hash rather than
// opaque S3 keys.
type DeploymentEntry struct {
	// S3Bucket holds the zip. Entries written before deploy zips moved to
	// their own bucket have none; readers fill in the assets bucket.
	S3Bucket    string `json:"s3_bucket,omitempty"`
	S3Key       string `json:"s3_key"`
	GitCommit   string `json:"git_commit,omitempty"`
	GitDirty    bool   `json:"git_dirty,omitempty"`
	GeneratedAt string `json:"generated_at,omitempty"`
}

// deploymentManifest tracks the history of deployed Lambda zips for a function.
// SchemaVersion 2 uses Entries; SchemaVersion 1 (or absent) uses Deployments
// (legacy []string of S3 keys). The reader normalizes both into Entries.
type deploymentManifest struct {
	SchemaVersion int               `json:"schema_version,omitempty"`
	Entries       []DeploymentEntry `json:"entries,omitempty"`
	// Deployments is the legacy v1 field. It is read for backwards compatibility
	// and dropped on the next write.
	Deployments []string `json:"deployments,omitempty"`
}

// newEmptyDeploymentManifest returns a manifest with no history.
func newEmptyDeploymentManifest() *deploymentManifest {
	return &deploymentManifest{SchemaVersion: 0, Entries: nil, Deployments: nil}
}

// normalize promotes legacy v1 entries into the v2 Entries slice and clears
// the legacy field. After normalization, only Entries should be consulted.
func (m *deploymentManifest) normalize() {
	if len(m.Entries) == 0 && len(m.Deployments) > 0 {
		for _, key := range m.Deployments {
			m.Entries = append(m.Entries, DeploymentEntry{
				S3Bucket: "", S3Key: key, GitCommit: "", GitDirty: false, GeneratedAt: "",
			})
		}
	}

	m.Deployments = nil
	m.SchemaVersion = deploymentManifestSchemaVersion
}

// fillBucket sets bucket on entries that name none (written before deploy
// zips had their own bucket).
func (m *deploymentManifest) fillBucket(bucket string) {
	for i := range m.Entries {
		if m.Entries[i].S3Bucket == "" {
			m.Entries[i].S3Bucket = bucket
		}
	}
}

// appendEntry normalizes the manifest, appends entry and trims the history
// to manifestMaxHistory, dropping the oldest entries.
func (m *deploymentManifest) appendEntry(entry DeploymentEntry) {
	m.normalize()

	m.Entries = append(m.Entries, entry)
	if len(m.Entries) > manifestMaxHistory {
		m.Entries = m.Entries[len(m.Entries)-manifestMaxHistory:]
	}
}

// manifestMaxHistory caps deployment retention. Matches the VPS daemon's
// pruneReleases keep value (5) so rollback semantics are uniform across targets.
const manifestMaxHistory = 5

// selectRollbackTarget picks a deployment from `history` (oldest-first) based on
// the rollback options. ToCommit takes precedence over Steps; ToCommit matches
// any entry whose GitCommit has the given hex prefix. With Steps=N (default 1),
// the target is the entry N positions before the most recent one. The current
// (last) entry is never returned, since rolling back to the active deployment
// is a no-op.
func selectRollbackTarget(history []DeploymentEntry, opts core.RollbackOptions) (DeploymentEntry, error) {
	if len(history) == 0 {
		return DeploymentEntry{}, errNoLambdaDeploymentHistory
	}

	if opts.ToCommit != "" {
		return findRollbackTargetByCommit(history, opts.ToCommit)
	}

	steps := opts.Steps
	if steps <= 0 {
		steps = 1
	}

	if len(history) < steps+1 {
		return DeploymentEntry{}, fmt.Errorf(
			"%w to rollback %d step(s) (found %d, need at least %d). "+
				"Ship your app more times or use a smaller --steps",
			errRollbackHistoryTooShort, steps, len(history), steps+1)
	}

	return history[len(history)-1-steps], nil
}

// findRollbackTargetByCommit returns the newest non-active entry whose commit
// starts with toCommit (case-insensitive), so a prefix collision picks the
// most recent build of that commit.
func findRollbackTargetByCommit(history []DeploymentEntry, toCommit string) (DeploymentEntry, error) {
	needle := strings.ToLower(strings.TrimSpace(toCommit))

	for index, entry := range slices.Backward(history) {
		if index == len(history)-1 {
			continue // skip the active deployment.
		}

		if strings.HasPrefix(strings.ToLower(entry.GitCommit), needle) {
			return entry, nil
		}
	}

	return DeploymentEntry{}, fmt.Errorf(
		"commit %q %w (retention=%d). Older deployments may have been pruned",
		toCommit, errRollbackCommitNotInHistory, manifestMaxHistory)
}

// shortCommit returns a 7-char prefix of a git commit hash, or "nogit" when
// the commit is unavailable. Used for human-readable S3 zip keys.
func shortCommit(full string) string {
	if len(full) >= shortCommitLength {
		return full[:shortCommitLength]
	}

	if full == "" {
		return "nogit"
	}

	return full
}

// deploymentManifestKey is the S3 key of a function's history manifest.
func deploymentManifestKey(functionName string) string {
	return fmt.Sprintf("deployments/%s/history.json", functionName)
}

// deploymentZipKey is the S3 key for one deployment zip.
func deploymentZipKey(functionName string, deployedAt time.Time, commit string) string {
	return fmt.Sprintf("deployments/%s/%s-%s.zip",
		functionName, deployedAt.UTC().Format(deploymentZipTimestampLayout), shortCommit(commit))
}

// newDeploymentEntry records zipKey with the git metadata from meta, if any.
func newDeploymentEntry(zipKey string, meta *nextcore.NextCorePayload) DeploymentEntry {
	entry := DeploymentEntry{S3Bucket: "", S3Key: zipKey, GitCommit: "", GitDirty: false, GeneratedAt: ""}
	if meta != nil {
		entry.GitCommit = meta.GitCommit
		entry.GitDirty = meta.GitDirty
		entry.GeneratedAt = meta.GeneratedAt
	}

	return entry
}

// saveLambdaZipToS3 streams the lambda zip from disk to a versioned S3 key and
// appends a DeploymentEntry to the history manifest. The zip is read straight
// from the file (never buffered whole into memory — these run up to Lambda's
// 250MB limit), and the returned key doubles as the deploy artifact the Lambda
// is pointed at via FunctionCode.S3Key. The key embeds the short git commit so
// deployments are recognizable in the bucket listing.
func (p *AWSProvider) saveLambdaZipToS3(
	ctx context.Context, bucketName, legacyBucket, functionName, zipPath string, meta *nextcore.NextCorePayload,
) (string, error) {
	return p.saveLambdaZipWith(ctx, s3.NewFromConfig(p.cfg), deployBuckets{current: bucketName, legacy: legacyBucket},
		functionName, zipPath, meta, time.Now())
}

// deployBuckets names where deploy zips and history live now (current) and
// where they lived before (legacy: the assets bucket).
type deployBuckets struct {
	current string
	legacy  string
}

// saveLambdaZipWith does the work of saveLambdaZipToS3 against any
// s3DeploymentStore, with the deploy time passed in.
func (p *AWSProvider) saveLambdaZipWith(
	ctx context.Context,
	client s3DeploymentStore,
	buckets deployBuckets,
	functionName, zipPath string,
	meta *nextcore.NextCorePayload,
	deployedAt time.Time,
) (string, error) {
	bucketName := buckets.current
	entry := newDeploymentEntry("", meta)
	zipKey := deploymentZipKey(functionName, deployedAt, entry.GitCommit)
	entry.S3Key = zipKey
	entry.S3Bucket = bucketName

	err := p.uploadLambdaZip(ctx, client, bucketName, zipKey, zipPath)
	if err != nil {
		return "", err
	}

	manifestKey := deploymentManifestKey(functionName)
	manifest := p.loadDeploymentManifestOrEmpty(ctx, client, bucketName, manifestKey)

	// First deploy since the move: carry the history over from the assets
	// bucket, so rollback still reaches the older zips there.
	if len(manifest.Entries) == 0 && len(manifest.Deployments) == 0 && buckets.legacy != "" {
		manifest = p.loadDeploymentManifestOrEmpty(ctx, client, buckets.legacy, manifestKey)
		manifest.normalize()
		manifest.fillBucket(buckets.legacy)
	}

	manifest.appendEntry(entry)

	err = putDeploymentManifest(ctx, client, bucketName, manifestKey, manifest)
	if err != nil {
		return zipKey, err
	}

	return zipKey, nil
}

// uploadLambdaZip streams the zip at zipPath to bucketName/zipKey.
func (p *AWSProvider) uploadLambdaZip(
	ctx context.Context, client s3DeploymentStore, bucketName, zipKey, zipPath string,
) error {
	zipFile, err := os.Open(zipPath) // #nosec G304 — zipPath is the packager's own temp output
	if err != nil {
		return fmt.Errorf("failed to open lambda zip %s: %w", zipPath, err)
	}

	defer p.closeAfterS3Read(zipFile, zipPath)

	info, err := zipFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat lambda zip %s: %w", zipPath, err)
	}

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(bucketName),
		Key:           aws.String(zipKey),
		Body:          zipFile,
		ContentLength: aws.Int64(info.Size()),
		ContentType:   aws.String("application/zip"),
	})
	if err != nil {
		return fmt.Errorf("failed to upload lambda zip to S3: %w", err)
	}

	return nil
}

// closeAfterS3Read closes something we only read from. Nothing was written, so a
// failed close loses no data; it is logged rather than returned.
func (p *AWSProvider) closeAfterS3Read(closer io.Closer, name string) {
	err := closer.Close()
	if err != nil {
		p.log.Warn("Failed to close %s: %v", name, err)
	}
}

// loadDeploymentManifestOrEmpty reads the history manifest. A missing or
// corrupt manifest yields an empty one, so a deploy never fails on history.
func (p *AWSProvider) loadDeploymentManifestOrEmpty(
	ctx context.Context, client s3DeploymentStore, bucketName, manifestKey string,
) *deploymentManifest {
	getOut, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(manifestKey),
	})
	if err != nil {
		return newEmptyDeploymentManifest()
	}

	defer p.closeAfterS3Read(getOut.Body, manifestKey)

	manifest := newEmptyDeploymentManifest()

	err = json.NewDecoder(getOut.Body).Decode(manifest)
	if err != nil {
		return newEmptyDeploymentManifest() // reset on parse error.
	}

	return manifest
}

// putDeploymentManifest writes the history manifest as JSON.
func putDeploymentManifest(
	ctx context.Context, client s3DeploymentStore, bucketName, manifestKey string, manifest *deploymentManifest,
) error {
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to encode deployment manifest: %w", err)
	}

	_, err = client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucketName),
		Key:         aws.String(manifestKey),
		Body:        bytes.NewReader(manifestBytes),
		ContentType: aws.String("application/json"),
	})
	if err != nil {
		return fmt.Errorf("failed to update deployment manifest: %w", err)
	}

	return nil
}

// getLambdaDeploymentHistory returns the deployment entries from the manifest,
// oldest-first. Legacy v1 manifests (bare []string) are normalized into entries
// with empty git metadata so callers always see a uniform shape.
//
// The history is read from the deploys bucket, falling back to the assets
// bucket (legacyBucket) for apps not deployed since zips moved; entries
// without a bucket get legacyBucket.
func (p *AWSProvider) getLambdaDeploymentHistory(
	ctx context.Context, bucketName, legacyBucket, functionName string,
) ([]DeploymentEntry, error) {
	client := s3.NewFromConfig(p.cfg)

	entries, err := p.readDeploymentHistory(ctx, client, bucketName, functionName)
	if err != nil {
		entries, err = p.readDeploymentHistory(ctx, client, legacyBucket, functionName)
	}

	if err != nil {
		return nil, err
	}

	manifest := deploymentManifest{SchemaVersion: deploymentManifestSchemaVersion, Entries: entries, Deployments: nil}
	manifest.fillBucket(legacyBucket)

	return manifest.Entries, nil
}

// readDeploymentHistory does the work of getLambdaDeploymentHistory against
// any s3DeploymentStore.
func (p *AWSProvider) readDeploymentHistory(
	ctx context.Context, client s3DeploymentStore, bucketName, functionName string,
) ([]DeploymentEntry, error) {
	manifestKey := deploymentManifestKey(functionName)

	out, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucketName),
		Key:    aws.String(manifestKey),
	})
	if err != nil {
		return nil, fmt.Errorf("no deployment history found (run nextdeploy ship at least twice first): %w", err)
	}

	defer p.closeAfterS3Read(out.Body, manifestKey)

	var manifest deploymentManifest

	err = json.NewDecoder(out.Body).Decode(&manifest)
	if err != nil {
		return nil, fmt.Errorf("failed to parse deployment manifest: %w", err)
	}

	manifest.normalize()

	return manifest.Entries, nil
}
