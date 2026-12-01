package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/cli/internal/dns"
	"github.com/aynaash/nextdeploy/cli/internal/server"
	"github.com/aynaash/nextdeploy/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/agenttrace"
	"github.com/aynaash/nextdeploy/shared/caddy"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/git"
	"github.com/aynaash/nextdeploy/shared/nextcore"
	"github.com/aynaash/nextdeploy/shared/telemetry"

	"github.com/spf13/cobra"
)

var (
	shipVerbose     bool
	shipNoProvision bool
	shipVerify      bool
	shipForce       bool
	shipEnvironment string
	shipCanary      int
)

var shipCmd = &cobra.Command{
	Use:     "ship",
	Aliases: []string{"deploy"},
	Short:   "Build and deploy: validates, runs `next build`, and ships to the configured target",
	Long: "Ships the deployment artifact to the target configured in nextdeploy.yml. " +
		"Replaces the prior `nextdeploy build && nextdeploy ship` two-step — ship now " +
		"runs the build flow itself (target-aware across Cloudflare Workers, AWS Lambda, and VPS).",
	Run: func(cmd *cobra.Command, args []string) {
		startShipReport()
		log := shared.PackageLogger("ship", "🚀 SHIP")
		log.Info("Starting NextDeploy ship process...")

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		cfg, err := config.Load()
		if err != nil {
			shipFail(log, "config", "Failed to load config: %v", err)
		}

		// Environment override (preview / staging stacks). Applied before any
		// provider is initialized so every derived resource name is namespaced.
		err = applyEnvironmentOverride(cfg, shipEnvironment)
		if err != nil {
			shipFail(log, "config", "%v", err)
		}
		if shipEnvironment != "" {
			log.Info("Deploying to environment: %s", cfg.App.Environment)
		}
		shipRep.App = cfg.App.Name
		shipRep.Environment = cfg.App.Environment
		if strings.EqualFold(cfg.ResolveTargetType(""), "vps") {
			if err := config.ValidateServers(cfg.Servers); err != nil {
				shipFail(log, "config", "%v", err)
			}
		}

		if git.IsDirty() {
			log.Warn(" Git directory is dirty (uncommitted changes).")
			log.Warn("   Commit before shipping for cleaner deployment provenance.")
		}

		if agenttrace.DetectHandoff(".") {
			if cp, err := agenttrace.ReadLatestCheckpoint("."); err == nil && cp != nil {
				log.Info("🔍 Agent Trace Active: Session %s (%s / %s)", cp.SessionID, cp.Agent, cp.Model)
				if cp.Objective != "" {
					log.Info("   Intent: %q", cp.Objective)
				}
			}
			_ = agenttrace.RecordEvent(".", agenttrace.HandoffEvent{
				Type:        "nextdeploy_ship_start",
				Target:      cfg.TargetType,
				Environment: cfg.App.Environment,
				Details:     fmt.Sprintf("Initiated deployment for %s", cfg.App.Name),
			})
		}

		result, err := buildflow.Run(ctx, buildflow.Opts{
			ProjectDir: ".",
			Cfg:        cfg,
			Force:      shipForce,
			Log:        log,
		})
		if err != nil {
			first := recordBuildDiagnostics(log, err)
			if agenttrace.DetectHandoff(".") {
				ev := agenttrace.HandoffEvent{
					Type:        "nextdeploy_build_error",
					Target:      cfg.TargetType,
					Environment: cfg.App.Environment,
					ErrorMsg:    err.Error(),
				}
				if first != nil {
					ev.ErrorCode, ev.Route, ev.FixHint = first.Kind, first.Route, first.Hint
				}
				_ = agenttrace.RecordEvent(".", ev)
				_ = agenttrace.UpdateTakeoverBrief(".", cfg.TargetType, cfg.App.Environment, "BUILD_FAILED", "", err)
			}
			shipFail(log, "build", "Build flow failed: %v", err)
		}

		shipRep.Target = result.EffectiveTarget
		shipRep.Build = "fresh"
		if result.Skipped {
			shipRep.Build = "cached"
		}

		if result.EffectiveTarget == "serverless" {
			shipServerless(ctx, log, cfg, &result.Payload)
			// Reached only on success — shipServerless exits the process on failure.
			telemetry.RecordShipSuccess(cfg.Serverless.Provider, shared.Version)
			finishShipReport()
			return
		}
		shipVPS(ctx, log, cfg, result)
		telemetry.RecordShipSuccess("vps", shared.Version)
		finishShipReport()
	},
}

