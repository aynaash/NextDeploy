// Package buildflow is the single entry point for "prepare a Next.js.
package buildflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aynaash/nextdeploy/internal/packaging"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/nextbuild"
	"github.com/aynaash/nextdeploy/shared/nextcore"
	"github.com/aynaash/nextdeploy/shared/utils"
)

// Opts configures a single Run invocation.
type Opts struct {
	ProjectDir string
	Cfg        *config.NextDeployConfig
	Force      bool
	Log        *shared.Logger
}

// Result is the artifact set produced by a Run.
type Result struct {
	Payload nextcore.NextCorePayload
	// "serverless" or "vps". Resolved from Cfg + payload.
	EffectiveTarget string
	StandaloneDir   string

	// ReleaseDir / TarballPath are populated only on the VPS path —
	// the artifact `nextdeploy ship` uploads to the remote daemon.
	ReleaseDir  string
	TarballPath string

	// Skipped is true when the incremental check matched and no rebuild
	// was attempted. `nextdeploy build` treats this as "exit success";
	// ship treats it as "use the existing artifacts".
	Skipped bool
}

// Run executes the unified build flow:
//
//  1. Incremental skip (unless Force): if the git commit AND the config
//     fingerprint are unchanged, skip `next build` — but still regenerate
//     metadata and repackage the VPS artifact, so what ships always matches
//     the current config.
//  2. Generate metadata (nextcore.GenerateMetadata) — reads next.config
//     and the routes/prerender manifests.
//  3. Validate output mode + features against the resolved target.
//  4. Decide whether `next build` needs to run, and with which flags
//     (Cloudflare requires --webpack; AWS / VPS take the user's default).
//  5. For VPS: copy public/ + static/ + metadata.json into the release
//     directory and create app.tar.gz.
//  6. Audit the standalone tree — informational warnings for size.
func Run(ctx context.Context, opts Opts) (*Result, error) {
	if opts.Cfg == nil {
		return nil, errors.New("buildflow: Cfg is required")
	}

	if opts.Log == nil {
		return nil, errors.New("buildflow: Log is required")
	}

	project := opts.ProjectDir
	if project == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("get working directory: %w", err)
		}

		project = cwd
		fmt.Printf("ProjectDir not set — using current working directory: %s\n", project)
	}

	// ── 1. Incremental skip ────────────────────────────────────────────.
	skipAllowed := !opts.Force
	if skipAllowed && requiresLegacyWebpackRebuild(opts.Cfg) && nextbuild.IsTurbopackOutput(".") {
		skipAllowed = false
	}

	if skipAllowed {
		err := nextcore.ValidateBuildState(opts.Cfg)
		if err == nil {
			opts.Log.Info("Compile inputs unchanged — reusing build, refreshing artifact metadata.")

			payload, mErr := nextcore.RefreshMetadata()
			if mErr != nil {
				return nil, fmt.Errorf("regenerate metadata after incremental skip: %w", mErr)
			}

			res := &Result{
				Payload:         payload,
				EffectiveTarget: opts.Cfg.ResolveTargetType(payload.Config.TargetType),
				StandaloneDir:   filepath.Join(payload.DistDir, "standalone"),
				Skipped:         true,
			}
			// Repackage even on skip. Skipping `next build` (expensive) is the
			// point; skipping the repackage (cheap — a copy and a tar) is what
			// shipped a tarball whose metadata.json predated the config edit.
			// Leaving TarballPath empty also made `ship` fall back to whatever
			// app.tar.gz happened to be on disk. The invariant: the artifact
			// uploaded is always a function of the CURRENT config plus code.
			if res.EffectiveTarget == "vps" {
				releaseDir, tarballPath, bErr := buildVPSArtifact(payload, opts.Log)
				if bErr != nil {
					return nil, fmt.Errorf("repackage on incremental skip: %w", bErr)
				}

				res.ReleaseDir = releaseDir
				res.TarballPath = tarballPath
			}

			return res, nil
		}
	}

	// ── 2. Metadata ────────────────────────────────────────────────────.
	payload, err := nextcore.GenerateMetadata()
	if err != nil {
		return nil, fmt.Errorf("generate metadata: %w", err)
	}

	target := opts.Cfg.ResolveTargetType(payload.Config.TargetType)
	opts.Log.Info("Build target: %s", target)

	// ── 3. Validate ────────────────────────────────────────────────────.
	vErr := validateForTarget(target, &payload, opts.Cfg, opts.Log)
	if vErr != nil {
		return nil, vErr
	}

	// ── 4. next build (if needed) ──────────────────────────────────────.
	rebuilt, err := ensureNextBuild(ctx, target, opts.Cfg, opts.Log)
	if err != nil {
		return nil, err
	}

	if rebuilt {
		// Manifests changed underneath us — refresh without re-running `next build`.
		payload, err = nextcore.RefreshMetadata()
		if err != nil {
			return nil, fmt.Errorf("regenerate metadata after build: %w", err)
		}
	}

	standaloneDir := filepath.Join(payload.DistDir, "standalone")
	result := &Result{
		Payload:         payload,
		EffectiveTarget: target,
		StandaloneDir:   standaloneDir,
	}

	// ── 5. VPS artifact ────────────────────────────────────────────────.
	if target == "vps" {
		releaseDir, tarballPath, err := buildVPSArtifact(payload, opts.Log)
		if err != nil {
			return nil, err
		}

		result.ReleaseDir = releaseDir
		result.TarballPath = tarballPath
	}

	// ── 6. Audit ───────────────────────────────────────────────────────.
	if payload.OutputMode == nextcore.OutputModeStandalone {
		if report, err := packaging.AuditStandaloneSize(standaloneDir); err == nil {
			opts.Log.Info("Bundle audit: %.2fMB total (node_modules: %.2fMB)", report.TotalMB, report.NodeModulesMB)

			if len(report.TopOffenders) > 0 {
				top := report.TopOffenders[0]
				opts.Log.Info("  Top offender: %s (%.2fMB)", top.Package, top.SizeMB)
			}
			// AWS Lambda's 250MB limit is the strictest of the three
			// targets; flag at 200MB / fail at 250MB regardless of
			// target so a CF-bound build can still flag a future AWS
			// switch as risky.
			if report.TotalMB > 250 {
				opts.Log.Warn("Bundle %.2fMB exceeds AWS Lambda's 250MB limit.", report.TotalMB)
			} else if report.TotalMB > 200 {
				opts.Log.Warn("Bundle %.2fMB approaching AWS Lambda's 250MB limit.", report.TotalMB)
			}
		}
	}

	return result, nil
}

