package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/ai_gateway"
	"github.com/cloudflare/cloudflare-go/v6/dns"
	"github.com/cloudflare/cloudflare-go/v6/vectorize"
)

// PlanAction is the verdict the diff engine emits for each declared resource.
// "immutable-drift" is its own action (vs. error) so the renderer can surface
// every problem in one pass instead of bailing on the first immutable mismatch.
type PlanAction string

const (
	PlanCreate         PlanAction = "create"
	PlanUpdate         PlanAction = "update"
	PlanNoOp           PlanAction = "no-op"
	PlanImmutableDrift PlanAction = "immutable-drift"
)

// Plan item kinds. These strings are rendered by `nextdeploy plan` and are
// also the cfstate record kinds, so their values must never change.
const (
	planItemKindD1            = "d1"
	planItemKindKV            = "kv"
	planItemKindHyperdrive    = "hyperdrive"
	planItemKindQueue         = "queue"
	planItemKindVectorize     = "vectorize"
	planItemKindAIGateway     = "ai_gateway"
	planItemKindDNS           = "dns"
	planItemKindZoneSettings  = "zone_settings"
	planItemKindWorkflow      = "workflow"
	planItemKindQueueConsumer = "queue_consumer"
	planItemKindCron          = "cron"
	planItemKindCustomDomain  = "custom_domain"
)

// Validation errors returned by the per-resource planners. Their text is
// part of the plan error output ("plan kv \"x\": name is required").
var (
	errPlanZoneRequired         = errors.New("zone is required")
	errPlanMinTTLAuto           = errors.New("min_ttl=1 (auto) is not a valid floor; pick an explicit seconds value")
	errPlanNameRequired         = errors.New("name is required")
	errPlanSlugRequired         = errors.New("slug is required")
	errPlanDNSFieldsRequired    = errors.New("zone, name, type, content are required")
	errVectorizeDimsNotPositive = errors.New("dimensions must be > 0")
)

// PlanItem is one row in the plan output. Detail is human-readable; for NoOp
// it is empty, for Update it describes the field-level diff, for Drift it
// explains the immutable mismatch.
type PlanItem struct {
	Kind   string
	Name   string
	Action PlanAction
	Detail string
}

// PlanResult is the full diff bundle. HasDrift() flags whether any item is
// ImmutableDrift so the cmd can exit non-zero (CI-friendly).
type PlanResult struct {
	Items []PlanItem

	// Warnings are advisory lines that aren't tied to a single declared
	// resource: declared-but-unwired features, and account resources that look
	// like they belong to this app but are no longer declared. They never
	// block an apply — they exist so the gap isn't silent.
	Warnings []string
}

// HasDrift reports whether any item is an immutable drift.
func (r *PlanResult) HasDrift() bool {
	for _, item := range r.Items {
		if item.Action == PlanImmutableDrift {
			return true
		}
	}

	return false
}

// HasChanges reports whether the plan includes creates, updates, or immutable drifts.
func (r *PlanResult) HasChanges() bool {
	for _, item := range r.Items {
		if item.Action == PlanCreate || item.Action == PlanUpdate || item.Action == PlanImmutableDrift {
			return true
		}
	}

	return false
}

// Plan computes a dry-run diff for every IaC resource declared under
// cfg.Serverless.Cloudflare.Resources. Read-only: makes GET / List calls
// against the CF API but no mutations. Caller must have already called
// Initialize() so p.cf is wired.
//
// Scope: hyperdrive, queues, vectorize, ai_gateway, dns. Custom domains and
// routes are tied to worker upload (not standalone resources) and so are not
// planned here — they're computed during DeployCompute.
func (p *CloudflareProvider) Plan(ctx context.Context, cfg *config.NextDeployConfig) (*PlanResult, error) {
	err := p.SyncResourceState(ctx, cfg)
	if err != nil {
		return nil, err
	}

	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return &PlanResult{Items: nil, Warnings: nil}, nil
	}

	out := &PlanResult{Items: nil, Warnings: nil}

	// Declaring nothing is not the same as having nothing. An account that
	// was provisioned by hand (or by a previous config) still has resources
	// this app's name points at, and that is exactly the case where the user
	// most needs to be told what exists — so the unmanaged scan runs even
	// with an empty resources block.
	if res := cfg.Serverless.Cloudflare.Resources; res != nil {
		err = p.appendDeclaredResourcePlans(ctx, cfg, res, out)
		if err != nil {
			return nil, err
		}
	}

	p.appendWorkerAndEdgePlan(cfg, out)
	p.appendAdvisories(ctx, cfg, out)

	return out, nil
}

