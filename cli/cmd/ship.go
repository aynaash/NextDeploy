package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v3/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v3/cli/internal/dns"
	"github.com/aynaash/nextdeploy/v3/cli/internal/server"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/agenttrace"
	"github.com/aynaash/nextdeploy/v3/shared/caddy"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/git"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
	"github.com/aynaash/nextdeploy/v3/shared/telemetry"

	"github.com/spf13/cobra"
)

const (
	// shipUploadTimeout bounds the upload, the daemon activation and the
	// --verify smoke check on the VPS path.
	shipUploadTimeout = 10 * time.Minute
	// shipDefaultPort is the app port the VPS report assumes when neither the
	// build metadata nor the config sets one.
	shipDefaultPort = 3000
	// shipUploadDir is where the daemon expects uploaded tarballs.
	shipUploadDir = "/opt/nextdeploy/uploads"
	// uploadStampRandomDigits random digits follow the nanosecond time in an
	// upload's stamp; uploadStampRandomRange is 10^uploadStampRandomDigits.
	uploadStampRandomDigits = 6
	uploadStampRandomRange  = 1_000_000
	// shipTraceDir is the project dir the agent trace is read from and written to.
	shipTraceDir = "."

	// Agent trace event types `ship` records.
	shipEventStart        = "nextdeploy_ship_start"
	shipEventBuildError   = "nextdeploy_build_error"
	shipEventDeployError  = "nextdeploy_deploy_error"
	shipEventProbeFailure = "nextdeploy_probe_failure"
	shipEventSuccess      = "nextdeploy_ship_success"

	// Takeover brief statuses `ship` writes.
	shipBriefBuildFailed  = "BUILD_FAILED"
	shipBriefDeployFailed = "DEPLOY_FAILED"
	shipBriefVerifyFailed = "VERIFY_FAILED"
	shipBriefSuccess      = "SUCCESS"
)

// shipOptions holds the flags of one `ship` invocation.
type shipOptions struct {
	verbose     bool
	noProvision bool
	verify      bool
	force       bool
	fullSync    bool
	json        bool
	environment string
	canary      int
	server      string
	// all is --all: deploy one release to every server in nextdeploy.yml.
	all bool
	// allowPartial is --allow-partial: with --all, skip (and report) servers
	// that are unreachable when the deploy starts instead of refusing.
	allowPartial bool
	// dryRun is --dry-run: build and bundle, then print what a ship would
	// change against the live state, changing nothing.
	dryRun bool
	// skipSecrets is --skip-secrets: a VPS ship leaves each server's secret
	// store as it is.
	skipSecrets bool
}

// shipVPSTarget is the server a VPS deploy goes to: its config name (the SSH
// client map key) and the address it resolves to.
type shipVPSTarget struct {
	name string
	host string
}

// shipVPSServer is the part of *server.ServerStruct a VPS deploy uses after
// the connection is open. Tests pass a fake.
type shipVPSServer interface {
	sshDeploySession
	ServerHost(name string) (string, error)
}

