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

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var errUnknownResourceKind = errors.New("unknown resource kind")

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
	return &resourceMap{mu: sync.RWMutex{}, m: map[string]resourceMeta{}, created: map[string]bool{}}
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

// isAdoptionTrackedKind reports whether kind's ensure* function calls
// markCreated. Only these kinds can be classified as adopted; other kinds
// (workflow, queue_consumer) are always bound to this app's own Worker.
func isAdoptionTrackedKind(kind string) bool {
	switch kind {
	case cfResourceKindR2, cfResourceKindD1, cfResourceKindKV, cfResourceKindHyperdrive, cfResourceKindQueue,
		cfResourceKindVectorize, cfResourceKindAIGateway, cfResourceKindSecretsStore, cfResourceKindDispatchNamespace:
		return true
	default:
		return false
	}
}

// adoptedFromHistory decides whether a resource that this run found (rather
// than created) is adopted. prior is its record in an earlier manifest, or
// nil when it was never recorded:
//   - already recorded in an earlier manifest → keep that record's value
//     (records written before this field existed read as owned)
//   - existed before we ever recorded it      → adopted (true)
//
// Untracked kinds are never adopted. A resource created by NextDeploy in this
// run is always owned; callers check that before calling.
func adoptedFromHistory(kind string, prior *cfstate.Record) bool {
	if !isAdoptionTrackedKind(kind) {
		return false
	}

	if prior != nil {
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

	r.m[kind+":"+name] = resourceMeta{
		ID: id, ConfigHash: configHash, Protected: protected, Created: false, Jurisdiction: "",
	}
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

	err := p.pullRemoteResourceState(ctx, cfg)
	if err != nil {
		return err
	}

	if p.provisioned == nil {
		p.provisioned = newResourceMap()
	}
	// Persist whatever we manage to provision even if a later resource fails —
	// each step below returns on first error, and without this a partial
	// provision would leave already-created (paid) resources unrecorded and
	// invisible to orphan detection / `nextdeploy destroy`.
	defer func() {
		persistErr := p.persistResourceState(ctx, cfg)
		if persistErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("persist resource state: %w", persistErr))
		}
	}()

	for _, drv := range p.resourceDrivers() {
		err = drv.Apply(ctx, cfg, p.provisioned)
		if err != nil {
			return fmt.Errorf("%s: %w", drv.Kind(), err)
		}
	}

	return p.provisionDeclaredResources(ctx, res, cfg)
}

// pullRemoteResourceState makes sure the shared state bucket exists and pulls
// the latest manifest from it when remote state is enabled.
func (p *CloudflareProvider) pullRemoteResourceState(ctx context.Context, cfg *config.NextDeployConfig) error {
	if !p.remoteStateEnabled() {
		return nil
	}

	bucket := p.getBucketName(cfg)

	err := p.ensureR2BucketExists(ctx, bucket)
	if err != nil {
		return fmt.Errorf("ensure R2 bucket for remote state: %w", err)
	}

	return p.SyncResourceState(ctx, cfg)
}

// provisionDeclaredResources runs the per-kind ensure steps that are not yet
// ResourceDrivers, in a fixed order, stopping at the first failure.
func (p *CloudflareProvider) provisionDeclaredResources(
	ctx context.Context, res *config.CFResources, cfg *config.NextDeployConfig,
) error {
	steps := []func(context.Context, *config.CFResources, *config.NextDeployConfig) error{
		p.provisionD1Resources,
		p.provisionKVResources,
		p.provisionHyperdriveResources,
		p.provisionQueueResources,
		p.provisionVectorizeResources,
		p.provisionAIGatewayResources,
		p.provisionDNSResources,
		p.provisionZoneSettingsResource,
	}
	for _, step := range steps {
		err := step(ctx, res, cfg)
		if err != nil {
			return err
		}
	}

	return nil
}

func (p *CloudflareProvider) provisionD1Resources(
	ctx context.Context, res *config.CFResources, _ *config.NextDeployConfig,
) error {
	for i := range res.D1 {
		decl := &res.D1[i]

		id, err := p.ensureD1Database(ctx, decl)
		if err != nil {
			return fmt.Errorf("d1 %q: %w", decl.Name, err)
		}

		p.provisioned.setWithMeta(cfResourceKindD1, decl.Name, id, "", decl.Protect)
	}

	return nil
}

