package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"

	"github.com/aynaash/nextdeploy/v2/shared"
)

const (
	// secretsMutateMaxAttempts bounds the compare-and-swap loop in
	// mutateSecrets so heavy contention cannot live-lock a deploy.
	secretsMutateMaxAttempts = 5
	// secretsManagerTagValueMaxLen is the Secrets Manager limit on a tag value.
	secretsManagerTagValueMaxLen = 256
	// secretsSyncedMessage is logged after every successful secret write.
	secretsSyncedMessage = "Secrets successfully synced to AWS."
)

// errSecretsConcurrentWriters is returned when mutateSecrets keeps losing the
// compare-and-swap race to other writers.
var errSecretsConcurrentWriters = errors.New("exceeded attempts due to concurrent writers")

// SetSecret performs an optimistic read-modify-write that survives concurrent
// writers. See mutateSecrets for the concurrency model.
func (p *AWSProvider) SetSecret(ctx context.Context, appName, key, value string) error {
	return p.mutateSecrets(ctx, appName, func(s map[string]string) (bool, error) {
		s[key] = value

		return true, nil
	})
}

// UnsetSecret performs an optimistic read-modify-write that survives concurrent
// writers. Returns nil if the key was already absent.
func (p *AWSProvider) UnsetSecret(ctx context.Context, appName, key string) error {
	return p.mutateSecrets(ctx, appName, func(s map[string]string) (bool, error) {
		if _, ok := s[key]; !ok {
			return false, nil // no-op.
		}

		delete(s, key)

		return true, nil
	})
}

// mutateSecrets implements optimistic concurrency for read-modify-write
// operations against AWS Secrets Manager.
//
// AWS Secrets Manager has no native conditional-write API on SecretString, so
// we approximate compare-and-swap with this loop:
//
//  1. GetSecretValue → record VersionId v1
//  2. Apply caller's mutation
//  3. GetSecretValue again → if VersionId == v1, write. If a different version
//     appeared, another writer raced us → retry from (1).
//
// A small race window remains between step 3 and the PUT, but it is orders of
// magnitude smaller than the original read-then-write. Bounded retries
// prevent live-lock under heavy contention.
//
// The mutator returns (changed bool, err) so a no-op (e.g. unsetting a key
// that does not exist) skips the write entirely.
func (p *AWSProvider) mutateSecrets(
	ctx context.Context,
	appName string,
	mutate func(map[string]string) (bool, error),
) error {
	client := secretsmanager.NewFromConfig(p.cfg)
	secretName := p.secretName(appName)

	for attempt := 1; attempt <= secretsMutateMaxAttempts; attempt++ {
		current, versionID, err := fetchSecretBlob(ctx, client, secretName)
		if err != nil {
			return err
		}

		changed, mErr := mutate(current)
		if mErr != nil {
			return mErr
		}

		if !changed {
			return nil
		}

		// Re-check version right before write. If another writer committed
		// between our initial fetch and now, retry the whole mutation.
		_, latestVersion, err := fetchSecretBlob(ctx, client, secretName)
		if err != nil {
			return err
		}

		if latestVersion != versionID {
			p.log.Warn("Concurrent write detected on %s (version %s → %s), retrying (%d/%d)...",
				secretName, versionID, latestVersion, attempt, secretsMutateMaxAttempts)

			continue
		}

		// mutateSecrets already holds the pre-image (pre-mutation `current`) and
		// has verified via CAS that the remote hasn't moved, so the diff-before-
		// write inside public UpdateSecrets would be pure waste here. Skip it by
		// calling writeSecretBlob directly.
		return p.writeSecretBlob(ctx, client, secretName, current)
	}

	return fmt.Errorf("mutateSecrets: %w: %d attempts on %s",
		errSecretsConcurrentWriters, secretsMutateMaxAttempts, secretName)
}

// fetchSecretBlob fetches the current secret map plus the AWSCURRENT VersionId.
// Missing secrets return an empty map and "" version (no error). Used by both
// the public GetSecrets path and the CAS loop in mutateSecrets.
func fetchSecretBlob(
	ctx context.Context,
	client *secretsmanager.Client,
	secretName string,
) (secrets map[string]string, versionID string, err error) {
	out, err := client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{
		SecretId: aws.String(secretName),
	})
	if err != nil {
		if _, ok := errors.AsType[*smtypes.ResourceNotFoundException](err); ok {
			return map[string]string{}, "", nil
		}

		return nil, "", fmt.Errorf("fetch secret %s: %w", secretName, err)
	}

	versionID = aws.ToString(out.VersionId)
	if out.SecretString == nil {
		return map[string]string{}, versionID, nil
	}

	err = json.Unmarshal([]byte(*out.SecretString), &secrets)
	if err != nil {
		return nil, "", fmt.Errorf("unmarshal secret %s: %w", secretName, err)
	}

	if secrets == nil {
		secrets = map[string]string{}
	}

	return secrets, versionID, nil
}

