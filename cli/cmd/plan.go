package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/aynaash/nextdeploy/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/spf13/cobra"
)

var (
	planOnlyFlag         string
	planDetailedExitCode bool
	planJSONFlag         bool
	planEnvironment      string
)

var planCmd = &cobra.Command{
	Use:   "plan",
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
	Run: func(cmd *cobra.Command, args []string) {
		log := shared.PackageLogger("plan", "📋 PLAN")

		cfg, err := config.Load()
		if err != nil {
			log.Error("Failed to load config: %v", err)
			os.Exit(1)
		}
		if err := applyEnvironmentOverride(cfg, planEnvironment); err != nil {
			log.Error("%v", err)
			os.Exit(1)
		}

		if cfg.Serverless == nil || cfg.Serverless.Cloudflare == nil {
			log.Error("plan only supports Cloudflare deployments — no serverless.cloudflare block found")
			os.Exit(1)
		}

		ctx := context.Background()
		provider := serverless.NewCloudflareProvider()
		if err := provider.Initialize(ctx, cfg); err != nil {
			log.Error("Cloudflare initialize failed: %v", err)
			os.Exit(1)
		}

		result, err := provider.Plan(ctx, cfg)
		if err != nil {
			log.Error("Plan failed: %v", err)
			os.Exit(1)
		}

		if planOnlyFlag != "" {
			filtered, err := filterPlanByModules(result, planOnlyFlag)
			if err != nil {
				log.Error("--only: %v", err)
				os.Exit(1)
			}
			result = filtered
		}

		if planJSONFlag {
			data, err := json.MarshalIndent(result, "", "  ")
			if err != nil {
				log.Error("JSON marshal failed: %v", err)
				os.Exit(1)
			}
			fmt.Println(string(data))
		} else {
			renderPlan(result)
		}

		if result.HasDrift() || (planDetailedExitCode && result.HasChanges()) {
			os.Exit(2)
		}
	},
}

func renderPlan(r *serverless.PlanResult) {
	if len(r.Items) == 0 {
		fmt.Println("No declared resources found under cloudflare.resources.*")
		renderPlanWarnings(r)
		return
	}

	creates, updates, noops, drifts := 0, 0, 0, 0
	for _, it := range r.Items {
		switch it.Action {
		case serverless.PlanCreate:
			creates++
		case serverless.PlanUpdate:
			updates++
		case serverless.PlanNoOp:
			noops++
		case serverless.PlanImmutableDrift:
			drifts++
		}
	}

	fmt.Println()
	fmt.Println("Cloudflare IaC Plan")
	fmt.Println("===================")
	for _, it := range r.Items {
		var marker string
		switch it.Action {
		case serverless.PlanCreate:
			marker = success("+")
		case serverless.PlanUpdate:
			marker = warning("~")
		case serverless.PlanNoOp:
			marker = " "
		case serverless.PlanImmutableDrift:
			marker = errorMsg("!")
		}
		line := fmt.Sprintf("  %s %-12s %s", marker, it.Kind, it.Name)
		if it.Detail != "" {
			line += "  " + it.Detail
		}
		fmt.Println(line)
	}
	fmt.Println()
	fmt.Printf("Summary: %d create, %d update, %d no-op, %d drift\n", creates, updates, noops, drifts)
	renderPlanWarnings(r)
	if drifts > 0 {
		fmt.Println()
		fmt.Println(errorMsg("✗ Immutable drift detected — manual intervention required."))
	}
}

// renderPlanWarnings prints advisory notes that aren't tied to a declared
// resource — most importantly orphaned resources, which is what a rename in
// nextdeploy.yml looks like from the account's side. They never change the
// exit code; they exist so the gap isn't silent.
func renderPlanWarnings(r *serverless.PlanResult) {
	if len(r.Warnings) == 0 {
		return
	}
	fmt.Println()
	fmt.Println(warning("Warnings"))
	for _, w := range r.Warnings {
		fmt.Printf("  %s %s\n", warning("!"), w)
	}
}

var kindToModule = map[string]string{
	"r2":                 "dataplane",
	"d1":                 "dataplane",
	"kv":                 "dataplane",
	"hyperdrive":         "dataplane",
	"queue":              "dataplane",
	"queue_consumer":     "dataplane",
	"vectorize":          "dataplane",
	"ai_gateway":         "dataplane",
	"secrets_store":      "dataplane",
	"dispatch_namespace": "dataplane",
	"workflow":           "dataplane",
	"cron":               "edge",
	"custom_domain":      "edge",
	"dns":                "edge",
	"zone_settings":      "edge",
}

var validModules = map[string]bool{
	"dataplane": true,
	"edge":      true,
}

func filterPlanByModules(r *serverless.PlanResult, only string) (*serverless.PlanResult, error) {
	want := map[string]bool{}
	for m := range strings.SplitSeq(only, ",") {
		m = strings.TrimSpace(strings.ToLower(m))
		if m == "" {
			continue
		}
		if !validModules[m] {
			return nil, fmt.Errorf("unknown module %q (valid: dataplane, edge)", m)
		}
		want[m] = true
	}
	if len(want) == 0 {
		return r, nil
	}
	out := &serverless.PlanResult{}
	for _, it := range r.Items {
		if want[kindToModule[it.Kind]] {
			out.Items = append(out.Items, it)
		}
	}
	return out, nil
}

func init() {
	planCmd.Flags().StringVar(&planOnlyFlag, "only", "", "Scope plan to module(s): comma-separated list of {dataplane,edge}")
	planCmd.Flags().BoolVar(&planDetailedExitCode, "detailed-exitcode", false, "Exit code 2 when drift or infrastructure changes are detected (for CI/CD pipelines)")
	planCmd.Flags().BoolVar(&planJSONFlag, "json", false, "Output machine-readable JSON plan for AI agents and scripts")
	planCmd.Flags().StringVarP(&planEnvironment, "environment", "e", "", "Plan against a named environment (e.g. staging, pr-42)")
	rootCmd.AddCommand(planCmd)
}