// appendDeclaredResourcePlans plans every standalone resource declared under
// resources, in a fixed order: registry drivers first, then d1, kv,
// hyperdrive, queues, vectorize, ai_gateway, dns and zone_settings. The first
// planner error aborts the whole plan.
func (p *CloudflareProvider) appendDeclaredResourcePlans(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	res *config.CFResources,
	out *PlanResult,
) error {
	steps := []func() error{
		func() error { return p.appendResourceDriverPlans(ctx, cfg, out) },
		func() error {
			return appendPlanItems(ctx, out, res.D1,
				func(decl *config.CFD1Resource) string { return fmt.Sprintf("plan d1 %q", decl.Name) },
				func(ctx context.Context, decl *config.CFD1Resource) (PlanItem, error) { return p.planD1(ctx, decl) })
		},
		func() error {
			return appendPlanItems(ctx, out, res.KV,
				func(decl *config.CFKVResource) string { return fmt.Sprintf("plan kv %q", decl.Name) },
				func(ctx context.Context, decl *config.CFKVResource) (PlanItem, error) { return p.planKV(ctx, *decl) })
		},
		func() error {
			return appendPlanItems(ctx, out, res.Hyperdrive,
				func(decl *config.CFHyperdriveResource) string { return fmt.Sprintf("plan hyperdrive %q", decl.Name) },
				func(ctx context.Context, decl *config.CFHyperdriveResource) (PlanItem, error) {
					return p.planHyperdrive(ctx, cfg, decl)
				})
		},
		func() error {
			return appendPlanItems(ctx, out, res.Queues,
				func(decl *config.CFQueueResource) string { return fmt.Sprintf("plan queue %q", decl.Name) },
				func(ctx context.Context, decl *config.CFQueueResource) (PlanItem, error) {
					return p.planQueue(ctx, *decl)
				})
		},
		func() error {
			return appendPlanItems(ctx, out, res.Vectorize,
				func(decl *config.CFVectorizeResource) string { return fmt.Sprintf("plan vectorize %q", decl.Name) },
				p.planVectorize)
		},
		func() error {
			return appendPlanItems(ctx, out, res.AIGateway,
				func(decl *config.CFAIGatewayResource) string { return fmt.Sprintf("plan ai_gateway %q", decl.Slug) },
				func(ctx context.Context, decl *config.CFAIGatewayResource) (PlanItem, error) {
					return p.planAIGateway(ctx, *decl)
				})
		},
		func() error {
			return appendPlanItems(ctx, out, res.DNS,
				func(decl *config.CFDNSRecord) string { return fmt.Sprintf("plan dns %s/%s", decl.Type, decl.Name) },
				p.planDNSRecord)
		},
		func() error { return p.appendZoneSettingsPlan(ctx, res.ZoneSettings, out) },
	}

	for _, step := range steps {
		err := step()
		if err != nil {
			return err
		}
	}

	return nil
}

// appendPlanItems runs plan for each declaration (by pointer, to avoid copying
// large config structs) and appends the results. A planner error is prefixed
// with label so the operator can tell which declaration failed.
func appendPlanItems[T any](
	ctx context.Context,
	out *PlanResult,
	decls []T,
	label func(decl *T) string,
	plan func(ctx context.Context, decl *T) (PlanItem, error),
) error {
	for i := range decls {
		item, err := plan(ctx, &decls[i])
		if err != nil {
			return fmt.Errorf("%s: %w", label(&decls[i]), err)
		}

		out.Items = append(out.Items, item)
	}

	return nil
}

// appendResourceDriverPlans plans every resource kind in the driver registry.
func (p *CloudflareProvider) appendResourceDriverPlans(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	out *PlanResult,
) error {
	for _, drv := range p.resourceDrivers() {
		items, err := drv.Plan(ctx, cfg)
		if err != nil {
			return fmt.Errorf("plan %s: %w", drv.Kind(), err)
		}

		out.Items = append(out.Items, items...)
	}

	return nil
}

