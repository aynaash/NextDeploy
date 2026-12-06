// ARCHITECTURAL INVARIANT — PURPOSE-BUILT, NEXT.JS-SCOPED IaC (NOT TERRAFORM):
//
// NextDeploy intentionally owns and maintains its own native Go reconciliation
// layer (plan/apply/destroy/cfstate) rather than delegating core deploys to
// Terraform/OpenTofu. This keeps NextDeploy a single zero-dependency binary
// where compiler output (nextcompile), runtime bindings (ASSETS, KV cache,
// DO/Workflow exports), D1 SQL migrations, R2 release versioning, and rollbacks
// stay tightly coupled to Next.js.
//
// SCOPE BOUNDARY: Only add native drivers here for Cloudflare developer-platform
// primitives that Next.js apps directly bind to or serve through (Workers, R2,
// D1, KV, Hyperdrive, Queues, Vectorize, Workflows, Durable Objects, AI/Gateway,
// Images, Secrets Store, Services, Dispatch Namespaces, Custom Domains, basic DNS).
// Do NOT expand this package into a generic cloud-everything IaC clone (WAF rules,
// Zero Trust org policies, Load Balancers, Magic Transit, etc.) — external infra
// integrates via explicit IDs / env refs or an optional user-managed OpenTofu step.
package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared/config"
)

type resourceMeta struct {
	ID         string
	ConfigHash string
	Protected  bool
	// Created is true when an ensure* call created the resource in this run
	// (as opposed to finding an existing one by name).
	Created bool
	// Jurisdiction is an R2 bucket's data jurisdiction ("" = default).
	Jurisdiction string
}

// resourceMap holds the IDs (and optional configHash/protected metadata) of
// resources provisioned by ensure* methods so later code (binding metadata,
// plan diffs, teardown) can resolve `ref: <name>` and preserve protection/hashes.
type resourceMap struct {
	mu      sync.RWMutex
	m       map[string]resourceMeta
	created map[string]bool
}

func newResourceMap() *resourceMap {
	return &resourceMap{m: map[string]resourceMeta{}, created: map[string]bool{}}
}

// markCreated records that kind:name was created (not adopted) in this run.
func (r *resourceMap) markCreated(kind, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.created == nil {
		r.created = map[string]bool{}
	}

	r.created[kind+":"+name] = true
}

// setJurisdiction records an R2 bucket's jurisdiction alongside its ID.
func (r *resourceMap) setJurisdiction(kind, name, jurisdiction string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := kind + ":" + name
	meta := r.m[key]
	meta.Jurisdiction = jurisdiction
	r.m[key] = meta
}

// markCreated is called by each ensure* at the point it creates a resource.
// Safe when no provisioning run is active.
func (p *CloudflareProvider) markCreated(kind, name string) {
	if p.provisioned != nil {
		p.provisioned.markCreated(kind, name)
	}
}

// adoptionTrackedKinds are the resource kinds whose ensure* functions call
// markCreated. Only these can be classified as adopted; other kinds (workflow,
// queue_consumer) are always bound to this app's own Worker.
var adoptionTrackedKinds = map[string]bool{
	"r2": true, "d1": true, "kv": true, "hyperdrive": true, "queue": true,
	"vectorize": true, "ai_gateway": true, "secrets_store": true, "dispatch_namespace": true,
}

// resolveAdopted decides whether a recorded resource is adopted:
//   - created by NextDeploy in this run      → owned (false)
//   - already recorded in an earlier manifest → keep that record's value
//     (records written before this field existed read as owned)
//   - existed before we ever recorded it      → adopted (true)
func resolveAdopted(kind string, created bool, prior *cfstate.Record, hadPrior bool) bool {
	if !adoptionTrackedKinds[kind] || created {
		return false
	}

	if hadPrior {
		return prior.Adopted
	}

	return true
}

func (r *resourceMap) set(kind, name, id string) {
	r.setWithMeta(kind, name, id, "", false)
}

func (r *resourceMap) setWithMeta(kind, name, id, configHash string, protected bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.m[kind+":"+name] = resourceMeta{ID: id, ConfigHash: configHash, Protected: protected}
}

func (r *resourceMap) get(kind, name string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	meta, ok := r.m[kind+":"+name]

	return meta.ID, ok
}

// snapshot returns a copy of the "kind:name" → resourceMeta map for persistence.
func (r *resourceMap) snapshot() map[string]resourceMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make(map[string]resourceMeta, len(r.m))
	maps.Copy(out, r.m)

	for k, meta := range out {
		meta.Created = r.created[k]
		out[k] = meta
	}

	return out
}

