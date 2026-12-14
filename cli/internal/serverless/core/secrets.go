package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/envstore"
	"github.com/aynaash/nextdeploy/v3/shared/secenv"
	"github.com/aynaash/nextdeploy/v3/shared/secrets"
)

const (
	dotenvFile       = ".env"
	dopplerVarPrefix = "DOPPLER_"
)

var errDopplerNoKeys = errors.New("doppler returned an empty key list (project/config not selected?)")

// managedStorePath is the JSON store written by `nextdeploy secrets set/load`.
func managedStorePath() string {
	return filepath.Join(".nextdeploy", ".env")
}

func secretsLogger() *shared.Logger {
	return shared.PackageLogger("serverless", "🔐 SECRETS")
}

// LoadLocalSecrets merges secrets from every supported source for the current
// project. Precedence (lowest → highest):
//
//  1. The project-root `.env`, only when no other source is in use (see
//     otherSecretSources). It is usually local development config, often
//     gitignored, so a project that set up Doppler, secrets.files or the
//     managed store doesn't push it unless secrets.files names it.
//  2. Files declared in `nextdeploy.yml` under `secrets.files[]` (in order)
//  3. Doppler — when running under `doppler run -- nextdeploy ship`, or when
//     `secrets.doppler.inject_env: true` is set in nextdeploy.yml, the
//     process environment is harvested and merged. See harvestDopplerEnv.
//  4. The managed JSON store at `.nextdeploy/.env`, populated by
//     `nextdeploy secrets set/load`
//
// Higher-precedence sources override lower ones. The managed store wins
// because it represents explicit user intent via the CLI. ctx bounds the
// `doppler secrets` subprocess, so Ctrl-C and deploy timeouts cancel it.
// The key names (never values) are logged by the source each value came
// from.
func LoadLocalSecrets(ctx context.Context, cfg *config.NextDeployConfig) (map[string]string, error) {
	return mergeSecretSources(ctx, cfg, secretsLogger())
}

// mergeSecretSources is LoadLocalSecrets with its logger passed in.
func mergeSecretSources(
	ctx context.Context, cfg *config.NextDeployConfig, log *shared.Logger,
) (map[string]string, error) {
	loaded := newLoadedSecrets()

	dopplerEnv, dopplerActive := harvestDopplerEnv(ctx, cfg, log)

	others := otherSecretSources(cfg, dopplerActive)

	switch {
	case declaresRootDotenv(cfg):
		// Loaded on purpose, in its place among secrets.files.
	case len(others) == 0:
		loadRootDotenv(loaded, cfg, log)
	default:
		skipRootDotenv(others, log)
	}

	err := mergeDeclaredFiles(loaded, cfg, log)
	if err != nil {
		return nil, err
	}

	if dopplerActive != "" {
		// Doppler only hands over declared secrets, so every value is a
		// credential and is redacted at any length.
		secenv.RegisterCredentials(dopplerEnv)
		loaded.add("Doppler", dopplerEnv)
		log.Info("Loaded %d secrets from Doppler (%s)", len(dopplerEnv), dopplerActive)
	}

	err = mergeManagedStore(loaded, cfg, log)
	if err != nil {
		return nil, err
	}

	log.Info("Total secrets to sync: %d", len(loaded.values))
	loaded.logOrigins(log)

	return loaded.values, nil
}

// loadedSecrets is the merged secret set and, for each key, the source its
// value came from (a later source overrides an earlier one).
type loadedSecrets struct {
	values map[string]string
	origin map[string]string
	order  []string // sources in the order they were first added.
}

func newLoadedSecrets() *loadedSecrets {
	return &loadedSecrets{values: map[string]string{}, origin: map[string]string{}, order: nil}
}

// add merges env, recording source as the origin of each of its keys.
func (l *loadedSecrets) add(source string, env map[string]string) {
	if len(env) > 0 && !slices.Contains(l.order, source) {
		l.order = append(l.order, source)
	}

	for name, value := range env {
		l.values[name] = value
		l.origin[name] = source
	}
}

// fromSource returns, sorted, the keys whose value came from source.
func (l *loadedSecrets) fromSource(source string) []string {
	var names []string

	for name, origin := range l.origin {
		if origin == source {
			names = append(names, name)
		}
	}

	slices.Sort(names)

	return names
}

// logOrigins prints one line per source with the key names it supplied.
func (l *loadedSecrets) logOrigins(log *shared.Logger) {
	for _, source := range l.order {
		names := l.fromSource(source)
		if len(names) > 0 {
			log.Info("Secrets from %s (%d): %s", source, len(names), strings.Join(names, ", "))
		}
	}
}