// newShipCmd returns a fresh `ship` command. Each call has its own flag
// values, so nothing leaks between runs (or between tests).
func newShipCmd() *cobra.Command {
	var opts shipOptions

	cmd := &cobra.Command{
		Use:     cmdShip,
		Aliases: []string{"deploy"},
		Short:   "Build and deploy: validates, runs `next build`, and ships to the configured target",
		Long: "Ships the deployment artifact to the target configured in nextdeploy.yml. " +
			"Replaces the prior `nextdeploy build && nextdeploy ship` two-step — ship now " +
			"runs the build flow itself (target-aware across Cloudflare Workers, AWS Lambda, and VPS).",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runShip(opts)
		},
	}

	flags := cmd.Flags()
	flags.BoolVarP(&opts.verbose, "verbose", "v", false,
		"Print the detail behind each step and finding: every prerendered page queued, esbuild warnings, "+
			"the files that import each stubbed module, the Caddy preview, S3/Lambda/CloudFront steps")
	flags.BoolVar(&opts.noProvision, "no-provision", false,
		"Skip provisioning declared Cloudflare resources (assumes `nextdeploy apply` already ran)")
	flags.BoolVar(&opts.verify, "verify", false,
		"Fail the deploy if the post-deploy smoke check does not pass (for CI)")
	flags.BoolVar(&opts.json, "json", false,
		"Print one JSON result object on stdout (logs go to stderr) for AI agents and scripts")
	// Every cache needs a manual invalidation escape hatch for the moment the
	// automatic one is wrong. `build` had --force; `ship` — the command people
	// actually run — did not, so working around a stale artifact meant dropping
	// to a sibling command or deleting lock files by hand.
	flags.BoolVarP(&opts.force, "force", "f", false,
		"Force a full rebuild even if the incremental state matches")
	flags.BoolVar(&opts.fullSync, "full-sync", false,
		"Cloudflare: check every R2 asset against the bucket instead of trusting the last deploy's "+
			"sync manifest (use after changing the bucket outside NextDeploy)")
	flags.StringVarP(&opts.environment, "environment", "e", "",
		"Deploy to a named environment (e.g. pr-42, staging). Overrides app.environment and "+
			"isolates the Worker, R2 bucket and resources under <app>-<environment>")
	flags.IntVar(&opts.canary, "canary", 0,
		"Shift this percentage (1-99) of Cloudflare Worker traffic to the new version; "+
			"run `nextdeploy promote` to advance to 100%")
	addServerFlag(cmd, &opts.server)
	flags.BoolVar(&opts.all, "all", false,
		"Deploy one release to every server in nextdeploy.yml: stage on all, then switch in "+
			"health-gated batches (deployment.batch_size); a failed batch rolls the fleet back")
	flags.BoolVar(&opts.allowPartial, "allow-partial", false,
		"With --all: skip servers that are unreachable at the start (reported, never hidden) "+
			"instead of refusing the deploy")
	flags.BoolVar(&opts.dryRun, "dry-run", false,
		"Build and bundle, then show what ship would change (secrets, bindings, crons, domains, routes, "+
			"D1 migrations, R2 assets, bundle size) against the live state. Uploads and changes nothing. "+
			"Cloudflare only")
	flags.BoolVar(&opts.skipSecrets, skipSecretsFlag, false,
		"VPS: do not sync local secrets (.env, secrets.files[], Doppler, the managed store) to the servers' "+
			"secret store before the release starts; each server keeps what it holds")
	registerExplain(cmd, shipExplanation())

	return cmd
}

func runShip(opts shipOptions) error {
	// Every package logger follows this level, so DEBUG detail (each
	// prerendered page, esbuild warnings, the Caddy preview) waits for -v.
	defer shared.SetDefaultLevel(shared.SetDefaultLevel(opts.logLevel()))

	log := shared.PackageLogger(cmdShip, "🚀 SHIP")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	run := newShipRun(ctx, opts, log)

	log.Info("Starting NextDeploy ship process...")

	cfg, err := run.loadConfig()
	if err != nil {
		return err
	}

	if git.IsDirty(ctx) {
		log.Warn("Git directory is dirty (uncommitted changes): commit before shipping, " +
			"so the deploy traces back to a commit.")
	}

	run.traceStart(cfg)

	err = run.beforeBuild(ctx, cfg)
	if err != nil {
		return err
	}

	result, err := run.build(ctx, cfg)
	if err != nil {
		return err
	}

	run.recordBuild(result)

	if opts.dryRun {
		return run.planBuilt(ctx, cfg, result)
	}

	telemetryTarget, err := run.deployBuilt(ctx, cfg, result)
	if err != nil {
		return err
	}

	telemetry.RecordShipSuccess(telemetryTarget, shared.Version)
	run.finish()

	return nil
}

// logLevel is the level `ship` logs at: Info, one line per step and per
// finding, or Debug with -v. --json reports every finding either way.
func (o shipOptions) logLevel() shared.LogLevel {
	if o.verbose {
		return shared.LevelDebug
	}

	return shared.LevelInfo
}

// beforeBuild runs every check that can refuse the ship in seconds, before
// a build that takes minutes: credentials and secrets (serverless), fleet
// readiness and reachability (ship --all), then the Server Actions key.
func (r *shipRun) beforeBuild(ctx context.Context, cfg *config.NextDeployConfig) error {
	preflighted, err := r.preflight(ctx, cfg)
	if err != nil {
		return err
	}

	// deployBuilt hands it to the serverless deploy, which then skips the
	// checks this already made.
	r.preflighted = preflighted

	// VPS: read the local secrets now, so a declared source that can't be
	// read fails before the build. They are written to each server just
	// before its release starts.
	err = r.loadShipSecrets(ctx, cfg)
	if err != nil {
		return err
	}

	if r.opts.all {
		// Refuse an app that can't run on several servers, then a dead
		// fleet, in seconds, not after a five-minute build.
		err = r.fleetReadinessBeforeBuild(cfg)
		if err != nil {
			return err
		}

		err = r.fleetPreflight(ctx, cfg)
		if err != nil {
			return err
		}
	}

	// Before the build: Server Action IDs come from this key, so a build
	// without it renames every action and breaks open tabs.
	return r.pinActionsKey(ctx, cfg)
}