// appendZoneSettingsPlan plans the optional zone_settings block.
func (p *CloudflareProvider) appendZoneSettingsPlan(
	ctx context.Context,
	settings *config.CFZoneSettings,
	out *PlanResult,
) error {
	if settings == nil {
		return nil
	}

	item, err := p.planZoneSettings(ctx, *settings)
	if err != nil {
		return fmt.Errorf("plan zone_settings %q: %w", settings.Zone, err)
	}

	out.Items = append(out.Items, item)

	return nil
}

// appendWorkerAndEdgePlan surfaces Worker-bound resources (Workflows, Queue
// consumers, Cron triggers, Custom Domains) in `nextdeploy plan` so the
// operator sees the full topology before running `apply` or `ship`.
func (p *CloudflareProvider) appendWorkerAndEdgePlan(cfg *config.NextDeployConfig, out *PlanResult) {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return
	}

	cfCfg := cfg.Serverless.Cloudflare
	workerName := p.getWorkerName(cfg)

	out.Items = append(out.Items, workflowBindingPlanItems(cfCfg.Bindings, workerName)...)
	out.Items = append(out.Items, queueConsumerPlanItems(cfCfg.Bindings, workerName)...)
	out.Items = append(out.Items, cronTriggerPlanItems(cfCfg.Triggers, workerName)...)
	out.Items = append(out.Items, customDomainPlanItems(cfCfg.CustomDomains, workerName)...)
}

// workflowBindingPlanItems reports each declared Workflow binding. A blank
// script_name means the Workflow runs on this app's own Worker.
func workflowBindingPlanItems(bindings *config.CFBindings, workerName string) []PlanItem {
	if bindings == nil {
		return nil
	}

	var items []PlanItem

	for _, workflow := range bindings.Workflows {
		script := strings.TrimSpace(workflow.ScriptName)
		if script == "" {
			script = workerName
		}

		items = append(items, PlanItem{
			Kind:   planItemKindWorkflow,
			Name:   workflow.Name,
			Action: PlanUpdate,
			Detail: fmt.Sprintf("class=%s script=%s (reconciled on ship)", workflow.ClassName, script),
		})
	}

	return items
}

// queueConsumerPlanItems reports each queue consumer the Worker will be wired to.
func queueConsumerPlanItems(bindings *config.CFBindings, workerName string) []PlanItem {
	if bindings == nil || bindings.Queues == nil {
		return nil
	}

	var items []PlanItem

	for _, consumer := range bindings.Queues.Consumers {
		detail := "worker=" + workerName
		if consumer.DeadLetterQueue != "" {
			detail += " dlq=" + consumer.DeadLetterQueue
		}

		items = append(items, PlanItem{
			Kind:   planItemKindQueueConsumer,
			Name:   consumer.Queue,
			Action: PlanUpdate,
			Detail: detail + " (wired on ship)",
		})
	}

	return items
}

// cronTriggerPlanItems reports the Worker's cron schedules as a single row.
func cronTriggerPlanItems(triggers *config.CFTriggers, workerName string) []PlanItem {
	if triggers == nil || len(triggers.Crons) == 0 {
		return nil
	}

	return []PlanItem{{
		Kind:   planItemKindCron,
		Name:   workerName,
		Action: PlanUpdate,
		Detail: fmt.Sprintf("%d schedule(s): %s", len(triggers.Crons), strings.Join(triggers.Crons, ", ")),
	}}
}

// customDomainPlanItems reports each custom domain attached on ship.
func customDomainPlanItems(domains []config.CFCustomDomain, workerName string) []PlanItem {
	items := make([]PlanItem, 0, len(domains))
	for _, domain := range domains {
		items = append(items, PlanItem{
			Kind:   planItemKindCustomDomain,
			Name:   domain.Hostname,
			Action: PlanUpdate,
			Detail: fmt.Sprintf("→ %s (attached on ship)", workerName),
		})
	}

	return items
}

