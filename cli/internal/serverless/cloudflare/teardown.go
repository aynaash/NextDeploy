package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/ai_gateway"
	"github.com/cloudflare/cloudflare-go/v6/d1"
	"github.com/cloudflare/cloudflare-go/v6/dns"
	"github.com/cloudflare/cloudflare-go/v6/hyperdrive"
	"github.com/cloudflare/cloudflare-go/v6/kv"
	"github.com/cloudflare/cloudflare-go/v6/queues"
	"github.com/cloudflare/cloudflare-go/v6/vectorize"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// cfstate record kinds handled by the legacy (non-driver) teardown path.
const (
	teardownKindD1            = "d1"
	teardownKindKV            = "kv"
	teardownKindHyperdrive    = "hyperdrive"
	teardownKindVectorize     = "vectorize"
	teardownKindQueue         = "queue"
	teardownKindQueueConsumer = "queue_consumer"
	teardownKindAIGateway     = "ai_gateway"
	teardownKindWorkflow      = "workflow"
)

var errUnknownTeardownResourceKind = errors.New("unknown resource kind")

// isCFNotFound reports whether err is a Cloudflare 404 — treated as
// already-gone (idempotent) during teardown.
func isCFNotFound(err error) bool {
	var apiErr *cloudflare.Error

	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// isCFConflict reports a 409 from the Cloudflare API (e.g. a hostname that
// already has a DNS record or is bound to another Worker).
func isCFConflict(err error) bool {
	var apiErr *cloudflare.Error

	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

// sweepR2Bucket empties an R2 bucket so it can be deleted (CF refuses to delete
// a non-empty bucket). Lists + batch-deletes every object via the S3-compatible
// client. A missing bucket is not an error.
func (p *CloudflareProvider) sweepR2Bucket(ctx context.Context, bucketName string) error {
	err := p.ensureR2Client(ctx, bucketName)
	if err != nil {
		return err
	}

	swept := 0

	pager := s3.NewListObjectsV2Paginator(p.r2s3, &s3.ListObjectsV2Input{
		Bucket: awsv2.String(bucketName),
	})
	for pager.HasMorePages() {
		page, pageErr := pager.NextPage(ctx)
		if pageErr != nil {
			if _, ok := errors.AsType[*s3types.NoSuchBucket](pageErr); ok {
				return nil // already gone.
			}

			return fmt.Errorf("list objects: %w", pageErr)
		}

		deleted, deleteErr := p.deleteR2ObjectPage(ctx, bucketName, page.Contents)
		if deleteErr != nil {
			return deleteErr
		}

		swept += deleted
	}

	if swept > 0 {
		p.log.Info("Swept %d object(s) from R2 bucket %s", swept, bucketName)
	}

	return nil
}

// deleteR2ObjectPage batch-deletes one listing page of objects and returns
// how many were requested for deletion. An empty page is a no-op.
func (p *CloudflareProvider) deleteR2ObjectPage(
	ctx context.Context, bucketName string, objects []s3types.Object,
) (int, error) {
	if len(objects) == 0 {
		return 0, nil
	}

	ids := r2ObjectIdentifiers(objects)

	out, err := p.r2s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{
		Bucket: awsv2.String(bucketName),
		Delete: &s3types.Delete{Objects: ids},
	})
	if err != nil {
		return 0, fmt.Errorf("delete objects: %w", err)
	}

	// A batch delete answers 200 and lists the keys it could not delete.
	err = r2DeleteErrors(out.Errors)
	if err != nil {
		return 0, err
	}

	return len(ids), nil
}

// r2DeleteErrors turns the per-key failures of a DeleteObjects reply into one
// error naming each key and its code, or nil when there are none.
func r2DeleteErrors(failures []s3types.Error) error {
	if len(failures) == 0 {
		return nil
	}

	keys := make([]string, 0, len(failures))
	for i := range failures {
		keys = append(keys, fmt.Sprintf("%s (%s: %s)", awsv2.ToString(failures[i].Key),
			awsv2.ToString(failures[i].Code), awsv2.ToString(failures[i].Message)))
	}

	return fmt.Errorf("%w: %d object(s): %s", errCFR2DeleteObjects, len(failures), strings.Join(keys, ", "))
}

// r2ObjectIdentifiers converts listed objects to delete identifiers.
func r2ObjectIdentifiers(objects []s3types.Object) []s3types.ObjectIdentifier {
	ids := make([]s3types.ObjectIdentifier, 0, len(objects))
	for i := range objects {
		ids = append(ids, s3types.ObjectIdentifier{Key: objects[i].Key})
	}

	return ids
}

// deleteProvisionedResource deletes a single provisioned resource by kind + id.
// id is the value cfstate recorded (a UUID for D1/KV/Hyperdrive/Queues, the
// index name for Vectorize, the slug for AI Gateway).
func (p *CloudflareProvider) deleteProvisionedResource(ctx context.Context, kind, id string) error {
	return p.deleteProvisionedRecord(ctx, &cfstate.Record{
		Kind:         kind,
		Name:         "",
		ID:           id,
		UpdatedAt:    "",
		DeletedAt:    "",
		ConfigHash:   "",
		Protected:    false,
		Adopted:      false,
		Jurisdiction: "",
	})
}

// deleteProvisionedRecord deletes the resource a state record describes,
// passing the whole record to drivers so per-resource details (e.g. an R2
// bucket's jurisdiction) reach the delete call.
func (p *CloudflareProvider) deleteProvisionedRecord(ctx context.Context, rec *cfstate.Record) error {
	for _, drv := range p.resourceDrivers() {
		if drv.Kind() == rec.Kind {
			err := drv.Destroy(ctx, rec)
			if err != nil {
				return fmt.Errorf("destroy %s %q: %w", rec.Kind, rec.ID, err)
			}

			return nil
		}
	}

	deleteFn, ok := p.legacyResourceDeleters()[rec.Kind]
	if !ok {
		return fmt.Errorf("%w %q", errUnknownTeardownResourceKind, rec.Kind)
	}

	return deleteFn(ctx, rec.ID)
}

// wrapTeardownDeleteErr adds the resource kind and id to a delete error;
// a nil err stays nil.
func wrapTeardownDeleteErr(kind, resourceID string, err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("delete %s %q: %w", kind, resourceID, err)
}

// teardownResourceDeleter deletes one resource of a fixed kind by its state ID.
type teardownResourceDeleter func(ctx context.Context, resourceID string) error

// legacyResourceDeleters maps the cfstate kinds that have no ResourceDriver
// to their delete calls.
func (p *CloudflareProvider) legacyResourceDeleters() map[string]teardownResourceDeleter {
	acc := cloudflare.F(p.accountID)

	return map[string]teardownResourceDeleter{
		teardownKindD1: func(ctx context.Context, resourceID string) error {
			_, err := p.cf.D1.Database.Delete(ctx, resourceID, d1.DatabaseDeleteParams{AccountID: acc})

			return wrapTeardownDeleteErr(teardownKindD1, resourceID, err)
		},
		teardownKindKV: func(ctx context.Context, resourceID string) error {
			_, err := p.cf.KV.Namespaces.Delete(ctx, resourceID, kv.NamespaceDeleteParams{AccountID: acc})

			return wrapTeardownDeleteErr(teardownKindKV, resourceID, err)
		},
		teardownKindHyperdrive: func(ctx context.Context, resourceID string) error {
			_, err := p.cf.Hyperdrive.Configs.Delete(ctx, resourceID, hyperdrive.ConfigDeleteParams{AccountID: acc})

			return wrapTeardownDeleteErr(teardownKindHyperdrive, resourceID, err)
		},
		teardownKindVectorize: func(ctx context.Context, resourceID string) error {
			_, err := p.cf.Vectorize.Indexes.Delete(ctx, resourceID, vectorize.IndexDeleteParams{AccountID: acc})

			return wrapTeardownDeleteErr(teardownKindVectorize, resourceID, err)
		},
		teardownKindQueue: func(ctx context.Context, resourceID string) error {
			_, err := p.cf.Queues.Delete(ctx, resourceID, queues.QueueDeleteParams{AccountID: acc})

			return wrapTeardownDeleteErr(teardownKindQueue, resourceID, err)
		},
		teardownKindQueueConsumer: p.deleteQueueConsumerRecord,
		teardownKindAIGateway: func(ctx context.Context, resourceID string) error {
			_, err := p.cf.AIGateway.Delete(ctx, resourceID, ai_gateway.AIGatewayDeleteParams{AccountID: acc})

			return wrapTeardownDeleteErr(teardownKindAIGateway, resourceID, err)
		},
		teardownKindWorkflow: p.deleteWorkflow,
	}
}

// teardownOutcome accumulates the result of deleting manifest records.
type teardownOutcome struct {
	survivors          *cfstate.Manifest // records to keep (and tombstones) after teardown.
	hasActiveSurvivors bool              // some record was kept live (protected or failed).
	failed             []string          // "kind:name" of records that failed to delete.
}

// teardownProvisionedResources deletes every resource recorded in the encrypted
// cfstate manifest (D1, KV, Hyperdrive, Queues, Vectorize, AI Gateway),
// including orphans. Successfully-deleted (or already-gone) records are dropped
// from state; records that fail to delete are kept so a re-run can retry.
// Returns the failed "kind:name" list.
func (p *CloudflareProvider) teardownProvisionedResources(ctx context.Context, cfg *config.NextDeployConfig) []string {
	if p.apiToken == "" {
		return nil
	}

	if p.remoteStateEnabled() {
		err := p.SyncResourceState(ctx, cfg)
		if err != nil {
			return []string{"resource state sync: " + err.Error()}
		}
	}

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		p.log.Warn("teardown: derive state key failed (skipping resource cleanup): %v", err)

		return []string{"resource state encryption key"}
	}

	statePath := p.cfStatePath()

	manifest, err := p.loadResourceManifest(statePath, key)
	if err != nil {
		p.log.Warn("teardown: could not read state manifest (skipping resource cleanup): %v", err)

		return []string{"resource state manifest"}
	}
	// A state file that couldn't be decrypted (this run or an earlier one) means
	// the manifest is incomplete: an empty or partial manifest must not be
	// reported as "everything destroyed" while untracked resources keep billing.
	failed := p.unreadableStateProblems(statePath)

	records := manifest.List()
	if len(records) == 0 {
		return failed
	}

	outcome := p.deleteManifestRecords(ctx, records)
	failed = append(failed, outcome.failed...)

	return append(failed, p.persistTeardownState(ctx, cfg, statePath, key, &outcome)...)
}

