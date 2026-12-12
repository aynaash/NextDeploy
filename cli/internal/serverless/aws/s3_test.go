package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

var (
	errStubS3UploadFailure = errors.New("temporary s3 upload failure")
	errStubS3Failure       = errors.New("stub s3 failure")
	errStubCloseFailure    = errors.New("stub close failure")
)

type fakeUploader struct {
	failuresRemaining *int
	calls             int
}

func (f *fakeUploader) UploadObject(
	_ context.Context, _ *transfermanager.UploadObjectInput, _ ...func(*transfermanager.Options),
) (*transfermanager.UploadObjectOutput, error) {
	f.calls++
	if *f.failuresRemaining > 0 {
		*f.failuresRemaining--

		return nil, &smithy.OperationError{Err: errStubS3UploadFailure}
	}

	return &transfermanager.UploadObjectOutput{}, nil
}

// newS3TestAppConfig builds a config with only the fields these tests use.
func newS3TestAppConfig(name, environment, region string) *cfgtypes.NextDeployConfig {
	appCfg := new(cfgtypes.NextDeployConfig)
	appCfg.App.Name = name
	appCfg.App.Environment = environment
	appCfg.Serverless = new(cfgtypes.ServerlessConfig)
	appCfg.Serverless.Region = region

	return appCfg
}

// newS3TestGitMeta builds build metadata carrying only git information.
func newS3TestGitMeta(commit string, dirty bool, generatedAt string) *nextcore.NextCorePayload {
	meta := new(nextcore.NextCorePayload)
	meta.GitCommit = commit
	meta.GitDirty = dirty
	meta.GeneratedAt = generatedAt

	return meta
}

func writeTestAsset(t *testing.T, name, content string) string {
	t.Helper()

	assetPath := filepath.Join(t.TempDir(), name)

	err := os.WriteFile(assetPath, []byte(content), 0o600)
	if err != nil {
		t.Fatalf("write temp asset: %v", err)
	}

	return assetPath
}

func TestUploadAssetWithRetryEventuallySucceeds(t *testing.T) {
	t.Parallel()

	assetPath := writeTestAsset(t, "asset.txt", "hello")

	remainingFailures := 2
	provider := NewAWSProvider(false)
	uploader := &fakeUploader{failuresRemaining: &remainingFailures, calls: 0}
	asset := packaging.S3Asset{
		LocalPath:    assetPath,
		S3Key:        "static/asset.txt",
		ContentType:  "text/plain",
		CacheControl: "public, max-age=60",
	}

	err := provider.uploadAssetWithRetry(context.Background(), uploader, "bucket", asset)
	if err != nil {
		t.Fatalf("expected upload to succeed after retries, got error: %v", err)
	}

	if uploader.calls != 3 {
		t.Fatalf("expected 3 upload attempts, got %d", uploader.calls)
	}
}

func TestUploadAssetWithRetryFailsAfterMaxAttempts(t *testing.T) {
	t.Parallel()

	assetPath := writeTestAsset(t, "asset.txt", "hello")

	remainingFailures := s3UploadMaxAttempts
	provider := NewAWSProvider(false)
	uploader := &fakeUploader{failuresRemaining: &remainingFailures, calls: 0}
	asset := packaging.S3Asset{
		LocalPath:    assetPath,
		S3Key:        "static/asset.txt",
		ContentType:  "text/plain",
		CacheControl: "public, max-age=60",
	}

	err := provider.uploadAssetWithRetry(context.Background(), uploader, "bucket", asset)
	if err == nil {
		t.Fatal("expected upload to fail after max attempts")
	}

	if uploader.calls != s3UploadMaxAttempts {
		t.Fatalf("expected %d upload attempts, got %d", s3UploadMaxAttempts, uploader.calls)
	}
}

func TestUploadAssetWithRetryErrors(t *testing.T) {
	t.Parallel()

	provider := NewAWSProvider(false)

	t.Run("missing local file", func(t *testing.T) {
		t.Parallel()

		remaining := 0
		uploader := &fakeUploader{failuresRemaining: &remaining, calls: 0}
		asset := packaging.S3Asset{
			LocalPath:    filepath.Join(t.TempDir(), "missing.txt"),
			S3Key:        "k",
			ContentType:  "",
			CacheControl: "",
		}

		err := provider.uploadAssetWithRetry(context.Background(), uploader, "bucket", asset)
		if err == nil || !strings.Contains(err.Error(), "failed to open local asset") || uploader.calls != 0 {
			t.Fatalf("err = %v, calls = %d", err, uploader.calls)
		}
	})

	t.Run("canceled while waiting to retry", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		remaining := 1
		uploader := &fakeUploader{failuresRemaining: &remaining, calls: 0}
		asset := packaging.S3Asset{
			LocalPath:    writeTestAsset(t, "a.txt", "x"),
			S3Key:        "k",
			ContentType:  "",
			CacheControl: "",
		}

		err := provider.uploadAssetWithRetry(ctx, uploader, "bucket", asset)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestUploadStaticAssetsContinuesPastFailures(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the failing asset gives up at its first retry wait.

	remaining := 1
	uploader := &fakeUploader{failuresRemaining: &remaining, calls: 0}
	assets := []packaging.S3Asset{
		{LocalPath: writeTestAsset(t, "a.css", "a"), S3Key: "a.css", ContentType: "text/css", CacheControl: ""},
		{LocalPath: writeTestAsset(t, "b.css", "b"), S3Key: "b.css", ContentType: "text/css", CacheControl: ""},
	}

	NewAWSProvider(true).uploadStaticAssets(ctx, uploader, "bucket", assets)

	if uploader.calls != 2 {
		t.Fatalf("upload calls = %d, want 2 (one failed, one succeeded)", uploader.calls)
	}
}

func TestLogStaticAssetUpload(t *testing.T) {
	t.Parallel()

	provider := NewAWSProvider(true)
	present := packaging.S3Asset{
		LocalPath:    writeTestAsset(t, "a.js", "x"),
		S3Key:        "a.js",
		ContentType:  "text/javascript",
		CacheControl: "",
	}
	missing := packaging.S3Asset{
		LocalPath:    filepath.Join(t.TempDir(), "gone.js"),
		S3Key:        "gone.js",
		ContentType:  "",
		CacheControl: "",
	}

	// Neither call may panic; the missing asset is skipped silently.
	provider.logStaticAssetUpload("bucket", present)
	provider.logStaticAssetUpload("bucket", missing)
}

func TestGetS3BucketName(t *testing.T) {
	t.Parallel()

	appCfg := newS3TestAppConfig("Shop", "Production", "")

	provider := NewAWSProvider(false)
	if got := provider.getS3BucketName(appCfg); got != "nextdeploy-shop-production-assets" {
		t.Errorf("without account = %q", got)
	}

	provider.accountID = "123456789012"
	if got := provider.getS3BucketName(appCfg); got != "nextdeploy-shop-production-assets-123456789012" {
		t.Errorf("with account = %q", got)
	}
}

func TestNewCreateBucketInput(t *testing.T) {
	t.Parallel()

	east := newCreateBucketInput("b", "us-east-1")
	if east.CreateBucketConfiguration != nil {
		t.Errorf("us-east-1 must not send a LocationConstraint: %+v", east.CreateBucketConfiguration)
	}

	west := newCreateBucketInput("b", "eu-west-1")
	if west.CreateBucketConfiguration == nil ||
		west.CreateBucketConfiguration.LocationConstraint != s3types.BucketLocationConstraintEuWest1 {
		t.Errorf("eu-west-1 config = %+v", west.CreateBucketConfiguration)
	}

	if aws.ToString(west.Bucket) != "b" {
		t.Errorf("bucket = %q", aws.ToString(west.Bucket))
	}
}

// s3StubRequestLog records the method and path of each stubbed S3 call.
type s3StubRequestLog struct {
	calls []string
}

func (l *s3StubRequestLog) record(method, path string) {
	l.calls = append(l.calls, method+" "+path)
}

func TestEnsureBucketExistsViaStubbedS3(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		headCode  int
		putCode   int
		wantErr   bool
		wantCalls int
	}{
		{name: "bucket exists", headCode: 200, putCode: 0, wantErr: false, wantCalls: 1},
		{name: "bucket created", headCode: 404, putCode: 200, wantErr: false, wantCalls: 2},
		{name: "create fails", headCode: 404, putCode: 409, wantErr: true, wantCalls: 2},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			requests := &s3StubRequestLog{calls: nil}
			provider := newProviderWithStubbedAWSHTTP(t, func(writer http.ResponseWriter, req *http.Request) {
				requests.record(req.Method, req.URL.Path)

				if req.Method == http.MethodHead {
					writer.WriteHeader(testCase.headCode)

					return
				}

				writer.WriteHeader(testCase.putCode)
			})

			err := provider.ensureBucketExists(context.Background(), s3.NewFromConfig(provider.cfg), "b", "eu-west-1")
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}

			if len(requests.calls) != testCase.wantCalls {
				t.Fatalf("calls = %v, want %d", requests.calls, testCase.wantCalls)
			}
		})
	}
}