func shipServerless(ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload) {
	if cfg.Serverless == nil {
		shipFail(log, "config", "Inferred 'serverless' target but 'serverless' config block is missing.")
	}
	log.Info("Deployment Target: SERVERLESS (provider=%s)", cfg.Serverless.Provider)
	shipRep.Provider = strings.ToLower(cfg.Serverless.Provider)
	shipRep.CanaryPercent = shipCanary
	if shipCanary < 0 || shipCanary >= 100 {
		shipFail(log, "config", "--canary must be between 1 and 99 (got %d)", shipCanary)
	}
	deployRes, err := serverless.DeployWithOptions(ctx, cfg, meta, serverless.DeployOptions{
		Verbose:       shipVerbose,
		Provision:     !shipNoProvision,
		Verify:        shipVerify,
		CanaryPercent: shipCanary,
	})
	if err != nil {
		if agenttrace.DetectHandoff(".") {
			_ = agenttrace.RecordEvent(".", agenttrace.HandoffEvent{
				Type:        "nextdeploy_deploy_error",
				Target:      "serverless/" + cfg.Serverless.Provider,
				Environment: cfg.App.Environment,
				ErrorMsg:    err.Error(),
			})
			_ = agenttrace.UpdateTakeoverBrief(".", "serverless/"+cfg.Serverless.Provider, cfg.App.Environment, "DEPLOY_FAILED", "", err)
		}
		if ctx.Err() != nil {
			log.Warn("Deploy interrupted — state may be partial. Re-run `nextdeploy ship` " +
				"to converge (steps are idempotent).")
		}
		shipFail(log, "deploy", "Serverless deployment failed: %v", err)
	}

	liveURL := ""
	if deployRes != nil {
		liveURL = deployRes.LiveURL
	}
	if strings.EqualFold(cfg.Serverless.Provider, "cloudflare") {
		workerName := serverless.CloudflareWorkerName(cfg.App.Name, cfg.App.Environment)
		shipRep.WorkerName = workerName
		// CI workflows grep these lines; in --json mode the same values are in the report.
		if !shipJSON {
			fmt.Printf("NEXTDEPLOY_WORKER_NAME=%s\n", workerName)
		}
		if deployRes != nil && deployRes.WorkerURL != "" {
			shipRep.PreviewURL = deployRes.WorkerURL
			if !shipJSON {
				fmt.Printf("NEXTDEPLOY_PREVIEW_URL=%s\n", deployRes.WorkerURL)
			}
			if liveURL == "" {
				liveURL = deployRes.WorkerURL
			}
		}
	}
	shipRep.LiveURL = liveURL
	// DeployWithOptions returns an error when --verify is set and the smoke check fails.
	shipRep.Verified = shipVerify

	if agenttrace.DetectHandoff(".") {
		_ = agenttrace.RecordEvent(".", agenttrace.HandoffEvent{
			Type:        "nextdeploy_ship_success",
			Target:      "serverless/" + cfg.Serverless.Provider,
			Environment: cfg.App.Environment,
			LiveURL:     liveURL,
			Details:     fmt.Sprintf("Serverless deployment succeeded for %s", cfg.App.Name),
		})
		_ = agenttrace.UpdateTakeoverBrief(".", "serverless/"+cfg.Serverless.Provider, cfg.App.Environment, "SUCCESS", liveURL, nil)
	}
}

