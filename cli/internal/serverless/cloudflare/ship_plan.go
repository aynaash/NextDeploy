package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v3/internal/packaging"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

// errShipPlanNeedsDryRun is returned by PlanShip on a provider that can write.
var errShipPlanNeedsDryRun = errors.New("PlanShip needs a dry-run provider: call EnableDryRun before Initialize")

// shipPlanProvider is the provider name a Cloudflare plan carries.
const shipPlanProvider = "cloudflare"

// Notes the plan gives when a part of it can't be known.
const (
	noteStaticExport = "static export: ship doesn't deploy a Worker"
	noteNoTriggers   = "no triggers block: ship leaves the live cron schedules alone"
	noteEdgePreview  = "preview environment without custom_domains or routes: ship attaches none"
	noteNoProvision  = "--no-provision: ship provisions nothing"
)

// ShipPlanInput is what a dry run plans from: the packaged build, its
// metadata, the secret set ship would push, and whether ship provisions.
type ShipPlanInput struct {
	Package   *packaging.PackageResult
	Meta      *nextcore.NextCorePayload
	Secrets   map[string]string
	Provision bool
}

// PlanShip works out what `nextdeploy ship` would change and diffs it
// against the live state: secrets, bindings, cron triggers, custom domains
// and routes, D1 migrations, declared resources, R2 assets and the Worker
// bundle. It builds the Worker bundle locally and only reads from
// Cloudflare: it refuses to run on a provider without EnableDryRun, whose
// clients can't send a write.
func (p *CloudflareProvider) PlanShip(
	ctx context.Context, cfg *config.NextDeployConfig, input *ShipPlanInput,
) (*core.ShipPlan, error) {
	if !p.DryRun() {
		return nil, errShipPlanNeedsDryRun
	}

	var (
		bundle *workerBundleArtifact
		err    error
	)

	if input.Meta == nil || input.Meta.OutputMode != nextcore.OutputModeExport {
		bundle, err = p.buildPlanBundle(ctx, cfg, input)
		if err != nil {
			return nil, err
		}
	}

	return p.planShipWith(ctx, cfg, input, bundle), nil
}

// planShipWith plans the ship around an already built Worker bundle (nil
// for a static export, which deploys no Worker).
func (p *CloudflareProvider) planShipWith(
	ctx context.Context, cfg *config.NextDeployConfig, input *ShipPlanInput, bundle *workerBundleArtifact,
) *core.ShipPlan {
	cfBlock := providerCloudflareBlock(cfg)
	workerName := p.getWorkerName(cfg)

	plan := newShipPlan(workerName, p.getBucketName(cfg))
	plan.Assets = p.planAssets(ctx, plan.Bucket, input.Package, input.Meta)
	plan.D1 = p.planD1Migrations(ctx, cfg, input)
	plan.Resources, plan.Warnings = p.planShipResources(ctx, cfg, input)

	if bundle == nil {
		plan.Secrets = unknownDiff(noteStaticExport)
		plan.Bindings = unknownDiff(noteStaticExport)
		plan.Crons = unknownDiff(noteStaticExport)
		plan.Domains = unknownDiff(noteStaticExport)
		plan.Routes = unknownDiff(noteStaticExport)
		plan.Bundle.Note = noteStaticExport
	} else {
		plan.Secrets = p.planSecrets(ctx, cfg, input.Secrets)
		bindings := p.compareBundle(ctx, cfg, bundle, input.Secrets, &plan.Bundle)
		plan.Bindings = p.planBindings(ctx, workerName, bindings)
		plan.Crons = p.planCrons(ctx, workerName, cfBlock)
		plan.Domains = p.planDomains(ctx, workerName, cfg, cfBlock)
		plan.Routes = p.planRoutes(ctx, workerName, cfBlock)
	}

	plan.RefusedWrites = p.RefusedWrites()

	return plan
}