// validateForTarget enforces output-mode / feature constraints that fail
// early in the build, not deep inside a packager. Errors are fatal;
// warnings let the deploy continue.
func validateForTarget(target string, payload *nextcore.NextCorePayload, cfg *config.NextDeployConfig, log *shared.Logger) error {
	if target == "serverless" && payload.OutputMode != nextcore.OutputModeStandalone {
		return errors.New("serverless deployments require 'output: \"standalone\"' in next.config — set it and rebuild")
	}

	if target == "vps" && payload.OutputMode == nextcore.OutputModeStandalone {
		log.Warn("Targeting 'vps' with 'output: standalone' — works, but the default mode is often preferred for VPS.")
	}

	if payload.DetectedFeatures != nil && payload.DetectedFeatures.HasServerActions && payload.OutputMode == nextcore.OutputModeExport {
		return errors.New("server actions detected with OutputMode=export — change Next.js config to a runtime-enabled mode")
	}

	if target == "serverless" && payload.DetectedFeatures != nil {
		if len(payload.RouteInfo.ISRRoutes) > 0 && !cfg.App.CDNEnabled {
			log.Warn("ISR routes detected but CDN is not enabled — revalidation may not work correctly.")
		}

		if payload.DetectedFeatures.HasStripe && os.Getenv("STRIPE_SECRET_KEY") == "" {
			log.Warn("Stripe detected but STRIPE_SECRET_KEY is not set in environment.")
		}
	}

	return nil
}