// recordBuild puts what the build produced in the report.
func (r *shipRun) recordBuild(result *buildflow.Result) {
	r.rep.Target = result.EffectiveTarget

	r.rep.Build = "fresh"
	if result.Skipped {
		r.rep.Build = "cached"
	}

	r.confirmActionsKey(result)
}

// deployBuilt deploys a finished build to its target. It returns the target
// name telemetry records (the serverless provider, or "vps").
func (r *shipRun) deployBuilt(
	ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result,
) (string, error) {
	switch {
	case result.EffectiveTarget == targetServerless:
		// deployServerless refuses a nil Serverless block, so read the
		// provider only after it succeeded.
		err := r.deployServerless(ctx, cfg, &result.Payload, r.preflighted)
		if err != nil {
			return "", err
		}

		return cfg.Serverless.Provider, nil
	case r.opts.all:
		return targetVPS, r.deployFleet(ctx, cfg, result)
	default:
		r.oneServerReadiness(ctx, cfg, result)

		return targetVPS, r.deployVPS(ctx, cfg, result)
	}
}

// loadConfig loads nextdeploy.yml, applies --environment, and checks the
// server list on VPS targets.
func (r *shipRun) loadConfig() (*config.NextDeployConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, r.failf("config", "Failed to load config: %v", err)
	}

	// Environment override (preview / staging stacks). Applied before any
	// provider is initialized so every derived resource name is namespaced.
	err = applyEnvironmentOverride(cfg, r.opts.environment)
	if err != nil {
		return nil, r.failf("config", "%v", err)
	}

	if r.opts.environment != "" {
		r.log.Info("Deploying to environment: %s", cfg.App.Environment)
	}

	r.rep.App = cfg.App.Name

	r.rep.Environment = cfg.App.Environment

	err = r.checkServerFlags(cfg)
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

// checkServerFlags checks --canary's range and --server / --all /
// --allow-partial against the target, before the build: refusing after a five-minute `next build` would
// waste the operator's time.
func (r *shipRun) checkServerFlags(cfg *config.NextDeployConfig) error {
	isVPS := strings.EqualFold(cfg.ResolveTargetType(""), targetVPS)

	switch {
	case r.opts.canary < 0 || r.opts.canary >= 100:
		return r.failf("config", "--canary must be between 1 and 99 (got %d)", r.opts.canary)
	case r.opts.allowPartial && !r.opts.all:
		return r.failf("config", "--allow-partial only applies to --all")
	case r.opts.all && !isVPS:
		return r.failf("config", "%v", errFleetNeedsVPS)
	case r.opts.dryRun:
		return r.checkDryRun(cfg)
	case !isVPS:
		return nil
	}

	_, err := config.SelectServers(cfg.Servers, config.ServerSelection{Name: r.opts.server, All: r.opts.all})
	if err != nil {
		return r.failf("config", "%v", err)
	}

	return nil
}

// traceStart logs the active agent session (if any) and records the start event.
func (r *shipRun) traceStart(cfg *config.NextDeployConfig) {
	if !agenttrace.DetectHandoff(shipTraceDir) {
		return
	}

	checkpoint, err := agenttrace.ReadLatestCheckpoint(shipTraceDir)
	if err == nil && checkpoint != nil {
		r.log.Info("🔍 Agent Trace Active: Session %s (%s / %s)",
			checkpoint.SessionID, checkpoint.Agent, checkpoint.Model)

		if checkpoint.Objective != "" {
			r.log.Info("   Intent: %q", checkpoint.Objective)
		}
	}

	event := shipHandoffEvent(shipEventStart, cfg.TargetType, cfg.App.Environment)
	event.Details = "Initiated deployment for " + cfg.App.Name
	r.recordEvent(event)
}

// build runs the build flow and, on failure, records diagnostics and the trace.
func (r *shipRun) build(ctx context.Context, cfg *config.NextDeployConfig) (*buildflow.Result, error) {
	result, err := buildflow.Run(ctx, buildflow.Opts{
		ProjectDir: ".",
		Cfg:        cfg,
		Force:      r.opts.force,
		Log:        r.log,
	})
	if err == nil {
		return result, nil
	}

	first := r.recordBuildDiagnostics(err)

	event := shipHandoffEvent(shipEventBuildError, cfg.TargetType, cfg.App.Environment)
	event.ErrorMsg = err.Error()

	if first != nil {
		event.ErrorCode, event.Route, event.FixHint = first.Kind, first.Route, first.Hint
	}

	r.traceOutcome(ctx, event, shipBriefBuildFailed, err)

	return nil, r.failf("build", "Build flow failed: %v", err)
}