func TestDeployStaticViaStubbedS3(t *testing.T) {
	t.Parallel()

	appCfg := newS3TestAppConfig("shop", "prod", "us-east-1")

	pkg := new(packaging.PackageResult)
	pkg.S3Assets = []packaging.S3Asset{{
		LocalPath:    writeTestAsset(t, "app.css", "body{}"),
		S3Key:        "_next/static/app.css",
		ContentType:  "text/css",
		CacheControl: "public, max-age=31536000, immutable",
	}}

	t.Run("uploads assets", func(t *testing.T) {
		t.Parallel()

		requests := &s3StubRequestLog{calls: nil}
		provider := newProviderWithStubbedAWSHTTP(t, func(writer http.ResponseWriter, req *http.Request) {
			requests.record(req.Method, req.URL.Path)
			writer.Header().Set("ETag", `"etag"`)
			writer.WriteHeader(http.StatusOK)
		})

		err := provider.DeployStatic(context.Background(), pkg, appCfg, nil)
		if err != nil {
			t.Fatalf("DeployStatic: %v", err)
		}

		joined := strings.Join(requests.calls, "\n")
		if !strings.Contains(joined, "PUT /_next/static/app.css") {
			t.Fatalf("asset upload not seen in calls:\n%s", joined)
		}
	})

	t.Run("bucket cannot be created", func(t *testing.T) {
		t.Parallel()

		provider := newProviderWithStubbedAWSHTTP(t, failEveryAWSRequest)

		err := provider.DeployStatic(context.Background(), pkg, appCfg, nil)
		if err == nil || !strings.Contains(err.Error(), "failed to ensure S3 bucket exists") {
			t.Fatalf("err = %v", err)
		}
	})
}

// fakeS3BucketEmptier serves list pages and records DeleteObjects calls.
type fakeS3BucketEmptier struct {
	versionPages   []*s3.ListObjectVersionsOutput
	versionListErr error
	objectPages    []*s3.ListObjectsV2Output
	objectListErr  error
	deleteErr      error
	deleted        [][]s3types.ObjectIdentifier
	versionCalls   int
	objectCalls    int
}

func newFakeS3BucketEmptier() *fakeS3BucketEmptier {
	return &fakeS3BucketEmptier{
		versionPages:   nil,
		versionListErr: nil,
		objectPages:    nil,
		objectListErr:  nil,
		deleteErr:      nil,
		deleted:        nil,
		versionCalls:   0,
		objectCalls:    0,
	}
}

func (f *fakeS3BucketEmptier) ListObjectVersions(
	_ context.Context, _ *s3.ListObjectVersionsInput, _ ...func(*s3.Options),
) (*s3.ListObjectVersionsOutput, error) {
	f.versionCalls++
	if f.versionListErr != nil {
		return nil, f.versionListErr
	}

	if len(f.versionPages) == 0 {
		return &s3.ListObjectVersionsOutput{}, nil
	}

	page := f.versionPages[f.versionCalls-1]
	if f.versionCalls < len(f.versionPages) {
		page.IsTruncated = aws.Bool(true)
		page.NextKeyMarker = aws.String(fmt.Sprintf("marker-%d", f.versionCalls))
	}

	return page, nil
}

func (f *fakeS3BucketEmptier) ListObjectsV2(
	_ context.Context, _ *s3.ListObjectsV2Input, _ ...func(*s3.Options),
) (*s3.ListObjectsV2Output, error) {
	f.objectCalls++
	if f.objectListErr != nil {
		return nil, f.objectListErr
	}

	if len(f.objectPages) == 0 {
		return &s3.ListObjectsV2Output{}, nil
	}

	page := f.objectPages[f.objectCalls-1]
	if f.objectCalls < len(f.objectPages) {
		page.IsTruncated = aws.Bool(true)
		page.NextContinuationToken = aws.String(fmt.Sprintf("token-%d", f.objectCalls))
	}

	return page, nil
}

func (f *fakeS3BucketEmptier) DeleteObjects(
	_ context.Context, params *s3.DeleteObjectsInput, _ ...func(*s3.Options),
) (*s3.DeleteObjectsOutput, error) {
	f.deleted = append(f.deleted, params.Delete.Objects)
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}

	return &s3.DeleteObjectsOutput{}, nil
}

