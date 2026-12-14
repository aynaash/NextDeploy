package cmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v3/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/secenv"
	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// Why a VPS ship syncs secrets:
//
// `.env` never enters the release tarball (shared/releasepack), so before
// this a VPS app only got the secrets someone had pushed with `nextdeploy
// secrets sync`. A project with only a `.env` shipped, started, and ran
// without its server-only variables, silently. Now ship reads the same
// sources, with the same precedence, as a serverless ship
// (serverless.LoadLocalSecrets) and writes them to each server's secret
// store before the daemon starts the new release, which renders the store
// into the release's EnvironmentFile.

const (
	// shipStageSecrets is the report's stage when the secrets step fails.
	shipStageSecrets = "secrets"
	// skipSecretsFlag turns the step off.
	skipSecretsFlag = "skip-secrets"

	// shipDopplerTokenEnv is where the Doppler CLI, and secrets.doppler.runtime,
	// read the token from.
	shipDopplerTokenEnv = "DOPPLER_TOKEN"
	// shipPublicEnvPrefix marks variables `next build` inlines into the bundle.
	shipPublicEnvPrefix = "NEXT_PUBLIC_"
	// shipDopplerEnvPrefix marks the Doppler CLI's own variables.
	shipDopplerEnvPrefix = "DOPPLER_"
)

var (
	// errDopplerRuntimeNoToken means secrets.doppler.runtime is on but there
	// is no token to store.
	errDopplerRuntimeNoToken = errors.New("secrets.doppler.runtime is on, but there is no Doppler service " +
		"token: set DOPPLER_TOKEN to a service token (dp.st.) for this project config, locally and in CI, or " +
		"turn runtime off to sync the values instead")
	// errDopplerRuntimeDaemonTooOld means the server's daemon predates
	// secrets.doppler.runtime.
	errDopplerRuntimeDaemonTooOld = errors.New("nextdeployd on this server is too old for " +
		"secrets.doppler.runtime: run `nextdeploy upgrade-daemon` (with --all on several servers), then ship again")
)

// shipSecrets is what a VPS ship writes to each server's secret store.
type shipSecrets struct {
	// values are the local secrets to write, plus the Doppler runtime token
	// under config.DopplerRuntimeTokenSecret when runtime is on.
	values map[string]string
	// runtime is secrets.doppler.runtime: the app runs under `doppler run`.
	runtime bool
}

// shipSecretsResult is one server's outcome, by key name. It is the --json
// report's `secrets` entry; values never appear in it.
type shipSecretsResult struct {
	Server         string   `json:"server"`
	Pushed         []string `json:"pushed"`
	Unchanged      int      `json:"unchanged"`
	DopplerRuntime bool     `json:"doppler_runtime"`
}

// loadShipSecrets reads the local secrets of a VPS ship before the build, so
// a declared source that can't be read fails in seconds, before anything is
// built or uploaded. With no source at all it does nothing, silently.
func (r *shipRun) loadShipSecrets(ctx context.Context, cfg *config.NextDeployConfig) error {
	if !strings.EqualFold(cfg.ResolveTargetType(""), targetVPS) {
		return nil
	}

	if r.opts.skipSecrets {
		r.log.Info("Secrets: not synced (--%s); each server keeps the secrets it holds.", skipSecretsFlag)

		return nil
	}

	runtime := dopplerRuntimeOn(cfg)
	if !runtime && !serverless.SecretSourcesPresent(cfg) {
		return nil
	}

	token, err := r.runtimeToken(cfg)
	if err != nil {
		return err
	}

	// Every error here is from a declared source (secrets.files[] or the
	// managed store): a missing .env or an unreachable Doppler CLI only warn.
	local, err := serverless.LoadLocalSecrets(ctx, cfg)
	if err != nil {
		return r.failf(shipStageSecrets, "Secrets are declared but failed to load: %v. Nothing was built or "+
			"deployed. Fix the source, or pass --%s to ship without syncing secrets.", err, skipSecretsFlag)
	}

	values := r.shipPushable(local, cfg)

	err = checkSecretValues(values)
	if err != nil {
		return r.failf(shipStageSecrets, "%v; nothing was built or deployed", err)
	}

	// Scrubbed from every later log line and error, as on serverless.
	secenv.RegisterSecrets(values)

	if runtime {
		values[config.DopplerRuntimeTokenSecret] = token
	}

	r.secrets = &shipSecrets{values: values, runtime: runtime}

	return nil
}