// newShipPlan returns an empty Cloudflare plan for workerName and bucket.
func newShipPlan(workerName, bucket string) *core.ShipPlan {
	return &core.ShipPlan{
		Provider:  shipPlanProvider,
		Worker:    workerName,
		Bucket:    bucket,
		Secrets:   unknownDiff(""),
		Bindings:  unknownDiff(""),
		Crons:     unknownDiff(""),
		Domains:   unknownDiff(""),
		Routes:    unknownDiff(""),
		D1:        []core.D1MigrationPlan{},
		Resources: []core.ResourceChange{},
		Assets:    unknownAssets(""),
		Bundle: core.BundlePlan{
			Built: false, SizeKB: 0, GzipKB: 0, LiveSizeKB: 0, LiveKnown: false,
			Unchanged: false, DeployHash: "", Note: "",
		},
		Warnings:      nil,
		RefusedWrites: nil,
	}
}

// unknownDiff is a diff whose live side wasn't read, with note saying why.
func unknownDiff(note string) core.NameDiff {
	return core.NameDiff{
		Added: []string{}, Removed: []string{}, Unchanged: []string{},
		RemovedAction: core.RemovedKeep, Known: false, Note: note,
	}
}

// diffNames compares the names a deploy sets with the live ones. Each list
// comes back sorted and without duplicates.
func diffNames(desired, live []string, removedAction string) core.NameDiff {
	diff := core.NameDiff{
		Added: []string{}, Removed: []string{}, Unchanged: []string{},
		RemovedAction: removedAction, Known: true, Note: "",
	}

	want := uniqueSorted(desired)
	have := uniqueSorted(live)

	for _, name := range want {
		if slices.Contains(have, name) {
			diff.Unchanged = append(diff.Unchanged, name)
		} else {
			diff.Added = append(diff.Added, name)
		}
	}

	for _, name := range have {
		if !slices.Contains(want, name) {
			diff.Removed = append(diff.Removed, name)
		}
	}

	return diff
}

// uniqueSorted returns names sorted, without blanks or duplicates.
func uniqueSorted(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}

	slices.Sort(out)

	return slices.Compact(out)
}

// planSecrets diffs the secret names ship pushes with the live Worker's.
// Values are never read or shown. A stale secret is kept by the upload
// unless delete_stale_secrets is set (see checkStaleSecrets).
func (p *CloudflareProvider) planSecrets(
	ctx context.Context, cfg *config.NextDeployConfig, pushed map[string]string,
) core.NameDiff {
	action := core.RemovedKeep
	if providerCloudflareBlock(cfg).DeletesStaleSecrets() {
		action = core.RemovedDelete
	}

	live, err := p.GetSecrets(ctx, cfg.App.Name)
	if isCFNotFound(err) {
		live, err = map[string]string{}, nil
	}

	if err != nil {
		diff := unknownDiff(fmt.Sprintf("could not list the live Worker secrets: %v", err))
		diff.Added = sortedKeys(pushed)
		diff.RemovedAction = action

		return diff
	}

	return diffNames(sortedKeys(pushed), sortedKeys(live), action)
}

// liveBinding is one binding of the live Worker's settings.
type liveBinding struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// liveBindingList is the result of GET .../workers/scripts/:name/settings.
type liveBindingList struct {
	Bindings []liveBinding `json:"bindings"`
}

// liveScriptSettings is the envelope of GET .../workers/scripts/:name/settings.
type liveScriptSettings struct {
	Result liveBindingList `json:"result"`
}

// bindingLabel is how the binding diff names a binding: "NAME (type)".
func bindingLabel(binding liveBinding) string {
	return binding.Name + " (" + binding.Type + ")"
}

// nonSecretBindingLabels labels every binding that isn't a secret.
func nonSecretBindingLabels(bindings []liveBinding) []string {
	labels := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		if !slices.Contains(keptWorkerSecretBindingTypes(), binding.Type) {
			labels = append(labels, bindingLabel(binding))
		}
	}

	return labels
}