func TestEmptyS3BucketWithDeletesVersionsAndObjects(t *testing.T) {
	t.Parallel()

	client := newFakeS3BucketEmptier()
	client.versionPages = []*s3.ListObjectVersionsOutput{
		{
			Versions:      []s3types.ObjectVersion{{Key: aws.String("a"), VersionId: aws.String("v1")}},
			DeleteMarkers: []s3types.DeleteMarkerEntry{{Key: aws.String("b"), VersionId: aws.String("m1")}},
		},
		{}, // empty page: nothing to delete.
		{Versions: []s3types.ObjectVersion{{Key: aws.String("c"), VersionId: aws.String("v2")}}},
	}
	client.objectPages = []*s3.ListObjectsV2Output{
		{Contents: []s3types.Object{{Key: aws.String("d")}, {Key: aws.String("e")}}},
	}

	err := emptyS3BucketWith(context.Background(), client, "bucket")
	if err != nil {
		t.Fatalf("emptyS3BucketWith: %v", err)
	}

	if client.versionCalls != 3 || client.objectCalls != 1 {
		t.Fatalf("list calls: versions=%d objects=%d", client.versionCalls, client.objectCalls)
	}

	if len(client.deleted) != 3 {
		t.Fatalf("DeleteObjects calls = %d, want 3", len(client.deleted))
	}

	first := client.deleted[0]
	if len(first) != 2 || aws.ToString(first[0].VersionId) != "v1" || aws.ToString(first[1].VersionId) != "m1" {
		t.Fatalf("first batch = %+v", first)
	}

	if last := client.deleted[2]; len(last) != 2 || last[0].VersionId != nil {
		t.Fatalf("current-object batch = %+v", last)
	}
}

func TestEmptyS3BucketWithErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		setup           func(*fakeS3BucketEmptier)
		wantErr         error
		wantObjectCalls int
	}{
		{
			name:            "bucket gone while listing versions",
			setup:           func(f *fakeS3BucketEmptier) { f.versionListErr = &s3types.NoSuchBucket{} },
			wantErr:         nil,
			wantObjectCalls: 0,
		},
		{
			name:            "bucket gone while listing objects",
			setup:           func(f *fakeS3BucketEmptier) { f.objectListErr = &s3types.NoSuchBucket{} },
			wantErr:         nil,
			wantObjectCalls: 1,
		},
		{
			name:            "version listing fails",
			setup:           func(f *fakeS3BucketEmptier) { f.versionListErr = errStubS3Failure },
			wantErr:         errStubS3Failure,
			wantObjectCalls: 0,
		},
		{
			name:            "object listing fails",
			setup:           func(f *fakeS3BucketEmptier) { f.objectListErr = errStubS3Failure },
			wantErr:         errStubS3Failure,
			wantObjectCalls: 1,
		},
		{
			name: "version delete fails",
			setup: func(f *fakeS3BucketEmptier) {
				f.versionPages = []*s3.ListObjectVersionsOutput{
					{Versions: []s3types.ObjectVersion{{Key: aws.String("a"), VersionId: aws.String("v")}}},
				}
				f.deleteErr = errStubS3Failure
			},
			wantErr:         errStubS3Failure,
			wantObjectCalls: 0,
		},
		{
			name: "object delete fails",
			setup: func(f *fakeS3BucketEmptier) {
				f.objectPages = []*s3.ListObjectsV2Output{{Contents: []s3types.Object{{Key: aws.String("a")}}}}
				f.deleteErr = errStubS3Failure
			},
			wantErr:         errStubS3Failure,
			wantObjectCalls: 1,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeS3BucketEmptier()
			testCase.setup(client)

			err := emptyS3BucketWith(context.Background(), client, "bucket")
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if client.objectCalls != testCase.wantObjectCalls {
				t.Fatalf("object list calls = %d, want %d", client.objectCalls, testCase.wantObjectCalls)
			}
		})
	}
}

func TestEmptyS3BucketWrapperUsesClient(t *testing.T) {
	t.Parallel()

	provider := newProviderWithStubbedAWSHTTP(t, failEveryAWSRequest)

	err := provider.emptyS3Bucket(context.Background(), s3.NewFromConfig(provider.cfg), "bucket")
	if err == nil || !strings.Contains(err.Error(), "list object versions in bucket") {
		t.Fatalf("err = %v", err)
	}
}

func TestS3ListingError(t *testing.T) {
	t.Parallel()

	err := s3ListingError("op", "b", &s3types.NoSuchBucket{})
	if !errors.Is(err, errS3BucketAlreadyGone) {
		t.Errorf("NoSuchBucket -> %v", err)
	}

	err = s3ListingError("list things", "b", errStubS3Failure)
	if !errors.Is(err, errStubS3Failure) || err.Error() != "list things in b: stub s3 failure" {
		t.Errorf("other -> %v", err)
	}
}

func TestIsS3NoSuchBucket(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "typed", err: &s3types.NoSuchBucket{}, want: true},
		{name: "generic API error code", err: fmt.Errorf("delete: %w", &smithy.GenericAPIError{Code: "NoSuchBucket"}), want: true},
		{name: "other API error code", err: &smithy.GenericAPIError{Code: "AccessDenied"}, want: false},
		{name: "not an API error", err: errStubS3Failure, want: false},
		{name: "nil", err: nil, want: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := isS3NoSuchBucket(testCase.err); got != testCase.want {
				t.Errorf("isS3NoSuchBucket(%v) = %v, want %v", testCase.err, got, testCase.want)
			}
		})
	}
}

func TestDeleteS3ObjectBatchSkipsEmptyBatch(t *testing.T) {
	t.Parallel()

	client := newFakeS3BucketEmptier()

	err := deleteS3ObjectBatch(context.Background(), client, "b", nil)
	if err != nil || len(client.deleted) != 0 {
		t.Fatalf("err = %v, deleted = %v", err, client.deleted)
	}
}

// legacyOACPolicyJSON rebuilds the policy the way the old map-based code
// did, so the typed structs can be checked byte for byte against it.
func legacyOACPolicyJSON(t *testing.T, existing []any, bucketName, accountID, distributionID string) []byte {
	t.Helper()

	statement := map[string]any{
		"Sid":       "AllowCloudFrontServicePrincipal",
		"Effect":    "Allow",
		"Principal": map[string]any{"Service": "cloudfront.amazonaws.com"},
		"Action":    []string{"s3:GetObject"},
		"Resource":  []string{fmt.Sprintf("arn:aws:s3:::%s/_next/static/*", bucketName)},
		"Condition": map[string]any{
			"StringEquals": map[string]any{
				"AWS:SourceArn": fmt.Sprintf("arn:aws:cloudfront::%s:distribution/%s", accountID, distributionID),
			},
		},
	}

	policy, err := json.Marshal(map[string]any{
		"Version":   "2012-10-17",
		"Statement": append(existing, statement),
	})
	if err != nil {
		t.Fatalf("marshal legacy policy: %v", err)
	}

	return policy
}