// GetSecrets returns the decoded secret map for appName. A secret that does
// not exist yet yields an empty map.
func (p *AWSProvider) GetSecrets(ctx context.Context, appName string) (map[string]string, error) {
	client := secretsmanager.NewFromConfig(p.cfg)

	secrets, _, err := fetchSecretBlob(ctx, client, p.secretName(appName))
	if err != nil {
		return nil, err
	}

	return secrets, nil
}

// UpdateSecrets is the public write entry point. It diffs against the remote
// blob first to avoid polluting version history and save API calls, then
// delegates to writeSecretBlob. Callers that already hold the pre-image
// (e.g. mutateSecrets) should call writeSecretBlob directly to skip the diff.
func (p *AWSProvider) UpdateSecrets(ctx context.Context, appName string, secrets map[string]string) error {
	p.log.Info("Syncing secrets to AWS Secrets Manager for app: %s...", appName)

	client := secretsmanager.NewFromConfig(p.cfg)
	secretName := p.secretName(appName)

	// Skip the write entirely if the remote already matches. Compares semantically
	// (map equality) rather than byte-for-byte so JSON key ordering doesn't cause
	// false diffs.
	existing, _, getErr := fetchSecretBlob(ctx, client, secretName)
	if getErr == nil && secretsEqual(existing, secrets) {
		p.log.Info("Secrets unchanged, skipping write to AWS.")

		return nil
	}

	if getErr == nil {
		p.warnRemoteOnlySecrets(existing, secrets)
	}

	return p.writeSecretBlob(ctx, client, secretName, secrets)
}

// warnRemoteOnlySecrets names the keys the write is about to delete: they
// are in Secrets Manager (set with `nextdeploy secrets set`, or in the
// console) but in no local source, and the local set replaces the remote
// one. Only names are logged, never values.
func (p *AWSProvider) warnRemoteOnlySecrets(remote, local map[string]string) {
	var removed []string

	for key := range remote {
		if _, ok := local[key]; !ok {
			removed = append(removed, key)
		}
	}

	if len(removed) == 0 {
		return
	}

	slices.Sort(removed)
	p.log.Warn("Removing %d secret(s) that exist only in Secrets Manager: %s. The local secret sources "+
		"(.env, secrets.files, Doppler, .nextdeploy/.env) replace the remote set on every ship; add these "+
		"keys to one of them to keep them.", len(removed), strings.Join(removed, ", "))
}

// writeSecretBlob marshals and writes the given map to Secrets Manager at
// secretName. Creates the secret if it doesn't exist, restores + retries if
// marked for deletion. No diffing — callers that need it should use
// UpdateSecrets.
func (p *AWSProvider) writeSecretBlob(
	ctx context.Context,
	client *secretsmanager.Client,
	secretName string,
	secrets map[string]string,
) error {
	secretString, err := json.Marshal(secrets)
	if err != nil {
		return fmt.Errorf("failed to marshal secrets: %w", err)
	}

	strVal := string(secretString)
	updateIn := p.secretUpdateInput(secretName, strVal)

	_, err = client.UpdateSecret(ctx, updateIn)
	if err == nil {
		p.refreshAuditTags(ctx, client, secretName)
		p.log.Info(secretsSyncedMessage)

		return nil
	}

	if _, ok := errors.AsType[*smtypes.ResourceNotFoundException](err); ok {
		return p.createSecretBlob(ctx, client, secretName, strVal)
	}

	if isSecretMarkedForDeletion(err) {
		return p.restoreAndUpdateSecret(ctx, client, secretName, updateIn)
	}

	return fmt.Errorf("failed to update secret %s: %w", secretName, err)
}

// secretUpdateInput builds the UpdateSecret request. KmsKeyId on UpdateSecret
// rotates the key on existing secrets; empty leaves the prior key in place
// (AWS treats omit as "no change").
func (p *AWSProvider) secretUpdateInput(secretName, secretString string) *secretsmanager.UpdateSecretInput {
	updateIn := &secretsmanager.UpdateSecretInput{
		SecretId:     aws.String(secretName),
		SecretString: aws.String(secretString),
	}
	if p.secretsKmsKeyID != "" {
		updateIn.KmsKeyId = aws.String(p.secretsKmsKeyID)
	}

	return updateIn
}

