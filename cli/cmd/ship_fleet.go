package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v3/cli/internal/buildflow"
	"github.com/aynaash/nextdeploy/v3/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v3/cli/internal/ingress"
	"github.com/aynaash/nextdeploy/v3/cli/internal/server"
	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// shipServerAll is the report's server value for `ship --all`.
const shipServerAll = "all"

// shipFleetStage maps the orchestrator's phase to the ship report's stage,
// so `ship --all --json` uses the same stage words as a single-server ship:
// inspect is "connect", stage is "upload", activate is "activate".
func shipFleetStage(phase string) string {
	switch phase {
	case fleet.PhaseInspect:
		return "connect"
	case fleet.PhaseStage:
		return "upload"
	case fleet.PhaseActivate:
		return "activate"
	default:
		return fleet.PhaseActivate
	}
}

// fleetOpener is how ship --all connects to each server.
func (r *shipRun) fleetOpener() func(string) (sshDeploySession, error) {
	if r.openSSH != nil {
		return r.openSSH
	}

	return defaultRemoteCommandDeps().openSSH
}

// fleetPlan is the deploy plan for cfg; Tarball and ReleaseID are filled in
// after the build.
func (r *shipRun) fleetPlan(cfg *config.NextDeployConfig) *fleet.Plan {
	return &fleet.Plan{
		App:          cfg.App.Name,
		Tarball:      "",
		ReleaseID:    "",
		BatchSize:    cfg.Deployment.Batch(),
		OnFailure:    cfg.Deployment.Failure(),
		AllowPartial: r.opts.allowPartial,
		Traffic:      nil,
		DrainWait:    time.Duration(cfg.Ingress.Drain()) * time.Second,
		Sleep:        nil,
	}
}

// shipFleetNodes is one node per configured server.
func (r *shipRun) shipFleetNodes(cfg *config.NextDeployConfig) ([]*sshNode, error) {
	deps := defaultRemoteCommandDeps()
	deps.openSSH = r.fleetOpener()

	nodes, err := fleetNodes(cfg, deps, config.ServerSelection{Name: "", All: true})
	if err != nil {
		return nil, r.failf("config", "%v", err)
	}

	return nodes, nil
}

// fleetPreflight connects to every server and reads its live release before
// the build. Nothing changes on any server. The connections are closed again:
// an SSH session left idle through a long `next build` can be dropped by a
// NAT or firewall, so the deploy opens fresh ones.
func (r *shipRun) fleetPreflight(ctx context.Context, cfg *config.NextDeployConfig) error {
	nodes, err := r.shipFleetNodes(cfg)
	if err != nil {
		return err
	}
	defer closeNodes(nodes)

	r.log.Info("Checking %d server(s) before the build...", len(nodes))

	plan := r.fleetPlan(cfg)
	rep := fleet.NewReport(asFleetNodes(nodes), plan)

	err = fleet.Inspect(ctx, asFleetNodes(nodes), plan, rep)
	r.rep.Fleet, r.rep.Server = rep, shipServerAll

	if errors.Is(err, server.ErrHostKeyRejected) {
		return r.failf("config", "Fleet deploy refused: %v. --allow-partial never skips a server whose host key "+
			"doesn't verify", err)
	}

	if errors.Is(err, server.ErrLocalSSHConfig) {
		// Not a dead server: the SSH settings on this machine are wrong, so
		// --allow-partial does not skip it.
		return r.failf("config", "Fleet deploy refused: %v. Fix servers[] in nextdeploy.yml (key_path, host, "+
			"username) and run it again; --allow-partial only skips servers that don't answer", err)
	}

	if err != nil {
		return r.failf("connect", "%s", fleetRefusal(err, plan))
	}

	r.logSkipped(rep)

	return r.checkFleetTraffic(ctx, cfg, plan, rep)
}