// planBindings diffs the non-secret bindings of the upload with the live
// Worker's. The upload replaces them (only secrets are kept), so a live
// binding the deploy doesn't list is removed.
func (p *CloudflareProvider) planBindings(ctx context.Context, workerName string, desired []liveBinding) core.NameDiff {
	if desired == nil {
		return unknownDiff("the upload's bindings could not be built (see bundle.note)")
	}

	var live liveScriptSettings

	err := p.cf.Get(ctx, p.workerScriptPath(workerName)+"/settings", nil, &live)
	if isCFNotFound(err) {
		return diffNames(nonSecretBindingLabels(desired), nil, core.RemovedDelete)
	}

	if err != nil {
		diff := unknownDiff(fmt.Sprintf("could not read the live Worker's bindings: %v", err))
		diff.Added = uniqueSorted(nonSecretBindingLabels(desired))

		return diff
	}

	return diffNames(nonSecretBindingLabels(desired), nonSecretBindingLabels(live.Result.Bindings),
		core.RemovedDelete)
}

// liveSchedule is one live cron trigger.
type liveSchedule struct {
	Cron string `json:"cron"`
}

// liveScheduleList is the result of GET .../workers/scripts/:name/schedules.
type liveScheduleList struct {
	Schedules []liveSchedule `json:"schedules"`
}

// liveSchedules is the envelope of GET .../workers/scripts/:name/schedules.
type liveSchedules struct {
	Result liveScheduleList `json:"result"`
}

// planCrons diffs the declared cron triggers with the live ones. Ship
// replaces the whole schedule, but only when a triggers block is declared.
func (p *CloudflareProvider) planCrons(
	ctx context.Context, workerName string, cfBlock *config.CloudflareConfig,
) core.NameDiff {
	if cfBlock == nil || cfBlock.Triggers == nil {
		return unknownDiff(noteNoTriggers)
	}

	var live liveSchedules

	err := p.cf.Get(ctx, p.workerScriptPath(workerName)+"/schedules", nil, &live)
	if isCFNotFound(err) {
		return diffNames(cfBlock.Triggers.Crons, nil, core.RemovedDelete)
	}

	if err != nil {
		diff := unknownDiff(fmt.Sprintf("could not read the live cron schedules: %v", err))
		diff.Added = uniqueSorted(cfBlock.Triggers.Crons)

		return diff
	}

	crons := make([]string, 0, len(live.Result.Schedules))
	for _, schedule := range live.Result.Schedules {
		crons = append(crons, schedule.Cron)
	}

	return diffNames(cfBlock.Triggers.Crons, crons, core.RemovedDelete)
}

// liveDomain is one custom domain bound to a Worker.
type liveDomain struct {
	Hostname string `json:"hostname"`
	Service  string `json:"service"`
}

// liveDomains is the envelope of GET /accounts/:id/workers/domains.
type liveDomains struct {
	Result []liveDomain `json:"result"`
}

// shipCustomDomains are the hostnames attachEdgeRoutes attaches: the
// declared custom domains, or on production with no edge block the ones
// derived from app.domain.name.
func (p *CloudflareProvider) shipCustomDomains(
	cfg *config.NextDeployConfig, cfBlock *config.CloudflareConfig,
) []string {
	var hosts []string

	if cfBlock != nil {
		for _, domain := range cfBlock.CustomDomains {
			hosts = append(hosts, domain.Hostname)
		}
	}

	if p.isProductionEnv() && cfg.App.Domain.Name != "" && hasNoExplicitEdge(cfBlock) {
		hosts = append(hosts, autoCustomDomainHostnames(cfg.App.Domain.Name)...)
	}

	return hosts
}

// planDomains diffs the custom domains ship attaches with the ones bound
// to the Worker. Ship never detaches a domain.
func (p *CloudflareProvider) planDomains(
	ctx context.Context, workerName string, cfg *config.NextDeployConfig, cfBlock *config.CloudflareConfig,
) core.NameDiff {
	if !p.isProductionEnv() && hasNoExplicitEdge(cfBlock) {
		diff := diffNames(nil, nil, core.RemovedKeep)
		diff.Note = noteEdgePreview

		return diff
	}

	desired := p.shipCustomDomains(cfg, cfBlock)

	var live liveDomains

	query := url.Values{"service": {workerName}}

	err := p.cf.Get(ctx, "/accounts/"+p.accountID+"/workers/domains?"+query.Encode(), nil, &live)
	if err != nil {
		diff := unknownDiff(fmt.Sprintf("could not list the Worker's custom domains: %v", err))
		diff.Added = uniqueSorted(desired)

		return diff
	}

	var bound []string

	for _, domain := range live.Result {
		if domain.Service == workerName {
			bound = append(bound, domain.Hostname)
		}
	}

	return diffNames(desired, bound, core.RemovedKeep)
}