func (p *CloudflareProvider) provisionKVResources(
	ctx context.Context, res *config.CFResources, _ *config.NextDeployConfig,
) error {
	for _, decl := range res.KV {
		id, err := p.ensureKVNamespace(ctx, decl.Name)
		if err != nil {
			return fmt.Errorf("kv %q: %w", decl.Name, err)
		}

		p.provisioned.setWithMeta(cfResourceKindKV, decl.Name, id, "", decl.Protect)
	}

	return nil
}

func (p *CloudflareProvider) provisionHyperdriveResources(
	ctx context.Context, res *config.CFResources, cfg *config.NextDeployConfig,
) error {
	for i := range res.Hyperdrive {
		decl := &res.Hyperdrive[i]

		id, cfgHash, err := p.ensureHyperdriveWithHash(ctx, cfg, decl)
		if err != nil {
			return fmt.Errorf("hyperdrive %q: %w", decl.Name, err)
		}

		p.provisioned.setWithMeta(cfResourceKindHyperdrive, decl.Name, id, cfgHash, false)
	}

	return nil
}

func (p *CloudflareProvider) provisionQueueResources(
	ctx context.Context, res *config.CFResources, _ *config.NextDeployConfig,
) error {
	for _, decl := range res.Queues {
		id, err := p.ensureQueue(ctx, decl.Name)
		if err != nil {
			return fmt.Errorf("queue %q: %w", decl.Name, err)
		}

		p.provisioned.set(cfResourceKindQueue, decl.Name, id)
	}

	return nil
}

func (p *CloudflareProvider) provisionVectorizeResources(
	ctx context.Context, res *config.CFResources, _ *config.NextDeployConfig,
) error {
	for i := range res.Vectorize {
		decl := &res.Vectorize[i]

		id, err := p.ensureVectorizeIndex(ctx, decl)
		if err != nil {
			return fmt.Errorf("vectorize %q: %w", decl.Name, err)
		}

		p.provisioned.set(cfResourceKindVectorize, decl.Name, id)
	}

	return nil
}

func (p *CloudflareProvider) provisionAIGatewayResources(
	ctx context.Context, res *config.CFResources, _ *config.NextDeployConfig,
) error {
	for _, decl := range res.AIGateway {
		slug, err := p.ensureAIGateway(ctx, decl)
		if err != nil {
			return fmt.Errorf("ai_gateway %q: %w", decl.Slug, err)
		}

		p.provisioned.set(cfResourceKindAIGateway, decl.Slug, slug)
	}

	return nil
}

func (p *CloudflareProvider) provisionDNSResources(
	ctx context.Context, res *config.CFResources, _ *config.NextDeployConfig,
) error {
	for i := range res.DNS {
		decl := &res.DNS[i]

		err := p.ensureDNSRecord(ctx, decl)
		if err != nil {
			return fmt.Errorf("dns %s/%s: %w", decl.Type, decl.Name, err)
		}
	}

	return nil
}

