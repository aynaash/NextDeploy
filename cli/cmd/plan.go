package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// planExitDrift is the exit code for immutable drift, or for any change when
// --detailed-exitcode is set.
const planExitDrift = 2

// planKindQueue is the plan item kind of a Cloudflare queue.
const planKindQueue = "queue"

// Modules that --only can scope the plan to.
const (
	planModuleDataplane = "dataplane"
	planModuleEdge      = "edge"
)

var errPlanUnknownModule = errors.New("unknown module")

// planOptions holds the flag values of one `plan` run.
type planOptions struct {
	only             string
	detailedExitCode bool
	json             bool
	environment      string
}

// planActionCounts tallies plan items by action.
type planActionCounts struct {
	creates int
	updates int
	noops   int
	drifts  int
}

// newPlanCmd returns a fresh `plan` command with its own flag values.
func newPlanCmd() *cobra.Command {
	var opts planOptions

	cmd := &cobra.Command{
		Use:   cmdPlan,
		Short: "Dry-run: show what nextdeploy would create or change",
		Long: `Reads cloudflare.resources.* from nextdeploy.yml, queries the Cloudflare
API for current state, and prints the diff without making any changes.

Exit codes:
  0  plan computed cleanly
  1  unable to compute plan (auth, network, etc.)
  2  immutable drift detected (e.g. Vectorize dimension mismatch)

Currently supports the IaC layer (hyperdrive, queues, vectorize, ai_gateway,
dns). Worker bindings, custom domains, and routes are evaluated at deploy
time and are not part of the plan.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runPlan(&opts)
		},
	}

	cmd.Flags().StringVar(&opts.only, "only", "",
		"Scope plan to module(s): comma-separated list of {dataplane,edge}")
	cmd.Flags().BoolVar(&opts.detailedExitCode, "detailed-exitcode", false,
		"Exit code 2 when drift or infrastructure changes are detected (for CI/CD pipelines)")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output machine-readable JSON plan for AI agents and scripts")
	cmd.Flags().StringVarP(&opts.environment, "environment", "e", "",
		"Plan against a named environment (e.g. staging, pr-42)")
	registerExplain(cmd, planExplanation())

	return cmd
}

func runPlan(opts *planOptions) error {
	log := shared.PackageLogger(cmdPlan, "📋 PLAN")

	result, ok := planCompute(log, opts)
	if !ok {
		return exitWith(1)
	}

	return planReport(log, result, opts)
}

// planReport prints result as text or --json and returns the exit code the
// plan calls for: 2 on immutable drift, or on any change with
// --detailed-exitcode.
func planReport(log *shared.Logger, result *serverless.PlanResult, opts *planOptions) error {
	if opts.json {
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			log.Error("JSON marshal failed: %v", err)

			return exitWith(1)
		}

		fmt.Println(string(data))
	} else {
		renderPlan(result)
	}

	if result.HasDrift() || (opts.detailedExitCode && result.HasChanges()) {
		return exitWith(planExitDrift)
	}

	return nil
}

// planCompute loads the config, asks Cloudflare for the plan and applies
// --only. It logs the error and returns false on failure.
func planCompute(log *shared.Logger, opts *planOptions) (*serverless.PlanResult, bool) {
	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return nil, false
	}

	err = applyEnvironmentOverride(cfg, opts.environment)
	if err != nil {
		log.Error("%v", err)

		return nil, false
	}

	if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
		log.Error("plan only supports Cloudflare deployments — no serverless.cloudflare block found")

		return nil, false
	}

	ctx := context.Background()

	provider := serverless.NewCloudflareProvider()

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		log.Error("Cloudflare initialize failed: %v", err)

		return nil, false
	}

	result, err := provider.Plan(ctx, cfg)
	if err != nil {
		log.Error("Plan failed: %v", err)

		return nil, false
	}

	if opts.only != "" {
		result, err = filterPlanByModules(result, opts.only)
		if err != nil {
			log.Error("--only: %v", err)

			return nil, false
		}
	}

	return result, true
}

func renderPlan(result *serverless.PlanResult) {
	if len(result.Items) == 0 {
		fmt.Println("No declared resources found under cloudflare.resources.*")
		renderPlanWarnings(result)

		return
	}

	counts := planCountActions(result.Items)

	fmt.Println()
	fmt.Println("Cloudflare IaC Plan")
	fmt.Println("===================")

	for _, item := range result.Items {
		line := fmt.Sprintf("  %s %-12s %s", planActionMarker(item.Action), item.Kind, item.Name)
		if item.Detail != "" {
			line += "  " + item.Detail
		}

		fmt.Println(line)
	}

	fmt.Println()
	fmt.Printf("Summary: %d create, %d update, %d no-op, %d drift\n",
		counts.creates, counts.updates, counts.noops, counts.drifts)
	renderPlanWarnings(result)

	if counts.drifts > 0 {
		fmt.Println()
		fmt.Println(errorMsg("✗ Immutable drift detected — manual intervention required."))
	}
}

// planCountActions tallies items by action. Unknown actions count nowhere.
func planCountActions(items []serverless.PlanItem) planActionCounts {
	counts := planActionCounts{creates: 0, updates: 0, noops: 0, drifts: 0}

	for _, item := range items {
		switch item.Action {
		case serverless.PlanCreate:
			counts.creates++
		case serverless.PlanUpdate:
			counts.updates++
		case serverless.PlanNoOp:
			counts.noops++
		case serverless.PlanImmutableDrift:
			counts.drifts++
		default:
		}
	}

	return counts
}

// planActionMarker is the one-character marker printed before a plan line.
// Unknown actions get no marker (an empty string).
func planActionMarker(action serverless.PlanAction) string {
	switch action {
	case serverless.PlanCreate:
		return success("+")
	case serverless.PlanUpdate:
		return warning("~")
	case serverless.PlanNoOp:
		return " "
	case serverless.PlanImmutableDrift:
		return errorMsg("!")
	default:
		return ""
	}
}

// renderPlanWarnings prints advisory notes that aren't tied to a declared
// resource — most importantly orphaned resources, which is what a rename in
// nextdeploy.yml looks like from the account's side. They never change the
// exit code; they exist so the gap isn't silent.
func renderPlanWarnings(result *serverless.PlanResult) {
	if len(result.Warnings) == 0 {
		return
	}

	fmt.Println()
	fmt.Println(warning("Warnings"))

	for _, w := range result.Warnings {
		fmt.Printf("  %s %s\n", warning("!"), w)
	}
}

// planKindModule maps a plan item's resource kind to its --only module.
// Kinds not listed here belong to no module, so any --only filter drops them.
func planKindModule(kind string) string {
	switch kind {
	case "r2", "d1", "kv", "hyperdrive", planKindQueue, "queue_consumer", "vectorize",
		"ai_gateway", "secrets_store", "dispatch_namespace", "workflow":
		return planModuleDataplane
	case "cron", "custom_domain", "dns", "zone_settings":
		return planModuleEdge
	default:
		return ""
	}
}

// planValidModule reports whether module is a valid --only value.
func planValidModule(module string) bool {
	return module == planModuleDataplane || module == planModuleEdge
}

func filterPlanByModules(result *serverless.PlanResult, only string) (*serverless.PlanResult, error) {
	want := map[string]bool{}

	for module := range strings.SplitSeq(only, ",") {
		module = strings.TrimSpace(strings.ToLower(module))
		if module == "" {
			continue
		}

		if !planValidModule(module) {
			return nil, fmt.Errorf("%w %q (valid: dataplane, edge)", errPlanUnknownModule, module)
		}

		want[module] = true
	}

	if len(want) == 0 {
		return result, nil
	}

	out := &serverless.PlanResult{Items: nil, Warnings: nil}

	for _, item := range result.Items {
		if want[planKindModule(item.Kind)] {
			out.Items = append(out.Items, item)
		}
	}

	return out, nil
}