// preflight checks credentials and the secret set before `next build`, for
// serverless targets, so a deploy that cannot succeed fails in seconds rather
// than after the build. It returns nil for VPS targets, which have their own
// connection check.
func (r *shipRun) preflight(ctx context.Context, cfg *config.NextDeployConfig) (*serverless.Preflighted, error) {
	if cfg.ResolveTargetType("") != targetServerless || cfg.Serverless == nil {
		return nil, nil //nolint:nilnil // no preflight for this target is not an error.
	}

	preflighted, err := serverless.Preflight(ctx, cfg, r.deployOptions(nil))
	if err != nil {
		return nil, r.failf("preflight", "Checks before the build failed: %v", err)
	}

	return preflighted, nil
}

// deployOptions maps the ship flags onto serverless.DeployOptions.
func (r *shipRun) deployOptions(preflighted *serverless.Preflighted) serverless.DeployOptions {
	return serverless.DeployOptions{
		Verbose:       r.opts.verbose,
		Provision:     !r.opts.noProvision,
		Verify:        r.opts.verify,
		CanaryPercent: r.opts.canary,
		FullAssetSync: r.opts.fullSync,
		Preflighted:   preflighted,
		DryRun:        r.opts.dryRun,
	}
}

func (r *shipRun) deployServerless(
	ctx context.Context, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload,
	preflighted *serverless.Preflighted,
) error {
	if cfg.Serverless == nil {
		return r.failf("config", "Inferred 'serverless' target but 'serverless' config block is missing.")
	}

	r.log.Info("Deployment Target: SERVERLESS (provider=%s)", cfg.Serverless.Provider)
	r.rep.Provider = strings.ToLower(cfg.Serverless.Provider)

	r.rep.CanaryPercent = r.opts.canary

	traceTarget := targetServerless + "/" + cfg.Serverless.Provider

	deployRes, err := serverless.DeployWithOptions(ctx, cfg, meta, r.deployOptions(preflighted))
	if err != nil {
		event := shipHandoffEvent(shipEventDeployError, traceTarget, cfg.App.Environment)
		event.ErrorMsg = err.Error()
		r.traceOutcome(ctx, event, shipBriefDeployFailed, err)

		if ctx.Err() != nil {
			r.log.Warn("Deploy interrupted — state may be partial. Re-run `nextdeploy ship` " +
				"to converge (steps are idempotent).")
		}

		return r.failf("deploy", "Serverless deployment failed: %v", err)
	}

	liveURL := ""
	if deployRes != nil {
		liveURL = deployRes.LiveURL
	}

	if strings.EqualFold(cfg.Serverless.Provider, providerCloudflare) {
		liveURL = r.recordCloudflare(cfg, deployRes, liveURL)
	}

	r.rep.LiveURL = liveURL
	// DeployWithOptions returns an error when --verify is set and the smoke check fails.
	r.rep.Verified = r.opts.verify

	event := shipHandoffEvent(shipEventSuccess, traceTarget, cfg.App.Environment)
	event.LiveURL = liveURL
	event.Details = "Serverless deployment succeeded for " + cfg.App.Name
	r.traceOutcome(ctx, event, shipBriefSuccess, nil)

	return nil
}

// recordCloudflare puts the Worker name and preview URL in the report (and
// prints them for CI outside --json mode). It returns the live URL, falling
// back to the workers.dev URL when there is no custom domain.
func (r *shipRun) recordCloudflare(
	cfg *config.NextDeployConfig, deployRes *serverless.DeployResult, liveURL string,
) string {
	workerName := serverless.CloudflareWorkerName(cfg.App.Name, cfg.App.Environment)
	r.rep.WorkerName = workerName
	// CI workflows grep these lines; in --json mode the same values are in the report.
	if !r.opts.json {
		fmt.Printf("NEXTDEPLOY_WORKER_NAME=%s\n", workerName)
	}

	if deployRes == nil || deployRes.WorkerURL == "" {
		return liveURL
	}

	r.rep.PreviewURL = deployRes.WorkerURL
	if !r.opts.json {
		fmt.Printf("NEXTDEPLOY_PREVIEW_URL=%s\n", deployRes.WorkerURL)
	}

	if liveURL == "" {
		return deployRes.WorkerURL
	}

	return liveURL
}