// setFleetTraffic points plan at the load balancer to drain servers
// through; without ingress.type cloudflare_lb there is none.
func (r *shipRun) setFleetTraffic(cfg *config.NextDeployConfig, plan *fleet.Plan) error {
	if !cfg.Ingress.LoadBalanced() {
		return nil
	}

	if r.newTraffic != nil {
		traffic, err := r.newTraffic(cfg)
		plan.Traffic = traffic

		return err
	}

	creds, err := resolveIngressCreds(cfg, defaultIngressDeps(nil))
	if err != nil {
		return fmt.Errorf("load balancer: %w", err)
	}

	plan.Traffic = lbTraffic{api: ingress.NewCloudflare(creds.token, creds.accountID, creds.zoneID), app: cfg.App.Name}

	return nil
}

// fleetDrainBudget is the extra time one batch needs for the drain wait.
func fleetDrainBudget(plan *fleet.Plan) time.Duration {
	if plan.Traffic == nil {
		return 0
	}

	return plan.DrainWait
}

// checkFleetTraffic refuses, before the build, a load balanced deploy that
// can't drain: missing Cloudflare credentials, or a batch that would take
// every server still in rotation out at once.
func (r *shipRun) checkFleetTraffic(
	ctx context.Context, cfg *config.NextDeployConfig, plan *fleet.Plan, rep *fleet.Report,
) error {
	err := r.setFleetTraffic(cfg, plan)
	if err != nil {
		return r.failf("config", "Fleet deploy refused: %v", err)
	}

	reachable := make([]string, 0, len(rep.Nodes))

	for _, node := range rep.Nodes {
		if !node.Skipped {
			reachable = append(reachable, node.Server)
		}
	}

	err = fleet.CheckDrainable(ctx, plan, reachable)
	if err != nil {
		return r.failf("config", "Fleet deploy refused: %v", err)
	}

	return nil
}

// fleetRefusal is the message for a fleet that could not be inspected. When
// servers were unreachable and --allow-partial was not given, it says how
// to go ahead without them.
func fleetRefusal(err error, plan *fleet.Plan) string {
	msg := "Fleet deploy refused: " + err.Error()
	if !plan.AllowPartial && errors.Is(err, fleet.ErrInspect) && strings.Contains(msg, fleet.ErrUnreachable.Error()) {
		msg += ". Fix or remove the unreachable server(s), or pass --allow-partial to deploy to the reachable ones " +
			"(the skipped servers are reported and keep their current release)"
	}

	return msg
}

// logSkipped warns about every server --allow-partial skipped.
func (r *shipRun) logSkipped(rep *fleet.Report) {
	for _, node := range rep.Nodes {
		if node.Skipped {
			r.log.Warn("SKIPPED %s (unreachable, --allow-partial): %s", node.Server, node.Error)
		}
	}
}

// deployFleet deploys the built tarball to every server as one release.
func (r *shipRun) deployFleet(ctx context.Context, cfg *config.NextDeployConfig, result *buildflow.Result) error {
	r.log.Info("Deployment Target: VPS fleet (%d servers)", len(cfg.Servers))
	r.rep.Server = shipServerAll

	tarball, err := r.checkArtifact(ctx, cfg, result, shipVPSTarget{name: shipServerAll, host: "every server"})
	if err != nil {
		return err
	}

	nodes, err := r.shipFleetNodes(cfg)
	if err != nil {
		return err
	}
	defer closeNodes(nodes)

	// Each server's secret store gets the local secrets first, deferred, so
	// the readiness checks below see the secrets the release will start with
	// and nothing running changes.
	err = r.pushFleetSecrets(ctx, nodes)
	if err != nil {
		return err
	}

	// Shared state: anything that would make the app answer differently
	// depending on the server a request lands on. Checked before any
	// server changes, on the same connections the deploy then uses.
	err = r.fleetReadiness(ctx, cfg, result, nodes)
	if err != nil {
		return err
	}

	plan := r.fleetPlan(cfg)
	plan.Tarball = tarball
	plan.ReleaseID = fleet.NewReleaseID(time.Now(), r.rep.GitCommit)

	err = r.setFleetTraffic(cfg, plan)
	if err != nil {
		return r.failf("config", "Fleet deploy refused: %v", err)
	}

	rep := fleet.NewReport(asFleetNodes(nodes), plan)
	r.rep.Fleet = rep

	batches := (len(nodes) + plan.BatchSize - 1) / plan.BatchSize

	// Each batch also waits out the load balancer drain (up to 10 minutes)
	// before it switches.
	budget := shipUploadTimeout*time.Duration(batches+1) + fleetDrainBudget(plan)*time.Duration(batches)

	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	r.log.Info("Release %s: staging on every server, then switching %d at a time (on_failure: %s)",
		plan.ReleaseID, plan.BatchSize, plan.OnFailure)

	err = fleet.Deploy(ctx, asFleetNodes(nodes), plan, rep, r.log.Info)
	if err != nil {
		return r.fleetFailed(ctx, cfg, rep, err)
	}

	return r.fleetSucceeded(ctx, cfg, rep)
}

