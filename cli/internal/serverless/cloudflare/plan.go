package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aynaash/nextdeploy/shared/config"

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

func (r *PlanResult) HasDrift() bool {
	for _, it := range r.Items {
		if it.Action == PlanImmutableDrift {
			return true
		}
	}

	return false
}

// HasChanges reports whether the plan includes creates, updates, or immutable drifts.
func (r *PlanResult) HasChanges() bool {
	for _, it := range r.Items {
		if it.Action == PlanCreate || it.Action == PlanUpdate || it.Action == PlanImmutableDrift {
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
		return &PlanResult{}, nil
	}

	out := &PlanResult{}

	// Declaring nothing is not the same as having nothing. An account that
	// was provisioned by hand (or by a previous config) still has resources
	// this app's name points at, and that is exactly the case where the user
	// most needs to be told what exists — so the unmanaged scan runs even
	// with an empty resources block.
	if cfg.Serverless.Cloudflare.Resources == nil {
		p.appendWorkerAndEdgePlan(cfg, out)
		p.appendAdvisories(ctx, cfg, out)

		return out, nil
	}

	res := cfg.Serverless.Cloudflare.Resources

	for _, drv := range p.resourceDrivers() {
		items, err := drv.Plan(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("plan %s: %w", drv.Kind(), err)
		}

		out.Items = append(out.Items, items...)
	}

	for _, d := range res.D1 {
		item, err := p.planD1(ctx, d)
		if err != nil {
			return nil, fmt.Errorf("plan d1 %q: %w", d.Name, err)
		}

		out.Items = append(out.Items, item)
	}

	for _, k := range res.KV {
		item, err := p.planKV(ctx, k)
		if err != nil {
			return nil, fmt.Errorf("plan kv %q: %w", k.Name, err)
		}

		out.Items = append(out.Items, item)
	}

	for _, h := range res.Hyperdrive {
		item, err := p.planHyperdrive(ctx, cfg, h)
		if err != nil {
			return nil, fmt.Errorf("plan hyperdrive %q: %w", h.Name, err)
		}

		out.Items = append(out.Items, item)
	}

	for _, q := range res.Queues {
		item, err := p.planQueue(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("plan queue %q: %w", q.Name, err)
		}

		out.Items = append(out.Items, item)
	}

	for _, v := range res.Vectorize {
		item, err := p.planVectorize(ctx, v)
		if err != nil {
			return nil, fmt.Errorf("plan vectorize %q: %w", v.Name, err)
		}

		out.Items = append(out.Items, item)
	}

	for _, g := range res.AIGateway {
		item, err := p.planAIGateway(ctx, g)
		if err != nil {
			return nil, fmt.Errorf("plan ai_gateway %q: %w", g.Slug, err)
		}

		out.Items = append(out.Items, item)
	}

	for _, d := range res.DNS {
		item, err := p.planDNSRecord(ctx, d)
		if err != nil {
			return nil, fmt.Errorf("plan dns %s/%s: %w", d.Type, d.Name, err)
		}

		out.Items = append(out.Items, item)
	}

	if res.ZoneSettings != nil {
		item, err := p.planZoneSettings(ctx, *res.ZoneSettings)
		if err != nil {
			return nil, fmt.Errorf("plan zone_settings %q: %w", res.ZoneSettings.Zone, err)
		}

		out.Items = append(out.Items, item)
	}

	p.appendWorkerAndEdgePlan(cfg, out)
	p.appendAdvisories(ctx, cfg, out)

	return out, nil
}

// appendWorkerAndEdgePlan surfaces Worker-bound resources (Workflows, Queue
// consumers, Cron triggers, Custom Domains) in `nextdeploy plan` so the
// operator sees the full topology before running `apply` or `ship`.
func (p *CloudflareProvider) appendWorkerAndEdgePlan(cfg *config.NextDeployConfig, out *PlanResult) {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		return
	}

	cf := cfg.Serverless.Cloudflare
	workerName := p.getWorkerName(cfg)

	if cf.Bindings != nil {
		for _, wf := range cf.Bindings.Workflows {
			script := strings.TrimSpace(wf.ScriptName)
			if script == "" {
				script = workerName
			}

			out.Items = append(out.Items, PlanItem{
				Kind:   "workflow",
				Name:   wf.Name,
				Action: PlanUpdate,
				Detail: fmt.Sprintf("class=%s script=%s (reconciled on ship)", wf.ClassName, script),
			})
		}

		if cf.Bindings.Queues != nil {
			for _, c := range cf.Bindings.Queues.Consumers {
				detail := "worker=" + workerName
				if c.DeadLetterQueue != "" {
					detail += " dlq=" + c.DeadLetterQueue
				}

				out.Items = append(out.Items, PlanItem{
					Kind:   "queue_consumer",
					Name:   c.Queue,
					Action: PlanUpdate,
					Detail: detail + " (wired on ship)",
				})
			}
		}
	}

	if cf.Triggers != nil && len(cf.Triggers.Crons) > 0 {
		out.Items = append(out.Items, PlanItem{
			Kind:   "cron",
			Name:   workerName,
			Action: PlanUpdate,
			Detail: fmt.Sprintf("%d schedule(s): %s", len(cf.Triggers.Crons), strings.Join(cf.Triggers.Crons, ", ")),
		})
	}

	for _, cd := range cf.CustomDomains {
		out.Items = append(out.Items, PlanItem{
			Kind:   "custom_domain",
			Name:   cd.Hostname,
			Action: PlanUpdate,
			Detail: fmt.Sprintf("→ %s (attached on ship)", workerName),
		})
	}
}