func (r *shipRun) deployVPS(ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result) error {
	r.log.Info("Deployment Target: VPS (Traditional Server)")

	meta := &result.Payload
	shipLogCaddyPlan(r.log, cfg, meta)
	r.noteWAFMode(cfg)
	r.noteCSPMode(cfg)

	srv, err := server.New(server.WithConfig(), server.WithTargetContext(ctx, r.opts.server))
	if err != nil {
		return r.failf("connect", "Failed to initialize server connection: %v", err)
	}
	defer shipCloseQuietly(r.log, "SSH connections", srv.CloseSSHConnection)

	return r.deployVPSTo(ctx, cfg, result, srv)
}

// deployVPSTo runs the VPS deploy over an open server connection: resolve the
// target, check the artifact, sync secrets, upload, activate, and optionally
// verify.
func (r *shipRun) deployVPSTo(
	ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result, srv shipVPSServer,
) error {
	meta := &result.Payload

	target, err := r.resolveVPSTarget(srv)
	if err != nil {
		return err
	}

	shipWriteDNSGuide(r.log, cfg, target.host)

	tarballName, err := r.checkArtifact(ctx, cfg, result, target)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, shipUploadTimeout)
	defer cancel()

	// Before the daemon starts the release: it renders the secret store into
	// the release's EnvironmentFile when it starts it.
	err = r.pushSecrets(ctx, secretsVPSStore{srv: srv, host: target.name, appName: cfg.App.Name})
	if err != nil {
		return err
	}

	err = r.uploadAndActivate(ctx, cfg, srv, target, tarballName)
	if err != nil {
		return err
	}

	liveVPSURL := ""
	if cfg.App.Domain.Name != "" {
		liveVPSURL = "https://" + cfg.App.Domain.Name
	}

	r.rep.LiveURL = liveVPSURL

	// The daemon only flips traffic once the new process is up. --verify adds
	// an end-to-end check through Caddy and DNS from where ship is running.
	if r.opts.verify {
		err = r.verifyVPS(ctx, cfg, liveVPSURL)
		if err != nil {
			return err
		}
	}

	event := shipHandoffEvent(shipEventSuccess, targetVPS, cfg.App.Environment)
	event.LiveURL = liveVPSURL
	event.Details = "VPS deployment succeeded to server " + target.name
	r.traceOutcome(ctx, event, shipBriefSuccess, nil)

	r.log.Info("Ship successful! Deployment instructions relayed to the daemon.")

	shipWriteVPSReport(r.log, cfg, meta, target.host)

	return nil
}

// wafDetectNote is what ship prints, once, when app.waf.mode is detect.
const wafDetectNote = "WAF is in detection-only mode: attacks are logged to /var/log/caddy/audit.log, " +
	"not blocked. Set waf.mode: block to enforce."

// noteWAFMode records app.waf.mode in the report and, in detect mode, prints
// wafDetectNote once for this ship.
func (r *shipRun) noteWAFMode(cfg *config.NextDeployConfig) {
	r.rep.WAFMode = cfg.App.WAF.ResolvedMode()
	if r.rep.WAFMode == config.WAFModeDetect {
		r.log.Warn("%s", wafDetectNote)
	}
}

// cspReportOnlyNote is what ship prints, once, when app.csp.mode is not set.
const cspReportOnlyNote = "CSP is report-only by default: browsers report what it would block and block nothing. " +
	"Add any missing sources under app.csp.allow, then set app.csp.mode: enforce to enforce it."

// noteCSPMode records app.csp.mode in the report and, when the mode is not
// set in nextdeploy.yml, prints cspReportOnlyNote once for this ship.
func (r *shipRun) noteCSPMode(cfg *config.NextDeployConfig) {
	r.rep.CSPMode = cfg.App.CSP.ResolvedMode()
	if !cfg.App.CSP.ModeSet() {
		r.log.Warn("%s", cspReportOnlyNote)
	}
}

// shipLogCaddyPlan prints the Caddyfile the daemon will generate, when the
// build metadata names an app and there is a domain to serve it on.
func shipLogCaddyPlan(log *shared.Logger, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload) {
	if meta.AppName == "" {
		return
	}

	domain := meta.Domain
	if domain == "" {
		domain = cfg.App.Domain.Name
	}

	if domain == "" {
		return
	}

	caddyPlan := caddy.GenerateCaddyfile(&caddy.SiteSpec{
		Domain:      domain,
		OutputMode:  string(meta.OutputMode),
		AppDir:      "/opt/nextdeploy/apps/" + meta.AppName + "/current",
		ExportDir:   meta.ExportDir,
		Features:    meta.DetectedFeatures,
		Port:        meta.Config.Port,
		SidecarPort: 0,
		// The preview runs on this machine, where the release dir does not
		// exist, so it shows the conservative everything-through-Next shape.
		DistDir: meta.DistDir,
		HSTS:    caddy.HSTSFromConfig(meta.Config.HSTS),
		WAF:     caddy.WAFModeFromConfig(meta.Config.WAF),
		CSP:     caddy.CSPFromConfig(meta.Config.CSP),
		// DNS-01 depends on the token secret on the server, which the
		// preview does not read; the daemon adds the tls block.
		DNSProvider:  "",
		DNSTokenFile: "",
	})

	// The daemon writes the real Caddyfile; the preview is -v detail.
	log.Debug("  Caddy Configuration Plan Preview:")

	for line := range strings.SplitSeq(caddyPlan, "\n") {
		if strings.TrimSpace(line) != "" {
			log.Debug("  %s", line)
		}
	}
}

