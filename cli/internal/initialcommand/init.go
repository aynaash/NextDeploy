// Package initialcommand processes the configuration variables needed to set up the project.
package initialcommand

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/v2/cli/internal/infrasniff"
	"github.com/aynaash/nextdeploy/v2/cli/internal/scaffold"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"

	"github.com/spf13/cobra"
)

// Deployment targets accepted by --target / --platform and returned by the
// target pickers.
const (
	targetVPS        = "vps"
	targetServerless = "serverless"
	targetCloudflare = "cloudflare"
	targetAWS        = "aws"
)

// Values accepted by --mode and --db.
const (
	modeScaffold = "scaffold"
	modeSniff    = "sniff"
	modeExisting = "existing"

	dbD1   = "d1"
	dbBYO  = "byo"
	dbNone = "none"
)

// Files written by init, relative to the project directory.
const (
	packageJSONFile         = "package.json"
	configFileName          = "nextdeploy.yml"
	suggestedConfigFileName = "nextdeploy.suggested.yml"

	// configFileMode keeps generated configs private to the owner: they can end
	// up holding account IDs and binding names.
	configFileMode os.FileMode = 0o600

	defaultAppName = "my-app"
)

// Interactive prompt labels. The pickers match on substrings of these, so keep
// "Scaffold", "None" and "Bring my own" in the respective labels.
const (
	labelScaffoldInfra = "Scaffold deployment infra (nextdeploy.yml + middleware/proxy + bindings + CI)"
	labelUseExisting   = "Use my existing app in this directory"

	labelDBNone = "None (no database)"
	labelDBD1   = "Cloudflare D1 (native SQLite)"
	labelDBBYO  = "Bring my own Postgres/MySQL (via Hyperdrive)"
)

// Step shown at the end of a scaffold run; the apply text depends on the DB.
const (
	stepNpmInstall = "npm install"
	stepNpmDev     = "npm run dev       (run locally at http://localhost:3000)"
	stepApplyD1    = "nextdeploy apply  (provision D1/KV from nextdeploy.yml)"
)

var (
	errNeedsNextProject      = errors.New("requires an existing Next.js project in this directory")
	errModeDBNeedTarget      = errors.New("--mode and --db require --target=cloudflare")
	errModeDBOnlyCloudflare  = errors.New("--mode and --db are only valid with --target=cloudflare")
	errInvalidMode           = errors.New("must be one of: scaffold, sniff")
	errInvalidDB             = errors.New("must be one of: d1, byo, none")
	errInvalidTarget         = errors.New("must be one of: vps, aws, cloudflare")
	errUnsupportedPlatform   = errors.New("unsupported platform")
	errSidecarSettingMissing = errors.New("could not find the Go sidecar setting in the VPS configuration template")
	errDBNeedsScaffold       = errors.New("--db is only valid with --mode=scaffold")
)

// initRunner carries what every init step needs: where to log and how to ask
// the user. Tests swap the prompter for a scripted fake.
type initRunner struct {
	log    *shared.Logger
	prompt prompter
}

// RunInitCommand analyses the current working directory and initializes a
// NextDeploy configuration or scaffolds a new fullstack Next.js project.
func RunInitCommand(cmd *cobra.Command, _ []string) error {
	runner := initRunner{
		log:    shared.PackageLogger("Initialization", "Initialization"),
		prompt: surveyPrompter{opts: nil},
	}

	return runner.run(cmd)
}

func (r initRunner) run(cmd *cobra.Command) error {
	r.log.Info("NextDeploy Initialization")
	r.log.Info("----------------------------------------")
	r.log.Info("Analyzing project directory...")

	flags, err := parseInitFlags(cmd)
	if err != nil {
		return err
	}

	cwd := currentDir()
	appName := detectAppName(cwd)

	nextVersion := r.detectNextVersion()
	if nextVersion == "" {
		return r.initWithoutNextProject(cwd, appName, flags)
	}

	return r.initExistingProject(cwd, appName, nextVersion, flags)
}

