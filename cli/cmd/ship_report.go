package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v3/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/git"
	"github.com/aynaash/nextdeploy/v3/shared/nextbuild"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

const (
	// shipSmokeAttempts is how many times verifyLiveURL probes before giving up.
	shipSmokeAttempts = 6
	// shipSmokeRetryDelay is the pause between smoke-check attempts. With
	// shipSmokeAttempts that gives Caddy about 30 seconds to issue a cert.
	shipSmokeRetryDelay = 5 * time.Second
)

// errShipHTTPStatus is the smoke-check failure for a non-2xx/3xx answer.
// Wrapped as "HTTP <code>".
var errShipHTTPStatus = errors.New("HTTP")

// shipReport is the single JSON object `nextdeploy ship --json` prints on
// stdout, on success and on every failure path.
type shipReport struct {
	Status string `json:"status"` // "success", "failed", or "planned" (--dry-run).
	// Stage is where it failed: config, preflight, secrets, build, plan, deploy, connect, upload,
	// activate, verify.
	Stage string `json:"stage,omitempty"`
	Error string `json:"error,omitempty"`
	// Diagnostics are the build failures parsed from `next build` output
	// (file, line, kind, message, hint). Present when stage is "build".
	Diagnostics   []nextbuild.Diagnostic `json:"diagnostics,omitempty"`
	App           string                 `json:"app,omitempty"`
	Environment   string                 `json:"environment,omitempty"`
	Target        string                 `json:"target,omitempty"`   // "vps" or "serverless".
	Provider      string                 `json:"provider,omitempty"` // "cloudflare" or "aws".
	LiveURL       string                 `json:"live_url,omitempty"`
	PreviewURL    string                 `json:"preview_url,omitempty"` // Cloudflare workers.dev URL.
	WorkerName    string                 `json:"worker_name,omitempty"`
	Server        string                 `json:"server,omitempty"`
	Build         string                 `json:"build,omitempty"` // "fresh" or "cached".
	Verified      bool                   `json:"verified"`        // the post-deploy smoke check ran and passed.
	CanaryPercent int                    `json:"canary_percent,omitempty"`
	GitCommit     string                 `json:"git_commit,omitempty"`
	GitDirty      bool                   `json:"git_dirty"`
	DurationMS    int64                  `json:"duration_ms"`
	Version       string                 `json:"nextdeploy_version"`
	// Warnings is every WARN and ERROR line the run logged, first line only
	// and never cut short, each once: the problems a long log would
	// otherwise bury. It does not depend on -v.
	Warnings []string `json:"warnings,omitempty"`
	// Fleet is the per-server outcome of `ship --all` (absent otherwise).
	// Its shape is fleet.Report, a stable contract.
	Fleet *fleet.Report `json:"fleet,omitempty"`
	// WAFMode is app.waf.mode as Caddy runs it on a VPS: detect, block or
	// off. Empty for serverless targets.
	WAFMode string `json:"waf_mode,omitempty"`
	// CSPMode is app.csp.mode as Caddy sends the generated policy on a VPS:
	// report-only (the default) or enforce. Empty for serverless targets.
	CSPMode string `json:"csp_mode,omitempty"`
	// Readiness is what `ship --all` found that would make the app behave
	// differently per server: [{level, code, message, fix}], errors first.
	// Any error means nothing was changed. Absent when there is nothing.
	Readiness []fleet.Finding `json:"readiness,omitempty"`
	// ActionsKey says where the VPS build's Server Actions key came from:
	// env, server, generated, or none (each build makes its own, so action
	// IDs change on every deploy). Absent on serverless targets.
	ActionsKey string `json:"actions_key,omitempty"`
	// DryRun is set by `ship --dry-run`: nothing was uploaded or changed,
	// and Status is "planned" when Plan was worked out.
	DryRun bool `json:"dry_run,omitempty"`
	// Plan is what the ship would change against the live state (dry run
	// only). Its shape is serverless.ShipPlan, a stable contract.
	Plan *serverless.ShipPlan `json:"plan,omitempty"`
	// Secrets is, per server, what a VPS ship wrote to its secret store
	// before the release started: key names only. Absent when nothing was
	// synced (no local source, --skip-secrets, or a serverless target).
	Secrets []shipSecretsResult `json:"secrets,omitempty"`
}

// shipRun is the state of one `ship` invocation: its flags, its logger, the
// report it builds up, and where that report goes in --json mode.
type shipRun struct {
	opts    shipOptions
	log     *shared.Logger
	rep     shipReport
	start   time.Time
	jsonOut io.Writer
	// openSSH connects to one server by name (ship --all opens one per
	// server). nil means the real SSH client.
	openSSH func(target string) (sshDeploySession, error)
	// newTraffic is the load balancer ship --all drains servers through
	// (ingress.type: cloudflare_lb). nil means the real Cloudflare API.
	newTraffic func(cfg *config.NextDeployConfig) (fleet.Traffic, error)
	// planShip plans a dry run (ship --dry-run). nil means
	// serverless.PlanShip against the real Cloudflare API.
	planShip func(ctx context.Context, cfg *config.NextDeployConfig, meta *nextcore.NextCorePayload,
		opts serverless.DeployOptions) (*serverless.ShipPlan, error)
	// preflighted is what the pre-build serverless preflight checked, or
	// nil on a VPS target. deployBuilt passes it to the serverless deploy.
	preflighted *serverless.Preflighted
	// secrets is what a VPS ship writes to each server's secret store
	// before the release starts; nil when there is nothing to write.
	secrets *shipSecrets
}