// resolveVPSTarget picks the deployment server and resolves its address.
func (r *shipRun) resolveVPSTarget(srv shipVPSServer) (shipVPSTarget, error) {
	deploymentServer, err := srv.Target()
	if err != nil {
		return shipVPSTarget{name: "", host: ""},
			r.failf("connect", "Failed to get deployment server: %v", err)
	}

	r.log.Info("Deployment server: %s", deploymentServer)
	r.rep.Server = deploymentServer

	// deploymentServer is the config NAME (the SSH client map key). The DNS guide
	// and the report tell the operator where to point an A record, so they need
	// the actual address — a record pointing at "production" is not a record.
	serverHost, err := srv.ServerHost(deploymentServer)
	if err != nil {
		return shipVPSTarget{name: deploymentServer, host: ""},
			r.failf("connect", "Could not resolve the address of server %q: %v", deploymentServer, err)
	}

	return shipVPSTarget{name: deploymentServer, host: serverHost}, nil
}

// shipWriteDNSGuide writes the DNS guide for the custom domain, if there is one.
func shipWriteDNSGuide(log *shared.Logger, cfg *config.NextDeployConfig, serverHost string) {
	if cfg.App.Domain.Name == "" {
		return
	}

	err := dns.GenerateVPSGuide(cfg.App.Domain.Name, serverHost)
	if err != nil {
		log.Warn("Failed to generate DNS guide: %v", err)

		return
	}

	log.Info("   DNS Guide Generated: %s (Point %s to %s)", dns.GuidePath, cfg.App.Domain.Name, serverHost)
}

// checkArtifact finds the tarball to upload, echoes the effective inputs, and
// refuses an artifact whose own metadata names a different app. It returns
// the tarball path.
func (r *shipRun) checkArtifact(
	ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result, target shipVPSTarget,
) (string, error) {
	tarballName := result.TarballPath
	if tarballName == "" {
		tarballName = "app.tar.gz"
	}

	_, err := os.Stat(tarballName)
	if os.IsNotExist(err) {
		return "", r.failf("build", "Deployment artifact %s not found. Run `nextdeploy build` to produce it "+
			"(or remove --skip-build flags upstream).", tarballName)
	}

	shipLogInputs(ctx, r.log, cfg, result, target, tarballName)

	// Cheap invariant, checked before a multi-MB upload: the artifact's own
	// metadata.json is what the daemon validates, so if it disagrees with the
	// config we are shipping something stale. With the config fingerprint in
	// the build lock this should never trip — which is exactly what makes it a
	// good assertion: it catches a future regression of that mechanism.
	artifactName, err := tarballAppName(r.log, tarballName)
	switch {
	case err == nil:
		if artifactName != cfg.App.Name {
			return "", r.failf("build", "Artifact app name %q does not match config app.name %q — the build is stale.\n"+
				"  Run `nextdeploy ship --force` to rebuild and repackage.", artifactName, cfg.App.Name)
		}
	case !errors.Is(err, errNoMetadata):
		r.log.Warn("Could not read app name from %s (%v) — skipping the pre-upload staleness check.", tarballName, err)
	default:
		// No metadata.json (an old or hand-built tarball): nothing to compare.
	}

	return tarballName, nil
}

// shipLogInputs echoes the effective inputs before acting on them. Half of
// "silent" bugs are the tool never saying what it was about to do — a reused
// cached build on a dirty tree is exactly the state where config and artifact
// diverge.
func shipLogInputs(
	ctx context.Context, log *shared.Logger, cfg *config.NextDeployConfig,
	result *buildflow.Result, target shipVPSTarget, tarball string,
) {
	log.Info("┌─ SHIP ────────────────────────────────────────────────")
	log.Info("│  app.name : %s", cfg.App.Name)
	log.Info("│  domain   : %s", cfg.App.Domain.Name)
	log.Info("│  target   : %s", result.EffectiveTarget)
	log.Info("│  server   : %s (%s)", target.name, target.host)
	log.Info("│  artifact : %s", tarball)

	if result.Skipped {
		log.Warn("│  build    : REUSED CACHED BUILD (no `next build` this run)")

		if git.IsDirty(ctx) {
			log.Warn("│             working tree is DIRTY — pass --force to rebuild if")
			log.Warn("│             the cached compile predates your latest source edit.")
		}
	} else {
		log.Info("│  build    : fresh")
	}

	log.Info("└───────────────────────────────────────────────────────")
}

