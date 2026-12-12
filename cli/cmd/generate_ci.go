package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/cicd"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/spf13/cobra"
)

// ciCmdName is the command's name, shared by Use, the logger and the explain text.
const ciCmdName = "generate-ci"

// CI platforms the generator can emit a workflow for.
const (
	ciProviderGitHub = "github-actions"
	ciProviderGitLab = "gitlab-ci"
)

// ciTargetAuto picks the deploy target at runtime from nextdeploy.yml.
const ciTargetAuto = "auto"

// File modes for the generated workflow directory and files.
const (
	ciDirMode  = 0o750
	ciFileMode = 0o600
)

var errCIUnsupportedProvider = errors.New("unsupported CI provider")

// ciOptions holds the flag values of one `generate-ci` run.
type ciOptions struct {
	force    bool
	preview  bool
	output   string
	provider string
	target   string
	multi    bool
}

// ciTargetChoice is the deploy target the workflow is generated for.
// effective is what the renderer gets: a provider name, "vps" or "auto".
type ciTargetChoice struct {
	target    string
	provider  string
	effective string
}

// newGenerateCICmd returns a fresh `generate-ci` command with its own flag values.
func newGenerateCICmd() *cobra.Command {
	var opts ciOptions

	cmd := &cobra.Command{
		Use:     ciCmdName,
		Aliases: []string{"ci"},
		Short:   "Generate a GitHub Actions workflow for zero-touch deployment",
		Long: `Creates a .github/workflows/nextdeploy.yml file that automatically
builds your Next.js project and ships it using NextDeploy on every push to main.

The target comes from nextdeploy.yml (or --target). The workflow contains only
that target's deploy step and secrets, so a VPS-only repo gets no Cloudflare or
AWS steps. If you change targets later, re-run with --force.

Pass --multi-target (or --target auto) for a workflow that carries all three
deploys and picks one AT RUNTIME from nextdeploy.yml, so retargeting needs no
regeneration. The generated job relies on ` + "`nextdeploy ship`" + ` owning the
Next build, so the workflow itself doesn't call ` + "`next build`" + `.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runGenerateCI(&opts)
		},
	}

	cmd.Flags().BoolVar(&opts.force, "force", false, "Overwrite existing workflow files")
	cmd.Flags().BoolVar(&opts.preview, "preview", false,
		"Also emit per-PR preview workflows (preview.yml + preview-cleanup.yml, Cloudflare only)")
	cmd.Flags().StringVar(&opts.output, "output", "",
		"Target workflow file destination (default: .github/workflows/nextdeploy.yml)")
	cmd.Flags().StringVar(&opts.provider, "provider", ciProviderGitHub,
		"CI provider to target (github-actions, gitlab-ci)")
	cmd.Flags().StringVar(&opts.target, "target", "",
		"Target deployment type override (cloudflare, vps, aws, auto)")
	cmd.Flags().BoolVar(&opts.multi, "multi-target", false,
		"Emit all deploy targets and pick one at runtime from nextdeploy.yml (same as --target auto)")
	registerExplain(cmd, generateCIExplanation())

	return cmd
}

func runGenerateCI(opts *ciOptions) error {
	log := shared.PackageLogger(ciCmdName, " CI/CD")

	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load nextdeploy.yml: %v", err)
		log.Info("Run `nextdeploy init` first.")

		return exitWith(1)
	}

	normProvider, err := normalizeCIProvider(opts.provider)
	if err != nil {
		log.Error("%v", err)

		return exitWith(1)
	}

	choice, ok := ciChooseTarget(log, cfg, opts)
	if !ok {
		return exitWith(1)
	}

	log.Info("Resolved target=%s provider=%s deployment_type=%s ci_provider=%s",
		choice.target, choice.provider, choice.effective, normProvider)

	if cicd.SingleTarget(choice.effective) {
		log.Info("Writing a %s-only workflow (use --multi-target to detect the target at runtime instead)",
			choice.effective)
	}

	if !ciWriteMainWorkflow(log, opts, normProvider, choice.effective, len(cfg.Servers)) {
		return exitWith(1)
	}

	if opts.preview && !ciWritePreviewWorkflows(log, opts, normProvider) {
		return exitWith(1)
	}

	ciPrintNextSteps(log, choice, normProvider, opts)

	return nil
}

// ciChooseTarget resolves the deploy target from nextdeploy.yml, then applies
// --target and --multi-target. It logs the error and returns false on bad flags.
func ciChooseTarget(log *shared.Logger, cfg *config.NextDeployConfig, opts *ciOptions) (ciTargetChoice, bool) {
	target, providerName := resolveCITarget(cfg)

	choice := ciTargetChoice{target: target, provider: providerName, effective: target}
	if target == targetServerless && providerName != "" {
		choice.effective = providerName
	}

	if opts.target != "" {
		normTarget := strings.ToLower(strings.TrimSpace(opts.target))
		switch normTarget {
		case providerCloudflare, providerAWS, targetVPS, ciTargetAuto:
			choice = ciOverrideTarget(choice, normTarget)
		default:
			log.Error("Unsupported target %q. Supported: cloudflare, vps, aws, auto", opts.target)

			return choice, false
		}
	}

	if opts.multi {
		if opts.target != "" && !strings.EqualFold(strings.TrimSpace(opts.target), ciTargetAuto) {
			log.Error("--multi-target conflicts with --target %s", opts.target)

			return choice, false
		}

		choice.effective = ciTargetAuto
	}

	return choice, true
}

// ciOverrideTarget applies a validated --target value (cloudflare, aws, vps
// or auto). "auto" changes only the rendered workflow, not the secrets list.
func ciOverrideTarget(choice ciTargetChoice, normTarget string) ciTargetChoice {
	choice.effective = normTarget
	if normTarget == ciTargetAuto {
		return choice
	}

	if normTarget == targetVPS {
		choice.target = targetVPS
		choice.provider = ""
	} else {
		choice.target = targetServerless
		choice.provider = normTarget
	}

	return choice
}

// ciWriteMainWorkflow renders and writes the deploy workflow for a project
// with servers VPS servers. It logs the error and returns false on failure.
func ciWriteMainWorkflow(
	log *shared.Logger, opts *ciOptions, normProvider, effectiveTarget string, servers int,
) bool {
	var (
		workflow            string
		defaultWorkflowPath string
	)

	if normProvider == ciProviderGitLab {
		workflow = cicd.RenderGitLabCIWorkflowForServers(effectiveTarget, servers)
		defaultWorkflowPath = filepath.FromSlash(cicd.GitLabWorkflowPath)
	} else {
		workflow = cicd.RenderDeployWorkflowForServers(effectiveTarget, servers)
		defaultWorkflowPath = filepath.FromSlash(cicd.WorkflowPath)
	}

	if servers > 1 && (effectiveTarget == targetVPS || effectiveTarget == ciTargetAuto) {
		log.Info("nextdeploy.yml lists %d servers: the VPS step runs `%s`. "+
			"Re-run generate-ci --force if you change the server list.", servers, cicd.VPSShipCommand(servers))
	}

	workflowPath := defaultWorkflowPath
	if opts.output != "" {
		workflowPath = filepath.FromSlash(opts.output)
	}

	err := os.MkdirAll(filepath.Dir(workflowPath), ciDirMode)
	if err != nil {
		log.Error("Failed to create %s: %v", filepath.Dir(workflowPath), err)

		return false
	}

	if !opts.force && ciFileExists(workflowPath) {
		log.Error("Workflow already exists at %s — pass --force to overwrite", workflowPath)

		return false
	}

	err = os.WriteFile(workflowPath, []byte(workflow), ciFileMode)
	if err != nil {
		log.Error("Failed to write workflow: %v", err)

		return false
	}

	log.Success("Wrote %s", workflowPath)

	return true
}

// ciWritePreviewWorkflows writes the per-PR preview workflows (GitHub only).
// It logs the error and returns false on failure.
func ciWritePreviewWorkflows(log *shared.Logger, opts *ciOptions, normProvider string) bool {
	if normProvider == ciProviderGitLab {
		log.Warn("Per-PR preview workflows are currently available for GitHub Actions only")

		return true
	}

	previews := map[string]string{
		cicd.PreviewWorkflowPath:        cicd.RenderPreviewWorkflow(),
		cicd.PreviewCleanupWorkflowPath: cicd.RenderPreviewCleanupWorkflow(),
	}
	for rel, body := range previews {
		previewPath := filepath.FromSlash(rel)
		if !opts.force && ciFileExists(previewPath) {
			log.Error("Workflow already exists at %s — pass --force to overwrite", previewPath)

			return false
		}

		err := os.WriteFile(previewPath, []byte(body), ciFileMode)
		if err != nil {
			log.Error("Failed to write %s: %v", previewPath, err)

			return false
		}

		log.Success("Wrote %s", previewPath)
	}

	return true
}

// ciFileExists reports whether os.Stat succeeds for path.
func ciFileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// ciPrintNextSteps prints the secrets to configure and what happens next.
func ciPrintNextSteps(log *shared.Logger, choice ciTargetChoice, normProvider string, opts *ciOptions) {
	log.Info("")
	log.Info("Next steps:")

	if normProvider == ciProviderGitLab {
		log.Info("  1. Configure secrets in GitLab → Settings → CI/CD → Variables:")
	} else {
		log.Info("  1. Configure secrets in GitHub → Settings → Secrets and variables → Actions:")
	}

	log.Info("     🔐 Doppler-first (Recommended):")
	log.Info("        You ONLY need to configure ONE secret:")
	log.Info("        - DOPPLER_TOKEN (all deployment credentials and application secrets " +
		"are streamed directly from Doppler)")
	log.Info("     🔑 Normal way (When not using Doppler):")
	log.Info("        Configure individual provider secrets:")

	for _, secret := range secretsForTarget(choice.target, choice.provider) {
		log.Info("        - %s", secret)
	}

	if opts.preview && normProvider != ciProviderGitLab {
		log.Info("        - CLOUDFLARE_WORKERS_SUBDOMAIN (required for preview URLs if not stored in Doppler)")
	}

	log.Info("  2. Commit and push to `main` — the workflow runs automatically.")
	log.Info("")
	log.Info("Tip: re-deploys are cheap. NextDeploy short-circuits when nothing changed:")
	log.Info("  - R2/S3 assets are content-hash deduped (only changed files upload).")
	log.Info("  - Worker bundle has a deploy-hash tag — identical bundles skip re-upload.")
}

// normalizeCIProvider standardizes user-provided CI platform strings.
func normalizeCIProvider(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return ciProviderGitHub, nil
	}

	switch norm {
	case "github", ciProviderGitHub:
		return ciProviderGitHub, nil
	case "gitlab", ciProviderGitLab:
		return ciProviderGitLab, nil
	default:
		return "", fmt.Errorf("%w %q. Currently supported: github-actions, gitlab-ci", errCIUnsupportedProvider, raw)
	}
}

// resolveCITarget collapses cfg into the (target, provider) pair the
// generated workflow needs. Returns ("vps", "") for VPS, or
// ("serverless", "<provider>") for AWS/Cloudflare.
func resolveCITarget(cfg *config.NextDeployConfig) (target, provider string) {
	target = strings.ToLower(cfg.ResolveTargetType(""))
	if target == targetServerless && cfg.Serverless != nil {
		provider = strings.ToLower(cfg.Serverless.Provider)
	}

	return target, provider
}

// secretsForTarget lists the GitHub secrets the workflow expects for the
// chosen deploy target. Order matters — CI logs show this list verbatim.
//
// These are DEPLOY credentials only. App secrets (AUTH_SECRET, database URLs,
// …) belong in nextdeploy.yml so `secenv` folds them into the deploy; putting
// them in the workflow means they only exist in CI, not in local ships.
func secretsForTarget(target, provider string) []string {
	switch target {
	case targetServerless:
		switch provider {
		case providerCloudflare:
			return []string{
				"CLOUDFLARE_API_TOKEN  (required)",
				"CLOUDFLARE_ACCOUNT_ID (optional; auto-discovered when unset)",
				"NEXTDEPLOY_CF_STATE_KEY (optional; openssl rand -base64 32, same value across team/CI for shared resource state)",
				"R2_ACCESS_KEY_ID      (optional; API token can provide R2 access)",
				"R2_SECRET_ACCESS_KEY  (optional; API token can provide R2 access)",
			}
		case providerAWS:
			return []string{
				"AWS_ACCESS_KEY_ID     (required)",
				"AWS_SECRET_ACCESS_KEY (required)",
				"AWS_REGION            (optional — defaults to cfg.cloud_provider.region)",
			}
		default:
			return ciNoSecrets()
		}
	case targetVPS:
		return []string{
			"VPS_HOST              (optional — required when nextdeploy.yml uses host: ${VPS_HOST} or omits host)",
			"SSH_PRIVATE_KEY       (required — private key configured in nextdeploy.yml)",
			"SSH_KNOWN_HOSTS       (optional — pins server host key in CI to prevent MITM)",
			"SSH_KEY_PASSPHRASE    (optional — if private key is encrypted with a passphrase)",
			"NEXTDEPLOY_STRICT_HOST_KEY (optional — set to 1 to fail closed if host key is unpinned)",
		}
	default:
		return ciNoSecrets()
	}
}

// ciNoSecrets is the secrets list for a target that needs no deploy credentials.
func ciNoSecrets() []string {
	return []string{"(no deploy credentials required for this target)"}
}