// ProvisionResources walks cfg.Serverless.Cloudflare.Resources and calls the
// matching ensure* helper for each declared resource. Stops on first error.
// Results are stashed on p.provisioned for binding ref resolution at upload
// time. Safe to call before DeployCompute.
func (p *CloudflareProvider) ProvisionResources(ctx context.Context, cfg *config.NextDeployConfig) (retErr error) {
	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil || cfg.Serverless.Cloudflare.Resources == nil {
		return nil
	}

	res := cfg.Serverless.Cloudflare.Resources
	if p.remoteStateEnabled() {
		bucket := p.getBucketName(cfg)
		err := p.ensureR2BucketExists(ctx, bucket)
		if err != nil {
			return fmt.Errorf("ensure R2 bucket for remote state: %w", err)
		}

		err = p.SyncResourceState(ctx, cfg)
		if err != nil {
			return err
		}
	}

	if p.provisioned == nil {
		p.provisioned = newResourceMap()
	}
	// Persist whatever we manage to provision even if a later resource fails —
	// each loop below returns on first error, and without this a partial
	// provision would leave already-created (paid) resources unrecorded and
	// invisible to orphan detection / `nextdeploy destroy`.
	defer func() {
		err := p.persistResourceState(ctx, cfg)
		if err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("persist resource state: %w", err))
		}
	}()

	for _, drv := range p.resourceDrivers() {
		err := drv.Apply(ctx, cfg, p.provisioned)
		if err != nil {
			return fmt.Errorf("%s: %w", drv.Kind(), err)
		}
	}

	for _, d := range res.D1 {
		id, err := p.ensureD1Database(ctx, d)
		if err != nil {
			return fmt.Errorf("d1 %q: %w", d.Name, err)
		}

		p.provisioned.setWithMeta("d1", d.Name, id, "", d.Protect)
	}

	for _, k := range res.KV {
		id, err := p.ensureKVNamespace(ctx, k.Name)
		if err != nil {
			return fmt.Errorf("kv %q: %w", k.Name, err)
		}

		p.provisioned.setWithMeta("kv", k.Name, id, "", k.Protect)
	}

	for _, h := range res.Hyperdrive {
		id, cfgHash, err := p.ensureHyperdriveWithHash(ctx, cfg, &h)
		if err != nil {
			return fmt.Errorf("hyperdrive %q: %w", h.Name, err)
		}

		p.provisioned.setWithMeta("hyperdrive", h.Name, id, cfgHash, false)
	}

	for _, q := range res.Queues {
		id, err := p.ensureQueue(ctx, q.Name)
		if err != nil {
			return fmt.Errorf("queue %q: %w", q.Name, err)
		}

		p.provisioned.set("queue", q.Name, id)
	}

	for _, v := range res.Vectorize {
		id, err := p.ensureVectorizeIndex(ctx, v)
		if err != nil {
			return fmt.Errorf("vectorize %q: %w", v.Name, err)
		}

		p.provisioned.set("vectorize", v.Name, id)
	}

	for _, g := range res.AIGateway {
		slug, err := p.ensureAIGateway(ctx, g)
		if err != nil {
			return fmt.Errorf("ai_gateway %q: %w", g.Slug, err)
		}

		p.provisioned.set("ai_gateway", g.Slug, slug)
	}

	for _, d := range res.DNS {
		err := p.ensureDNSRecord(ctx, d)
		if err != nil {
			return fmt.Errorf("dns %s/%s: %w", d.Type, d.Name, err)
		}
	}

	if res.ZoneSettings != nil {
		err := p.ensureZoneSettings(ctx, *res.ZoneSettings)
		if err != nil {
			return fmt.Errorf("zone_settings: %w", err)
		}
	}

	return nil
}

// cfStatePath returns the env-scoped path for the encrypted resource manifest.
// Production uses the legacy path (backward compatible with existing deploys);
// non-production environments get an env-suffixed path so a preview teardown
// can never read — or delete — production's provisioned resources.
func (p *CloudflareProvider) cfStatePath() string {
	if p.isProductionEnv() {
		return ".nextdeploy/cf-state.json.enc"
	}

	return fmt.Sprintf(".nextdeploy/cf-state.%s.json.enc", p.environment)
}