// uploadRemotePath names this ship's tarball on the server as
// nextdeploy_<app>_<stamp>.tar.gz. The stamp is now in Unix nanoseconds
// followed by uploadStampRandomDigits random digits, so two ships of one app
// started in the same instant still get different paths; with a shared path
// the second upload would truncate the first. The stamp is digits only: the
// daemon's isAppUpload (daemon/internal/daemon/command_handler.go) matches
// uploads by a digits-only stamp, and daemons released before this change
// apply the same check, so they still sweep and destroy these uploads.
func uploadRemotePath(appName string, now time.Time, random io.Reader) (string, error) {
	suffix, err := rand.Int(random, big.NewInt(uploadStampRandomRange))
	if err != nil {
		return "", fmt.Errorf("random upload stamp: %w", err)
	}

	return fmt.Sprintf("%s/nextdeploy_%s_%d%0*d.tar.gz",
		shipUploadDir, appName, now.UnixNano(), uploadStampRandomDigits, suffix.Int64()), nil
}

// uploadAndActivate uploads the tarball and asks the remote daemon to deploy it.
func (r *shipRun) uploadAndActivate(
	ctx context.Context, cfg *config.NextDeployConfig, srv shipVPSServer, target shipVPSTarget, tarball string,
) error {
	remotePath, err := uploadRemotePath(cfg.App.Name, time.Now(), rand.Reader)
	if err != nil {
		return r.failf("upload", "Failed to name the remote tarball: %v", err)
	}

	r.log.Info("Uploading %s to %s on %s...", tarball, remotePath, target.name)

	err = srv.UploadFile(ctx, target.name, tarball, remotePath)
	if err != nil {
		event := shipHandoffEvent(shipEventDeployError, targetVPS, cfg.App.Environment)
		event.ErrorMsg = err.Error()
		r.traceOutcome(ctx, event, shipBriefDeployFailed, err)

		// The connection died before the partial file could be removed. The
		// daemon's removeStaleUploads deletes it on the app's next ship once
		// it is an hour old (staleUploadAge).
		if errors.Is(err, server.ErrPartialUploadLeft) {
			return r.failf("upload", "Failed to upload tarball: %v\n"+
				"The partial file is still on the server at %s:%s. "+
				"The next ship of %s removes it once it is an hour old.",
				err, target.name, remotePath, cfg.App.Name)
		}

		return r.failf("upload", "Failed to upload tarball: %v", err)
	}

	r.log.Info("Upload complete. Triggering daemon to process deployment...")

	daemonCmd := fmt.Sprintf("sudo /usr/local/bin/nextdeployd ship --tarball=%s "+
		"--socket-path=/run/nextdeployd/nextdeployd.sock", shellQuote(remotePath))

	output, err := srv.ExecuteCommand(ctx, target.name, daemonCmd, os.Stdout)
	if err != nil {
		event := shipHandoffEvent(shipEventDeployError, targetVPS, cfg.App.Environment)
		event.ErrorMsg = fmt.Sprintf("%v: %s", err, output)
		r.traceOutcome(ctx, event, shipBriefDeployFailed, err)

		return r.failf("activate", "Failed to trigger daemon (ensure nextdeployd is in PATH): %v\nOutput: %s",
			err, output)
	}

	return nil
}

// verifyVPS runs the --verify smoke check against the live URL.
func (r *shipRun) verifyVPS(ctx context.Context, cfg *config.NextDeployConfig, liveVPSURL string) error {
	if liveVPSURL == "" {
		return r.failf("verify", "--verify needs app.domain to be set so there is a URL to check")
	}

	err := verifyLiveURL(ctx, r.log, liveVPSURL)
	if err != nil {
		event := shipHandoffEvent(shipEventProbeFailure, targetVPS, cfg.App.Environment)
		event.LiveURL = liveVPSURL
		event.ErrorMsg = err.Error()
		r.traceOutcome(ctx, event, shipBriefVerifyFailed, err)

		scope := r.serverScope()

		return r.failf("verify", "Smoke check failed for %s: %v. The new release is live; "+
			"check `nextdeploy status%s` and `nextdeploy logs`, and roll back with `nextdeploy rollback%s` if needed.",
			liveVPSURL, err, scope, scope)
	}

	r.rep.Verified = true

	return nil
}

