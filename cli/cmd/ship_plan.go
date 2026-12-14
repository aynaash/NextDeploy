package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/aynaash/nextdeploy/v3/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// shipStatusPlanned is the report status of a dry run that produced a plan.
const shipStatusPlanned = "planned"

// shipPlanShortHash is how much of a deploy hash or release the text plan shows.
const shipPlanShortHash = 12

var (
	// errDryRunProvider is the refusal of --dry-run on a target that can't plan.
	errDryRunProvider = errors.New("ship --dry-run is not supported for provider")
	// errDryRunRefusedWrites fails a dry run in which the read-only guard refused a write.
	errDryRunRefusedWrites = errors.New("the dry run tried to write; the read-only guard refused it and nothing was sent")
)

// checkDryRun refuses --dry-run, before any connection or build, on targets
// that can't plan a ship yet: a VPS, and serverless providers other than
// Cloudflare. They never fall through to a real deploy.
func (r *shipRun) checkDryRun(cfg *config.NextDeployConfig) error {
	provider := targetVPS
	if !strings.EqualFold(cfg.ResolveTargetType(""), targetVPS) && cfg.Serverless != nil {
		provider = strings.ToLower(cfg.Serverless.Provider)
	}

	if provider == providerCloudflare {
		return nil
	}

	return r.failf("config", "%v %s yet: nothing was built or changed. "+
		"It plans Cloudflare deploys only (run `nextdeploy plan` for Cloudflare resources)",
		errDryRunProvider, provider)
}

// planBuilt is the end of `ship --dry-run`: it plans the built app against
// the live state, prints the plan (or puts it in the --json report) and
// changes nothing.
func (r *shipRun) planBuilt(ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result) error {
	r.rep.DryRun = true
	r.rep.Provider = strings.ToLower(cfg.Serverless.Provider)

	planShip := r.planShip
	if planShip == nil {
		planShip = serverless.PlanShip
	}

	plan, err := planShip(ctx, cfg, &result.Payload, r.deployOptions(r.preflighted))
	if err != nil {
		return r.failf("plan", "Dry run failed: %v", err)
	}

	r.rep.Plan = plan
	r.rep.WorkerName = plan.Worker

	if len(plan.RefusedWrites) > 0 {
		return r.failf("plan", "%v: %s", errDryRunRefusedWrites, strings.Join(plan.RefusedWrites, ", "))
	}

	if !r.opts.json {
		renderShipPlan(os.Stdout, plan)
	}

	r.rep.Status = shipStatusPlanned
	r.emit()

	return nil
}

// renderShipPlan writes plan for a person: one section per part, + for
// what ship adds, - for what is live but not in this deploy, = for counts
// of what stays the same.
func renderShipPlan(out io.Writer, plan *serverless.ShipPlan) {
	var text strings.Builder

	fmt.Fprintf(&text, "\nDry run: nothing was uploaded or changed. What `nextdeploy ship` would do to "+
		"Worker %s (bucket %s):\n", plan.Worker, plan.Bucket)

	renderNameDiff(&text, "Secrets (names only)", &plan.Secrets)
	renderNameDiff(&text, "Bindings", &plan.Bindings)
	renderNameDiff(&text, "Cron triggers", &plan.Crons)
	renderNameDiff(&text, "Custom domains", &plan.Domains)
	renderNameDiff(&text, "Routes", &plan.Routes)
	renderD1Plan(&text, plan.D1)
	renderResourcePlan(&text, plan.Resources)
	renderAssetPlan(&text, &plan.Assets)
	renderBundlePlan(&text, &plan.Bundle)

	for _, warning := range plan.Warnings {
		fmt.Fprintf(&text, "\nwarning: %s", warning)
	}

	text.WriteString("\n")

	_, err := io.WriteString(out, text.String())
	if err != nil {
		return
	}
}

// renderNameDiff writes one name diff section.
func renderNameDiff(text *strings.Builder, title string, diff *serverless.NameDiff) {
	text.WriteString("\n" + title)

	if diff.Note != "" {
		text.WriteString(" (" + diff.Note + ")")
	}

	text.WriteString("\n")

	if !diff.Known && len(diff.Added) == 0 {
		return
	}

	renderDiffNames(text, diff)

	if !diff.Known {
		text.WriteString("  ? live state unknown\n")

		return
	}

	if len(diff.Added) == 0 && len(diff.Removed) == 0 && len(diff.Unchanged) == 0 {
		text.WriteString("  none\n")

		return
	}

	fmt.Fprintf(text, "  = %d unchanged\n", len(diff.Unchanged))
}