// dopplerRuntimeOn reports whether nextdeploy.yml sets secrets.doppler.runtime.
func dopplerRuntimeOn(cfg *config.NextDeployConfig) bool {
	return cfg.Secrets.Doppler != nil && cfg.Secrets.Doppler.Runtime
}

// runtimeToken is the Doppler service token secrets.doppler.runtime stores,
// registered for redaction; "" when runtime is off.
func (r *shipRun) runtimeToken(cfg *config.NextDeployConfig) (string, error) {
	if !dopplerRuntimeOn(cfg) {
		return "", nil
	}

	token, err := dopplerRuntimeToken(cfg, os.Getenv)
	if err != nil {
		return "", r.failf("config", "%v", err)
	}

	sensitive.Register(token)

	return token, nil
}

// shipPushable drops what must not become a runtime secret on the server:
// NEXT_PUBLIC_* (inlined by `next build`, which still sees it) unless named
// exactly in secrets.doppler.include, the Doppler CLI's own DOPPLER_*
// variables (the runtime token has its own path), and the runtime token's
// store name. The dropped names go to one log line.
func (r *shipRun) shipPushable(local map[string]string, cfg *config.NextDeployConfig) map[string]string {
	var included []string
	if cfg.Secrets.Doppler != nil {
		included = cfg.Secrets.Doppler.Include
	}

	values := make(map[string]string, len(local))

	var dropped []string

	for _, key := range slices.Sorted(maps.Keys(local)) {
		public := strings.HasPrefix(key, shipPublicEnvPrefix) && !slices.Contains(included, key)
		if public || strings.HasPrefix(key, shipDopplerEnvPrefix) || key == config.DopplerRuntimeTokenSecret {
			dropped = append(dropped, key)

			continue
		}

		values[key] = local[key]
	}

	if len(dropped) > 0 {
		r.log.Info("Secrets not synced to the server (%d; NEXT_PUBLIC_* is inlined at build time, DOPPLER_* "+
			"is the Doppler CLI's own): %s", len(dropped), strings.Join(dropped, ", "))
	}

	return values
}

// dopplerRuntimeToken is the service token secrets.doppler.runtime stores on
// the servers: DOPPLER_TOKEN, else secrets.doppler.token. A personal or CLI
// token is refused (config.ValidateDopplerServiceToken).
func dopplerRuntimeToken(cfg *config.NextDeployConfig, getenv func(string) string) (string, error) {
	token := getenv(shipDopplerTokenEnv)
	if token == "" {
		token = cfg.Secrets.Doppler.Token
	}

	if token == "" {
		return "", errDopplerRuntimeNoToken
	}

	err := config.ValidateDopplerServiceToken(token)
	if err != nil {
		return "", fmt.Errorf("doppler runtime token: %w", err)
	}

	return token, nil
}

// forBuild is the set to write for a build made with buildKey (the Server
// Actions key it was pinned to, "" for none). A local Server Actions key
// that differs from it is left out with a warning: the server must keep the
// key the build's action IDs came from.
func (s *shipSecrets) forBuild(buildKey string, warn func(format string, args ...any)) map[string]string {
	values := maps.Clone(s.values)

	local, found := values[fleet.ActionsKeyEnv]
	if !found || buildKey == "" || local == buildKey {
		return values
	}

	delete(values, fleet.ActionsKeyEnv)
	warn("Secrets: NOT syncing %s from your local sources: it differs from the key this build was made "+
		"with, and the server must keep that one. To change the key on purpose, run `nextdeploy secrets sync "+
		"--replace-actions-key` (with --all on several servers), then `nextdeploy ship --force`.",
		fleet.ActionsKeyEnv)

	return values
}