// initWithoutNextProject handles a directory with no Next.js package.json:
// adopt a bare Wrangler project, or scaffold a brand new app.
func (r initRunner) initWithoutNextProject(cwd, appName string, flags initFlags) error {
	if hasWranglerConfig(cwd) {
		r.log.Info("Cloudflare Wrangler configuration detected.")

		return r.runSniffExisting(appName)
	}

	if flags.mode != "" && normalizeFlag(flags.mode) != modeScaffold {
		return fmt.Errorf("--mode=%s %w", flags.mode, errNeedsNextProject)
	}

	r.log.Warn("No Next.js project detected in current directory.")
	r.log.Info("NextDeploy will generate a complete fullstack Next.js 15 starter for you.\n")

	return r.runNewProjectInit(appName, flags.target, flags.db)
}

// initExistingProject writes a config for the Next.js app already in cwd.
func (r initRunner) initExistingProject(cwd, appName, nextVersion string, flags initFlags) error {
	r.log.Info("Next.js %s detected", nextVersion)
	r.logPackageManager(cwd)
	r.log.Info("\nNextDeploy understands your application.\n")

	targetType, err := r.selectExistingProjectTarget(flags.target)
	if err != nil {
		return err
	}

	// Cloudflare has two paths: scaffold a fresh fullstack app, or sniff the
	// existing app in this directory and prefill its bindings.
	if targetType == targetCloudflare {
		return r.runCloudflareInit(appName, flags.mode, flags.db, nextVersion)
	}

	opts := templateOptions{targetType: targetType, appName: appName, goSidecar: false}

	// Only ask about the sidecar when the user is driving init interactively.
	if targetType == targetVPS && flags.target == "" {
		opts.goSidecar, err = r.prompt.Confirm(
			"Enable the Go sidecar for eligible prerendered pages and image requests?", false)
		if err != nil {
			return fmt.Errorf("confirm Go sidecar: %w", err)
		}
	}

	return r.writeTemplateConfig(opts)
}

// detectNextVersion looks for a Next.js dependency in ./package.json, then in
// the usual monorepo app folders.
func (r initRunner) detectNextVersion() string {
	if version := readNextVersion(packageJSONFile); version != "" {
		return version
	}

	for _, sub := range []string{"apps/web", "web", "frontend", "packages/web"} {
		if version := readNextVersion(filepath.Join(sub, packageJSONFile)); version != "" {
			r.log.Info("Next.js %s detected in %s", version, sub)

			return version
		}
	}

	return ""
}

// readNextVersion returns the "next" dependency version from a package.json, or
// "" when the file is missing, unreadable, or does not depend on Next.js.
// A missing package.json is the normal "new project" case, not an error.
func readNextVersion(path string) string {
	version, err := nextcore.GetNextJsVersion(path)
	if err != nil {
		return ""
	}

	return version
}

func (r initRunner) logPackageManager(cwd string) {
	pkgManager, err := nextcore.DetectPackageManager(cwd)
	if err != nil || pkgManager == nextcore.Unknown {
		return
	}

	r.log.Info("Package manager: %s\n", pkgManager.String())
}

// currentDir returns the working directory, or "" if it cannot be determined
// (detectAppName then falls back to a default name).
func currentDir() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}

	return cwd
}

type initFlags struct {
	target string
	mode   string
	db     string
}

func parseInitFlags(cmd *cobra.Command) (initFlags, error) {
	flags, err := readInitFlags(cmd)
	if err != nil {
		return initFlags{}, err
	}

	err = validateInitFlags(flags)
	if err != nil {
		return initFlags{}, err
	}

	return flags, nil
}