func shipVPS(ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig, result *buildflow.Result) {
	log.Info("Deployment Target: VPS (Traditional Server)")
	meta := &result.Payload

	if meta.AppName != "" {
		domain := meta.Domain
		if domain == "" {
			domain = cfg.App.Domain.Name
		}
		if domain != "" {
			caddyPlan := caddy.GenerateCaddyfile(meta.AppName, domain, string(meta.OutputMode), meta.Config.Port, "/opt/nextdeploy/apps/"+meta.AppName+"/current", meta.DetectedFeatures, meta.DistDir, meta.ExportDir)
			log.Info("  Caddy Configuration Plan Preview:")
			for line := range strings.SplitSeq(caddyPlan, "\n") {
				if strings.TrimSpace(line) != "" {
					log.Info("  %s", line)
				}
			}
		}
	}

	srv, err := server.New(server.WithConfig(), server.WithSSH())
	if err != nil {
		shipFail(log, "connect", "Failed to initialize server connection: %v", err)
	}
	defer srv.CloseSSHConnection()

	deploymentServer, err := srv.GetDeploymentServer()
	if err != nil {
		shipFail(log, "connect", "Failed to get deployment server: %v", err)
	}
	log.Info("Deployment server: %s", deploymentServer)
	shipRep.Server = deploymentServer

	// deploymentServer is the config NAME (the SSH client map key). The DNS guide
	// and the report tell the operator where to point an A record, so they need
	// the actual address — a record pointing at "production" is not a record.
	serverHost, err := srv.ServerHost(deploymentServer)
	if err != nil {
		shipFail(log, "connect", "Could not resolve the address of server %q: %v", deploymentServer, err)
	}

	if cfg.App.Domain.Name != "" {
		if err := dns.GenerateVPSGuide(cfg.App.Domain.Name, serverHost); err != nil {
			log.Warn("Failed to generate DNS guide: %v", err)
		} else {
			log.Info("   DNS Guide Generated: %s (Point %s to %s)", dns.GuidePath, cfg.App.Domain.Name, serverHost)
		}
	}

	tarballName := result.TarballPath
	if tarballName == "" {
		tarballName = "app.tar.gz"
	}
	if _, err := os.Stat(tarballName); os.IsNotExist(err) {
		shipFail(log, "build", "Deployment artifact %s not found. Run `nextdeploy build` to produce it (or remove --skip-build flags upstream).", tarballName)
	}

	// Echo the effective inputs before acting on them. Half of "silent" bugs
	// are the tool never saying what it was about to do — a reused cached build
	// on a dirty tree is exactly the state where config and artifact diverge.
	log.Info("┌─ SHIP ────────────────────────────────────────────────")
	log.Info("│  app.name : %s", cfg.App.Name)
	log.Info("│  domain   : %s", cfg.App.Domain.Name)
	log.Info("│  target   : %s", result.EffectiveTarget)
	log.Info("│  server   : %s (%s)", deploymentServer, serverHost)
	log.Info("│  artifact : %s", tarballName)
	if result.Skipped {
		log.Warn("│  build    : REUSED CACHED BUILD (no `next build` this run)")
		if git.IsDirty() {
			log.Warn("│             working tree is DIRTY — pass --force to rebuild if")
			log.Warn("│             the cached compile predates your latest source edit.")
		}
	} else {
		log.Info("│  build    : fresh")
	}
	log.Info("└───────────────────────────────────────────────────────")

	// Cheap invariant, checked before a multi-MB upload: the artifact's own
	// metadata.json is what the daemon validates, so if it disagrees with the
	// config we are shipping something stale. With the config fingerprint in
	// the build lock this should never trip — which is exactly what makes it a
	// good assertion: it catches a future regression of that mechanism.
	if artifactName, err := tarballAppName(tarballName); err == nil {
		if artifactName != cfg.App.Name {
			shipFail(log, "build", "Artifact app name %q does not match config app.name %q — the build is stale.\n"+
				"  Run `nextdeploy ship --force` to rebuild and repackage.", artifactName, cfg.App.Name)
		}
	} else if !errors.Is(err, errNoMetadata) {
		log.Warn("Could not read app name from %s (%v) — skipping the pre-upload staleness check.", tarballName, err)
	}

	remotePath := fmt.Sprintf("/opt/nextdeploy/uploads/nextdeploy_%s_%d.tar.gz", cfg.App.Name, time.Now().Unix())
	log.Info("Uploading %s to %s on %s...", tarballName, remotePath, deploymentServer)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	if err := srv.UploadFile(ctx, deploymentServer, tarballName, remotePath); err != nil {
		if agenttrace.DetectHandoff(".") {
			_ = agenttrace.RecordEvent(".", agenttrace.HandoffEvent{
				Type:        "nextdeploy_deploy_error",
				Target:      "vps",
				Environment: cfg.App.Environment,
				ErrorMsg:    err.Error(),
			})
			_ = agenttrace.UpdateTakeoverBrief(".", "vps", cfg.App.Environment, "DEPLOY_FAILED", "", err)
		}
		shipFail(log, "upload", "Failed to upload tarball: %v", err)
	}

	log.Info("Upload complete. Triggering daemon to process deployment...")

	daemonCmd := fmt.Sprintf("sudo /usr/local/bin/nextdeployd ship --tarball=%s --socket-path=/run/nextdeployd/nextdeployd.sock", shellQuote(remotePath))
	output, err := srv.ExecuteCommand(ctx, deploymentServer, daemonCmd, os.Stdout)
	if err != nil {
		if agenttrace.DetectHandoff(".") {
			_ = agenttrace.RecordEvent(".", agenttrace.HandoffEvent{
				Type:        "nextdeploy_deploy_error",
				Target:      "vps",
				Environment: cfg.App.Environment,
				ErrorMsg:    fmt.Sprintf("%v: %s", err, output),
			})
			_ = agenttrace.UpdateTakeoverBrief(".", "vps", cfg.App.Environment, "DEPLOY_FAILED", "", err)
		}
		shipFail(log, "activate", "Failed to trigger daemon (ensure nextdeployd is in PATH): %v\nOutput: %s", err, output)
	}

	liveVPSURL := ""
	if cfg.App.Domain.Name != "" {
		liveVPSURL = "https://" + cfg.App.Domain.Name
	}
	shipRep.LiveURL = liveVPSURL

	// The daemon only flips traffic once the new process is up. --verify adds
	// an end-to-end check through Caddy and DNS from where ship is running.
	if shipVerify {
		if liveVPSURL == "" {
			shipFail(log, "verify", "--verify needs app.domain to be set so there is a URL to check")
		}
		if err := verifyLiveURL(ctx, log, liveVPSURL); err != nil {
			if agenttrace.DetectHandoff(".") {
				_ = agenttrace.RecordEvent(".", agenttrace.HandoffEvent{
					Type:        "nextdeploy_probe_failure",
					Target:      "vps",
					Environment: cfg.App.Environment,
					LiveURL:     liveVPSURL,
					ErrorMsg:    err.Error(),
				})
				_ = agenttrace.UpdateTakeoverBrief(".", "vps", cfg.App.Environment, "VERIFY_FAILED", liveVPSURL, err)
			}
			shipFail(log, "verify", "Smoke check failed for %s: %v. The new release is live; check `nextdeploy status` and `nextdeploy logs`, and roll back with `nextdeploy rollback` if needed.", liveVPSURL, err)
		}
		shipRep.Verified = true
	}
	if agenttrace.DetectHandoff(".") {
		_ = agenttrace.RecordEvent(".", agenttrace.HandoffEvent{
			Type:        "nextdeploy_ship_success",
			Target:      "vps",
			Environment: cfg.App.Environment,
			LiveURL:     liveVPSURL,
			Details:     fmt.Sprintf("VPS deployment succeeded to server %s", deploymentServer),
		})
		_ = agenttrace.UpdateTakeoverBrief(".", "vps", cfg.App.Environment, "SUCCESS", liveVPSURL, nil)
	}

	log.Info("Ship successful! Deployment instructions relayed to the daemon.")

	port := meta.Config.Port
	if port == 0 {
		port = cfg.App.Port
	}
	if port == 0 {
		port = 3000
	}

	dnsProvider := "other"
	if cfg.SSLConfig != nil {
		dnsProvider = cfg.SSLConfig.DNSProvider
	} else if cfg.SSL != nil {
		dnsProvider = cfg.SSL.DNSProvider
	}

	resMap := server.VPSResourceMap{
		AppName:        cfg.App.Name,
		Environment:    "production",
		ServerIP:       serverHost,
		CustomDomain:   cfg.App.Domain.Name,
		Port:           port,
		DeploymentTime: time.Now(),
		DNSProvider:    dnsProvider,
	}

	reportPath, err := server.GenerateVPSResourceView(&cfg.App, resMap)
	if err == nil {
		log.Info("┌────────────────────────────────────────────────────────────┐")
		log.Success("│  ✨  VPS DEPLOYMENT REPORT READY                           │")
		log.Info("├────────────────────────────────────────────────────────────┤")
		log.Info("│  Location: %s", reportPath)
		log.Info("│                                                            │")
		log.Info("│  🚨  DNS ACTION REQUIRED: Point your domain to %s     ", serverHost)
		log.Info("│     Open this report for the full DNS setup strategy.      │")
		log.Info("└────────────────────────────────────────────────────────────┘")
	} else {
		log.Warn("Failed to generate visual report: %v", err)
	}
}