func (p *CloudflareProvider) planZoneSettings(ctx context.Context, settings config.CFZoneSettings) (PlanItem, error) {
	if settings.Zone == "" {
		return PlanItem{}, errPlanZoneRequired
	}

	if settings.MinTTL <= 0 {
		return PlanItem{
			Kind:   planItemKindZoneSettings,
			Name:   settings.Zone,
			Action: PlanNoOp,
			Detail: "no min_ttl override configured",
		}, nil
	}

	if settings.MinTTL == dnsAutoTTL {
		return PlanItem{}, errPlanMinTTLAuto
	}

	zoneID, err := p.getZoneID(ctx, settings.Zone)
	if err != nil {
		return PlanItem{}, err
	}

	toLower, skippedUnsupported, err := p.countRecordsAboveMinTTL(ctx, zoneID, settings.MinTTL)
	if err != nil {
		return PlanItem{}, err
	}

	return zoneSettingsPlanItem(settings, toLower, skippedUnsupported), nil
}

// countRecordsAboveMinTTL counts the zone's records whose TTL exceeds minTTL
// and would be lowered, plus those that would be skipped because NextDeploy
// cannot rebuild their record body. Auto-TTL records are left alone.
func (p *CloudflareProvider) countRecordsAboveMinTTL(
	ctx context.Context,
	zoneID string,
	minTTL int,
) (toLower, skippedUnsupported int, err error) {
	target := dns.TTL(minTTL)

	iter := p.cf.DNS.Records.ListAutoPaging(ctx, dns.RecordListParams{
		ZoneID: cloudflare.F(zoneID),
	})
	for iter.Next() {
		record := iter.Current()
		if record.TTL <= target || record.TTL == dnsAutoTTL {
			continue
		}

		_, _, buildErr := buildDNSRecordBody(record.Name, string(record.Type), record.Content, minTTL, record.Proxied)
		if buildErr != nil {
			skippedUnsupported++

			continue
		}

		toLower++
	}

	err = iter.Err()
	if err != nil {
		return 0, 0, fmt.Errorf("list records: %w", err)
	}

	return toLower, skippedUnsupported, nil
}

// zoneSettingsPlanItem renders the zone_settings row from the record counts.
func zoneSettingsPlanItem(settings config.CFZoneSettings, toLower, skippedUnsupported int) PlanItem {
	action := PlanUpdate
	detail := fmt.Sprintf("will lower TTL on %d record(s) to %ds", toLower, settings.MinTTL)

	if toLower == 0 {
		action = PlanNoOp
		detail = fmt.Sprintf("all supported records already <= %ds", settings.MinTTL)
	}

	if skippedUnsupported > 0 {
		detail += fmt.Sprintf(" (%d unsupported record(s) skipped)", skippedUnsupported)
	}

	return PlanItem{
		Kind:   planItemKindZoneSettings,
		Name:   settings.Zone,
		Action: action,
		Detail: detail,
	}
}

// appendAdvisories attaches the non-resource-scoped warnings: undeclared queue
// consumers, and account resources that match this app but aren't declared.
//
// Advisory only. A token that can't list one product shouldn't sink a plan
// that otherwise succeeded, so a scan failure degrades to a note.
func (p *CloudflareProvider) appendAdvisories(ctx context.Context, cfg *config.NextDeployConfig, out *PlanResult) {
	out.Warnings = append(out.Warnings, queueConsumerWarnings(cfg.Serverless.Cloudflare)...)

	unmanaged, err := p.scanUnmanaged(ctx, cfg)
	if err != nil {
		out.Warnings = append(out.Warnings,
			fmt.Sprintf("could not check for orphaned resources: %v", err))
	}

	out.Warnings = append(out.Warnings, unmanagedWarnings(unmanaged)...)
}