func readInitFlags(cmd *cobra.Command) (initFlags, error) {
	target, err := cmd.Flags().GetString("target")
	if err != nil {
		return initFlags{}, fmt.Errorf("read --target: %w", err)
	}

	if target == "" {
		target = platformFlag(cmd)
	}

	mode, err := cmd.Flags().GetString("mode")
	if err != nil {
		return initFlags{}, fmt.Errorf("read --mode: %w", err)
	}

	db, err := cmd.Flags().GetString("db")
	if err != nil {
		return initFlags{}, fmt.Errorf("read --db: %w", err)
	}

	return initFlags{target: target, mode: mode, db: db}, nil
}

// platformFlag reads --platform, the older alias of --target. It is optional:
// a command without the flag simply has no platform.
func platformFlag(cmd *cobra.Command) string {
	platform, err := cmd.Flags().GetString("platform")
	if err != nil {
		return ""
	}

	return platform
}

func validateInitFlags(flags initFlags) error {
	if flags.mode != "" || flags.db != "" {
		if flags.target == "" {
			return errModeDBNeedTarget
		}

		if normalizeInitTarget(flags.target) != targetCloudflare {
			return errModeDBOnlyCloudflare
		}
	}

	if flags.mode != "" {
		_, err := cloudflareModeFromFlag(flags.mode)
		if err != nil {
			return fmt.Errorf("--mode %w (got %q)", err, flags.mode)
		}
	}

	if flags.db != "" {
		_, err := dbVariantFromFlag(flags.db)
		if err != nil {
			return fmt.Errorf("--db %w (got %q)", err, flags.db)
		}
	}

	return nil
}

// normalizeFlag makes flag values case- and whitespace-insensitive.
func normalizeFlag(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// cloudflareModeFromFlag maps a --mode value to modeScaffold or modeSniff
// ("existing" is an alias of "sniff").
func cloudflareModeFromFlag(flagMode string) (string, error) {
	switch normalizeFlag(flagMode) {
	case modeScaffold:
		return modeScaffold, nil
	case modeSniff, modeExisting:
		return modeSniff, nil
	default:
		return "", errInvalidMode
	}
}

// dbVariantFromFlag maps a --db value to the scaffold database variant.
func dbVariantFromFlag(flagDB string) (scaffold.DBVariant, error) {
	switch normalizeFlag(flagDB) {
	case dbD1:
		return scaffold.DBD1, nil
	case dbBYO:
		return scaffold.DBBYO, nil
	case dbNone:
		return scaffold.DBNone, nil
	default:
		return "", errInvalidDB
	}
}

// dbVariantFromChoice maps an interactive database answer to its variant; D1
// is the default.
func dbVariantFromChoice(choice string) scaffold.DBVariant {
	switch {
	case strings.Contains(choice, "None"):
		return scaffold.DBNone
	case strings.Contains(choice, "Bring my own"):
		return scaffold.DBBYO
	default:
		return scaffold.DBD1
	}
}

func detectAppName(cwd string) string {
	if name := packageJSONName(packageJSONFile); name != "" {
		return config.SlugifyAppName(name)
	}

	if cwd != "" {
		base := filepath.Base(cwd)
		if base != "" && base != "." && base != "/" {
			return config.SlugifyAppName(base)
		}
	}

	return defaultAppName
}

// packageJSONName returns the "name" field of a package.json, or "" when the
// file is missing or not valid JSON (the caller falls back to the directory).
func packageJSONName(path string) string {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return ""
	}

	var pkg struct {
		Name string `json:"name"`
	}

	if json.Unmarshal(data, &pkg) != nil {
		return ""
	}

	return pkg.Name
}

func hasWranglerConfig(dir string) bool {
	checkDirs := []string{
		dir,
		filepath.Join(dir, "apps", "web"),
		filepath.Join(dir, "web"),
		filepath.Join(dir, "frontend"),
	}

	for _, candidate := range checkDirs {
		for _, name := range []string{"wrangler.jsonc", "wrangler.json", "wrangler.toml"} {
			if isRegularFile(filepath.Join(candidate, name)) {
				return true
			}
		}
	}

	return false
}

// isRegularFile reports whether path exists and is not a directory.
func isRegularFile(path string) bool {
	info, err := os.Stat(path)

	return err == nil && !info.IsDir()
}