// serverScope is the flag that points a follow-up command at the servers
// this ship deployed to: " --all" for a fleet (a bare `rollback` would be
// refused, or would roll back one server only), " --server <name>" when one
// was picked, and nothing otherwise.
func (r *shipRun) serverScope() string {
	switch {
	case r.opts.all:
		return " --all"
	case r.opts.server != "":
		return " --server " + r.opts.server
	default:
		return ""
	}
}

// shipWriteVPSReport writes the HTML deployment report and points at it.
func shipWriteVPSReport(
	log *shared.Logger, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload, serverHost string,
) {
	port := meta.Config.Port
	if port == 0 {
		port = cfg.App.Port
	}

	if port == 0 {
		port = shipDefaultPort
	}

	dnsProvider := "other"
	if cfg.SSLConfig != nil {
		dnsProvider = cfg.SSLConfig.DNSProvider
	} else if cfg.SSL != nil {
		dnsProvider = cfg.SSL.DNSProvider
	}

	resMap := server.VPSResourceMap{
		AppName:        cfg.App.Name,
		Environment:    envProduction,
		ServerIP:       serverHost,
		CustomDomain:   cfg.App.Domain.Name,
		Port:           port,
		DeploymentTime: time.Now(),
		DNSProvider:    dnsProvider,
	}

	reportPath, err := server.GenerateVPSResourceView(&cfg.App, &resMap)
	if err != nil {
		log.Warn("Failed to generate visual report: %v", err)

		return
	}

	log.Info("┌────────────────────────────────────────────────────────────┐")
	log.Success("│  ✨  VPS DEPLOYMENT REPORT READY                           │")
	log.Info("├────────────────────────────────────────────────────────────┤")
	log.Info("│  Location: %s", reportPath)
	log.Info("│                                                            │")
	log.Info("│  🚨  DNS ACTION REQUIRED: Point your domain to %s     ", serverHost)
	log.Info("│     Open this report for the full DNS setup strategy.      │")
	log.Info("└────────────────────────────────────────────────────────────┘")
}

// shipHandoffEvent is an agent trace event with only its type, target and
// environment set. RecordEvent fills in the timestamp and source.
func shipHandoffEvent(eventType, target, environment string) *agenttrace.HandoffEvent {
	return &agenttrace.HandoffEvent{
		Type:        eventType,
		Timestamp:   time.Time{},
		Source:      "",
		Target:      target,
		Environment: environment,
		Details:     "",
		LiveURL:     "",
		ErrorCode:   "",
		ErrorMsg:    "",
		Route:       "",
		FixHint:     "",
	}
}

// recordEvent appends event to the agent trace. The trace is best effort: a
// failed write never fails the deploy, it is only logged at debug level.
func (r *shipRun) recordEvent(event *agenttrace.HandoffEvent) {
	// A dry run deploys nothing, so it leaves no deploy trace.
	if r.opts.dryRun {
		return
	}

	err := agenttrace.RecordEvent(shipTraceDir, event)
	if err != nil {
		r.log.Debug("could not record agent trace event %s: %v", event.Type, err)
	}
}

// traceOutcome records event and rewrites the takeover brief with status,
// when an agent session is active. Best effort, like recordEvent.
//
// The brief is the post-mortem of this run, so it is written even when ctx
// was canceled (Ctrl-C, upload timeout): cancellation is dropped with
// context.WithoutCancel so the git file list in the brief stays accurate.
func (r *shipRun) traceOutcome(
	ctx context.Context, event *agenttrace.HandoffEvent, status string, deployErr error,
) {
	if r.opts.dryRun || !agenttrace.DetectHandoff(shipTraceDir) {
		return
	}

	r.recordEvent(event)

	err := agenttrace.UpdateTakeoverBrief(context.WithoutCancel(ctx), shipTraceDir,
		event.Target, event.Environment, status, event.LiveURL, deployErr)
	if err != nil {
		r.log.Debug("could not update the agent takeover brief: %v", err)
	}
}

// shipCloseQuietly runs a cleanup whose failure doesn't change the outcome
// (closing a read-only file, tearing down SSH after the work is done) and
// logs any error at debug level.
func shipCloseQuietly(log *shared.Logger, what string, closeFn func() error) {
	err := closeFn()
	if err != nil {
		log.Debug("could not close %s: %v", what, err)
	}
}