// ensureNextBuild decides whether `next build` needs to run for the
// resolved target and runs it if so. Returns (rebuilt, err): rebuilt is
// true when the build actually executed (so the caller knows to refresh
// any cached metadata).
//
// Decision matrix:
//
//	target=serverless, provider=cloudflare:
//	    no standalone           → run with --webpack
//	    standalone is Turbopack → re-run with --webpack (overwrite)
//	    standalone is Webpack   → no-op
//	target=serverless (AWS) / target=vps:
//	    no standalone → run vanilla `next build`
//	    standalone exists → no-op (trust the user)
//
// The Cloudflare branch runs the explicit Webpack path because the
// adapter scans .next/server/app/*.js and dynamic-imports each compiled
// page from a dispatch table — Turbopack's runtime-resolved chunks crash
// once esbuild bundles them. AWS and VPS ship the full standalone
// server.js so either bundler works there.
func ensureNextBuild(ctx context.Context, target string, cfg *config.NextDeployConfig, log *shared.Logger) (bool, error) {
	standalone := ".next/standalone"
	info, err := os.Stat(standalone)
	hasBuild := err == nil && info.IsDir()

	if target == "serverless" && cfg.Serverless != nil && cfg.Serverless.Provider == "cloudflare" {
		if requiresLegacyWebpackRebuild(cfg) {
			if hasBuild && !nextbuild.IsTurbopackOutput(".") {
				log.Info("Existing Webpack standalone detected — skipping rebuild.")

				return false, nil
			}

			if !hasBuild {
				log.Info("No standalone build found — running `next build --webpack` (legacy engine).")
			} else {
				log.Warn("Turbopack standalone detected — legacy Cloudflare engine requires Webpack output.")
				log.Info("Re-running `next build --webpack` (this overwrites .next/).")
			}

			err := nextbuild.Run(ctx, nextbuild.Opts{
				ProjectDir: ".",
				Target:     nextbuild.TargetCloudflareWorker,
				Log:        log,
			})
			if err != nil {
				return false, err
			}

			return true, nil
		}

		if hasBuild {
			if nextbuild.IsTurbopackOutput(".") {
				log.Info("Existing Turbopack standalone detected — using NextServer Worker engine.")
			} else {
				log.Info("Existing Webpack standalone detected — skipping rebuild.")
			}

			return false, nil
		}

		log.Info("No standalone build found — running `next build`.")

		err := nextbuild.Run(ctx, nextbuild.Opts{
			ProjectDir: ".",
			Target:     nextbuild.TargetGeneric,
			Log:        log,
		})
		if err != nil {
			return false, err
		}

		return true, nil
	}

	if hasBuild {
		log.Info("Existing standalone build detected — skipping rebuild.")

		return false, nil
	}

	log.Info("No standalone build found — running `next build`.")

	if err := nextbuild.Run(ctx, nextbuild.Opts{
		ProjectDir: ".",
		Target:     nextbuildTargetFor(target),
		Log:        log,
	}); err != nil {
		return false, err
	}

	return true, nil
}

func requiresLegacyWebpackRebuild(cfg *config.NextDeployConfig) bool {
	if cfg == nil || cfg.Serverless == nil || cfg.Serverless.Provider != "cloudflare" {
		return false
	}

	return cfg.Serverless.Cloudflare.ResolveEngine() == "legacy"
}

func nextbuildTargetFor(target string) nextbuild.Target {
	switch target {
	case "vps":
		return nextbuild.TargetVPS
	case "serverless":
		return nextbuild.TargetAWSLambda
	default:
		return nextbuild.TargetGeneric
	}
}

// buildVPSArtifact stages public/ + static/ + metadata.json into the
// release directory and tars it into app.tar.gz. Mirrors what the old
// `nextdeploy build` did for the VPS path.
func buildVPSArtifact(payload nextcore.NextCorePayload, log *shared.Logger) (releaseDir, tarballPath string, err error) {
	rd := ""

	switch payload.OutputMode {
	case nextcore.OutputModeStandalone:
		rd = filepath.Join(payload.DistDir, "standalone")
		// public/ is optional in Next.js.
		if _, statErr := os.Stat("public"); statErr == nil {
			log.Info("Copying public/ → %s/public/", rd)

			err := utils.CopyDir("public", filepath.Join(rd, "public"))
			if err != nil {
				return "", "", fmt.Errorf("copy public/: %w", err)
			}
		}

		log.Info("Copying %s/static/ → %s/%s/static/", payload.DistDir, rd, payload.DistDir)

		err := utils.CopyDir(filepath.Join(payload.DistDir, "static"), filepath.Join(rd, payload.DistDir, "static"))
		if err != nil {
			return "", "", fmt.Errorf("copy %s/static/: %w", payload.DistDir, err)
		}

		err = utils.CopyFile(".nextdeploy/metadata.json", filepath.Join(rd, "metadata.json"))
		if err != nil {
			return "", "", fmt.Errorf("copy metadata.json: %w", err)
		}
	case nextcore.OutputModeExport:
		rd = payload.ExportDir
		err := utils.CopyFile(".nextdeploy/metadata.json", filepath.Join(rd, "metadata.json"))
		if err != nil {
			return "", "", fmt.Errorf("copy metadata.json: %w", err)
		}
	default:
		rd = "."

		err := utils.CopyFile(".nextdeploy/metadata.json", "metadata.json")
		if err != nil {
			return "", "", fmt.Errorf("copy metadata.json: %w", err)
		}
	}

	log.Info("Release directory: %s", rd)

	tarball := "app.tar.gz"
	log.Info("Creating tarball: %s", tarball)

	if err := utils.CreateTarball(rd, tarball, "vps", &payload, log); err != nil {
		return "", "", fmt.Errorf("create tarball: %w", err)
	}

	return rd, tarball, nil
}