func init() {
	shipCmd.Flags().BoolVarP(&shipVerbose, "verbose", "v", false, "Print detailed deployment logs (S3 uploads, Lambda steps, CloudFront status)")
	shipCmd.Flags().BoolVar(&shipNoProvision, "no-provision", false, "Skip provisioning declared Cloudflare resources (assumes `nextdeploy apply` already ran)")
	shipCmd.Flags().BoolVar(&shipVerify, "verify", false, "Fail the deploy if the post-deploy smoke check does not pass (for CI)")
	shipCmd.Flags().BoolVar(&shipJSON, "json", false, "Print one JSON result object on stdout (logs go to stderr) for AI agents and scripts")
	// Every cache needs a manual invalidation escape hatch for the moment the
	// automatic one is wrong. `build` had --force; `ship` — the command people
	// actually run — did not, so working around a stale artifact meant dropping
	// to a sibling command or deleting lock files by hand.
	shipCmd.Flags().BoolVarP(&shipForce, "force", "f", false,
		"Force a full rebuild even if the incremental state matches")
	shipCmd.Flags().StringVarP(&shipEnvironment, "environment", "e", "",
		"Deploy to a named environment (e.g. pr-42, staging). Overrides app.environment and "+
			"isolates the Worker, R2 bucket and resources under <app>-<environment>")
	shipCmd.Flags().IntVar(&shipCanary, "canary", 0,
		"Shift this percentage (1-99) of Cloudflare Worker traffic to the new version; run `nextdeploy promote` to advance to 100%")
	rootCmd.AddCommand(shipCmd)
}