// unreadableStateProblems warns about and reports state files that could not
// be decrypted. Returns nil when there are none.
func (p *CloudflareProvider) unreadableStateProblems(statePath string) []string {
	backups := unreadableStateBackups(statePath)
	if len(backups) == 0 {
		return nil
	}

	p.log.Warn("teardown: %d unreadable state file(s) exist (%s). Resources recorded only there were NOT deleted. "+
		"Decrypt them with the previous API token (or remove them once you have cleaned up manually) and re-run destroy.",
		len(backups), strings.Join(backups, ", "))

	return []string{"unreadable resource state (" + strings.Join(backups, ", ") + ")"}
}

// deleteManifestRecords deletes every record that is neither protected nor
// adopted, collecting survivors, tombstones and failures.
func (p *CloudflareProvider) deleteManifestRecords(ctx context.Context, records []cfstate.Record) teardownOutcome {
	outcome := teardownOutcome{survivors: cfstate.New(), hasActiveSurvivors: false, failed: nil}
	now := stateRecordTimestamp()

	for i := range records {
		p.teardownManifestRecord(ctx, &records[i], now, &outcome)
	}

	return outcome
}

// teardownManifestRecord handles one manifest record: protected records are
// kept, adopted ones are tombstoned without deleting, the rest are deleted
// (kept on failure so a re-run can retry).
func (p *CloudflareProvider) teardownManifestRecord(
	ctx context.Context, rec *cfstate.Record, now string, outcome *teardownOutcome,
) {
	if rec.Protected {
		p.log.Warn("Skipping protected resource %s:%s (protect: true in nextdeploy.yml)", rec.Kind, rec.Name)
		outcome.survivors.SetRecord(rec)
		outcome.hasActiveSurvivors = true

		return
	}

	if rec.Adopted {
		// Existed before NextDeploy recorded it (matched by name): it may be
		// another app's or the user's own resource. Never delete it; drop it
		// from this app's state instead.
		p.log.Warn("Leaving adopted %s %q (id=%s) in place: it already existed when NextDeploy first used it. "+
			"Delete it manually if it is no longer needed.",
			rec.Kind, rec.Name, rec.ID)
		outcome.survivors.Tombstone(rec.Kind, rec.Name, now)

		return
	}

	p.log.Info("Deleting %s: %s (id=%s)...", rec.Kind, rec.Name, rec.ID)

	err := p.deleteProvisionedRecord(ctx, rec)
	if err != nil && !isCFNotFound(err) {
		p.log.Warn("  failed to delete %s %q: %v", rec.Kind, rec.Name, err)
		outcome.failed = append(outcome.failed, rec.Kind+":"+rec.Name)
		outcome.survivors.SetRecord(rec)
		outcome.hasActiveSurvivors = true

		return
	}

	outcome.survivors.Tombstone(rec.Kind, rec.Name, now)
}