// createSecretBlob creates a brand-new secret holding secretString, tagged
// with the audit tags and encrypted with the configured KMS key if any.
func (p *AWSProvider) createSecretBlob(
	ctx context.Context,
	client *secretsmanager.Client,
	secretName, secretString string,
) error {
	p.log.Info("Secret %s does not exist, creating...", secretName)

	createIn := &secretsmanager.CreateSecretInput{
		Name:         aws.String(secretName),
		SecretString: aws.String(secretString),
		Tags:         p.auditTags(),
	}
	if p.secretsKmsKeyID != "" {
		createIn.KmsKeyId = aws.String(p.secretsKmsKeyID)
	}

	_, err := client.CreateSecret(ctx, createIn)
	if err != nil {
		return fmt.Errorf("failed to create secret: %w", err)
	}

	p.log.Info(secretsSyncedMessage)

	return nil
}

// restoreAndUpdateSecret restores a secret that is pending deletion and then
// replays the UpdateSecret call.
func (p *AWSProvider) restoreAndUpdateSecret(
	ctx context.Context,
	client *secretsmanager.Client,
	secretName string,
	updateIn *secretsmanager.UpdateSecretInput,
) error {
	p.log.Info("Secret %s is marked for deletion. Restoring...", secretName)

	_, err := client.RestoreSecret(ctx, &secretsmanager.RestoreSecretInput{
		SecretId: aws.String(secretName),
	})
	if err != nil {
		return fmt.Errorf("failed to restore secret: %w", err)
	}

	_, err = client.UpdateSecret(ctx, updateIn)
	if err != nil {
		return fmt.Errorf("failed to update secret after restoration: %w", err)
	}

	p.refreshAuditTags(ctx, client, secretName)
	p.log.Info(secretsSyncedMessage)

	return nil
}

// auditTags returns the LastDeployed* tags applied to every secret write.
// Versions in Secrets Manager are immutable and cannot be tagged individually,
// so these reflect only the latest write. Historical audit data lives in
// CloudTrail (TagResource + PutSecretValue events).
func (p *AWSProvider) auditTags() []smtypes.Tag {
	return []smtypes.Tag{
		{Key: aws.String("LastDeployedBy"), Value: aws.String(sanitizeTagValue(p.callerArn))},
		{Key: aws.String("LastGitCommit"), Value: aws.String(sanitizeTagValue(shared.Commit))},
		{Key: aws.String("LastDeployedAt"), Value: aws.String(time.Now().UTC().Format(time.RFC3339))},
		{Key: aws.String("ManagedBy"), Value: aws.String("nextdeploy")},
	}
}

// refreshAuditTags overwrites the LastDeployed* tags after an UpdateSecret.
// Best-effort: a missing secretsmanager:TagResource permission logs a warning
// but never fails the secret write.
func (p *AWSProvider) refreshAuditTags(ctx context.Context, client *secretsmanager.Client, secretName string) {
	_, err := client.TagResource(ctx, &secretsmanager.TagResourceInput{
		SecretId: aws.String(secretName),
		Tags:     p.auditTags(),
	})
	if err != nil {
		p.log.Warn("Audit tagging of %s failed (non-fatal, grant secretsmanager:TagResource to fix): %v", secretName, err)
	}
}

// sanitizeTagValue trims a tag value to the 256-char Secrets Manager limit
// and falls back to "unknown" on empty. Empty Value is rejected by the API.
func sanitizeTagValue(value string) string {
	if value == "" {
		return "unknown"
	}

	if len(value) > secretsManagerTagValueMaxLen {
		return value[:secretsManagerTagValueMaxLen]
	}

	return value
}

// isSecretMarkedForDeletion reports whether err signals that the target secret
// is pending deletion and can be restored. Secrets Manager returns
// InvalidRequestException for several unrelated conditions (versioning,
// KMS issues, deletion state), so we intersect the typed check with the
// message substring — defense in depth if AWS reformats it.
func isSecretMarkedForDeletion(err error) bool {
	if err == nil {
		return false
	}

	if _, ok := errors.AsType[*smtypes.InvalidRequestException](err); !ok {
		return false
	}

	return strings.Contains(err.Error(), "marked for deletion")
}

// secretsEqual reports whether two flat secret maps are semantically equal.
// A nil map and an empty map compare equal.
func secretsEqual(left, right map[string]string) bool {
	return maps.Equal(left, right)
}