func TestMergeOACBucketPolicyMatchesLegacyEncoding(t *testing.T) {
	t.Parallel()

	keep := map[string]any{"Sid": "KeepMe", "Effect": "Deny", "Action": "s3:*"}
	existing := `{"Version":"2012-10-17","Statement":[` +
		`{"Sid":"KeepMe","Effect":"Deny","Action":"s3:*"},` +
		`{"Sid":"AllowCloudFrontServicePrincipal","Effect":"Allow"},` +
		`"not-an-object"]}`

	tests := []struct {
		name     string
		existing string
		retained []any
	}{
		{name: "no existing policy", existing: "", retained: nil},
		{name: "unparsable policy", existing: "{not json", retained: nil},
		{name: "statement is not a list", existing: `{"Statement":{"Sid":"x"}}`, retained: nil},
		{name: "old OAC statement replaced", existing: existing, retained: []any{keep, "not-an-object"}},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := mergeOACBucketPolicy(
				testCase.existing, newS3OACPolicyStatement("assets", "123456789012", "E2ABCDEFGHIJ", s3StaticObjects))
			if err != nil {
				t.Fatalf("mergeOACBucketPolicy: %v", err)
			}

			want := legacyOACPolicyJSON(t, testCase.retained, "assets", "123456789012", "E2ABCDEFGHIJ")
			if !bytes.Equal(got, want) {
				t.Fatalf("policy mismatch\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

// Item 7: CloudFront could read (and list) every object, deploy zips
// included. It now reads only /_next/static/*, or every object of a static
// export, and never lists.
func TestS3OACPolicyStatementScope(t *testing.T) {
	t.Parallel()

	ssr := newS3OACPolicyStatement("assets", "1", "E1", s3StaticObjects)
	if !slices.Equal(ssr.Action, []string{"s3:GetObject"}) ||
		!slices.Equal(ssr.Resource, []string{"arn:aws:s3:::assets/_next/static/*"}) {
		t.Errorf("ssr = %+v", ssr)
	}

	export := newS3OACPolicyStatement("assets", "1", "E1", s3AllObjects)
	if !slices.Equal(export.Action, []string{"s3:GetObject"}) ||
		!slices.Equal(export.Resource, []string{"arn:aws:s3:::assets/*"}) {
		t.Errorf("export = %+v", export)
	}
}

func TestIsOACBucketPolicyStatement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		stmt any
		want bool
	}{
		{name: "ours", stmt: map[string]any{"Sid": "AllowCloudFrontServicePrincipal"}, want: true},
		{name: "other sid", stmt: map[string]any{"Sid": "Other"}, want: false},
		{name: "not an object", stmt: "x", want: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := isOACBucketPolicyStatement(testCase.stmt); got != testCase.want {
				t.Fatalf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

// fakeS3BucketPolicyEditor is an in-memory s3BucketPolicyEditor.
type fakeS3BucketPolicyEditor struct {
	policy    *string
	getErr    error
	putErr    error
	putPolicy string
}

func (f *fakeS3BucketPolicyEditor) GetBucketPolicy(
	_ context.Context, _ *s3.GetBucketPolicyInput, _ ...func(*s3.Options),
) (*s3.GetBucketPolicyOutput, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}

	return &s3.GetBucketPolicyOutput{Policy: f.policy}, nil
}

func (f *fakeS3BucketPolicyEditor) PutBucketPolicy(
	_ context.Context, params *s3.PutBucketPolicyInput, _ ...func(*s3.Options),
) (*s3.PutBucketPolicyOutput, error) {
	f.putPolicy = aws.ToString(params.Policy)
	if f.putErr != nil {
		return nil, f.putErr
	}

	return &s3.PutBucketPolicyOutput{}, nil
}

func TestUpdateS3BucketPolicyForOACWith(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		editor       *fakeS3BucketPolicyEditor
		wantErr      error
		wantRetained string
	}{
		{
			name: "keeps other statements",
			editor: &fakeS3BucketPolicyEditor{
				policy:    aws.String(`{"Statement":[{"Sid":"Mine"}]}`),
				getErr:    nil,
				putErr:    nil,
				putPolicy: "",
			},
			wantErr:      nil,
			wantRetained: `"Sid":"Mine"`,
		},
		{
			name:         "no existing policy",
			editor:       &fakeS3BucketPolicyEditor{policy: nil, getErr: errStubS3Failure, putErr: nil, putPolicy: ""},
			wantErr:      nil,
			wantRetained: "",
		},
		{
			name:         "put fails",
			editor:       &fakeS3BucketPolicyEditor{policy: nil, getErr: nil, putErr: errStubS3Failure, putPolicy: ""},
			wantErr:      errStubS3Failure,
			wantRetained: "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			provider := NewAWSProvider(false)
			provider.accountID = "123456789012"

			err := provider.updateS3BucketPolicyForOACWith(context.Background(), testCase.editor, "assets", "E2ABCDEFGHIJ",
				s3StaticObjects)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			put := testCase.editor.putPolicy
			if !strings.Contains(put, `"AWS:SourceArn":"arn:aws:cloudfront::123456789012:distribution/E2ABCDEFGHIJ"`) {
				t.Fatalf("policy missing OAC condition: %s", put)
			}

			if testCase.wantRetained != "" && !strings.Contains(put, testCase.wantRetained) {
				t.Fatalf("policy dropped %s: %s", testCase.wantRetained, put)
			}
		})
	}
}

func TestUpdateS3BucketPolicyForOACWrapper(t *testing.T) {
	t.Parallel()

	provider := newProviderWithStubbedAWSHTTP(t, failEveryAWSRequest)

	err := provider.updateS3BucketPolicyForOAC(context.Background(), "assets", "E2ABCDEFGHIJ", s3StaticObjects)
	if err == nil || !strings.Contains(err.Error(), "failed to update S3 bucket policy for OAC") {
		t.Fatalf("err = %v", err)
	}
}

func TestFormatBytes(t *testing.T) {
	t.Parallel()

	tests := map[int64]string{
		0:                 "0 B",
		1023:              "1023 B",
		1024:              "1.0 KB",
		1536:              "1.5 KB",
		1024 * 1024:       "1.0 MB",
		5*1024*1024 + 512: "5.0 MB",
	}

	for size, want := range tests {
		if got := formatBytes(size); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", size, got, want)
		}
	}
}

func TestDeploymentManifestNormalizeAndAppend(t *testing.T) {
	t.Parallel()

	manifest := newEmptyDeploymentManifest()
	manifest.Deployments = []string{"k1", "k2"}

	manifest.normalize()

	if manifest.SchemaVersion != 2 || manifest.Deployments != nil || len(manifest.Entries) != 2 ||
		manifest.Entries[1].S3Key != "k2" {
		t.Fatalf("normalized manifest = %+v", manifest)
	}

	dropped := make([]DeploymentEntry, 0, manifestMaxHistory)

	for i := range manifestMaxHistory + 2 {
		dropped = append(dropped, manifest.appendEntry(
			DeploymentEntry{S3Bucket: "", S3Key: fmt.Sprintf("n%d", i), GitCommit: "", GitDirty: false, GeneratedAt: ""})...)
	}

	if manifest.Active != "n6" {
		t.Fatalf("active = %q, want the newest entry n6", manifest.Active)
	}

	if len(dropped) != 4 || dropped[0].S3Key != "k1" || dropped[3].S3Key != "n1" {
		t.Fatalf("dropped = %+v, want k1, k2, n0, n1", dropped)
	}

	if len(manifest.Entries) != manifestMaxHistory {
		t.Fatalf("entries = %d, want %d", len(manifest.Entries), manifestMaxHistory)
	}

	if manifest.Entries[len(manifest.Entries)-1].S3Key != "n6" || manifest.Entries[0].S3Key != "n2" {
		t.Fatalf("trimmed wrong end: %+v", manifest.Entries)
	}
}

func rollbackHistory(commits ...string) []DeploymentEntry {
	history := make([]DeploymentEntry, 0, len(commits))
	for i, commit := range commits {
		history = append(history, DeploymentEntry{
			S3Bucket:    "",
			S3Key:       fmt.Sprintf("k%d", i),
			GitCommit:   commit,
			GitDirty:    false,
			GeneratedAt: "",
		})
	}

	return history
}

func TestSelectRollbackTarget(t *testing.T) {
	t.Parallel()

	history := rollbackHistory("aaa1111", "bbb2222", "AAA3333", "ccc4444")

	tests := []struct {
		name    string
		history []DeploymentEntry
		active  string
		opts    core.RollbackOptions
		wantKey string
		wantErr error
		wantMsg string
	}{
		{
			name:    "empty history",
			history: nil,
			active:  "",
			opts:    core.RollbackOptions{Steps: 0, ToCommit: ""},
			wantKey: "",
			wantErr: errNoLambdaDeploymentHistory,
			wantMsg: "no deployment history available; ship your app first",
		},
		{
			name:    "default one step",
			history: history,
			active:  "",
			opts:    core.RollbackOptions{Steps: 0, ToCommit: ""},
			wantKey: "k2",
			wantErr: nil,
			wantMsg: "",
		},
		{
			name:    "two steps",
			history: history,
			active:  "",
			opts:    core.RollbackOptions{Steps: 2, ToCommit: ""},
			wantKey: "k1",
			wantErr: nil,
			wantMsg: "",
		},
		{
			name:    "too many steps",
			history: history,
			active:  "",
			opts:    core.RollbackOptions{Steps: 4, ToCommit: ""},
			wantKey: "",
			wantErr: errRollbackHistoryTooShort,
			wantMsg: "not enough deployment history to rollback 4 step(s) (found 4 at or before the active one, need at least 5). " +
				"Ship your app more times or use a smaller --steps",
		},
		{
			name:    "commit prefix picks newest match, case-insensitive",
			history: history,
			active:  "",
			opts:    core.RollbackOptions{Steps: 0, ToCommit: " aaa "},
			wantKey: "k2",
			wantErr: nil,
			wantMsg: "",
		},
		{
			name:    "active commit is never returned",
			history: history,
			active:  "",
			opts:    core.RollbackOptions{Steps: 0, ToCommit: "ccc"},
			wantKey: "",
			wantErr: errRollbackCommitNotInHistory,
			wantMsg: `commit "ccc" not found in deployment history (retention=5). Older deployments may have been pruned`,
		},
		{
			name:    "after a rollback, one step walks back from the active entry",
			history: history,
			active:  "k2",
			opts:    core.RollbackOptions{Steps: 1, ToCommit: ""},
			wantKey: "k1",
			wantErr: nil,
			wantMsg: "",
		},
		{
			name:    "after a rollback, steps count from the active entry",
			history: history,
			active:  "k1",
			opts:    core.RollbackOptions{Steps: 2, ToCommit: ""},
			wantKey: "",
			wantErr: errRollbackHistoryTooShort,
			wantMsg: "not enough deployment history to rollback 2 step(s) (found 2 at or before the active one, " +
				"need at least 3). Ship your app more times or use a smaller --steps",
		},
		{
			name:    "after a rollback, a newer commit can be rolled forward to",
			history: history,
			active:  "k1",
			opts:    core.RollbackOptions{Steps: 0, ToCommit: "ccc"},
			wantKey: "k3",
			wantErr: nil,
			wantMsg: "",
		},
		{
			name:    "the active commit is skipped after a rollback",
			history: history,
			active:  "k1",
			opts:    core.RollbackOptions{Steps: 0, ToCommit: "bbb"},
			wantKey: "",
			wantErr: errRollbackCommitNotInHistory,
			wantMsg: `commit "bbb" not found in deployment history (retention=5). Older deployments may have been pruned`,
		},
		{
			name:    "an active key no longer in history means the newest",
			history: history,
			active:  "gone",
			opts:    core.RollbackOptions{Steps: 0, ToCommit: ""},
			wantKey: "k2",
			wantErr: nil,
			wantMsg: "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := selectRollbackTarget(testCase.history, testCase.active, testCase.opts)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if err != nil && err.Error() != testCase.wantMsg {
				t.Fatalf("message = %q, want %q", err.Error(), testCase.wantMsg)
			}

			if got.S3Key != testCase.wantKey {
				t.Fatalf("target = %q, want %q", got.S3Key, testCase.wantKey)
			}
		})
	}
}