// otherSecretSources names the secret sources in use besides the root
// .env: secrets.files that don't list .env, Doppler when it is active, and
// the managed store. With any of them, the root .env is not auto-loaded.
// dopplerActive is harvestDopplerEnv's source label, "" when Doppler is off.
func otherSecretSources(cfg *config.NextDeployConfig, dopplerActive string) []string {
	var others []string

	if cfg != nil && slices.ContainsFunc(cfg.Secrets.Files, func(file config.SecretFile) bool {
		return file.Path != "" && !isRootDotenv(file.Path)
	}) {
		others = append(others, "secrets.files")
	}

	if dopplerActive != "" {
		others = append(others, "Doppler")
	}

	if managedStoreExists() {
		others = append(others, "the managed store ("+managedStorePath()+")")
	}

	return others
}

// isRootDotenv reports whether path is the project-root .env.
func isRootDotenv(path string) bool {
	return filepath.Clean(path) == dotenvFile
}

// declaresRootDotenv reports whether secrets.files names the root .env, so
// it is loaded on purpose there.
func declaresRootDotenv(cfg *config.NextDeployConfig) bool {
	return cfg != nil && slices.ContainsFunc(cfg.Secrets.Files, func(file config.SecretFile) bool {
		return isRootDotenv(file.Path)
	})
}

// SecretsDeclared reports whether the project references any secret source.
// When true, a LoadLocalSecrets failure must abort the deploy rather than ship
// an empty set — CF Worker uploads are replace-not-merge, so an empty set
// strips every live secret. When false (no declared sources) an empty set is
// legitimately the intended state.
func SecretsDeclared(cfg *config.NextDeployConfig) bool {
	if cfg == nil {
		return false
	}

	if len(cfg.Secrets.Files) > 0 || cfg.Secrets.Doppler != nil || cfg.Secrets.Vault != nil {
		return true
	}

	// Managed store, populated by `nextdeploy secrets set/load`.
	return managedStoreExists()
}

// SecretSourcesPresent reports whether the project has any local secret
// source at all: a declared one (SecretsDeclared), a project-root .env, or
// an active Doppler (`doppler run`, or secrets.doppler.inject_env). When it
// is false, LoadLocalSecrets has nothing to read.
func SecretSourcesPresent(cfg *config.NextDeployConfig) bool {
	return SecretsDeclared(cfg) || fileExists(dotenvFile) || dopplerSource(cfg, os.Getenv) != ""
}

// managedStoreExists reports whether .nextdeploy/.env holds the managed JSON
// store. The same path is also the project's dotenv of deploy settings
// (VPS_HOST=..., read by shared/config), which is not a secret store: a
// file whose first non-blank byte is not '{' is that dotenv file. A broken
// JSON store still starts with '{' and still fails the load loudly.
func managedStoreExists() bool {
	data, err := os.ReadFile(managedStorePath())
	if err != nil {
		return false
	}

	trimmed := bytes.TrimLeft(data, " \t\r\n")

	return len(trimmed) > 0 && trimmed[0] == '{'
}

// fileExists reports whether path can be stat'ed. Any error, not only "does
// not exist", counts as absent, as the callers always treated it.
func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// loadRootDotenv merges the project-root .env when it is the only source.
// A missing file is skipped silently; any other read failure is logged and
// skipped. A production deploy gets a warning naming the keys, because a
// local file is about to become production secrets.
func loadRootDotenv(loaded *loadedSecrets, cfg *config.NextDeployConfig, log *shared.Logger) {
	env := readRootDotenv(log)
	if len(env) == 0 {
		return
	}

	loaded.add(dotenvFile, env)
	log.Info("Loaded %d secrets from .env", len(env))

	if cfg != nil && cfg.App.Environment != "" && cfg.App.Environment != "production" {
		return
	}

	log.Warn("Pushing %d key(s) from .env to production: %s. .env is usually local config; NextDeploy "+
		"loads it only when no other secret source is set up. If these are production secrets, list .env "+
		"under secrets.files to say so (this warning stops), or move them to Doppler or "+
		"`nextdeploy secrets set`.",
		len(env), strings.Join(slices.Sorted(maps.Keys(env)), ", "))
}

// skipRootDotenv says, when a root .env exists, that its keys are not pushed
// because the project uses other secret sources.
func skipRootDotenv(others []string, log *shared.Logger) {
	env := readRootDotenv(log)
	if len(env) == 0 {
		return
	}

	log.Info("Not pushing the %d key(s) in .env (%s): this project's secrets come from %s, and .env is "+
		"usually local config. To push it too, list it in nextdeploy.yml: secrets: { files: [{ path: .env }] }",
		len(env), strings.Join(slices.Sorted(maps.Keys(env)), ", "), strings.Join(others, " and "))
}