func (r initRunner) selectExistingProjectTarget(flagTarget string) (string, error) {
	if flagTarget != "" {
		targetType := normalizeInitTarget(flagTarget)
		if targetType == "" {
			return "", fmt.Errorf("--target %w (got %q)", errInvalidTarget, flagTarget)
		}

		r.log.Info("Target: %s (from --target flag)", targetType)

		return targetType, nil
	}

	if hasWranglerConfig(".") {
		r.log.Info("Target: cloudflare (automatically detected from wrangler config)")

		return targetCloudflare, nil
	}

	targetChoice, err := r.prompt.Select("Where would you like to deploy your Next.js application?", []string{
		"VPS (Virtual Private Server - SSH)",
		"Serverless (AWS CloudFront & Lambda)",
		"Serverless (Cloudflare Workers + R2)",
	})
	if err != nil {
		return "", fmt.Errorf("choose deploy target: %w", err)
	}

	switch {
	case strings.Contains(targetChoice, "Cloudflare"):
		return targetCloudflare, nil
	case strings.Contains(targetChoice, "Serverless"):
		return targetServerless, nil
	default:
		return targetVPS, nil
	}
}

// templateOptions selects the sample nextdeploy.yml to write for an existing app.
type templateOptions struct {
	targetType string
	appName    string
	goSidecar  bool
}

// renderTemplateConfig returns the sample config for opts. It uses the raw
// template to preserve comments. The domain is configured in the generated
// nextdeploy.yml (bare hostname or a provider/DNS block), not via a prompt —
// see the `domain:` field and its comment in the template.
func renderTemplateConfig(opts templateOptions) (string, error) {
	configContent := config.GetSampleConfigTemplate(opts.targetType)
	configContent = strings.ReplaceAll(configContent, "name: example-app", "name: "+opts.appName)

	if !opts.goSidecar {
		return configContent, nil
	}

	return setGoSidecarEnabled(configContent)
}

func (r initRunner) writeTemplateConfig(opts templateOptions) error {
	configContent, err := renderTemplateConfig(opts)
	if err != nil {
		return err
	}

	// An existing nextdeploy.yml is the user's tuned config: never replace
	// it with the sample. The sniff path and scaffold keep it too.
	target := configFileName

	_, statErr := os.Stat(configFileName)
	if statErr == nil {
		target = suggestedConfigFileName
		r.log.Warn("nextdeploy.yml already exists — writing the generated config to %s instead.", target)
	}

	err = os.WriteFile(target, []byte(configContent), configFileMode)
	if err != nil {
		return fmt.Errorf("failed to save configuration: %w", err)
	}

	r.log.Info("\n🎉 Setup complete! Next steps:")
	r.log.Info("- Review your nextdeploy.yml configuration")
	r.log.Info("- Run 'nextdeploy prepare' to prepare a target server")

	return nil
}

func (r initRunner) runNewProjectInit(appName, flagTarget, flagDB string) error {
	targetType, err := r.selectNewProjectTarget(flagTarget)
	if err != nil {
		return err
	}

	switch targetType {
	case targetCloudflare:
		return r.runScaffold(cloudflareScaffold{appName: appName, flagDB: flagDB, infraOnly: false, nextVersion: ""})
	case targetVPS:
		enableGoSidecar, confirmErr := r.newVPSGoSidecar(flagTarget)
		if confirmErr != nil {
			return confirmErr
		}

		return r.scaffoldNewVPS(appName, enableGoSidecar)
	case targetServerless, targetAWS:
		return r.scaffoldNewAWS(appName)
	default:
		return fmt.Errorf("%w %q", errUnsupportedPlatform, targetType)
	}
}