func (p *CloudflareProvider) provisionZoneSettingsResource(
	ctx context.Context, res *config.CFResources, _ *config.NextDeployConfig,
) error {
	if res.ZoneSettings == nil {
		return nil
	}

	err := p.ensureZoneSettings(ctx, *res.ZoneSettings)
	if err != nil {
		return fmt.Errorf("zone_settings: %w", err)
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
func (p *CloudflareProvider) refResolverWithFallback(ctx context.Context) refResolver {
	return func(kind, name string) (string, bool) {
		// Fast path: in-memory map from a ProvisionResources call in this process.
		if p.provisioned != nil {
			id, ok := p.provisioned.get(kind, name)
			if ok {
				return id, true
			}
		}
		// Fallback: the persisted state manifest from a prior apply/ship.
		if p.apiToken == "" {
			return "", false
		}

		return p.resolveRefFromStateOrLive(ctx, kind, name)
	}
}

// resolveRefFromStateOrLive looks kind:name up in the encrypted state
// manifest and, when it is not recorded there, asks the Cloudflare API.
func (p *CloudflareProvider) resolveRefFromStateOrLive(ctx context.Context, kind, name string) (string, bool) {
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
	liveID, liveErr := p.findResourceIDLive(ctx, kind, name)
	if liveErr == nil && liveID != "" {
		p.log.Info("Resolved ref %s:%s live from Cloudflare (id=%s)", kind, name, liveID)

		return liveID, true
	}

	return "", false
}

// findResourceIDLive queries the Cloudflare API directly to find the UUID / ID
// of an existing resource by name when it is not in the local state manifest.
func (p *CloudflareProvider) findResourceIDLive(ctx context.Context, kind, name string) (string, error) {
	for _, drv := range p.resourceDrivers() {
		if drv.Kind() != kind {
			continue
		}

		id, err := drv.FindLiveID(ctx, name)
		if err != nil {
			return "", fmt.Errorf("find live %s %q: %w", kind, name, err)
		}

		return id, nil
	}

	switch kind {
	case cfResourceKindD1:
		return p.findD1ID(ctx, name)
	case cfResourceKindKV:
		return p.findKVNamespaceID(ctx, name)
	case cfResourceKindHyperdrive:
		return p.findHyperdriveID(ctx, name)
	case cfResourceKindQueue:
		return p.findQueueID(ctx, name)
	case cfResourceKindVectorize, cfResourceKindAIGateway, cfResourceKindWorkflow:
		return name, nil
	default:
		return "", fmt.Errorf("%w: %s", errUnknownResourceKind, kind)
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

	manifest, err := p.loadResourceManifest(statePath, key)
	if err != nil {
		return fmt.Errorf("read prior manifest: %w", err)
	}

	snap := p.provisioned.snapshot()
	p.warnResourceOrphans(manifest, snap)
	// Merge into the prior manifest rather than rebuilding from scratch. The old
	// cfstate.New() dropped orphans (recorded earlier, no longer declared) right
	// after warning about them — destroying the only record that made cleanup
	// possible. Keeping them means they stay visible every run until `destroy`.
	p.mergeProvisionedRecords(manifest, snap, stateRecordTimestamp())

	err = cfstate.Save(statePath, manifest, key)
	if err != nil {
		return fmt.Errorf("save local manifest: %w", err)
	}

	p.log.Info("Recorded %d resource(s) to encrypted state manifest (%s)", len(snap), statePath)

	if p.remoteStateEnabled() {
		return p.SyncResourceState(ctx, cfg)
	}

	return nil
}

// warnResourceOrphans logs every record in prior that is no longer declared.
func (p *CloudflareProvider) warnResourceOrphans(prior *cfstate.Manifest, snap map[string]resourceMeta) {
	declared := make(map[string]bool, len(snap))
	for k := range snap {
		declared[k] = true
	}

	orphans := prior.Orphans(declared)
	for i := range orphans {
		orphan := &orphans[i]
		// Resource state is saved once before the worker deploy, when queue
		// consumers aren't wired yet. They're only orphans if they're still
		// missing after wiring.
		if orphan.Kind == cfResourceKindQueueConsumer && !p.consumersWired {
			continue
		}

		p.log.Warn("orphaned resource: %s %q (id=%s) was provisioned earlier but is no longer in nextdeploy.yml"+
			" — clean up manually if unused",
			orphan.Kind, orphan.Name, orphan.ID)
	}
}

// mergeProvisionedRecords writes one record per provisioned resource into
// manifest, keeping each resource's adoption status stable across runs.
func (p *CloudflareProvider) mergeProvisionedRecords(
	manifest *cfstate.Manifest, snap map[string]resourceMeta, now string,
) {
	for k, meta := range snap {
		kind, name, found := strings.Cut(k, ":")
		if !found {
			continue
		}

		priorRec, hadPrior := manifest.Get(kind, name)

		var prior *cfstate.Record
		if hadPrior {
			prior = &priorRec
		}

		adopted := !meta.Created && adoptedFromHistory(kind, prior)
		if adopted && !hadPrior {
			p.log.Info("Adopted existing %s %q (id=%s): it predates this app's state,"+
				" so `nextdeploy destroy` will leave it in place",
				kind, name, meta.ID)
		}

		manifest.SetRecord(&cfstate.Record{
			Kind:         kind,
			Name:         name,
			ID:           meta.ID,
			UpdatedAt:    now,
			DeletedAt:    "",
			ConfigHash:   meta.ConfigHash,
			Protected:    meta.Protected,
			Adopted:      adopted,
			Jurisdiction: meta.Jurisdiction,
		})
	}
}
