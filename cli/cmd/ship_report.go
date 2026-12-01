package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/git"
	"github.com/aynaash/nextdeploy/shared/nextbuild"
	"github.com/aynaash/nextdeploy/shared/sensitive"
)

// shipReport is the single JSON object `nextdeploy ship --json` prints on
// stdout, on success and on every failure path.
type shipReport struct {
	Status string `json:"status"`          // "success" or "failed"
	Stage  string `json:"stage,omitempty"` // where it failed: config, build, deploy, connect, upload, activate, verify
	Error  string `json:"error,omitempty"`
	// Diagnostics are the build failures parsed from `next build` output
	// (file, line, kind, message, hint). Present when stage is "build".
	Diagnostics   []nextbuild.Diagnostic `json:"diagnostics,omitempty"`
	App           string                 `json:"app,omitempty"`
	Environment   string                 `json:"environment,omitempty"`
	Target        string                 `json:"target,omitempty"`   // "vps" or "serverless"
	Provider      string                 `json:"provider,omitempty"` // "cloudflare" or "aws"
	LiveURL       string                 `json:"live_url,omitempty"`
	PreviewURL    string                 `json:"preview_url,omitempty"` // Cloudflare workers.dev URL
	WorkerName    string                 `json:"worker_name,omitempty"`
	Server        string                 `json:"server,omitempty"`
	Build         string                 `json:"build,omitempty"` // "fresh" or "cached"
	Verified      bool                   `json:"verified"`        // the post-deploy smoke check ran and passed
	CanaryPercent int                    `json:"canary_percent,omitempty"`
	GitCommit     string                 `json:"git_commit,omitempty"`
	GitDirty      bool                   `json:"git_dirty"`
	DurationMS    int64                  `json:"duration_ms"`
	Version       string                 `json:"nextdeploy_version"`
}

var (
	shipJSON    bool
	shipRep     shipReport
	shipStart   time.Time
	shipJSONOut io.Writer = os.Stdout
	shipExit              = os.Exit // swapped in tests
)

// startShipReport resets the report and, in --json mode, points os.Stdout at
// stderr for the rest of the run. Build output, daemon streams and any stray
// fmt.Print then land on stderr, and stdout carries only the final report.
func startShipReport() {
	shipStart = time.Now()
	shipRep = shipReport{Status: "running", Version: shared.Version}
	if commit, err := git.GetCommitHash(); err == nil {
		shipRep.GitCommit = commit
	}
	shipRep.GitDirty = git.IsDirty()

	if shipJSON {
		shipJSONOut = os.Stdout
		os.Stdout = os.Stderr
	}
}

func emitShipReport() {
	if !shipJSON {
		return
	}
	shipRep.DurationMS = time.Since(shipStart).Milliseconds()
	data, err := json.MarshalIndent(shipRep, "", "  ")
	if err != nil {
		return
	}
	_, _ = fmt.Fprintln(shipJSONOut, string(data))
}

func finishShipReport() {
	shipRep.Status = "success"
	emitShipReport()
}

// shipFail logs the error, records the failed stage in the report, prints the
// report in --json mode, and exits 1.
func shipFail(log *shared.Logger, stage, format string, args ...interface{}) {
	log.Error(format, args...)
	shipRep.Status = "failed"
	shipRep.Stage = stage
	shipRep.Error = sensitive.Scrub(fmt.Sprintf(format, args...))
	emitShipReport()
	shipExit(1)
}

// recordBuildDiagnostics pulls parsed `next build` failures out of err (if
// any), adds them to the report, and prints a short summary so a person
// doesn't have to scroll the build log either. It returns the first one.
func recordBuildDiagnostics(log *shared.Logger, err error) *nextbuild.Diagnostic {
	var be *nextbuild.BuildError
	if !errors.As(err, &be) || len(be.Diagnostics) == 0 {
		return nil
	}
	// Build output can echo connection strings or tokens (e.g. a prerender
	// error from a failed DB connect); scrub before it reaches JSON or the trace.
	for i := range be.Diagnostics {
		be.Diagnostics[i].Message = sensitive.Scrub(be.Diagnostics[i].Message)
	}
	shipRep.Diagnostics = be.Diagnostics
	log.Error("next build failed with %d problem(s):", len(be.Diagnostics))
	for i := range be.Diagnostics {
		d := &be.Diagnostics[i]
		log.Error("  %s", d.String())
		if d.Hint != "" {
			log.Info("    fix: %s", d.Hint)
		}
	}
	return &be.Diagnostics[0]
}

// verifyLiveURL probes url until it answers 2xx/3xx. It retries for about 30
// seconds because Caddy may still be issuing the certificate on a first deploy.
func verifyLiveURL(ctx context.Context, log *shared.Logger, url string) error {
	const attempts = 6
	var last error
	for i := 1; i <= attempts; i++ {
		res := probeEndpoint(ctx, url)
		switch {
		case res.err != nil:
			last = res.err
		case res.statusCode >= 200 && res.statusCode < 400:
			log.Info("Smoke check passed: %s answered HTTP %d in %v", url, res.statusCode, res.duration.Round(time.Millisecond))
			return nil
		default:
			last = fmt.Errorf("HTTP %d", res.statusCode)
		}
		if i < attempts {
			log.Warn("Smoke check %d/%d for %s failed (%v), retrying...", i, attempts, url, last)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
			}
		}
	}
	return last
}