// newVPSGoSidecar decides whether a new VPS project gets the Go sidecar: on by
// default, and asked about only when the platform was picked interactively.
func (r initRunner) newVPSGoSidecar(flagTarget string) (bool, error) {
	if flagTarget != "" {
		return true, nil
	}

	enable, err := r.prompt.Confirm("Enable the Go sidecar for sub-millisecond static page and asset caching?", true)
	if err != nil {
		return false, fmt.Errorf("confirm Go sidecar: %w", err)
	}

	return enable, nil
}

func (r initRunner) selectNewProjectTarget(flagTarget string) (string, error) {
	if flagTarget != "" {
		targetType := normalizeInitTarget(flagTarget)
		if targetType == "" {
			return "", fmt.Errorf("--target/--platform %w (got %q)", errInvalidTarget, flagTarget)
		}

		r.log.Info("Platform: %s (from flag)", targetType)

		return targetType, nil
	}

	targetChoice, err := r.prompt.Select("Which platform would you like to build for?", []string{
		"Cloudflare Workers (Edge Serverless + D1 SQLite / Hyperdrive + R2)",
		"VPS / Self-Hosted (Fullstack Node.js + Go Sidecar + Caddy)",
		"AWS Serverless (Lambda + CloudFront + S3)",
	})
	if err != nil {
		return "", fmt.Errorf("choose platform: %w", err)
	}

	switch {
	case strings.Contains(targetChoice, "Cloudflare"):
		return targetCloudflare, nil
	case strings.Contains(targetChoice, "VPS"):
		return targetVPS, nil
	default:
		return targetServerless, nil
	}
}

func (r initRunner) scaffoldNewVPS(appName string, enableGoSidecar bool) error {
	written, skipped, err := scaffold.Scaffold(&scaffold.Options{
		AppName:         appName,
		Platform:        scaffold.PlatformVPS,
		DBVariant:       "",
		EnableGoSidecar: enableGoSidecar,
		Dir:             ".",
		InfraOnly:       false,
		NextVersion:     "",
	})
	if err != nil {
		return fmt.Errorf("scaffold VPS project: %w", err)
	}

	r.log.Info("\n🎉 Scaffolded fullstack Next.js project for VPS (conventions by aynaash/Hersi).")
	r.log.Info("  Wrote %d files.", len(written))
	r.logSkipped(skipped)
	r.log.Info("\nNext steps:")
	r.logLines(numberSteps([]string{
		stepNpmInstall,
		stepNpmDev,
		"nextdeploy prepare (configure your VPS target server)",
		"nextdeploy ship   (build and deploy)",
	}))

	return nil
}

func (r initRunner) scaffoldNewAWS(appName string) error {
	written, skipped, err := scaffold.Scaffold(&scaffold.Options{
		AppName:         appName,
		Platform:        scaffold.PlatformAWS,
		DBVariant:       "",
		EnableGoSidecar: false,
		Dir:             ".",
		InfraOnly:       false,
		NextVersion:     "",
	})
	if err != nil {
		return fmt.Errorf("scaffold AWS project: %w", err)
	}

	r.log.Info("\n🎉 Scaffolded fullstack Next.js project for AWS Serverless (conventions by aynaash/Hersi).")
	r.log.Info("  Wrote %d files.", len(written))
	r.logSkipped(skipped)
	r.log.Info("\nNext steps:")
	r.logLines(numberSteps([]string{
		stepNpmInstall,
		stepNpmDev,
		"nextdeploy plan   (dry-run preview)",
		"nextdeploy ship   (deploy to AWS Lambda & CloudFront)",
	}))

	return nil
}

func (r initRunner) logSkipped(skipped []string) {
	for _, path := range skipped {
		r.log.Warn("  Kept existing file (not overwritten): %s", path)
	}
}

func (r initRunner) logLines(lines []string) {
	for _, line := range lines {
		r.log.Info("%s", line)
	}
}

// numberSteps renders steps as the indented "  1. step" list init prints.
func numberSteps(steps []string) []string {
	out := make([]string, len(steps))
	for idx, step := range steps {
		out[idx] = fmt.Sprintf("  %d. %s", idx+1, step)
	}

	return out
}