func TestShortCommit(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"":                 "nogit",
		"abc":              "abc",
		"abcdef1":          "abcdef1",
		"abcdef1234567890": "abcdef1",
	}

	for input, want := range tests {
		if got := shortCommit(input); got != want {
			t.Errorf("shortCommit(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestDeploymentKeysAndEntry(t *testing.T) {
	t.Parallel()

	deployedAt := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.FixedZone("x", 3600))
	if got := deploymentZipKey("fn", deployedAt, "abcdef123"); got != "deployments/fn/20260304T040607Z-abcdef1.zip" {
		t.Errorf("zip key = %q", got)
	}

	if got := deploymentManifestKey("fn"); got != "deployments/fn/history.json" {
		t.Errorf("manifest key = %q", got)
	}

	if got := newDeploymentEntry("k", nil); got.GitCommit != "" || got.S3Key != "k" {
		t.Errorf("entry without meta = %+v", got)
	}

	meta := newS3TestGitMeta("abc", true, "2026-01-01")
	if got := newDeploymentEntry("k", meta); got.GitCommit != "abc" || !got.GitDirty || got.GeneratedAt != "2026-01-01" {
		t.Errorf("entry with meta = %+v", got)
	}
}

// fakeS3DeploymentStore is an in-memory s3DeploymentStore keyed by object key.
type fakeS3DeploymentStore struct {
	objects map[string][]byte
	// other holds objects of buckets other than the one under test, by
	// bucket then key.
	other       map[string]map[string][]byte
	getErr      error
	putErrByKey map[string]error
	bodyCloses  int
	deleted     []string
}

func newFakeS3DeploymentStore() *fakeS3DeploymentStore {
	return &fakeS3DeploymentStore{
		objects:     map[string][]byte{},
		other:       map[string]map[string][]byte{},
		getErr:      nil,
		putErrByKey: map[string]error{},
		bodyCloses:  0,
		deleted:     nil,
	}
}

func (f *fakeS3DeploymentStore) PutObject(
	_ context.Context, params *s3.PutObjectInput, _ ...func(*s3.Options),
) (*s3.PutObjectOutput, error) {
	key := aws.ToString(params.Key)

	err := f.putErrByKey[key]
	if err != nil {
		return nil, err
	}

	body, err := io.ReadAll(params.Body)
	if err != nil {
		return nil, fmt.Errorf("fake s3: read body: %w", err)
	}

	f.objects[key] = body

	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3DeploymentStore) DeleteObject(
	_ context.Context, params *s3.DeleteObjectInput, _ ...func(*s3.Options),
) (*s3.DeleteObjectOutput, error) {
	f.deleted = append(f.deleted, aws.ToString(params.Bucket)+"/"+aws.ToString(params.Key))
	delete(f.objects, aws.ToString(params.Key))

	return &s3.DeleteObjectOutput{}, nil
}

func (f *fakeS3DeploymentStore) GetObject(
	_ context.Context, params *s3.GetObjectInput, _ ...func(*s3.Options),
) (*s3.GetObjectOutput, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}

	objects := f.objects
	if bucket, ok := f.other[aws.ToString(params.Bucket)]; ok {
		objects = bucket
	}

	body, ok := objects[aws.ToString(params.Key)]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}

	return &s3.GetObjectOutput{Body: &countingReadCloser{Reader: strings.NewReader(string(body)), closes: &f.bodyCloses}}, nil
}

