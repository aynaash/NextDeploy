package serverless

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func TestProviderConstructors(t *testing.T) {
	t.Parallel()

	if NewAWSProvider(false) == nil {
		t.Error("NewAWSProvider returned nil")
	}

	if NewCloudflareProvider() == nil {
		t.Error("NewCloudflareProvider returned nil")
	}
}

func TestCloudflareNames(t *testing.T) {
	t.Parallel()

	if got := CloudflareWorkerName("Shop", ""); got != "shop-production" {
		t.Errorf("CloudflareWorkerName = %q", got)
	}

	if got := CloudflareAssetBucketName("shop", "staging"); got != "nextdeploy-shop-staging-assets" {
		t.Errorf("CloudflareAssetBucketName = %q", got)
	}
}

func TestBuildWorkerBundle_WrapsAdapterError(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "standalone")

	_, err := BuildWorkerBundle(context.Background(), missing, new(nextcore.NextCorePayload),
		new(config.NextDeployConfig), testLogger())
	if err == nil || !strings.HasPrefix(err.Error(), "build worker bundle: ") {
		t.Errorf("want wrapped adapter error, got %v", err)
	}
}