// pushSecrets writes the secrets to one server's store, deferred: the live
// release keeps running as it is, and the release this ship activates starts
// with them. Remote keys that are not local are kept (`secrets prune`
// removes them). With secrets.doppler.runtime off, a runtime token an
// earlier ship stored is removed, so the app no longer runs under `doppler
// run`. It logs one line of key names.
func (r *shipRun) pushSecrets(ctx context.Context, store secretsVPSStore) error {
	if r.secrets == nil {
		return nil
	}

	err := r.prepareRuntimeToken(ctx, store)
	if err != nil {
		return err
	}

	values := r.secrets.forBuild(os.Getenv(fleet.ActionsKeyEnv), r.log.Warn)
	opts := secretsWriteOptions{replaceActionsKey: false}

	res := store.write(ctx, values, opts, daemonDeferRestartFlag, r.log)
	if res.failed > 0 {
		return r.failf(shipStageSecrets, "%s: %d secret(s) failed to sync (see above). Nothing was deployed; "+
			"ship again, or pass --%s", store.host, res.failed, skipSecretsFlag)
	}

	r.rep.Secrets = append(r.rep.Secrets, shipSecretsResult{
		Server: store.host, Pushed: res.written, Unchanged: len(res.unchanged), DopplerRuntime: r.secrets.runtime,
	})

	pushed := "none"
	if len(res.written) > 0 {
		pushed = strings.Join(res.written, ", ")
	}

	r.log.Info("Secrets → %s: pushed %d (%s), %d unchanged", store.host, len(res.written), pushed,
		len(res.unchanged))

	return nil
}

// prepareRuntimeToken readies the server for the Doppler runtime token: with
// secrets.doppler.runtime on, its daemon must support it; with it off, a
// token an earlier ship stored is removed.
func (r *shipRun) prepareRuntimeToken(ctx context.Context, store secretsVPSStore) error {
	if r.secrets.runtime {
		err := requireDeferRestart(ctx, store)
		if err != nil {
			return r.failf(shipStageSecrets, "secrets.doppler.runtime on %s: %v", store.host, err)
		}

		return nil
	}

	removed, err := dropRuntimeToken(ctx, store)
	if err != nil {
		return r.failf(shipStageSecrets, "Could not check for a stored Doppler runtime token: %v. Nothing "+
			"was deployed", err)
	}

	if removed {
		r.log.Info("Secrets → %s: removed the stored Doppler runtime token (secrets.doppler.runtime is "+
			"off), so the new release does not run under `doppler run`", store.host)
	}

	return nil
}

// requireDeferRestart refuses a daemon too old for secrets.doppler.runtime:
// it would keep the token under its store name in the app's environment and
// never start the app under `doppler run`.
func requireDeferRestart(ctx context.Context, store secretsVPSStore) error {
	out, err := store.runDaemon(ctx, daemonCmdPrefix+" help")
	if err != nil {
		return err
	}

	if !strings.Contains(out, daemonDeferRestartFlag) {
		return errDopplerRuntimeDaemonTooOld
	}

	return nil
}

// dropRuntimeToken removes a stored Doppler runtime token, deferred, when
// the server holds one. removed says whether it did.
func dropRuntimeToken(ctx context.Context, store secretsVPSStore) (removed bool, err error) {
	out, err := store.runDaemon(ctx, secretsDaemonCmd(secretsActionList, store.appName))
	if err != nil {
		return false, err
	}

	if !slices.Contains(parseSecretNames(out), config.DopplerRuntimeTokenSecret) {
		return false, nil
	}

	_, err = store.runDaemon(ctx, secretsDaemonKeyCmd(secretsActionUnset, store.appName,
		config.DopplerRuntimeTokenSecret)+" "+daemonDeferRestartFlag)

	return err == nil, err
}