type countingReadCloser struct {
	io.Reader

	closes *int
}

func (c *countingReadCloser) Close() error {
	*c.closes++

	return nil
}

func readStoredManifest(t *testing.T, store *fakeS3DeploymentStore) deploymentManifest {
	t.Helper()

	var manifest deploymentManifest

	err := json.Unmarshal(store.objects["deployments/fn/history.json"], &manifest)
	if err != nil {
		t.Fatalf("decode stored manifest: %v", err)
	}

	return manifest
}

func TestStageLambdaZipWith(t *testing.T) {
	t.Parallel()

	deployedAt := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	meta := newS3TestGitMeta("deadbeef99", true, "gen")
	wantKey := "deployments/fn/20260102T030405Z-deadbee.zip"

	store := newFakeS3DeploymentStore()

	entry, err := NewAWSProvider(false).stageLambdaZipWith(
		context.Background(), store, "bucket", "fn", writeTestAsset(t, "fn.zip", "zip-bytes"), meta, deployedAt)
	if err != nil {
		t.Fatalf("stageLambdaZipWith: %v", err)
	}

	if entry.S3Key != wantKey || entry.S3Bucket != "bucket" || entry.GitCommit != "deadbeef99" || !entry.GitDirty ||
		entry.GeneratedAt != "gen" || string(store.objects[wantKey]) != "zip-bytes" {
		t.Fatalf("entry = %+v, stored = %q", entry, store.objects[wantKey])
	}

	// Staging must not touch the history: the code is not live yet.
	if _, ok := store.objects["deployments/fn/history.json"]; ok {
		t.Fatal("staging wrote the history manifest before the code went live")
	}
}

func TestRecordLiveDeploymentWith(t *testing.T) {
	t.Parallel()

	entry := DeploymentEntry{
		S3Bucket: "bucket", S3Key: "deployments/fn/new.zip", GitCommit: "deadbeef99", GitDirty: true, GeneratedAt: "gen",
	}

	tests := []struct {
		name        string
		existing    string
		wantEntries int
	}{
		{name: "no manifest yet", existing: "", wantEntries: 1},
		{name: "corrupt manifest is reset", existing: "{broken", wantEntries: 1},
		{name: "legacy v1 manifest is migrated", existing: `{"deployments":["old1","old2"]}`, wantEntries: 3},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			store := newFakeS3DeploymentStore()
			if testCase.existing != "" {
				store.objects["deployments/fn/history.json"] = []byte(testCase.existing)
			}

			err := NewAWSProvider(false).recordLiveDeploymentWith(
				context.Background(), store, deployBuckets{current: "bucket", legacy: ""}, "fn", entry)
			if err != nil {
				t.Fatalf("recordLiveDeploymentWith: %v", err)
			}

			manifest := readStoredManifest(t, store)
			if manifest.SchemaVersion != 2 || len(manifest.Entries) != testCase.wantEntries ||
				manifest.Active != entry.S3Key {
				t.Fatalf("manifest = %+v", manifest)
			}

			if last := manifest.Entries[len(manifest.Entries)-1]; last != entry {
				t.Fatalf("last entry = %+v", last)
			}

			if testCase.existing != "" && store.bodyCloses != 1 {
				t.Fatalf("manifest body closes = %d, want 1", store.bodyCloses)
			}
		})
	}
}

// Item 7: deploy zips moved from the assets bucket (which CloudFront reads)
// to a private deploys bucket. The first deploy after the move carries the
// old history over, so rollback still reaches zips in the assets bucket.
func TestRecordLiveDeploymentCarriesLegacyHistory(t *testing.T) {
	t.Parallel()

	store := newFakeS3DeploymentStore()
	store.other["assets"] = map[string][]byte{
		"deployments/fn/history.json": []byte(`{"schema_version":2,"entries":[{"s3_key":"deployments/fn/old.zip"}]}`),
	}

	err := NewAWSProvider(false).recordLiveDeploymentWith(context.Background(), store,
		deployBuckets{current: "deploys", legacy: "assets"}, "fn",
		DeploymentEntry{S3Bucket: "deploys", S3Key: "deployments/fn/new.zip", GitCommit: "", GitDirty: false, GeneratedAt: ""})
	if err != nil {
		t.Fatal(err)
	}

	manifest := readStoredManifest(t, store)
	if len(manifest.Entries) != 2 || manifest.Entries[0].S3Bucket != "assets" ||
		manifest.Entries[0].S3Key != "deployments/fn/old.zip" || manifest.Entries[1].S3Bucket != "deploys" {
		t.Fatalf("manifest = %+v", manifest.Entries)
	}
}

