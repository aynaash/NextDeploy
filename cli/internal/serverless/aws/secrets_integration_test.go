//go:build integration

// Integration tests for the Secrets Manager store, against real AWS.
//
// Run with: mage testIntegration
//
// Requires AWS credentials in the environment with permissions for
// secretsmanager:CreateSecret/UpdateSecret/GetSecretValue/DeleteSecret on
// the test secret name. Tests are namespaced under "nextdeploy/test/<rand>"
// and clean up on success.

package aws

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

func newTestProvider(t *testing.T) *AWSProvider {
	t.Helper()

	if os.Getenv("AWS_REGION") == "" && os.Getenv("AWS_DEFAULT_REGION") == "" {
		t.Skip("AWS_REGION not set; skipping integration test")
	}

	cfg, err := config.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatalf("load AWS config: %v", err)
	}

	provider := NewAWSProvider(false)
	provider.cfg = cfg
	provider.environment = "test"

	return provider
}

func uniqueAppName() string {
	return fmt.Sprintf("nd-it-%d-%s", time.Now().UnixNano(), strings.ToLower(rand.Text()[:6]))
}

// cleanupSecret runs from t.Cleanup, after t.Context() is canceled, so it
// detaches from that cancellation.
func cleanupSecret(t *testing.T, provider *AWSProvider, appName string) {
	t.Helper()

	client := secretsmanager.NewFromConfig(provider.cfg)

	_, err := client.DeleteSecret(context.WithoutCancel(t.Context()), &secretsmanager.DeleteSecretInput{
		SecretId:                   aws.String(provider.secretName(appName)),
		ForceDeleteWithoutRecovery: aws.Bool(true),
		RecoveryWindowInDays:       nil,
	})
	if err != nil {
		t.Logf("cleanup: delete secret for %s: %v", appName, err)
	}
}

func TestIntegration_SetGetUnset(t *testing.T) {
	provider := newTestProvider(t)
	app := uniqueAppName()

	t.Cleanup(func() { cleanupSecret(t, provider, app) })

	ctx := t.Context()

	err := provider.SetSecret(ctx, app, "FOO", "bar")
	if err != nil {
		t.Fatalf("SetSecret: %v", err)
	}

	got, err := provider.GetSecrets(ctx, app)
	if err != nil {
		t.Fatalf("GetSecrets: %v", err)
	}

	if got["FOO"] != "bar" {
		t.Errorf("expected FOO=bar, got %q", got["FOO"])
	}

	err = provider.UnsetSecret(ctx, app, "FOO")
	if err != nil {
		t.Fatalf("UnsetSecret: %v", err)
	}

	got, err = provider.GetSecrets(ctx, app)
	if err != nil {
		t.Fatalf("GetSecrets after unset: %v", err)
	}

	if _, ok := got["FOO"]; ok {
		t.Error("expected FOO to be unset, still present")
	}
}

func TestIntegration_DiffSkipsRedundantWrites(t *testing.T) {
	provider := newTestProvider(t)
	app := uniqueAppName()

	t.Cleanup(func() { cleanupSecret(t, provider, app) })

	ctx := t.Context()
	want := map[string]string{"A": "1", "B": "2"}

	err := provider.UpdateSecrets(ctx, app, want)
	if err != nil {
		t.Fatalf("first UpdateSecrets: %v", err)
	}

	// Second call with identical content must be a no-op (no new version).
	client := secretsmanager.NewFromConfig(provider.cfg)
	input := &secretsmanager.GetSecretValueInput{
		SecretId:     aws.String(provider.secretName(app)),
		VersionId:    nil,
		VersionStage: nil,
	}

	before, err := client.GetSecretValue(ctx, input)
	if err != nil {
		t.Fatalf("GetSecretValue before: %v", err)
	}

	err = provider.UpdateSecrets(ctx, app, want)
	if err != nil {
		t.Fatalf("second UpdateSecrets: %v", err)
	}

	after, err := client.GetSecretValue(ctx, input)
	if err != nil {
		t.Fatalf("GetSecretValue after: %v", err)
	}

	if aws.ToString(before.VersionId) != aws.ToString(after.VersionId) {
		t.Errorf("expected no new version on identical write; before=%s after=%s",
			aws.ToString(before.VersionId), aws.ToString(after.VersionId))
	}
}