// persistTeardownState removes the local state file when nothing survives
// (and remote state is off); otherwise it saves the survivors and pushes the
// tombstones to remote state. Returns failure descriptors.
func (p *CloudflareProvider) persistTeardownState(
	ctx context.Context, cfg *config.NextDeployConfig, statePath string, key []byte, outcome *teardownOutcome,
) []string {
	if !outcome.hasActiveSurvivors && !p.remoteStateEnabled() {
		return p.removeTeardownStateFile(statePath)
	}

	err := cfstate.Save(statePath, outcome.survivors, key)
	if err != nil {
		p.log.Warn("teardown: could not persist remaining state: %v", err)

		return []string{"resource state persistence"}
	}

	if p.remoteStateEnabled() {
		// Push tombstones to R2 so destroyed resources never resurrect on another
		// machine. Best effort: the local state already holds the tombstones.
		syncErr := p.SyncResourceState(ctx, cfg)
		if syncErr != nil {
			p.log.Warn("teardown: could not push tombstones to remote state: %v", syncErr)
		}
	}

	return nil
}

// removeTeardownStateFile deletes the local state file; a missing file is fine.
func (p *CloudflareProvider) removeTeardownStateFile(statePath string) []string {
	err := os.Remove(statePath)
	if err != nil && !os.IsNotExist(err) {
		p.log.Warn("teardown: could not remove state file %s: %v", statePath, err)

		return []string{"resource state file"}
	}

	return nil
}