func normalizeInitTarget(target string) string {
	switch normalizeFlag(target) {
	case targetVPS:
		return targetVPS
	case targetAWS, targetServerless:
		return targetServerless
	case targetCloudflare:
		return targetCloudflare
	default:
		return ""
	}
}

func setGoSidecarEnabled(configContent string) (string, error) {
	const disabled = "enabled: false # Opt in after reviewing the sidecar's supported request paths"
	if strings.Count(configContent, disabled) != 1 {
		return "", errSidecarSettingMissing
	}

	return strings.Replace(configContent, disabled, strings.Replace(disabled, "false", "true", 1), 1), nil
}

// runCloudflareInit drives the Cloudflare-specific init: scaffold a new
// opinionated fullstack template, or use the current directory's app (sniffing
// its infra to prefill nextdeploy.yml). When flagMode/flagDB are non-empty the
// interactive prompts are bypassed (non-interactive / CI use).
func (r initRunner) runCloudflareInit(appName, flagMode, flagDB, nextVersion string) error {
	mode, err := r.resolveCloudflareMode(flagMode)
	if err != nil {
		return err
	}

	if mode == modeScaffold {
		return r.runScaffold(cloudflareScaffold{
			appName:     appName,
			flagDB:      flagDB,
			infraOnly:   true,
			nextVersion: nextVersion,
		})
	}

	if flagDB != "" {
		return errDBNeedsScaffold
	}

	return r.runSniffExisting(appName)
}

// resolveCloudflareMode picks scaffold or sniff from --mode, an existing
// Wrangler config, or a prompt, in that order.
func (r initRunner) resolveCloudflareMode(flagMode string) (string, error) {
	switch {
	case flagMode != "":
		normalized := normalizeFlag(flagMode)

		mode, err := cloudflareModeFromFlag(normalized)
		if err != nil {
			return "", fmt.Errorf("--mode %w (got %q)", err, normalized)
		}

		r.log.Info("Mode: %s (from --mode flag)", normalized)

		return mode, nil
	case hasWranglerConfig("."):
		r.log.Info("Mode: sniff (automatically adopting declared infrastructure from wrangler config)")

		return modeSniff, nil
	default:
		choice, err := r.prompt.Select("Cloudflare deployment — how do you want to start?", []string{
			labelScaffoldInfra,
			labelUseExisting,
		})
		if err != nil {
			return "", fmt.Errorf("choose Cloudflare mode: %w", err)
		}

		if strings.Contains(choice, "Scaffold") {
			return modeScaffold, nil
		}

		return modeSniff, nil
	}
}

// cloudflareScaffold describes one Cloudflare scaffold run: the fullstack
// starter (infraOnly=false) or deployment infra only (infraOnly=true, for an
// existing Next.js app). A non-empty flagDB bypasses the database prompt.
type cloudflareScaffold struct {
	appName     string
	flagDB      string
	nextVersion string
	infraOnly   bool
}

// banner is the success line printed after the scaffold is written.
func (s cloudflareScaffold) banner() string {
	if s.infraOnly {
		return "\n🎉 Scaffolded Cloudflare deployment infra (nextdeploy.yml + middleware/proxy + lib/env.ts + CI)."
	}

	return "\n🎉 Scaffolded Cloudflare fullstack Next.js project (conventions by aynaash/Hersi)."
}

// nextSteps returns the numbered follow-up commands for this scaffold.
func (s cloudflareScaffold) nextSteps(variant scaffold.DBVariant) []string {
	var steps []string

	if !s.infraOnly {
		steps = append(steps, stepNpmInstall, stepNpmDev)
	}

	steps = append(steps, `nextdeploy secrets set AUTH_SECRET "$(openssl rand -hex 32)"`)

	if variant == scaffold.DBBYO {
		steps = append(steps,
			`nextdeploy secrets set DATABASE_URL "postgres://user:pass@host:5432/db"  (or export DATABASE_URL)`)
	}

	steps = append(steps,
		"nextdeploy plan   (dry-run preview of Cloudflare resources)",
		applyStep(variant),
		"nextdeploy ship",
	)

	return numberSteps(steps)
}