// liveRoute is one Worker route of a zone.
type liveRoute struct {
	Pattern string `json:"pattern"`
	Script  string `json:"script"`
}

// liveRoutes is the envelope of GET /zones/:id/workers/routes.
type liveRoutes struct {
	Result []liveRoute `json:"result"`
}

// planRoutes diffs the declared routes with the Worker's routes in the
// same zones. Ship never deletes a route.
func (p *CloudflareProvider) planRoutes(
	ctx context.Context, workerName string, cfBlock *config.CloudflareConfig,
) core.NameDiff {
	if cfBlock == nil || len(cfBlock.Routes) == 0 {
		return diffNames(nil, nil, core.RemovedKeep)
	}

	var desired, live []string

	seenZones := map[string]bool{}

	for _, route := range cfBlock.Routes {
		desired = append(desired, route.Pattern)

		patterns, err := p.zoneRoutesFor(ctx, workerName, route, seenZones)
		if err != nil {
			diff := unknownDiff(fmt.Sprintf("could not list the routes for %s: %v", route.Pattern, err))
			diff.Added = uniqueSorted(desiredRoutePatterns(cfBlock.Routes))

			return diff
		}

		live = append(live, patterns...)
	}

	return diffNames(desired, live, core.RemovedKeep)
}

// desiredRoutePatterns lists the declared route patterns.
func desiredRoutePatterns(routes []config.CFRoute) []string {
	patterns := make([]string, 0, len(routes))
	for _, route := range routes {
		patterns = append(patterns, route.Pattern)
	}

	return patterns
}

// zoneRoutesFor lists the patterns of workerName's routes in route's zone,
// once per zone (seen records the zones already listed).
func (p *CloudflareProvider) zoneRoutesFor(
	ctx context.Context, workerName string, route config.CFRoute, seen map[string]bool,
) ([]string, error) {
	zoneID, err := p.routeZoneID(ctx, route.Pattern, route.Zone)
	if err != nil {
		return nil, err
	}

	if seen[zoneID] {
		return nil, nil
	}

	seen[zoneID] = true

	var live liveRoutes

	err = p.cf.Get(ctx, "/zones/"+zoneID+"/workers/routes", nil, &live)
	if err != nil {
		return nil, fmt.Errorf("list routes: %w", err)
	}

	var patterns []string

	for _, existing := range live.Result {
		if existing.Script == workerName {
			patterns = append(patterns, existing.Pattern)
		}
	}

	return patterns, nil
}

// workerScriptPath is the API path of workerName's script.
func (p *CloudflareProvider) workerScriptPath(workerName string) string {
	return "/accounts/" + p.accountID + "/workers/scripts/" + url.PathEscape(workerName)
}

// planShipResources is the `nextdeploy plan` rows ship provisions, without
// the cron and custom-domain rows the plan diffs itself.
func (p *CloudflareProvider) planShipResources(
	ctx context.Context, cfg *config.NextDeployConfig, input *ShipPlanInput,
) (changes []core.ResourceChange, warnings []string) {
	if !input.Provision {
		return []core.ResourceChange{}, []string{noteNoProvision + " (declared resources are not planned)"}
	}

	result, err := p.Plan(ctx, cfg)
	if err != nil {
		return []core.ResourceChange{}, []string{fmt.Sprintf("could not plan the declared resources: %v", err)}
	}

	changes = make([]core.ResourceChange, 0, len(result.Items))
	for _, item := range result.Items {
		if item.Kind == planItemKindCron || item.Kind == planItemKindCustomDomain {
			continue
		}

		changes = append(changes, core.ResourceChange{
			Kind: item.Kind, Name: item.Name, Action: string(item.Action), Detail: item.Detail,
		})
	}

	return changes, result.Warnings
}