// teardownDeclaredDNS deletes the DNS records nextdeploy provisioned — matched
// by (name, type, content) so unrelated sibling records in the zone are never
// touched. Returns the failed record descriptors.
func (p *CloudflareProvider) teardownDeclaredDNS(ctx context.Context, cfg *config.NextDeployConfig) []string {
	// Non-production environments must never delete production DNS records.
	// DNS declarations in nextdeploy.yml are not env-scoped, so a preview
	// destroy would match and delete the live production records.
	if !p.isProductionEnv() {
		p.log.Info("Skipping DNS record teardown — non-production environment %q", p.environment)

		return nil
	}

	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil || cfg.Serverless.Cloudflare.Resources == nil {
		return nil
	}

	var failed []string

	declared := cfg.Serverless.Cloudflare.Resources.DNS
	for i := range declared {
		decl := &declared[i]
		if decl.Zone == "" || decl.Name == "" || decl.Type == "" {
			continue
		}

		failed = append(failed, p.teardownDNSRecord(ctx, decl)...)
	}

	return failed
}

// teardownDNSRecord deletes the record(s) matching one DNS declaration by value,
// leaving unrelated siblings in the zone untouched. Returns failure descriptors.
func (p *CloudflareProvider) teardownDNSRecord(ctx context.Context, decl *config.CFDNSRecord) []string {
	zoneID, err := p.getZoneID(ctx, decl.Zone)
	if err != nil {
		p.log.Warn("teardown dns: zone %q lookup failed: %v", decl.Zone, err)

		return []string{"dns " + decl.Type + "/" + decl.Name}
	}

	fqdn := dnsRecordFQDN(decl.Name, decl.Zone)
	recType := strings.ToUpper(decl.Type)
	ttl := dnsEffectiveTTL(decl.TTL)

	records, err := p.findDNSRecords(ctx, zoneID, fqdn, recType)
	if err != nil {
		p.log.Warn("teardown dns: list %s %s failed: %v", recType, fqdn, err)

		return []string{"dns " + recType + "/" + fqdn}
	}

	var failed []string

	want := newDNSRecordValue(decl, recType, ttl)

	for idx := range records {
		// Only delete the record whose value nextdeploy set — never a sibling.
		if !dnsRecordMatches(&records[idx], &want) {
			continue
		}

		p.log.Info("Deleting DNS record: %s %s → %s...", recType, fqdn, decl.Content)

		_, err = p.cf.DNS.Records.Delete(ctx, records[idx].ID, dns.RecordDeleteParams{
			ZoneID: cloudflare.F(zoneID),
		})
		if err != nil && !isCFNotFound(err) {
			p.log.Warn("  failed to delete DNS %s %s: %v", recType, fqdn, err)
			failed = append(failed, "dns "+recType+"/"+fqdn)
		}
	}

	return failed
}