// A history that cannot be read (throttled, denied, a network error) must
// not be treated as empty: the write would replace five entries with one.
func TestRecordLiveDeploymentKeepsHistoryOnReadError(t *testing.T) {
	t.Parallel()

	stored := `{"schema_version":2,"entries":[{"s3_key":"a"},{"s3_key":"b"},{"s3_key":"c"}]}`
	store := newFakeS3DeploymentStore()
	store.objects["deployments/fn/history.json"] = []byte(stored)
	store.getErr = errStubS3Failure

	err := NewAWSProvider(false).recordLiveDeploymentWith(context.Background(), store,
		deployBuckets{current: "bucket", legacy: "assets"}, "fn",
		DeploymentEntry{S3Bucket: "bucket", S3Key: "new", GitCommit: "", GitDirty: false, GeneratedAt: ""})
	if !errors.Is(err, errStubS3Failure) {
		t.Fatalf("err = %v, want the read error", err)
	}

	if got := string(store.objects["deployments/fn/history.json"]); got != stored {
		t.Fatalf("history was overwritten after a failed read: %s", got)
	}
}

func TestRecordLiveDeploymentDeletesPrunedZips(t *testing.T) {
	t.Parallel()

	store := newFakeS3DeploymentStore()
	store.objects["deployments/fn/history.json"] = []byte(`{"schema_version":2,"entries":[` +
		`{"s3_bucket":"assets","s3_key":"k0"},{"s3_bucket":"bucket","s3_key":"k1"},{"s3_bucket":"bucket","s3_key":"k2"},` +
		`{"s3_bucket":"bucket","s3_key":"k3"},{"s3_bucket":"bucket","s3_key":"k4"}]}`)

	err := NewAWSProvider(false).recordLiveDeploymentWith(context.Background(), store,
		deployBuckets{current: "bucket", legacy: ""}, "fn",
		DeploymentEntry{S3Bucket: "bucket", S3Key: "k5", GitCommit: "", GitDirty: false, GeneratedAt: ""})
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(store.deleted, []string{"assets/k0"}) {
		t.Fatalf("deleted = %v, want only the pruned zip assets/k0", store.deleted)
	}

	if manifest := readStoredManifest(t, store); len(manifest.Entries) != manifestMaxHistory ||
		manifest.Entries[0].S3Key != "k1" {
		t.Fatalf("manifest = %+v", manifest.Entries)
	}
}

func TestStageAndRecordErrors(t *testing.T) {
	t.Parallel()

	deployedAt := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	zipKey := "deployments/fn/20260102T030405Z-nogit.zip"

	t.Run("zip missing", func(t *testing.T) {
		t.Parallel()

		_, err := NewAWSProvider(false).stageLambdaZipWith(context.Background(), newFakeS3DeploymentStore(),
			"bucket", "fn", filepath.Join(t.TempDir(), "missing.zip"), nil, deployedAt)
		if err == nil || !strings.Contains(err.Error(), "failed to open lambda zip") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("zip upload fails", func(t *testing.T) {
		t.Parallel()

		store := newFakeS3DeploymentStore()
		store.putErrByKey[zipKey] = errStubS3Failure

		entry, err := NewAWSProvider(false).stageLambdaZipWith(context.Background(), store,
			"bucket", "fn", writeTestAsset(t, "fn.zip", "z"), nil, deployedAt)
		if !errors.Is(err, errStubS3Failure) || entry.S3Key != "" {
			t.Fatalf("entry = %+v, err = %v", entry, err)
		}
	})

	t.Run("manifest upload fails", func(t *testing.T) {
		t.Parallel()

		store := newFakeS3DeploymentStore()
		store.putErrByKey["deployments/fn/history.json"] = errStubS3Failure

		err := NewAWSProvider(false).recordLiveDeploymentWith(context.Background(), store,
			deployBuckets{current: "bucket", legacy: ""}, "fn",
			DeploymentEntry{S3Bucket: "bucket", S3Key: zipKey, GitCommit: "", GitDirty: false, GeneratedAt: ""})
		if !errors.Is(err, errStubS3Failure) || !strings.Contains(err.Error(), "failed to update deployment manifest") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestUploadLambdaZipUnreadableBody(t *testing.T) {
	t.Parallel()

	// A directory opens and stats fine, but reading it as the request body
	// fails, which must surface as an upload error.
	err := NewAWSProvider(false).uploadLambdaZip(
		context.Background(), newFakeS3DeploymentStore(), "bucket", "k", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "failed to upload lambda zip to S3") {
		t.Fatalf("err = %v, want an upload error for a directory", err)
	}
}

type failingCloser struct{}

func (failingCloser) Close() error {
	return errStubCloseFailure
}

func TestCloseAfterS3ReadLogsFailure(t *testing.T) {
	t.Parallel()

	// Must not panic or return anything; the failure is only logged.
	NewAWSProvider(false).closeAfterS3Read(failingCloser{}, "thing")
}

func TestReadDeploymentHistory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		stored   string
		getErr   error
		wantKeys []string
		wantMsg  string
	}{
		{
			name:     "v2 manifest",
			stored:   `{"schema_version":2,"entries":[{"s3_key":"a","git_commit":"c1"}]}`,
			getErr:   nil,
			wantKeys: []string{"a"},
			wantMsg:  "",
		},
		{
			name:     "legacy manifest",
			stored:   `{"deployments":["x","y"]}`,
			getErr:   nil,
			wantKeys: []string{"x", "y"},
			wantMsg:  "",
		},
		{
			name:     "missing manifest",
			stored:   "",
			getErr:   errStubS3Failure,
			wantKeys: nil,
			wantMsg:  "no deployment history found",
		},
		{
			name:     "corrupt manifest",
			stored:   "{nope",
			getErr:   nil,
			wantKeys: nil,
			wantMsg:  "failed to parse deployment manifest",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			store := newFakeS3DeploymentStore()
			store.getErr = testCase.getErr
			store.objects["deployments/fn/history.json"] = []byte(testCase.stored)

			manifest, err := NewAWSProvider(false).readDeploymentHistory(context.Background(), store, "bucket", "fn")
			if testCase.wantMsg != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantMsg) {
					t.Fatalf("err = %v, want %q", err, testCase.wantMsg)
				}

				return
			}

			if err != nil {
				t.Fatalf("readDeploymentHistory: %v", err)
			}

			keys := make([]string, 0, len(manifest.Entries))
			for _, entry := range manifest.Entries {
				keys = append(keys, entry.S3Key)
			}

			if strings.Join(keys, ",") != strings.Join(testCase.wantKeys, ",") {
				t.Fatalf("keys = %v, want %v", keys, testCase.wantKeys)
			}
		})
	}
}