// planD1 reports create, update (when pending SQL migrations exist), or no-op
// for a D1 database. For an existing DB with MigrationsDir, it queries
// _nextdeploy_migrations read-only to surface exact pending migration names.
func (p *CloudflareProvider) planD1(ctx context.Context, decl *config.CFD1Resource) (PlanItem, error) {
	if decl.Name == "" {
		return PlanItem{}, errPlanNameRequired
	}

	dbID, err := p.findD1ID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, err
	}

	var files []string

	detail := ""

	if decl.MigrationsDir != "" {
		files, err = sortedMigrationFiles(decl.MigrationsDir)
		if err != nil {
			return PlanItem{}, err
		}

		detail = fmt.Sprintf("%d migration file(s) in %s", len(files), decl.MigrationsDir)
	}

	if dbID == "" {
		return PlanItem{Kind: planItemKindD1, Name: decl.Name, Action: PlanCreate, Detail: detail}, nil
	}

	if len(files) > 0 {
		item, ok := p.planExistingD1Migrations(ctx, decl.Name, dbID, files)
		if ok {
			return item, nil
		}
	}

	return PlanItem{Kind: planItemKindD1, Name: decl.Name, Action: PlanNoOp, Detail: detail}, nil
}

// planExistingD1Migrations compares the migration files against the applied
// set recorded in the live database. ok is false when the applied set could
// not be read (e.g. the tracking table does not exist yet), in which case the
// caller falls back to a plain no-op row.
func (p *CloudflareProvider) planExistingD1Migrations(
	ctx context.Context,
	name, dbID string,
	files []string,
) (item PlanItem, ok bool) {
	applied, err := p.queryAppliedMigrationsReadOnly(ctx, dbID)
	if err != nil {
		return PlanItem{Kind: "", Name: "", Action: "", Detail: ""}, false
	}

	pending := pendingMigrations(files, applied)
	if len(pending) == 0 {
		return PlanItem{
			Kind:   planItemKindD1,
			Name:   name,
			Action: PlanNoOp,
			Detail: fmt.Sprintf("all %d migration(s) applied", len(files)),
		}, true
	}

	names := make([]string, 0, len(pending))
	for _, file := range pending {
		names = append(names, filepathBase(file))
	}

	return PlanItem{
		Kind:   planItemKindD1,
		Name:   name,
		Action: PlanUpdate,
		Detail: fmt.Sprintf("%d pending migration(s): %s", len(pending), strings.Join(names, ", ")),
	}, true
}