// newShipRun starts a fresh report and, in --json mode, points os.Stdout at
// stderr for the rest of the run. Build output, daemon streams and any stray
// fmt.Print then land on stderr, and stdout carries only the final report.
func newShipRun(ctx context.Context, opts shipOptions, log *shared.Logger) *shipRun {
	run := &shipRun{
		opts:    opts,
		log:     log,
		rep:     newShipReport(),
		start:   time.Now(),
		jsonOut: os.Stdout,
		openSSH: nil,

		newTraffic:  nil,
		preflighted: nil,
		planShip:    nil,
		secrets:     nil,
	}

	// Collect every WARN and ERROR from here on, for the recap emit prints.
	shared.StartRecap()

	commit, err := git.GetCommitHash(ctx)
	if err == nil {
		run.rep.GitCommit = commit
	}

	run.rep.GitDirty = git.IsDirty(ctx)

	if opts.json {
		run.jsonOut = os.Stdout
		os.Stdout = os.Stderr
	}

	return run
}

// newShipReport is the report at the start of a run, before anything is known.
func newShipReport() shipReport {
	return shipReport{
		Status:        "running",
		Stage:         "",
		Error:         "",
		Diagnostics:   nil,
		App:           "",
		Environment:   "",
		Target:        "",
		Provider:      "",
		LiveURL:       "",
		PreviewURL:    "",
		WorkerName:    "",
		Server:        "",
		Build:         "",
		Verified:      false,
		CanaryPercent: 0,
		GitCommit:     "",
		GitDirty:      false,
		DurationMS:    0,
		Version:       shared.Version,
		Warnings:      nil,
		Fleet:         nil,
		WAFMode:       "",
		CSPMode:       "",
		Readiness:     nil,
		ActionsKey:    "",
		DryRun:        false,
		Plan:          nil,
		Secrets:       nil,
	}
}

// emit ends the run: it repeats the run's warnings in one recap and, in
// --json mode, prints the report.
func (r *shipRun) emit() {
	r.rep.Warnings = shared.StopRecap()
	r.logRecap()

	if !r.opts.json {
		return
	}

	r.rep.DurationMS = time.Since(r.start).Milliseconds()

	data, err := json.MarshalIndent(r.rep, "", "  ")
	if err != nil {
		return
	}

	_, err = fmt.Fprintln(r.jsonOut, string(data))
	if err != nil {
		r.log.Debug("could not write the ship report: %v", err)
	}
}

func (r *shipRun) finish() {
	r.rep.Status = "success"

	r.emit()
}

// failf logs the error, records the failed stage in the report, prints the
// report in --json mode, and returns the error that makes the CLI exit 1.
func (r *shipRun) failf(stage, format string, args ...any) error {
	r.log.Error(format, args...)

	r.rep.Status = "failed"
	r.rep.Stage = stage
	r.rep.Error = sensitive.Scrub(fmt.Sprintf(format, args...))

	r.emit()

	return exitWith(1)
}

// recordBuildDiagnostics pulls parsed `next build` failures out of err (if
// any), adds them to the report, and prints a short summary so a person
// doesn't have to scroll the build log either. It returns the first one.
func (r *shipRun) recordBuildDiagnostics(err error) *nextbuild.Diagnostic {
	var buildErr *nextbuild.BuildError
	if !errors.As(err, &buildErr) || len(buildErr.Diagnostics) == 0 {
		return nil
	}
	// Build output can echo connection strings or tokens (e.g. a prerender
	// error from a failed DB connect); scrub before it reaches JSON or the trace.
	for i := range buildErr.Diagnostics {
		buildErr.Diagnostics[i].Message = sensitive.Scrub(buildErr.Diagnostics[i].Message)
	}

	r.rep.Diagnostics = buildErr.Diagnostics
	r.log.Error("next build failed with %d problem(s):", len(buildErr.Diagnostics))

	for i := range buildErr.Diagnostics {
		d := &buildErr.Diagnostics[i]
		r.log.Error("  %s", d.String())

		if d.Hint != "" {
			r.log.Info("    fix: %s", d.Hint)
		}
	}

	return &buildErr.Diagnostics[0]
}

// verifyLiveURL probes url until it answers 2xx/3xx. It retries for about 30
// seconds because Caddy may still be issuing the certificate on a first deploy.
func verifyLiveURL(ctx context.Context, log *shared.Logger, url string) error {
	var last error

	for attempt := 1; attempt <= shipSmokeAttempts; attempt++ {
		res := probeEndpoint(ctx, url)
		switch {
		case res.err != nil:
			last = res.err
		case res.statusCode >= 200 && res.statusCode < 400:
			log.Info("Smoke check passed: %s answered HTTP %d in %v",
				url, res.statusCode, res.duration.Round(time.Millisecond))

			return nil
		default:
			last = fmt.Errorf("%w %d", errShipHTTPStatus, res.statusCode)
		}

		if attempt < shipSmokeAttempts {
			log.Warn("Smoke check %d/%d for %s failed (%v), retrying...", attempt, shipSmokeAttempts, url, last)

			select {
			case <-ctx.Done():
				return fmt.Errorf("interrupted: %w", ctx.Err())
			case <-time.After(shipSmokeRetryDelay):
			}
		}
	}

	return last
}

// logRecap repeats the run's warnings at the end, so the ones that need
// action (a failed cache purge, an outdated compatibility_date) aren't lost
// in the log above.
func (r *shipRun) logRecap() {
	if len(r.rep.Warnings) == 0 {
		return
	}

	var recap strings.Builder

	fmt.Fprintf(&recap, "%d warning(s) in this run, repeated here so they don't get lost:", len(r.rep.Warnings))

	for _, warning := range r.rep.Warnings {
		recap.WriteString("\n  • " + shared.ClipRecapEntry(warning))
	}

	if !r.opts.verbose {
		recap.WriteString("\n  Run `nextdeploy ship -v` for the detail behind each one.")
	}

	r.log.Warn("%s", recap.String())
}