// renderDiffNames writes the added and removed names of diff.
func renderDiffNames(text *strings.Builder, diff *serverless.NameDiff) {
	for _, name := range diff.Added {
		text.WriteString("  + " + name + "\n")
	}

	removed := "kept: ship leaves it in place"
	if diff.RemovedAction == serverless.RemovedDelete {
		removed = "deleted by ship"
	}

	for _, name := range diff.Removed {
		text.WriteString("  - " + name + "  (" + removed + ")\n")
	}
}

// renderD1Plan writes the pending D1 migrations.
func renderD1Plan(text *strings.Builder, plans []serverless.D1MigrationPlan) {
	if len(plans) == 0 {
		return
	}

	text.WriteString("\nD1 migrations\n")

	for _, database := range plans {
		switch {
		case !database.Known:
			fmt.Fprintf(text, "  ? %s: unknown (%s)\n", database.Database, database.Note)
		case len(database.Pending) == 0:
			fmt.Fprintf(text, "  = %s: all applied\n", database.Database)
		default:
			fmt.Fprintf(text, "  + %s: %d pending: %s\n",
				database.Database, len(database.Pending), strings.Join(database.Pending, ", "))
		}

		if database.Known && database.Note != "" {
			fmt.Fprintf(text, "    %s\n", database.Note)
		}
	}
}

// renderResourcePlan writes the declared resources ship would create or update.
func renderResourcePlan(text *strings.Builder, changes []serverless.ResourceChange) {
	if len(changes) == 0 {
		return
	}

	text.WriteString("\nResources\n")

	for _, change := range changes {
		marker := "="
		if change.Action != string(serverless.PlanNoOp) {
			marker = "~"
		}

		if change.Action == string(serverless.PlanCreate) {
			marker = "+"
		}

		fmt.Fprintf(text, "  %s %s %s  (%s)", marker, change.Kind, change.Name, change.Action)

		if change.Detail != "" {
			text.WriteString(" " + change.Detail)
		}

		text.WriteString("\n")
	}
}

// renderAssetPlan writes the R2 asset sync.
func renderAssetPlan(text *strings.Builder, assets *serverless.AssetPlan) {
	text.WriteString("\nR2 assets")

	if assets.Note != "" {
		text.WriteString(" (" + assets.Note + ")")
	}

	text.WriteString("\n")

	if !assets.Known {
		fmt.Fprintf(text, "  ? %d asset(s); which ones change is unknown\n", assets.Total)

		return
	}

	fmt.Fprintf(text, "  + %d to upload, = %d unchanged, of %d", assets.UploadCount, assets.Unchanged, assets.Total)

	if assets.Release != "" {
		text.WriteString("; release " + shortID(assets.Release))
	}

	text.WriteString("\n")

	if len(assets.PruneReleases) > 0 {
		short := make([]string, 0, len(assets.PruneReleases))
		for _, release := range assets.PruneReleases {
			short = append(short, shortID(release))
		}

		fmt.Fprintf(text, "  - prune %d old release(s) after the new Worker is live: %s\n",
			len(short), strings.Join(short, ", "))
	}
}

// renderBundlePlan writes the Worker bundle next to the live one.
func renderBundlePlan(text *strings.Builder, bundle *serverless.BundlePlan) {
	text.WriteString("\nWorker bundle")

	if bundle.Note != "" {
		text.WriteString(" (" + bundle.Note + ")")
	}

	text.WriteString("\n")

	if !bundle.Built {
		return
	}

	fmt.Fprintf(text, "  %d KB (%d KB gzip)", bundle.SizeKB, bundle.GzipKB)

	if bundle.LiveKnown {
		fmt.Fprintf(text, ", live %d KB (%+d KB)", bundle.LiveSizeKB, bundle.SizeKB-bundle.LiveSizeKB)
	} else {
		text.WriteString(", no live Worker to compare")
	}

	text.WriteString("\n")

	if bundle.Unchanged {
		text.WriteString("  = deploy hash matches the live Worker: ship skips the upload\n")
	} else {
		fmt.Fprintf(text, "  ~ new deploy hash %s: ship uploads the Worker\n", shortID(bundle.DeployHash))
	}
}

// shortID shortens a hash or release id for the text plan.
func shortID(id string) string {
	return id[:min(shipPlanShortHash, len(id))]
}