// refResolverWithFallback tries the in-memory provisioned map first, then falls
// back to the encrypted cf-state manifest. This lets `ship --no-provision`
// (the CI path: apply in one process, ship in another) resolve ref: bindings
// from resources provisioned by a prior `apply` without re-provisioning.
func (p *CloudflareProvider) refResolverWithFallback() refResolver {
	return func(kind, name string) (string, bool) {
		// Fast path: in-memory map from a ProvisionResources call in this process.
		if p.provisioned != nil {
			if id, ok := p.provisioned.get(kind, name); ok {
				return id, true
			}
		}
		// Fallback: the persisted state manifest from a prior apply/ship.
		if p.apiToken == "" {
			return "", false
		}

		key, err := p.cfStateEncryptionKey()
		if err != nil {
			return "", false
		}

		manifest, err := p.loadResourceManifest(p.cfStatePath(), key)
		if err != nil {
			p.log.Warn("ref resolution: could not read state manifest (%v)", err)

			return "", false
		}

		rec, ok := manifest.Get(kind, name)
		if ok {
			p.log.Info("Resolved ref %s:%s from state manifest (id=%s)", kind, name, rec.ID)

			return rec.ID, true
		}
		// Fallback: if not found in state manifest (e.g. cache was invalidated on token rotation),
		// query Cloudflare API directly.
		liveID, liveErr := p.findResourceIDLive(context.Background(), kind, name)
		if liveErr == nil && liveID != "" {
			p.log.Info("Resolved ref %s:%s live from Cloudflare (id=%s)", kind, name, liveID)

			return liveID, true
		}

		return "", false
	}
}

// findResourceIDLive queries the Cloudflare API directly to find the UUID / ID
// of an existing resource by name when it is not in the local state manifest.
func (p *CloudflareProvider) findResourceIDLive(ctx context.Context, kind, name string) (string, error) {
	for _, drv := range p.resourceDrivers() {
		if drv.Kind() == kind {
			return drv.FindLiveID(ctx, name)
		}
	}

	switch kind {
	case "d1":
		return p.findD1ID(ctx, name)
	case "kv":
		return p.findKVNamespaceID(ctx, name)
	case "hyperdrive":
		return p.findHyperdriveID(ctx, name)
	case "queue":
		return p.findQueueID(ctx, name)
	case "vectorize", "ai_gateway", "workflow":
		return name, nil
	default:
		return "", fmt.Errorf("unknown resource kind: %s", kind)
	}
}

// persistResourceState writes provisioned IDs locally and syncs them to R2
// when shared state encryption is configured.
func (p *CloudflareProvider) persistResourceState(ctx context.Context, cfg *config.NextDeployConfig) error {
	if p.provisioned == nil || p.apiToken == "" {
		return nil
	}

	key, err := p.cfStateEncryptionKey()
	if err != nil {
		return fmt.Errorf("derive encryption key: %w", err)
	}

	statePath := p.cfStatePath()

	prior, err := p.loadResourceManifest(statePath, key)
	if err != nil {
		return fmt.Errorf("read prior manifest: %w", err)
	}

	snap := p.provisioned.snapshot()

	declared := make(map[string]bool, len(snap))
	for k := range snap {
		declared[k] = true
	}

	for _, orphan := range prior.Orphans(declared) {
		// Resource state is saved once before the worker deploy, when queue
		// consumers aren't wired yet. They're only orphans if they're still
		// missing after wiring.
		if orphan.Kind == "queue_consumer" && !p.consumersWired {
			continue
		}

		p.log.Warn("orphaned resource: %s %q (id=%s) was provisioned earlier but is no longer in nextdeploy.yml — clean up manually if unused",
			orphan.Kind, orphan.Name, orphan.ID)
	}

	now := stateRecordTimestamp()
	// Merge into the prior manifest rather than rebuilding from scratch. The old
	// cfstate.New() dropped orphans (recorded earlier, no longer declared) right
	// after warning about them — destroying the only record that made cleanup
	// possible. Keeping them means they stay visible every run until `destroy`.
	manifest := prior

	for k, meta := range snap {
		kind, name, found := strings.Cut(k, ":")
		if !found {
			continue
		}

		priorRec, hadPrior := prior.Get(kind, name)

		adopted := resolveAdopted(kind, meta.Created, &priorRec, hadPrior)
		if adopted && !hadPrior {
			p.log.Info("Adopted existing %s %q (id=%s): it predates this app's state, so `nextdeploy destroy` will leave it in place",
				kind, name, meta.ID)
		}

		manifest.SetRecord(cfstate.Record{
			Kind:         kind,
			Name:         name,
			ID:           meta.ID,
			UpdatedAt:    now,
			ConfigHash:   meta.ConfigHash,
			Protected:    meta.Protected,
			Adopted:      adopted,
			Jurisdiction: meta.Jurisdiction,
		})
	}

	if err := cfstate.Save(statePath, manifest, key); err != nil {
		return fmt.Errorf("save local manifest: %w", err)
	}

	p.log.Info("Recorded %d resource(s) to encrypted state manifest (%s)", len(snap), statePath)

	if p.remoteStateEnabled() {
		err := p.SyncResourceState(ctx, cfg)
		if err != nil {
			return err
		}
	}

	return nil
}