// applyStep describes what `nextdeploy apply` provisions for a DB variant.
func applyStep(variant scaffold.DBVariant) string {
	steps := map[scaffold.DBVariant]string{
		scaffold.DBNone: "nextdeploy apply  (provision KV from nextdeploy.yml)",
		scaffold.DBBYO:  "nextdeploy apply  (provision Hyperdrive/KV from nextdeploy.yml)",
		scaffold.DBD1:   stepApplyD1,
	}

	if step, ok := steps[variant]; ok {
		return step
	}

	return stepApplyD1
}

// runScaffold writes the Cloudflare scaffold described by plan into cwd.
func (r initRunner) runScaffold(plan cloudflareScaffold) error {
	variant, err := r.resolveDBVariant(plan.flagDB)
	if err != nil {
		return err
	}

	written, skipped, err := scaffold.Scaffold(&scaffold.Options{
		AppName:         plan.appName,
		Platform:        scaffold.PlatformCloudflare,
		DBVariant:       variant,
		EnableGoSidecar: false,
		Dir:             ".",
		InfraOnly:       plan.infraOnly,
		NextVersion:     plan.nextVersion,
	})
	if err != nil {
		return fmt.Errorf("scaffold: %w", err)
	}

	r.log.Info("%s", plan.banner())
	r.log.Info("  Wrote %d files (db=%s).", len(written), variant)
	r.logSkipped(skipped)
	r.log.Info("\nNext steps:")
	r.logLines(plan.nextSteps(variant))

	return nil
}

// resolveDBVariant picks the database from --db or, when unset, a prompt.
func (r initRunner) resolveDBVariant(flagDB string) (scaffold.DBVariant, error) {
	if flagDB != "" {
		normalized := normalizeFlag(flagDB)

		variant, err := dbVariantFromFlag(normalized)
		if err != nil {
			return "", fmt.Errorf("--db %w (got %q)", err, normalized)
		}

		r.log.Info("Database: %s (from --db flag)", normalized)

		return variant, nil
	}

	choice, err := r.prompt.Select("Which database?", []string{labelDBNone, labelDBD1, labelDBBYO})
	if err != nil {
		return "", fmt.Errorf("choose database: %w", err)
	}

	return dbVariantFromChoice(choice), nil
}

// runSniffExisting scans the cwd app and prefills nextdeploy.yml.
func (r initRunner) runSniffExisting(appName string) error {
	res, err := infrasniff.Sniff(".")
	if err != nil {
		return fmt.Errorf("sniff infra: %w", err)
	}

	r.log.Info("\n🔎 %s", res.Summary())

	// Domain is configured in the generated nextdeploy.yml (see the commented
	// `domain:` block under `app:`), not prompted on the CLI.
	err = r.writeSniffedConfig(res.RenderNextDeployYAML(appName))
	if err != nil {
		return err
	}

	if secrets := res.SecretsChecklist(); len(secrets) > 0 {
		r.log.Info("\nSet these server secrets before shipping:")

		for _, secret := range secrets {
			r.log.Info("  nextdeploy secrets set %s <value>", secret)
		}
	}

	r.log.Info("\n🎉 Setup complete! Review nextdeploy.yml, then run 'nextdeploy ship'.")

	return nil
}

// writeSniffedConfig writes the sniffed config to nextdeploy.yml, or, when one
// already exists, to nextdeploy.suggested.yml so hand-tuned bindings survive.
func (r initRunner) writeSniffedConfig(configContent string) error {
	_, statErr := os.Stat(configFileName)
	if statErr != nil {
		err := os.WriteFile(configFileName, []byte(configContent), configFileMode)
		if err != nil {
			return fmt.Errorf("failed to save configuration: %w", err)
		}

		return nil
	}

	r.addDomainStubToExisting()
	r.log.Warn("nextdeploy.yml already exists — writing the full suggestion to nextdeploy.suggested.yml.")

	err := os.WriteFile(suggestedConfigFileName, []byte(configContent), configFileMode)
	if err != nil {
		return fmt.Errorf("failed to save suggestion: %w", err)
	}

	return nil
}

