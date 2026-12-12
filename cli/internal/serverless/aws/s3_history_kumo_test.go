//go:build kumo

// Deploy history against kumo's S3. Run with: mage testKumo, or
//
//	KUMO_ENDPOINT=http://localhost:4566 go test -tags=kumo ./cli/internal/serverless/aws/ -run Kumo
//
// No AWS account or credentials are involved.

package aws

import (
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
)

// kumoS3 is a path-style S3 client for the kumo provider, with a fresh bucket.
func kumoS3(t *testing.T, prov *AWSProvider) (client *s3.Client, bucket string) {
	t.Helper()

	client = s3.NewFromConfig(prov.cfg, func(o *s3.Options) { o.UsePathStyle = true })
	bucket = "nd-history-" + strconv.FormatInt(time.Now().UnixNano(), 36)

	_, err := client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatalf("create bucket: %v", err)
	}

	return client, bucket
}

// kumoObjectExists reports whether bucket/key is there.
func kumoObjectExists(t *testing.T, client *s3.Client, bucket, key string) bool {
	t.Helper()

	_, err := client.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err == nil {
		return true
	}

	if _, ok := errors.AsType[*s3types.NotFound](err); ok {
		return false
	}

	t.Fatalf("head %s: %v", key, err)

	return false
}

// Six deploys keep five history entries and delete the zip that fell out;
// the legacy bucket does not exist, which counts as no legacy history.
func TestKumoDeployHistoryPrunesOldZips(t *testing.T) {
	prov := kumoProvider(t)
	client, bucket := kumoS3(t, prov)
	buckets := deployBuckets{current: bucket, legacy: bucket + "-missing-legacy"}
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	keys := make([]string, 0, manifestMaxHistory+1)

	for deploy := range manifestMaxHistory + 1 {
		meta := newS3TestGitMeta(fmt.Sprintf("c%06d", deploy), false, "")

		entry, err := prov.stageLambdaZipWith(t.Context(), client, bucket, "fn",
			writeTestAsset(t, "fn.zip", "zip"), meta, start.Add(time.Duration(deploy)*time.Minute))
		if err != nil {
			t.Fatalf("stage %d: %v", deploy, err)
		}

		err = prov.recordLiveDeploymentWith(t.Context(), client, buckets, "fn", entry)
		if err != nil {
			t.Fatalf("record %d: %v", deploy, err)
		}

		keys = append(keys, entry.S3Key)
	}

	manifest, err := prov.readDeploymentHistory(t.Context(), client, bucket, "fn")
	if err != nil {
		t.Fatal(err)
	}

	if len(manifest.Entries) != manifestMaxHistory || manifest.Entries[0].S3Key != keys[1] ||
		manifest.Active != keys[len(keys)-1] {
		t.Fatalf("history = %+v", manifest)
	}

	if kumoObjectExists(t, client, bucket, keys[0]) {
		t.Fatalf("pruned zip %s is still in the bucket", keys[0])
	}

	for _, key := range keys[1:] {
		if !kumoObjectExists(t, client, bucket, key) {
			t.Fatalf("kept zip %s was deleted", key)
		}
	}
}

// After a rollback the history names the rolled-back-to entry as active, so
// a second rollback walks further back instead of picking the same target.
func TestKumoRollbackMovesActiveEntry(t *testing.T) {
	prov := kumoProvider(t)
	client, bucket := kumoS3(t, prov)
	buckets := deployBuckets{current: bucket, legacy: ""}
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	for i := range 3 {
		entry, err := prov.stageLambdaZipWith(t.Context(), client, bucket, "fn",
			writeTestAsset(t, "fn.zip", "zip"), newS3TestGitMeta(fmt.Sprintf("c%06d", i), false, ""),
			start.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}

		err = prov.recordLiveDeploymentWith(t.Context(), client, buckets, "fn", entry)
		if err != nil {
			t.Fatal(err)
		}
	}

	opts := core.RollbackOptions{Steps: 1, ToCommit: ""}

	for _, wantCommit := range []string{"c000001", "c000000"} {
		history, err := prov.readDeploymentHistory(t.Context(), client, bucket, "fn")
		if err != nil {
			t.Fatal(err)
		}

		target, err := selectRollbackTarget(history.Entries, history.Active, opts)
		if err != nil {
			t.Fatalf("select: %v", err)
		}

		if target.GitCommit != wantCommit {
			t.Fatalf("rollback target = %s, want %s", target.GitCommit, wantCommit)
		}

		err = markRollbackActive(t.Context(), client, bucket, "fn", history.Entries, target)
		if err != nil {
			t.Fatal(err)
		}
	}

	history, err := prov.readDeploymentHistory(t.Context(), client, bucket, "fn")
	if err != nil {
		t.Fatal(err)
	}

	_, err = selectRollbackTarget(history.Entries, history.Active, opts)
	if !errors.Is(err, errRollbackHistoryTooShort) {
		t.Fatalf("third rollback err = %v, want %v", err, errRollbackHistoryTooShort)
	}
}