// pushFleetSecrets writes the local secrets to every server this deploy goes
// to (not those --allow-partial skipped), one at a time, the same way a
// single-server ship does. A failure stops the deploy before anything is
// staged.
func (r *shipRun) pushFleetSecrets(ctx context.Context, nodes []*sshNode) error {
	if r.secrets == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, secretsVPSSyncTimeout*time.Duration(len(nodes)))
	defer cancel()

	for _, node := range r.readinessTargets(nodes) {
		err := node.connect()
		if err != nil {
			return r.failf(shipStageSecrets, "%s: %v. Nothing was deployed", node.name, err)
		}

		err = r.pushSecrets(ctx, secretsVPSStore{srv: node.session, host: node.name, appName: node.app})
		if err != nil {
			return err
		}
	}

	return nil
}

// fleetFailed records a failed fleet deploy and returns the exit error.
func (r *shipRun) fleetFailed(ctx context.Context, cfg *config.NextDeployConfig, rep *fleet.Report, err error) error {
	r.logFleet(rep)

	event := shipHandoffEvent(shipEventDeployError, targetVPS, cfg.App.Environment)
	event.ErrorMsg = err.Error()
	r.traceOutcome(ctx, event, shipBriefDeployFailed, err)

	return r.failf(shipFleetStage(rep.FailedPhase), "Fleet deploy failed: %v", err)
}

// fleetSucceeded verifies (with --verify) and records a successful deploy.
func (r *shipRun) fleetSucceeded(ctx context.Context, cfg *config.NextDeployConfig, rep *fleet.Report) error {
	r.logFleet(rep)

	if cfg.App.Domain.Name != "" {
		r.rep.LiveURL = "https://" + cfg.App.Domain.Name
	}

	if r.opts.verify {
		err := r.verifyVPS(ctx, cfg, r.rep.LiveURL)
		if err != nil {
			return err
		}
	}

	event := shipHandoffEvent(shipEventSuccess, targetVPS, cfg.App.Environment)
	event.LiveURL = r.rep.LiveURL
	event.Details = "VPS fleet deployment succeeded: release " + rep.ReleaseID
	r.traceOutcome(ctx, event, shipBriefSuccess, nil)

	if rep.Partial {
		r.log.Warn("PARTIAL DEPLOY: release %s is live on the reachable servers only; "+
			"the skipped servers still run their old release. Re-run `nextdeploy ship --all` once they are back.",
			rep.ReleaseID)
	} else {
		r.log.Info("Ship successful! Release %s is live on every server.", rep.ReleaseID)
	}

	return nil
}

// logFleet prints one line per server.
func (r *shipRun) logFleet(rep *fleet.Report) {
	r.log.Info("Fleet result (release %s):", rep.ReleaseID)

	for _, node := range rep.Nodes {
		line := node.Server + ": " + node.State
		if node.Previous != "" {
			line += " (was " + node.Previous + ")"
		}

		if node.Error != "" {
			line += " - " + node.Error
		}

		r.log.Info("  %s", line)

		if node.ManuallyDrained {
			r.log.Warn("%s was already out of the load balancer (drained by hand) and stays out; "+
				"run `nextdeploy undrain %s` to put it back", node.Server, node.Server)
		}
	}
}