// addDomainStubToExisting adds the domain block to an existing nextdeploy.yml
// that has none — that's the field the CF deploy reads to attach a custom
// domain. Failure is only a warning: the suggestion file is still written.
func (r initRunner) addDomainStubToExisting() {
	added, err := addDomainStubToFile(configFileName)
	if err != nil {
		r.log.Warn("Could not add a domain block to nextdeploy.yml: %v", err)

		return
	}

	if added {
		r.log.Info("Added app.domain to nextdeploy.yml — set a value to attach a custom domain on ship.")
	}
}

// domainStub is the single active `domain:` line inserted under `app:`. Active
// (not commented) and valid as-is (empty domain), so the user just fills in the
// value — no uncommenting, no indentation or duplicate-key mistakes. For a
// custom registrar/DNS mode they can expand it into a name/provider/dns/zone block.
const domainStub = "  domain: \"\" # optional custom domain, e.g. example.com — attached automatically on ship\n"

// addDomainStubToFile inserts domainStub into an existing config file when its
// app block has no domain. Returns whether it modified the file.
func addDomainStubToFile(path string) (bool, error) {
	cleanPath := filepath.Clean(path)

	data, err := os.ReadFile(cleanPath) // #nosec G304 -- path is the project's own nextdeploy.yml
	if err != nil {
		return false, fmt.Errorf("read %s: %w", cleanPath, err)
	}

	out, added := insertDomainStub(string(data))
	if !added {
		return false, nil
	}

	// #nosec G304,G703 -- path is the project's own nextdeploy.yml
	err = os.WriteFile(cleanPath, []byte(out), configFileMode)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", cleanPath, err)
	}

	return true, nil
}

// insertDomainStub adds the domain line to a nextdeploy.yml's app block, right
// after the `name:` line, when no domain is set. It only edits text (no YAML
// round-trip) so existing comments and formatting are preserved. It is a no-op
// (added=false) if the app block already declares a domain or has no
// recognizable `app:` / `name:` anchor.
func insertDomainStub(content string) (out string, added bool) {
	lines := strings.Split(content, "\n")

	nameIdx, hasDomain := findAppNameLine(lines)
	if hasDomain || nameIdx == -1 {
		return content, false
	}

	stubLines := strings.Split(strings.TrimRight(domainStub, "\n"), "\n")
	newLines := make([]string, 0, len(lines)+len(stubLines))
	newLines = append(newLines, lines[:nameIdx+1]...)
	newLines = append(newLines, stubLines...)
	newLines = append(newLines, lines[nameIdx+1:]...)

	return strings.Join(newLines, "\n"), true
}

// findAppNameLine scans the top-level `app:` block and returns the index of its
// first `  name:` line (-1 if none) and whether the block declares a domain.
func findAppNameLine(lines []string) (nameIdx int, hasDomain bool) {
	inApp := false
	nameIdx = -1

	for idx, line := range lines {
		if strings.HasPrefix(line, "app:") {
			inApp = true
		} else if inApp && isTopLevelYAMLKey(line) {
			inApp = false
		}

		if !inApp {
			continue
		}

		if isIndentedDomainKey(line) {
			return nameIdx, true
		}

		if nameIdx == -1 && strings.HasPrefix(line, "  name:") {
			nameIdx = idx
		}
	}

	return nameIdx, false
}

func isTopLevelYAMLKey(line string) bool {
	return line != "" && line[0] != ' ' && line[0] != '\t' && line[0] != '#'
}

func isIndentedDomainKey(line string) bool {
	return strings.HasPrefix(line, "  ") && strings.HasPrefix(strings.TrimSpace(line), "domain:")
}