// filepathBase returns the last element of a slash- or backslash-separated
// path, so migration names render the same on every OS.
func filepathBase(path string) string {
	idx := strings.LastIndexAny(path, `/\`)
	if idx < 0 {
		return path
	}

	return path[idx+1:]
}

func (p *CloudflareProvider) planKV(ctx context.Context, decl config.CFKVResource) (PlanItem, error) {
	if decl.Name == "" {
		return PlanItem{}, errPlanNameRequired
	}

	nsID, err := p.findKVNamespaceID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, err
	}

	if nsID == "" {
		return PlanItem{Kind: planItemKindKV, Name: decl.Name, Action: PlanCreate, Detail: ""}, nil
	}

	return PlanItem{Kind: planItemKindKV, Name: decl.Name, Action: PlanNoOp, Detail: ""}, nil
}

func (p *CloudflareProvider) planHyperdrive(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	decl *config.CFHyperdriveResource,
) (PlanItem, error) {
	hyperdriveID, err := p.findHyperdriveID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, err
	}

	if hyperdriveID == "" {
		return PlanItem{Kind: planItemKindHyperdrive, Name: decl.Name, Action: PlanCreate, Detail: ""}, nil
	}
	// Compare SHA-256 fingerprint of desired origin + caching against cfstate
	// ConfigHash so unchanged Hyperdrive configs report PlanNoOp (keeping
	// `nextdeploy plan --detailed-exitcode` idempotent in CI).
	desiredHash, hashErr := p.computeHyperdriveConfigHash(ctx, cfg, decl)
	if hashErr == nil && desiredHash != "" &&
		p.lookupStoredConfigHash(planItemKindHyperdrive, decl.Name) == desiredHash {
		return PlanItem{Kind: planItemKindHyperdrive, Name: decl.Name, Action: PlanNoOp, Detail: ""}, nil
	}

	return PlanItem{
		Kind:   planItemKindHyperdrive,
		Name:   decl.Name,
		Action: PlanUpdate,
		Detail: "origin/caching will be reconciled",
	}, nil
}

func (p *CloudflareProvider) planQueue(ctx context.Context, decl config.CFQueueResource) (PlanItem, error) {
	queueID, err := p.findQueueID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, err
	}

	if queueID == "" {
		return PlanItem{Kind: planItemKindQueue, Name: decl.Name, Action: PlanCreate, Detail: ""}, nil
	}

	return PlanItem{Kind: planItemKindQueue, Name: decl.Name, Action: PlanNoOp, Detail: ""}, nil
}

func (p *CloudflareProvider) planVectorize(ctx context.Context, decl *config.CFVectorizeResource) (PlanItem, error) {
	if decl.Dimensions <= 0 {
		return PlanItem{}, errVectorizeDimsNotPositive
	}

	metric, err := normalizeVectorizeMetric(decl.Metric)
	if err != nil {
		return PlanItem{}, err
	}

	existing, err := p.cf.Vectorize.Indexes.Get(ctx, decl.Name, vectorize.IndexGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		if isCFNotFound(err) {
			return PlanItem{
				Kind:   planItemKindVectorize,
				Name:   decl.Name,
				Action: PlanCreate,
				Detail: fmt.Sprintf("dims=%d metric=%s", decl.Dimensions, metric),
			}, nil
		}

		return PlanItem{}, fmt.Errorf("get index: %w", err)
	}

	drifts := vectorizeImmutableDrifts(decl.Dimensions, metric, &existing.Config)
	if len(drifts) > 0 {
		return PlanItem{
			Kind:   planItemKindVectorize,
			Name:   decl.Name,
			Action: PlanImmutableDrift,
			Detail: strings.Join(drifts, "; ") + " (immutable; manual delete required)",
		}, nil
	}

	item, ok := p.planVectorizeMetadataIndexes(ctx, decl)
	if ok {
		return item, nil
	}

	return PlanItem{Kind: planItemKindVectorize, Name: decl.Name, Action: PlanNoOp, Detail: ""}, nil
}

// vectorizeImmutableDrifts lists the immutable settings (dimensions, metric)
// where the live index differs from the declaration.
func vectorizeImmutableDrifts(
	dimensions int,
	metric vectorize.IndexDimensionConfigurationMetric,
	existing *vectorize.IndexDimensionConfiguration,
) []string {
	var drifts []string
	if int64(dimensions) != existing.Dimensions {
		drifts = append(drifts, fmt.Sprintf("dimensions: declared=%d existing=%d", dimensions, existing.Dimensions))
	}

	if existing.Metric != metric {
		drifts = append(drifts, fmt.Sprintf("metric: declared=%q existing=%q", metric, existing.Metric))
	}

	return drifts
}

// planVectorizeMetadataIndexes returns an update row when declared metadata
// indexes are missing on the live index. ok is false when nothing is missing
// or the live list could not be read (advisory: plan stays a no-op).
func (p *CloudflareProvider) planVectorizeMetadataIndexes(
	ctx context.Context,
	decl *config.CFVectorizeResource,
) (item PlanItem, ok bool) {
	if len(decl.MetadataIndexes) == 0 {
		return PlanItem{Kind: "", Name: "", Action: "", Detail: ""}, false
	}

	missing, err := p.missingVectorizeMetadataIndexes(ctx, decl.Name, decl.MetadataIndexes)
	if err != nil || len(missing) == 0 {
		return PlanItem{Kind: "", Name: "", Action: "", Detail: ""}, false
	}

	props := make([]string, 0, len(missing))
	for _, index := range missing {
		props = append(props, index.PropertyName+":"+index.Type)
	}

	return PlanItem{
		Kind:   planItemKindVectorize,
		Name:   decl.Name,
		Action: PlanUpdate,
		Detail: fmt.Sprintf("create %d metadata index(es): %s", len(missing), strings.Join(props, ", ")),
	}, true
}

func (p *CloudflareProvider) planAIGateway(ctx context.Context, decl config.CFAIGatewayResource) (PlanItem, error) {
	if decl.Slug == "" {
		return PlanItem{}, errPlanSlugRequired
	}

	_, err := p.cf.AIGateway.Get(ctx, decl.Slug, ai_gateway.AIGatewayGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err == nil {
		return PlanItem{Kind: planItemKindAIGateway, Name: decl.Slug, Action: PlanNoOp, Detail: ""}, nil
	}

	if isCFNotFound(err) {
		return PlanItem{Kind: planItemKindAIGateway, Name: decl.Slug, Action: PlanCreate, Detail: ""}, nil
	}

	return PlanItem{}, fmt.Errorf("get gateway: %w", err)
}

func (p *CloudflareProvider) planDNSRecord(ctx context.Context, decl *config.CFDNSRecord) (PlanItem, error) {
	if decl.Zone == "" || decl.Name == "" || decl.Type == "" || decl.Content == "" {
		return PlanItem{}, errPlanDNSFieldsRequired
	}

	zoneID, err := p.getZoneID(ctx, decl.Zone)
	if err != nil {
		return PlanItem{}, err
	}

	fqdn := dnsRecordFQDN(decl.Name, decl.Zone)
	recType := strings.ToUpper(decl.Type)

	existing, err := p.findDNSRecords(ctx, zoneID, fqdn, recType)
	if err != nil {
		return PlanItem{}, err
	}

	return dnsRecordPlanItem(decl, fqdn, recType, existing), nil
}

// dnsRecordPlanItem mirrors ensureDNSRecord: a matching record anywhere in the
// set is a no-op; the same record with other settings, or a single-valued
// type (CNAME) with exactly one record, updates in place; otherwise we create
// (never rewrite a multi-valued sibling).
func dnsRecordPlanItem(decl *config.CFDNSRecord, fqdn, recType string, existing []dns.RecordResponse) PlanItem {
	ttl := decl.TTL
	if ttl <= 0 {
		ttl = dnsAutoTTL
	}

	itemName := fmt.Sprintf("%s/%s", recType, fqdn)
	create := PlanItem{
		Kind:   planItemKindDNS,
		Name:   itemName,
		Action: PlanCreate,
		Detail: fmt.Sprintf("→ %s (ttl=%d, proxied=%v)", decl.Content, ttl, decl.Proxied),
	}

	want := newDNSRecordValue(decl, recType, ttl)
	if anyDNSRecordMatches(existing, &want) {
		return PlanItem{Kind: planItemKindDNS, Name: itemName, Action: PlanNoOp, Detail: ""}
	}

	if idx := dnsRecordToEdit(existing, &want); idx >= 0 {
		return PlanItem{
			Kind:   planItemKindDNS,
			Name:   itemName,
			Action: PlanUpdate,
			Detail: strings.Join(dnsRecordDiffs(&existing[idx], &want), ", "),
		}
	}

	return create
}

// dnsRecordDiffs describes the field-level changes between the live record
// and the declaration.
func dnsRecordDiffs(cur *dns.RecordResponse, want *dnsRecordValue) []string {
	var diffs []string
	if want.recType != dnsRecTypeSRV && cur.Content != want.content {
		diffs = append(diffs, fmt.Sprintf("content: %q → %q", cur.Content, want.content))
	}

	if int(cur.TTL) != want.ttl {
		diffs = append(diffs, fmt.Sprintf("ttl: %d → %d", int(cur.TTL), want.ttl))
	}

	if cur.Proxied != want.proxied {
		diffs = append(diffs, fmt.Sprintf("proxied: %v → %v", cur.Proxied, want.proxied))
	}

	return append(diffs, dnsPriorityDiffs(cur, want)...)
}

// dnsPriorityDiffs describes MX and SRV priority and weight changes.
func dnsPriorityDiffs(cur *dns.RecordResponse, want *dnsRecordValue) []string {
	var diffs []string

	if want.recType == dnsRecTypeMX && cur.Priority != want.priority {
		diffs = append(diffs, fmt.Sprintf("priority: %g → %g", cur.Priority, want.priority))
	}

	data, ok := cur.Data.(dns.SRVRecordData)
	if !ok || want.recType != dnsRecTypeSRV {
		return diffs
	}

	if data.Priority != want.srv.priority {
		diffs = append(diffs, fmt.Sprintf("priority: %g → %g", data.Priority, want.srv.priority))
	}

	if data.Weight != want.srv.weight {
		diffs = append(diffs, fmt.Sprintf("weight: %g → %g", data.Weight, want.srv.weight))
	}

	return diffs
}