// readRootDotenv reads the project-root .env (dotenv format). A missing file
// is nil, silently; any other read failure is logged and nil.
func readRootDotenv(log *shared.Logger) map[string]string {
	env, err := envstore.ReadEnvFile(dotenvFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warn("Failed to read .env (non-fatal): %v", err)
		}

		return nil
	}

	return env
}

// mergeDeclaredFiles merges each cfg.Secrets.Files entry, parsed as dotenv.
// Parse errors are not swallowed: a misconfigured secrets file should be loud.
func mergeDeclaredFiles(loaded *loadedSecrets, cfg *config.NextDeployConfig, log *shared.Logger) error {
	for _, file := range cfg.Secrets.Files {
		if file.Path == "" {
			continue
		}

		env, err := envstore.ReadEnvFile(file.Path)
		if err != nil {
			return fmt.Errorf("failed to read secrets file %s: %w", file.Path, err)
		}

		loaded.add(file.Path, env)
		log.Info("Loaded %d secrets from %s", len(env), file.Path)
	}

	return nil
}

// mergeManagedStore merges the managed JSON store, the highest-precedence
// source. The secret manager is built first, as before, so a broken key setup
// fails even when the store does not exist yet.
func mergeManagedStore(loaded *loadedSecrets, cfg *config.NextDeployConfig, log *shared.Logger) error {
	manager, err := secrets.NewSecretManager(secrets.WithConfig(cfg))
	if err != nil {
		return fmt.Errorf("failed to init secret manager: %w", err)
	}

	managedPath := managedStorePath()

	if !managedStoreExists() {
		if fileExists(managedPath) {
			log.Info("%s is a dotenv file of deploy settings, not the managed secret store; not loaded as secrets",
				managedPath)
		}

		return nil
	}

	err = manager.ImportSecrets(managedPath)
	if err != nil {
		return fmt.Errorf("failed to load secrets from %s: %w", managedPath, err)
	}

	managed := manager.FlattenSecrets()
	// Values set with `nextdeploy secrets set` are declared secrets.
	secenv.RegisterCredentials(managed)
	loaded.add("the managed store", managed)
	log.Info("Loaded %d secrets from managed store", len(managed))

	return nil
}

// harvestDopplerEnv inspects the process environment for Doppler-injected
// secrets and returns them as a name→value map. Returns an empty map when
// Doppler is not in play.
//
// Activation, in order:
//
//  1. The standard variables `doppler run` injects (DOPPLER_PROJECT,
//     DOPPLER_CONFIG, DOPPLER_ENVIRONMENT, DOPPLER_TOKEN) are present →
//     auto-detected, no config required. This is the
//     `doppler run -- nextdeploy ship` path.
//
//  2. The user explicitly opts in via nextdeploy.yml:
//
//     secrets:
//     doppler:
//     inject_env: true
//
// Filtering, in two steps:
//
// 1. Allowlist, not denylist:
//
// We shell out to `doppler secrets --json` (which inherits DOPPLER_*
// from our env) to get the canonical list of Doppler-managed key names
// for the active project/config, then keep only env vars whose names
// appear in that list. This guarantees the user's local shell
// environment (KITTY_PID, WAYLAND_DISPLAY, GNOME_DESKTOP_SESSION_ID, …)
// can never leak into a deploy, even if a future shell adds a brand-new
// SCREAMING_SNAKE_CASE variable that no denylist anticipates.
//
// 2. Of those keys, filterDopplerKeys pushes every one except DOPPLER_*,
// the built-in DefaultDopplerExcludes (deploy credentials, NEXT_PUBLIC_*)
// and secrets.doppler.exclude. secrets.doppler.include adds default-excluded
// keys back by exact name; it never narrows the set. secrets.doppler.only,
// when set, is the allowlist. Pushed names go to one log line and each dropped name gets a WARN
// with its reason; values are never logged. The process environment is
// not touched, so the build still sees every variable.
//
// When the doppler CLI is unavailable or the call fails (no network,
// expired token), nothing is harvested and a loud warning says why.
//
// The second return value is a short label describing the activation
// source, used for logging. Empty string means "Doppler not active,
// nothing was harvested".
func harvestDopplerEnv(
	ctx context.Context, cfg *config.NextDeployConfig, log *shared.Logger,
) (harvested map[string]string, source string) {
	source = dopplerSource(cfg, os.Getenv)
	if source == "" {
		return nil, ""
	}

	allowlist, err := dopplerKeyAllowlist(ctx)
	if err != nil {
		// Do NOT fall back to harvesting the whole shell environment — that
		// leaks desktop/session vars (WAYLAND_DISPLAY, DBUS_SESSION_BUS_ADDRESS,
		// …) as Worker secret_text and churns the deploy hash every run. Ship
		// only explicitly-declared secrets instead.
		log.Warn("Could not query `doppler secrets --json` (%v). NOT harvesting the "+
			"shell environment (would leak desktop/session vars as Worker secrets). "+
			"Fix the doppler CLI, or declare secrets in secrets.files[].", err)

		return nil, source
	}

	filter := dopplerFilters(cfg)
	kept, dropped := filterDopplerKeys(slices.Collect(maps.Keys(allowlist)), filter)
	logDopplerFilter(log, kept, dropped, filter)

	return pickEnv(envSliceToMap(os.Environ()), kept), source
}

