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
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/ai_gateway"
	"github.com/cloudflare/cloudflare-go/v6/d1"
	"github.com/cloudflare/cloudflare-go/v6/dns"
	"github.com/cloudflare/cloudflare-go/v6/hyperdrive"
	"github.com/cloudflare/cloudflare-go/v6/kv"
	"github.com/cloudflare/cloudflare-go/v6/queues"
	"github.com/cloudflare/cloudflare-go/v6/vectorize"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared/config"
)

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
		page, err := pager.NextPage(ctx)
		if err != nil {
			if _, ok := errors.AsType[*s3Types.NoSuchBucket](err); ok {
				return nil // already gone.
			}

			return fmt.Errorf("list objects: %w", err)
		}

		if len(page.Contents) == 0 {
			continue
		}

		ids := make([]s3Types.ObjectIdentifier, 0, len(page.Contents))
		for _, obj := range page.Contents {
			ids = append(ids, s3Types.ObjectIdentifier{Key: obj.Key})
		}

		if _, err := p.r2s3.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: awsv2.String(bucketName),
			Delete: &s3Types.Delete{Objects: ids},
		}); err != nil {
			return fmt.Errorf("delete objects: %w", err)
		}

		swept += len(ids)
	}

	if swept > 0 {
		p.log.Info("Swept %d object(s) from R2 bucket %s", swept, bucketName)
	}

	return nil
}

// deleteProvisionedResource deletes a single provisioned resource by kind + id.
// id is the value cfstate recorded (a UUID for D1/KV/Hyperdrive/Queues, the
// index name for Vectorize, the slug for AI Gateway).
func (p *CloudflareProvider) deleteProvisionedResource(ctx context.Context, kind, id string) error {
	return p.deleteProvisionedRecord(ctx, &cfstate.Record{Kind: kind, ID: id})
}

// deleteProvisionedRecord deletes the resource a state record describes,
// passing the whole record to drivers so per-resource details (e.g. an R2
// bucket's jurisdiction) reach the delete call.
func (p *CloudflareProvider) deleteProvisionedRecord(ctx context.Context, rec *cfstate.Record) error {
	kind, id := rec.Kind, rec.ID
	for _, drv := range p.resourceDrivers() {
		if drv.Kind() == kind {
			return drv.Destroy(ctx, *rec)
		}
	}

	acc := cloudflare.F(p.accountID)

	switch kind {
	case "d1":
		_, err := p.cf.D1.Database.Delete(ctx, id, d1.DatabaseDeleteParams{AccountID: acc})

		return err
	case "kv":
		_, err := p.cf.KV.Namespaces.Delete(ctx, id, kv.NamespaceDeleteParams{AccountID: acc})

		return err
	case "hyperdrive":
		_, err := p.cf.Hyperdrive.Configs.Delete(ctx, id, hyperdrive.ConfigDeleteParams{AccountID: acc})

		return err
	case "vectorize":
		_, err := p.cf.Vectorize.Indexes.Delete(ctx, id, vectorize.IndexDeleteParams{AccountID: acc})

		return err
	case "queue":
		_, err := p.cf.Queues.Delete(ctx, id, queues.QueueDeleteParams{AccountID: acc})

		return err
	case "queue_consumer":
		return p.deleteQueueConsumerRecord(ctx, id)
	case "ai_gateway":
		_, err := p.cf.AIGateway.Delete(ctx, id, ai_gateway.AIGatewayDeleteParams{AccountID: acc})

		return err
	case "workflow":
		return p.deleteWorkflow(ctx, id)
	default:
		return fmt.Errorf("unknown resource kind %q", kind)
	}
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
	var failed []string

	if backups := unreadableStateBackups(statePath); len(backups) > 0 {
		p.log.Warn("teardown: %d unreadable state file(s) exist (%s). Resources recorded only there were NOT deleted. "+
			"Decrypt them with the previous API token (or remove them once you have cleaned up manually) and re-run destroy.",
			len(backups), strings.Join(backups, ", "))
		failed = append(failed, "unreadable resource state ("+strings.Join(backups, ", ")+")")
	}

	records := manifest.List()
	if len(records) == 0 {
		return failed
	}

	now := stateRecordTimestamp()
	survivors := cfstate.New()
	hasActiveSurvivors := false

	for _, r := range records {
		if r.Protected {
			p.log.Warn("Skipping protected resource %s:%s (protect: true in nextdeploy.yml)", r.Kind, r.Name)
			survivors.SetRecord(r)

			hasActiveSurvivors = true

			continue
		}

		if r.Adopted {
			// Existed before NextDeploy recorded it (matched by name): it may be
			// another app's or the user's own resource. Never delete it; drop it
			// from this app's state instead.
			p.log.Warn("Leaving adopted %s %q (id=%s) in place: it already existed when NextDeploy first used it. Delete it manually if it is no longer needed.",
				r.Kind, r.Name, r.ID)
			survivors.Tombstone(r.Kind, r.Name, now)

			continue
		}

		p.log.Info("Deleting %s: %s (id=%s)...", r.Kind, r.Name, r.ID)

		err := p.deleteProvisionedRecord(ctx, &r)
		if err != nil && !isCFNotFound(err) {
			p.log.Warn("  failed to delete %s %q: %v", r.Kind, r.Name, err)
			failed = append(failed, r.Kind+":"+r.Name)
			survivors.SetRecord(r)

			hasActiveSurvivors = true
		} else {
			survivors.Tombstone(r.Kind, r.Name, now)
		}
	}

	if !hasActiveSurvivors && !p.remoteStateEnabled() {
		err := os.Remove(statePath)
		if err != nil && !os.IsNotExist(err) {
			p.log.Warn("teardown: could not remove state file %s: %v", statePath, err)

			failed = append(failed, "resource state file")
		}
	} else {
		err := cfstate.Save(statePath, survivors, key)
		if err != nil {
			p.log.Warn("teardown: could not persist remaining state: %v", err)

			failed = append(failed, "resource state persistence")
		} else if p.remoteStateEnabled() {
			// Push tombstones to R2 so destroyed resources never resurrect on another machine.
			_ = p.SyncResourceState(ctx, cfg)
		}
	}

	return failed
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

	for _, decl := range cfg.Serverless.Cloudflare.Resources.DNS {
		if decl.Zone == "" || decl.Name == "" || decl.Type == "" {
			continue
		}

		failed = append(failed, p.teardownDNSRecord(ctx, &decl)...)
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

	ttl := decl.TTL
	if ttl <= 0 {
		ttl = 1
	}

	records, err := p.findDNSRecords(ctx, zoneID, fqdn, recType)
	if err != nil {
		p.log.Warn("teardown dns: list %s %s failed: %v", recType, fqdn, err)

		return []string{"dns " + recType + "/" + fqdn}
	}

	var failed []string

	for i := range records {
		// Only delete the record whose value nextdeploy set — never a sibling.
		if !dnsRecordMatches(records[i], decl.Content, ttl, decl.Proxied) {
			continue
		}

		p.log.Info("Deleting DNS record: %s %s → %s...", recType, fqdn, decl.Content)

		if _, err := p.cf.DNS.Records.Delete(ctx, records[i].ID, dns.RecordDeleteParams{
			ZoneID: cloudflare.F(zoneID),
		}); err != nil && !isCFNotFound(err) {
			p.log.Warn("  failed to delete DNS %s %s: %v", recType, fqdn, err)
			failed = append(failed, "dns "+recType+"/"+fqdn)
		}
	}

	return failed
}