func TestDeploymentHistoryWrappersViaStubbedS3(t *testing.T) {
	t.Parallel()

	stored := map[string]string{}
	provider := newProviderWithStubbedAWSHTTP(t, func(writer http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodPut:
			body, err := io.ReadAll(req.Body)
			if err != nil {
				writer.WriteHeader(http.StatusInternalServerError)

				return
			}

			stored[req.URL.Path] = string(body)

			writer.WriteHeader(http.StatusOK)
		case http.MethodGet:
			body, ok := stored[req.URL.Path]
			if !ok {
				writer.WriteHeader(http.StatusNotFound)

				return
			}

			_, err := io.WriteString(writer, body)
			if err != nil {
				writer.WriteHeader(http.StatusInternalServerError)
			}
		default:
			writer.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	zipPath := writeTestAsset(t, "fn.zip", "zip")
	meta := newS3TestGitMeta("abcdef123", false, "")

	entry, err := provider.stageLambdaZipToS3(context.Background(), "bucket", "fn", zipPath, meta)
	if err != nil {
		t.Fatalf("stageLambdaZipToS3: %v", err)
	}

	key := entry.S3Key
	if !strings.HasSuffix(key, "-abcdef1.zip") { // gitleaks:allow (an S3 object key ending in a short git SHA, not a credential)
		t.Fatalf("key = %q", key)
	}

	err = provider.recordLiveDeployment(context.Background(), deployBuckets{current: "bucket", legacy: "legacy"}, "fn", entry)
	if err != nil {
		t.Fatalf("recordLiveDeployment: %v", err)
	}

	history, err := provider.getLambdaDeploymentHistory(context.Background(), "bucket", "legacy", "fn")
	if err != nil {
		t.Fatalf("getLambdaDeploymentHistory: %v", err)
	}

	if len(history.Entries) != 1 || history.Entries[0].S3Key != key || history.Entries[0].S3Bucket != "bucket" ||
		history.Active != key {
		t.Fatalf("history = %+v", history)
	}
}

// failingHistoryStore is a fakeS3DeploymentStore whose reads of one bucket
// and deletes of one key fail.
type failingHistoryStore struct {
	*fakeS3DeploymentStore

	failReadBucket string
	failDeleteKey  string
}

func (f *failingHistoryStore) GetObject(
	ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options),
) (*s3.GetObjectOutput, error) {
	if aws.ToString(params.Bucket) == f.failReadBucket {
		return nil, errStubS3Failure
	}

	return f.fakeS3DeploymentStore.GetObject(ctx, params, optFns...)
}

func (f *failingHistoryStore) DeleteObject(
	ctx context.Context, params *s3.DeleteObjectInput, optFns ...func(*s3.Options),
) (*s3.DeleteObjectOutput, error) {
	if aws.ToString(params.Key) == f.failDeleteKey {
		f.deleted = append(f.deleted, aws.ToString(params.Bucket)+"/"+aws.ToString(params.Key))

		return nil, errStubS3Failure
	}

	return f.fakeS3DeploymentStore.DeleteObject(ctx, params, optFns...)
}

// A legacy history that cannot be read must fail the record rather than
// start a fresh history that drops every older rollback target.
func TestRecordLiveDeploymentFailsOnUnreadableLegacyHistory(t *testing.T) {
	t.Parallel()

	store := &failingHistoryStore{
		fakeS3DeploymentStore: newFakeS3DeploymentStore(), failReadBucket: "assets", failDeleteKey: "",
	}

	err := NewAWSProvider(false).recordLiveDeploymentWith(context.Background(), store,
		deployBuckets{current: "deploys", legacy: "assets"}, "fn",
		DeploymentEntry{S3Bucket: "deploys", S3Key: "new", GitCommit: "", GitDirty: false, GeneratedAt: ""})
	if !errors.Is(err, errStubS3Failure) || !strings.Contains(err.Error(), "s3://assets/deployments/fn/history.json") {
		t.Fatalf("err = %v, want the legacy read error naming s3://assets", err)
	}

	if _, ok := store.objects["deployments/fn/history.json"]; ok {
		t.Fatal("a history was written although the legacy history could not be read")
	}
}

func TestDeletePrunedDeploymentZips(t *testing.T) {
	t.Parallel()

	store := &failingHistoryStore{
		fakeS3DeploymentStore: newFakeS3DeploymentStore(), failReadBucket: "", failDeleteKey: "broken.zip",
	}

	entry := func(bucket, key string) DeploymentEntry {
		return DeploymentEntry{S3Bucket: bucket, S3Key: key, GitCommit: "", GitDirty: false, GeneratedAt: ""}
	}

	dropped := []DeploymentEntry{
		entry("", "no-bucket.zip"),
		entry("deploys", ""),
		entry("deploys", "still-kept.zip"),
		entry("deploys", "broken.zip"),
		entry("deploys", "old.zip"),
	}
	kept := []DeploymentEntry{entry("deploys", "still-kept.zip")}

	var logs bytes.Buffer

	prov := NewAWSProvider(true)
	prov.log.SetOutput(&logs)

	prov.deletePrunedDeploymentZips(context.Background(), store, dropped, kept)

	// Entries without a bucket or key, and zips a kept entry still names,
	// are left alone; a failed delete does not stop the next one.
	if want := []string{"deploys/broken.zip", "deploys/old.zip"}; !slices.Equal(store.deleted, want) {
		t.Fatalf("deleted = %v, want %v", store.deleted, want)
	}

	if !strings.Contains(logs.String(), "Could not delete the old deploy zip s3://deploys/broken.zip") {
		t.Errorf("logs do not warn about the failed delete:\n%s", logs.String())
	}

	if !strings.Contains(logs.String(), "Deleted old deploy zip s3://deploys/old.zip") {
		t.Errorf("logs do not report the deleted zip:\n%s", logs.String())
	}
}

func TestIsS3NotFound(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"no such key", &s3types.NoSuchKey{}, true},
		{"typed not found", &s3types.NotFound{}, true},
		{"wrapped not found", fmt.Errorf("head: %w", &s3types.NotFound{}), true},
		{"generic not found code", &smithy.GenericAPIError{Code: "NotFound"}, true},
		{"no such bucket", &s3types.NoSuchBucket{}, true},
		{"denied", &smithy.GenericAPIError{Code: "AccessDenied"}, false},
		{"plain", errStubS3Failure, false},
	}

	for _, testCase := range cases {
		if got := isS3NotFound(testCase.err); got != testCase.want {
			t.Errorf("%s: got %v, want %v", testCase.name, got, testCase.want)
		}
	}
}