// dopplerSource says why Doppler is active, or "" when it is not: the
// variables `doppler run` injects, or secrets.doppler.inject_env in config.
func dopplerSource(cfg *config.NextDeployConfig, getenv func(string) string) string {
	if !dopplerRunDetected(getenv) {
		if dopplerOptIn(cfg) {
			return "config opt-in"
		}

		return ""
	}

	project := getenv("DOPPLER_PROJECT")
	configName := getenv("DOPPLER_CONFIG")

	if project != "" && configName != "" {
		return fmt.Sprintf("doppler run: project=%s config=%s", project, configName)
	}

	return "doppler run"
}

// dopplerRunDetected reports whether any variable `doppler run` injects is set.
func dopplerRunDetected(getenv func(string) string) bool {
	for _, name := range []string{"DOPPLER_PROJECT", "DOPPLER_CONFIG", "DOPPLER_ENVIRONMENT", "DOPPLER_TOKEN"} {
		if getenv(name) != "" {
			return true
		}
	}

	return false
}

// dopplerOptIn reports whether nextdeploy.yml sets secrets.doppler.inject_env.
func dopplerOptIn(cfg *config.NextDeployConfig) bool {
	return cfg != nil && cfg.Secrets.Doppler != nil && cfg.Secrets.Doppler.InjectEnv
}

// pickEnv returns the named env vars that are set. Names that are not set
// (listed by Doppler but absent from this process) are skipped.
func pickEnv(env map[string]string, names []string) map[string]string {
	out := make(map[string]string, len(names))

	for _, name := range names {
		if value, found := env[name]; found {
			out[name] = value
		}
	}

	return out
}

// dopplerKeyAllowlist queries the local doppler CLI for the set of
// secret names managed by the active project/config. The CLI inherits
// DOPPLER_PROJECT/DOPPLER_CONFIG/DOPPLER_TOKEN from our process env, so
// this matches whatever `doppler run` would inject.
//
// Returns (set, nil) on success, (nil, err) when the CLI is missing,
// the call fails, or the JSON shape is unexpected.
func dopplerKeyAllowlist(ctx context.Context) (map[string]struct{}, error) {
	bin, err := exec.LookPath("doppler")
	if err != nil {
		return nil, fmt.Errorf("doppler CLI not on PATH: %w", err)
	}

	// `doppler secrets --json` returns an object keyed by secret name.
	// Values contain {computed, computedValueType, computedVisibility,
	// note, ...}. We only need the keys.
	// #nosec G204 -- bin comes from LookPath and every argument is a constant.
	cmd := exec.CommandContext(ctx, bin, "secrets", "--json", "--no-check-version")

	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("`doppler secrets --json`: %w", err)
	}

	return parseDopplerKeys(out)
}

// parseDopplerKeys returns the top-level keys of `doppler secrets --json`.
func parseDopplerKeys(out []byte) (map[string]struct{}, error) {
	var raw map[string]json.RawMessage

	err := json.Unmarshal(out, &raw)
	if err != nil {
		return nil, fmt.Errorf("parse doppler json: %w", err)
	}

	if len(raw) == 0 {
		return nil, errDopplerNoKeys
	}

	keys := make(map[string]struct{}, len(raw))
	for name := range raw {
		keys[name] = struct{}{}
	}

	return keys, nil
}

// envSliceToMap turns os.Environ() output into a name→value map.
func envSliceToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))

	for _, pair := range env {
		name, value, found := strings.Cut(pair, "=")
		if !found || name == "" {
			continue
		}

		out[name] = value
	}

	return out
}