func (p *CloudflareProvider) planZoneSettings(ctx context.Context, s config.CFZoneSettings) (PlanItem, error) {
	if s.Zone == "" {
		return PlanItem{}, errors.New("zone is required")
	}

	if s.MinTTL <= 0 {
		return PlanItem{
			Kind:   "zone_settings",
			Name:   s.Zone,
			Action: PlanNoOp,
			Detail: "no min_ttl override configured",
		}, nil
	}

	if s.MinTTL == 1 {
		return PlanItem{}, errors.New("min_ttl=1 (auto) is not a valid floor; pick an explicit seconds value")
	}

	zoneID, err := p.getZoneID(ctx, s.Zone)
	if err != nil {
		return PlanItem{}, err
	}

	target := dns.TTL(s.MinTTL)

	var toLower, skippedUnsupported int

	iter := p.cf.DNS.Records.ListAutoPaging(ctx, dns.RecordListParams{
		ZoneID: cloudflare.F(zoneID),
	})
	for iter.Next() {
		r := iter.Current()
		if r.TTL <= target || r.TTL == 1 {
			continue
		}

		if _, _, err := buildDNSRecordBody(r.Name, string(r.Type), r.Content, s.MinTTL, r.Proxied); err != nil {
			skippedUnsupported++

			continue
		}

		toLower++
	}

	if err := iter.Err(); err != nil {
		return PlanItem{}, fmt.Errorf("list records: %w", err)
	}

	if toLower == 0 {
		detail := fmt.Sprintf("all supported records already <= %ds", s.MinTTL)
		if skippedUnsupported > 0 {
			detail += fmt.Sprintf(" (%d unsupported record(s) skipped)", skippedUnsupported)
		}

		return PlanItem{
			Kind:   "zone_settings",
			Name:   s.Zone,
			Action: PlanNoOp,
			Detail: detail,
		}, nil
	}

	detail := fmt.Sprintf("will lower TTL on %d record(s) to %ds", toLower, s.MinTTL)
	if skippedUnsupported > 0 {
		detail += fmt.Sprintf(" (%d unsupported record(s) skipped)", skippedUnsupported)
	}

	return PlanItem{
		Kind:   "zone_settings",
		Name:   s.Zone,
		Action: PlanUpdate,
		Detail: detail,
	}, nil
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
func (p *CloudflareProvider) planD1(ctx context.Context, decl config.CFD1Resource) (PlanItem, error) {
	if decl.Name == "" {
		return PlanItem{}, errors.New("name is required")
	}

	id, err := p.findD1ID(ctx, decl.Name)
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

	if id == "" {
		return PlanItem{Kind: "d1", Name: decl.Name, Action: PlanCreate, Detail: detail}, nil
	}

	if len(files) > 0 {
		applied, qErr := p.queryAppliedMigrationsReadOnly(ctx, id)
		if qErr == nil {
			pending := pendingMigrations(files, applied)
			if len(pending) > 0 {
				names := make([]string, 0, len(pending))
				for _, f := range pending {
					names = append(names, filepathBase(f))
				}

				return PlanItem{
					Kind:   "d1",
					Name:   decl.Name,
					Action: PlanUpdate,
					Detail: fmt.Sprintf("%d pending migration(s): %s", len(pending), strings.Join(names, ", ")),
				}, nil
			}

			return PlanItem{Kind: "d1", Name: decl.Name, Action: PlanNoOp, Detail: fmt.Sprintf("all %d migration(s) applied", len(files))}, nil
		}
	}

	return PlanItem{Kind: "d1", Name: decl.Name, Action: PlanNoOp, Detail: detail}, nil
}

func filepathBase(p string) string {
	idx := strings.LastIndexAny(p, `/\`)
	if idx < 0 {
		return p
	}

	return p[idx+1:]
}

func (p *CloudflareProvider) planKV(ctx context.Context, decl config.CFKVResource) (PlanItem, error) {
	if decl.Name == "" {
		return PlanItem{}, errors.New("name is required")
	}

	id, err := p.findKVNamespaceID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, err
	}

	if id == "" {
		return PlanItem{Kind: "kv", Name: decl.Name, Action: PlanCreate}, nil
	}

	return PlanItem{Kind: "kv", Name: decl.Name, Action: PlanNoOp}, nil
}

func (p *CloudflareProvider) planHyperdrive(ctx context.Context, cfg *config.NextDeployConfig, decl config.CFHyperdriveResource) (PlanItem, error) {
	id, err := p.findHyperdriveID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, err
	}

	if id == "" {
		return PlanItem{Kind: "hyperdrive", Name: decl.Name, Action: PlanCreate}, nil
	}
	// Compare SHA-256 fingerprint of desired origin + caching against cfstate
	// ConfigHash so unchanged Hyperdrive configs report PlanNoOp (keeping
	// `nextdeploy plan --detailed-exitcode` idempotent in CI).
	if desiredHash, hErr := p.computeHyperdriveConfigHash(cfg, decl); hErr == nil && desiredHash != "" {
		if stored := p.lookupStoredConfigHash("hyperdrive", decl.Name); stored != "" && stored == desiredHash {
			return PlanItem{Kind: "hyperdrive", Name: decl.Name, Action: PlanNoOp}, nil
		}
	}

	return PlanItem{Kind: "hyperdrive", Name: decl.Name, Action: PlanUpdate, Detail: "origin/caching will be reconciled"}, nil
}

func (p *CloudflareProvider) planQueue(ctx context.Context, decl config.CFQueueResource) (PlanItem, error) {
	id, err := p.findQueueID(ctx, decl.Name)
	if err != nil {
		return PlanItem{}, err
	}

	if id == "" {
		return PlanItem{Kind: "queue", Name: decl.Name, Action: PlanCreate}, nil
	}

	return PlanItem{Kind: "queue", Name: decl.Name, Action: PlanNoOp}, nil
}

func (p *CloudflareProvider) planVectorize(ctx context.Context, decl config.CFVectorizeResource) (PlanItem, error) {
	if decl.Dimensions <= 0 {
		return PlanItem{}, errors.New("dimensions must be > 0")
	}

	metric, err := normalizeVectorizeMetric(decl.Metric)
	if err != nil {
		return PlanItem{}, err
	}

	existing, err := p.cf.Vectorize.Indexes.Get(ctx, decl.Name, vectorize.IndexGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return PlanItem{Kind: "vectorize", Name: decl.Name, Action: PlanCreate, Detail: fmt.Sprintf("dims=%d metric=%s", decl.Dimensions, metric)}, nil
		}

		return PlanItem{}, err
	}

	var drifts []string
	if int64(decl.Dimensions) != existing.Config.Dimensions {
		drifts = append(drifts, fmt.Sprintf("dimensions: declared=%d existing=%d", decl.Dimensions, existing.Config.Dimensions))
	}

	if existing.Config.Metric != metric {
		drifts = append(drifts, fmt.Sprintf("metric: declared=%q existing=%q", metric, existing.Config.Metric))
	}

	if len(drifts) > 0 {
		return PlanItem{
			Kind:   "vectorize",
			Name:   decl.Name,
			Action: PlanImmutableDrift,
			Detail: strings.Join(drifts, "; ") + " (immutable; manual delete required)",
		}, nil
	}

	if len(decl.MetadataIndexes) > 0 {
		missing, mErr := p.missingVectorizeMetadataIndexes(ctx, decl.Name, decl.MetadataIndexes)
		if mErr == nil && len(missing) > 0 {
			props := make([]string, 0, len(missing))
			for _, m := range missing {
				props = append(props, m.PropertyName+":"+m.Type)
			}

			return PlanItem{
				Kind:   "vectorize",
				Name:   decl.Name,
				Action: PlanUpdate,
				Detail: fmt.Sprintf("create %d metadata index(es): %s", len(missing), strings.Join(props, ", ")),
			}, nil
		}
	}

	return PlanItem{Kind: "vectorize", Name: decl.Name, Action: PlanNoOp}, nil
}

func (p *CloudflareProvider) planAIGateway(ctx context.Context, decl config.CFAIGatewayResource) (PlanItem, error) {
	if decl.Slug == "" {
		return PlanItem{}, errors.New("slug is required")
	}

	_, err := p.cf.AIGateway.Get(ctx, decl.Slug, ai_gateway.AIGatewayGetParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err == nil {
		return PlanItem{Kind: "ai_gateway", Name: decl.Slug, Action: PlanNoOp}, nil
	}

	var apiErr *cloudflare.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return PlanItem{Kind: "ai_gateway", Name: decl.Slug, Action: PlanCreate}, nil
	}

	return PlanItem{}, err
}

func (p *CloudflareProvider) planDNSRecord(ctx context.Context, decl config.CFDNSRecord) (PlanItem, error) {
	if decl.Zone == "" || decl.Name == "" || decl.Type == "" || decl.Content == "" {
		return PlanItem{}, errors.New("zone, name, type, content are required")
	}

	zoneID, err := p.getZoneID(ctx, decl.Zone)
	if err != nil {
		return PlanItem{}, err
	}

	fqdn := dnsRecordFQDN(decl.Name, decl.Zone)
	recType := strings.ToUpper(decl.Type)

	ttl := decl.TTL
	if ttl <= 0 {
		ttl = 1
	}

	existing, err := p.findDNSRecords(ctx, zoneID, fqdn, recType)
	if err != nil {
		return PlanItem{}, err
	}

	itemName := fmt.Sprintf("%s/%s", recType, fqdn)

	// Mirror ensureDNSRecord: a matching record anywhere in the set is a no-op;
	// a single-valued type (CNAME) with exactly one record updates in place;
	// otherwise we create (never rewrite a multi-valued sibling).
	if len(existing) == 0 {
		return PlanItem{Kind: "dns", Name: itemName, Action: PlanCreate, Detail: fmt.Sprintf("→ %s (ttl=%d, proxied=%v)", decl.Content, ttl, decl.Proxied)}, nil
	}
	// Index to avoid copying the large dns.RecordResponse per iteration.
	for i := range existing {
		if dnsRecordMatches(existing[i], decl.Content, ttl, decl.Proxied) {
			return PlanItem{Kind: "dns", Name: itemName, Action: PlanNoOp}, nil
		}
	}

	if isSingleValued(recType) && len(existing) == 1 {
		cur := &existing[0]

		var diffs []string
		if cur.Content != decl.Content {
			diffs = append(diffs, fmt.Sprintf("content: %q → %q", cur.Content, decl.Content))
		}

		if int(cur.TTL) != ttl {
			diffs = append(diffs, fmt.Sprintf("ttl: %d → %d", int(cur.TTL), ttl))
		}

		if cur.Proxied != decl.Proxied {
			diffs = append(diffs, fmt.Sprintf("proxied: %v → %v", cur.Proxied, decl.Proxied))
		}

		return PlanItem{Kind: "dns", Name: itemName, Action: PlanUpdate, Detail: strings.Join(diffs, ", ")}, nil
	}

	return PlanItem{Kind: "dns", Name: itemName, Action: PlanCreate, Detail: fmt.Sprintf("→ %s (ttl=%d, proxied=%v)", decl.Content, ttl, decl.Proxied)}, nil
}
