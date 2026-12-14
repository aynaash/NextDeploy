package cmd

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v3/cli/internal/fleet"
	"github.com/aynaash/nextdeploy/v3/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v3/shared"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	"github.com/aynaash/nextdeploy/v3/shared/envstore"
)

const (
	// secretsCmdName is the command's name, shared by Use, the logger and the explain text.
	secretsCmdName = "secrets"

	// Actions shared by the subcommand names and the per-target dispatch.
	secretsActionSet   = "set"
	secretsActionGet   = "get"
	secretsActionList  = "list"
	secretsActionUnset = "unset"

	// secretsDefaultEnvFile is what `secrets load` reads when no file is given.
	secretsDefaultEnvFile = ".env"

	// secretsVPSActionTimeout bounds one set/get/list/unset run against the daemon.
	secretsVPSActionTimeout = 30 * time.Second
	// secretsVPSSyncTimeout bounds a whole `secrets sync` run against the daemon.
	secretsVPSSyncTimeout = 60 * time.Second

	// daemonDeferRestartFlag makes the daemon only store a set or unset:
	// the running release keeps its environment until the next one starts.
	// Daemons that support it list it in `nextdeployd help`; older ones
	// ignore it and restart the app, as they always did.
	daemonDeferRestartFlag = "--defer-restart"
)

// secretsScope holds the persistent flags of the `secrets` tree: which
// environment and, on a VPS, which server the subcommands act on.
type secretsScope struct {
	environment string
	server      string
	// all is --all: apply to every server, then compare their checksums.
	all bool
}

// deps returns the remote backends, connecting SSH to the --server choice.
func (s *secretsScope) deps() remoteCommandDeps {
	return defaultRemoteCommandDeps().withServer(s.server).withAllServers(s.all)
}

// newSecretsCmd returns a fresh `secrets` command tree. --environment and
// --server are persistent flags on the parent; every subcommand reads them
// through the same pointer once flags are parsed.
func newSecretsCmd() *cobra.Command {
	scope := &secretsScope{environment: "", server: "", all: false}

	cmd := &cobra.Command{
		Use:   secretsCmdName,
		Short: "Manage application secrets and environment variables",
		Long: "Allows you to set, get, list, and unset environment variables for your deployed application. " +
			"Secrets are securely synced to the daemon.",
	}

	cmd.PersistentFlags().StringVarP(&scope.environment, "environment", "e", "",
		"Target a named environment (e.g. staging, pr-42)")
	addPersistentServerFlag(cmd, &scope.server)
	cmd.PersistentFlags().BoolVar(&scope.all, "all", false,
		"VPS: act on every server in nextdeploy.yml, then check they all hold the same secrets")

	cmd.AddCommand(
		newSecretsSetCmd(scope),
		newSecretsGetCmd(scope),
		newSecretsListCmd(scope),
		newSecretsUnsetCmd(scope),
		newSecretsLoadCmd(scope),
		newSecretsSyncCmd(scope),
		newSecretsPruneCmd(scope),
	)

	registerExplain(cmd, secretsExplanation())

	return cmd
}

// secretsActionRunE runs one of the set/get/list/unset actions with the
// --environment and --server values parsed for this invocation.
func secretsActionRunE(action string, scope *secretsScope) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
		return runSecretAction(action, args, scope.environment, scope.deps())
	}
}

func newSecretsSetCmd(scope *secretsScope) *cobra.Command {
	return &cobra.Command{
		Use:   "set KEY=VALUE...",
		Short: "Set one or more secrets",
		Args:  cobra.MinimumNArgs(1),
		RunE:  secretsActionRunE(secretsActionSet, scope),
	}
}

func newSecretsGetCmd(scope *secretsScope) *cobra.Command {
	return &cobra.Command{
		Use:   "get KEY",
		Short: "Get a secret value",
		Args:  cobra.ExactArgs(1),
		RunE:  secretsActionRunE(secretsActionGet, scope),
	}
}

func newSecretsListCmd(scope *secretsScope) *cobra.Command {
	return &cobra.Command{
		Use:   secretsActionList,
		Short: "List all secret names",
		RunE:  secretsActionRunE(secretsActionList, scope),
	}
}

func newSecretsUnsetCmd(scope *secretsScope) *cobra.Command {
	return &cobra.Command{
		Use:   "unset KEY...",
		Short: "Remove one or more secrets",
		Args:  cobra.MinimumNArgs(1),
		RunE:  secretsActionRunE(secretsActionUnset, scope),
	}
}

func newSecretsLoadCmd(scope *secretsScope) *cobra.Command {
	var opts secretsWriteOptions

	cmd := &cobra.Command{
		Use:   "load [FILENAME]",
		Short: "Load secrets from a .env file",
		Long: "Reads a local .env file and uploads all key-value pairs to the daemon or cloud provider. " +
			"Defaults to '.env' if no filename is provided.\n\n" + secretsActionsKeyHelp,
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			filename := secretsDefaultEnvFile
			if len(args) > 0 {
				filename = args[0]
			}

			return runSecretsLoad(filename, scope.environment, opts, scope.deps())
		},
	}

	addReplaceActionsKeyFlag(cmd, &opts)

	return cmd
}

func newSecretsSyncCmd(scope *secretsScope) *cobra.Command {
	var opts secretsWriteOptions

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync secrets from local sources (including Doppler) to remote",
		Long: `Reads secrets from local allowlisted sources (Doppler if active via doppler run,
.env, and secrets.files[]) and updates the remote target (the VPS daemon, Cloudflare Worker secrets
or AWS Secrets Manager).

` + secretsActionsKeyHelp,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runSecretsSync(scope.environment, opts, scope.deps())
		},
	}

	addReplaceActionsKeyFlag(cmd, &opts)

	return cmd
}

// secretsActionsKeyHelp is the load/sync help on the pinned Server Actions key.
const secretsActionsKeyHelp = "VPS: a NEXT_SERVER_ACTIONS_ENCRYPTION_KEY that differs from the one the " +
	"server holds (the first ship pins it) is skipped with a warning, because changing it changes every " +
	"Server Action ID once. Pass --replace-actions-key to write it anyway."

// addReplaceActionsKeyFlag adds --replace-actions-key to load or sync.
func addReplaceActionsKeyFlag(cmd *cobra.Command, opts *secretsWriteOptions) {
	cmd.Flags().BoolVar(&opts.replaceActionsKey, replaceActionsKeyFlag, false,
		"VPS: replace the Server Actions key the server holds (every Server Action ID changes once)")
}

// secretsPruneOptions carries the flag values of one `secrets prune` run.
type secretsPruneOptions struct {
	apply       bool
	environment string
}

func newSecretsPruneCmd(scope *secretsScope) *cobra.Command {
	var apply bool

	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Delete remote secrets that are not in the local allowlist",
		Long: `Diffs the secrets currently stored on your deploy target against the
canonical local set (Doppler keys + .env + nextdeploy managed store) and
removes anything on the remote that isn't owned by you.

Useful after a leaky deploy that pushed shell environment variables (e.g.
KITTY_PID, WAYLAND_DISPLAY, GNOME_DESKTOP_SESSION_ID) to a Cloudflare
Worker. Prints the diff and exits without changes by default — pass
--apply to actually delete.`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runSecretsPrune(secretsPruneOptions{apply: apply, environment: scope.environment}, scope.deps())
		},
	}

	cmd.Flags().BoolVar(&apply, "apply", false, "Actually delete the candidates (default is dry-run)")

	return cmd
}

func secretsLogger() *shared.Logger {
	return shared.PackageLogger(secretsCmdName, "🔐 SECRETS")
}

// secretsLoadConfig loads nextdeploy.yml and applies --environment. On failure
// it has already logged the error and returns exitWith(1).
func secretsLoadConfig(environment string, log *shared.Logger) (*config.NextDeployConfig, error) {
	cfg, err := config.Load()
	if err != nil {
		log.Error("Failed to load config: %v", err)

		return nil, exitWith(1)
	}

	err = applyEnvironmentOverride(cfg, environment)
	if err != nil {
		log.Error("%v", err)

		return nil, exitWith(1)
	}

	return cfg, nil
}

// secretsProviderName is the configured serverless provider, AWS by default.
func secretsProviderName(cfg *config.NextDeployConfig) string {
	if cfg.Serverless != nil && cfg.Serverless.Provider != "" {
		return strings.ToLower(cfg.Serverless.Provider)
	}

	return providerAWS
}

// secretsStoreName is the user-facing name of the provider's secret store.
func secretsStoreName(providerName string) string {
	if providerName == providerCloudflare {
		return "Cloudflare Worker secrets"
	}

	return "AWS Secrets Manager"
}

// secretsServerlessStore is one app's secret store on a serverless provider.
type secretsServerlessStore struct {
	provider  serverless.Provider
	appName   string
	storeName string
}

// secretsOpenStore builds and initializes the configured serverless provider.
// On failure it has already logged the error and returns exitWith(1).
func secretsOpenStore(
	ctx context.Context,
	cfg *config.NextDeployConfig,
	log *shared.Logger,
	deps remoteCommandDeps,
) (secretsServerlessStore, error) {
	providerName := secretsProviderName(cfg)

	provider, err := deps.newProvider(providerName, false)
	if err != nil {
		log.Error("Failed to initialize serverless provider: %v", err)

		return secretsServerlessStore{}, exitWith(1)
	}

	err = provider.Initialize(ctx, cfg)
	if err != nil {
		log.Error("Failed to initialize provider: %v", err)

		return secretsServerlessStore{}, exitWith(1)
	}

	return secretsServerlessStore{
		provider:  provider,
		appName:   cfg.App.Name,
		storeName: secretsStoreName(providerName),
	}, nil
}

// secretsLoadLocal reads the local allowlist (Doppler + .env + managed store).
// On failure it has already logged the error and returns exitWith(1).
func secretsLoadLocal(
	ctx context.Context, cfg *config.NextDeployConfig, log *shared.Logger,
) (map[string]string, error) {
	local, err := serverless.LoadLocalSecrets(ctx, cfg)
	if err != nil {
		log.Error("Failed to load local secrets: %v", err)

		return nil, exitWith(1)
	}

	return local, nil
}

// runSecretsPrune is the workhorse for `nextdeploy secrets prune`.
//
// Algorithm:
//  1. Compute the local allowlist via serverless.LoadLocalSecrets — this
//     is the same merge that `nextdeploy ship` would push (Doppler keys
//     + .env + managed store).
//  2. Fetch the remote secret name list via Provider.GetSecrets.
//  3. Diff: anything on the remote that isn't in the local allowlist is
//     a deletion candidate.
//  4. Print the candidates. With --apply, call Provider.UnsetSecret for
//     each.
//
// The dry-run-by-default policy is intentional: deleting secrets is
// destructive and the user should see exactly what will be removed
// before authorizing it.
func runSecretsPrune(opts secretsPruneOptions, deps remoteCommandDeps) error {
	log := secretsLogger()

	cfg, err := secretsLoadConfig(opts.environment, log)
	if err != nil {
		return err
	}

	target := strings.ToLower(cfg.ResolveTargetType(""))
	if target != targetServerless || deps.allServers {
		log.Error("`secrets prune` is only supported for serverless targets, without --all (got: %s)", target)

		return exitWith(1)
	}

	ctx := context.Background()

	store, err := secretsOpenStore(ctx, cfg, log, deps)
	if err != nil {
		return err
	}

	local, err := secretsLoadPruneAllowlist(ctx, cfg, log)
	if err != nil {
		return err
	}

	remote, err := store.provider.GetSecrets(ctx, store.appName)
	if err != nil {
		log.Error("Failed to list remote secrets: %v", err)

		return exitWith(1)
	}

	candidates := diffPruneCandidates(remote, local)
	if len(candidates) == 0 {
		log.Success("No leaked secrets — remote matches local allowlist (%d keys)", len(local))

		return nil
	}

	secretsPrintPruneCandidates(len(local), len(remote), candidates, log)

	if !opts.apply {
		log.Info("Dry-run only. Re-run with `--apply` to delete these from the remote.")

		return nil
	}

	if failed := store.deletePruneCandidates(ctx, candidates, log); failed > 0 {
		return exitWith(1)
	}

	return nil
}

// secretsLoadPruneAllowlist loads the local allowlist and refuses an empty
// one. On failure it has already logged the error and returns exitWith(1).
func secretsLoadPruneAllowlist(
	ctx context.Context, cfg *config.NextDeployConfig, log *shared.Logger,
) (map[string]string, error) {
	local, err := secretsLoadLocal(ctx, cfg, log)
	if err != nil {
		return nil, err
	}

	if len(local) == 0 {
		log.Error(
			"Local allowlist is empty — refusing to prune. " +
				"This usually means Doppler is not configured or .env is missing. " +
				"Pruning against an empty allowlist would delete every remote secret, " +
				"which is almost certainly not what you want.",
		)

		return nil, exitWith(1)
	}

	return local, nil
}

// secretsPrintPruneCandidates shows the diff sizes and every deletion candidate.
func secretsPrintPruneCandidates(localCount, remoteCount int, candidates []string, log *shared.Logger) {
	log.Info("Local allowlist: %d keys", localCount)
	log.Info("Remote: %d keys", remoteCount)
	log.Warn("Candidates to delete: %d", len(candidates))

	for _, k := range candidates {
		fmt.Printf("  - %s\n", k)
	}
}

// deletePruneCandidates deletes each candidate from the remote, reports how
// many went through, and returns how many failed. Any failure is a warning,
// never "Success": the caller exits 1 so scripts see the partial prune.
func (s secretsServerlessStore) deletePruneCandidates(
	ctx context.Context, candidates []string, log *shared.Logger,
) int {
	log.Info("Applying — deleting %d secrets...", len(candidates))

	deleted, failed := 0, 0

	for _, k := range candidates {
		err := s.provider.UnsetSecret(ctx, s.appName, k)
		if err != nil {
			log.Warn("Failed to delete %s: %v", k, err)

			failed++

			continue
		}

		deleted++
	}

	if failed > 0 {
		log.Warn("Pruned %d of %d secrets; %d failed to delete (see above)", deleted, len(candidates), failed)

		return failed
	}

	log.Success("Pruned %d secrets", deleted)

	return 0
}

// diffPruneCandidates returns the remote secret names that are absent
// from the local allowlist, sorted ascending so the dry-run output is
// stable across runs.
func diffPruneCandidates(remote, local map[string]string) []string {
	var out []string

	for k := range remote {
		if _, ok := local[k]; !ok {
			out = append(out, k)
		}
	}

	slices.Sort(out)

	return out
}

func runSecretAction(action string, args []string, environment string, deps remoteCommandDeps) error {
	log := secretsLogger()

	// Checked here, before the target switch, so one server, --all and
	// serverless all refuse a value that would break every server.
	if action == secretsActionSet {
		err := checkSecretValues(secretArgValues(args))
		if err != nil {
			log.Error("%v; nothing was set", err)

			return exitWith(1)
		}
	}

	cfg, err := secretsLoadConfig(environment, log)
	if err != nil {
		return err
	}

	appName := cfg.App.Name
	target := strings.ToLower(cfg.ResolveTargetType(""))

	if target == "" {
		log.Warn("No target_type specified in nextdeploy.yml, defaulting to VPS")

		target = targetVPS
	}

	switch target {
	case targetServerless:
		if deps.allServers {
			log.Error("%v", errFleetNeedsVPS)

			return exitWith(1)
		}

		return runServerlessSecretAction(action, args, cfg, log, deps)
	case targetVPS:
		if deps.allServers {
			return runFleetSecretAction(action, args, cfg, log, deps)
		}

		log.Info("Using Server Secrets (VPS NextDeploy Daemon)")

		return runVPSSecretAction(action, args, appName, log, deps)
	default:
		log.Warn("Unknown target_type '%s', attempting VPS fallback", target)

		return runVPSSecretAction(action, args, appName, log, deps)
	}
}

func runServerlessSecretAction(
	action string, args []string, cfg *config.NextDeployConfig, log *shared.Logger, deps remoteCommandDeps,
) error {
	log.Info("Using Cloud Secrets (%s)", secretsStoreName(secretsProviderName(cfg)))

	ctx := context.Background()

	store, err := secretsOpenStore(ctx, cfg, log, deps)
	if err != nil {
		return err
	}

	if !store.run(ctx, action, args, log) {
		return exitWith(1)
	}

	return nil
}

// run performs action against the cloud store. It reports whether every
// call succeeded (failures are already logged), so a failed set, get, list
// or unset exits non-zero like it does on a VPS.
func (s secretsServerlessStore) run(ctx context.Context, action string, args []string, log *shared.Logger) bool {
	switch action {
	case secretsActionSet:
		return s.set(ctx, args, log)
	case secretsActionGet:
		return s.get(ctx, args[0], log)
	case secretsActionList:
		return s.list(ctx, log)
	case secretsActionUnset:
		return s.unset(ctx, args, log)
	default:
		// Only the four actions above are wired to subcommands.
		return true
	}
}

func (s secretsServerlessStore) set(ctx context.Context, args []string, log *shared.Logger) bool {
	allSet := true

	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			log.Error("Invalid format for '%s', expected KEY=VALUE", arg)

			allSet = false

			continue
		}

		err := s.provider.SetSecret(ctx, s.appName, key, value)
		if err != nil {
			log.Error("Failed to set secret %s: %v", key, err)

			allSet = false
		} else {
			log.Success("Secret %s set in %s", key, s.storeName)
		}
	}

	return allSet
}

func (s secretsServerlessStore) get(ctx context.Context, key string, log *shared.Logger) bool {
	secrets, err := s.provider.GetSecrets(ctx, s.appName)
	if err != nil {
		log.Error("Failed to get secrets: %v", err)

		return false
	}

	val, ok := secrets[key]
	if !ok {
		log.Error("Secret %s not found", key)

		return false
	}

	// Intentional plaintext sink: 'secrets get' is the canonical
	// way to retrieve a value. Do NOT route through sensitive.Printf
	// — that would scrub registered values and break the command.
	fmt.Printf("%s=%s\n", key, val)

	return true
}

func (s secretsServerlessStore) list(ctx context.Context, log *shared.Logger) bool {
	secrets, err := s.provider.GetSecrets(ctx, s.appName)
	if err != nil {
		log.Error("Failed to list secrets: %v", err)

		return false
	}

	fmt.Printf("Secrets for %s (%s):\n", s.appName, s.storeName)

	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	for _, k := range keys {
		fmt.Println(k)
	}

	return true
}

func (s secretsServerlessStore) unset(ctx context.Context, keys []string, log *shared.Logger) bool {
	allUnset := true

	for _, key := range keys {
		err := s.provider.UnsetSecret(ctx, s.appName, key)
		if err != nil {
			log.Error("Failed to unset secret %s: %v", key, err)

			allUnset = false
		} else {
			log.Success("Secret %s removed from %s", key, s.storeName)
		}
	}

	return allUnset
}

// secretsDaemonCmd is the VPS daemon command for an action on one app.
func secretsDaemonCmd(action, appName string) string {
	return "sudo /usr/local/bin/nextdeployd secrets --action=" + action + " --appName=" + shellQuote(appName)
}

// secretsDaemonKeyCmd is the VPS daemon command for an action on one key.
func secretsDaemonKeyCmd(action, appName, key string) string {
	return secretsDaemonCmd(action, appName) + " --key=" + shellQuote(key)
}

// secretsDaemonSetCmd is the daemon command that reads one key's value from stdin.
func secretsDaemonSetCmd(appName, key string) string {
	return secretsDaemonKeyCmd(secretsActionSet, appName, key) + " --stdin"
}

// secretsCloseSSH closes the SSH connection. A failed close changes nothing
// for the user, so it is only logged at debug level.
func secretsCloseSSH(srv sshDeploySession, log *shared.Logger) {
	err := srv.CloseSSHConnection()
	if err != nil {
		log.Debug("Failed to close SSH connection: %v", err)
	}
}

// secretsConnectVPS opens the SSH connection and resolves the deployment
// server, returning appName's store there. On failure it has already logged
// the error and returns exitWith(1); on success the caller must close the
// connection with secretsCloseSSH(store.srv, log).
func secretsConnectVPS(log *shared.Logger, deps remoteCommandDeps, appName string) (secretsVPSStore, error) {
	srv, err := deps.openSSH(deps.server)
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return secretsVPSStore{srv: nil, host: "", appName: appName}, exitWith(1)
	}

	deploymentServer, err := srv.Target()
	if err != nil {
		log.Error("Failed to get deployment server: %v", err)
		secretsCloseSSH(srv, log)

		return secretsVPSStore{srv: nil, host: "", appName: appName}, exitWith(1)
	}

	return secretsVPSStore{srv: srv, host: deploymentServer, appName: appName}, nil
}

// secretsVPSStore is one app's secret store in the VPS daemon.
type secretsVPSStore struct {
	srv     sshDeploySession
	host    string
	appName string
}

func runVPSSecretAction(
	action string, args []string, appName string, log *shared.Logger, deps remoteCommandDeps,
) error {
	store, err := secretsConnectVPS(log, deps, appName)
	if err != nil {
		return err
	}
	defer secretsCloseSSH(store.srv, log)

	ctx, cancel := context.WithTimeout(context.Background(), secretsVPSActionTimeout)
	defer cancel()

	if !store.run(ctx, action, args, log) {
		return exitWith(1)
	}

	return nil
}

// run performs action against the store. It reports whether every daemon
// call succeeded (failures are already logged).
func (s secretsVPSStore) run(ctx context.Context, action string, args []string, log *shared.Logger) bool {
	switch action {
	case secretsActionSet:
		return s.set(ctx, args, log)
	case secretsActionGet:
		return s.get(ctx, args[0], log)
	case secretsActionList:
		return s.list(ctx, log)
	case secretsActionUnset:
		return s.unset(ctx, args, log)
	default:
		// Only the four actions above are wired to subcommands.
		return true
	}
}

func (s secretsVPSStore) set(ctx context.Context, args []string, log *shared.Logger) bool {
	allSet := true

	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			log.Error("Invalid format for '%s', expected KEY=VALUE", arg)

			allSet = false

			continue
		}

		daemonCmd := secretsDaemonSetCmd(s.appName, key)

		output, err := s.srv.ExecuteCommandWithStdin(ctx, s.host, daemonCmd, strings.NewReader(value), nil)
		if err != nil {
			log.Error("Failed to set secret %s: %v\nOutput: %s", key, err, output)

			allSet = false
		} else {
			log.Success(" Secret %s set", key)
		}
	}

	return allSet
}

func (s secretsVPSStore) get(ctx context.Context, key string, log *shared.Logger) bool {
	daemonCmd := secretsDaemonKeyCmd(secretsActionGet, s.appName, key)

	output, err := s.srv.ExecuteCommand(ctx, s.host, daemonCmd, nil)
	if err != nil {
		log.Error("Failed to get secret %s: %v\nOutput: %s", key, err, output)

		return false
	}

	fmt.Printf("%s=%s\n", key, strings.TrimSpace(output))

	return true
}

func (s secretsVPSStore) list(ctx context.Context, log *shared.Logger) bool {
	daemonCmd := secretsDaemonCmd(secretsActionList, s.appName)

	output, err := s.srv.ExecuteCommand(ctx, s.host, daemonCmd, nil)
	if err != nil {
		log.Error("Failed to list secrets: %v\nOutput: %s", err, output)

		return false
	}

	fmt.Printf("Secrets for %s:\n%s\n", s.appName, output)

	return true
}

func (s secretsVPSStore) unset(ctx context.Context, keys []string, log *shared.Logger) bool {
	allUnset := true

	for _, key := range keys {
		daemonCmd := secretsDaemonKeyCmd(secretsActionUnset, s.appName, key)

		output, err := s.srv.ExecuteCommand(ctx, s.host, daemonCmd, nil)
		if err != nil {
			log.Error("Failed to unset secret %s: %v\nOutput: %s", key, err, output)

			allUnset = false
		} else {
			log.Success("✅ Secret %s removed", key)
		}
	}

	return allUnset
}

func runSecretsLoad(filename, environment string, opts secretsWriteOptions, deps remoteCommandDeps) error {
	log := secretsLogger()

	// The path is the user's own CLI argument, read with the user's own
	// permissions: there is no trust boundary to cross.
	data, err := os.ReadFile(filepath.Clean(filename))
	if err != nil {
		log.Error("Failed to read file %s: %v", filename, err)

		return exitWith(1)
	}

	secrets := secretsParseEnvLines(string(data))

	if len(secrets) == 0 {
		log.Warn("No valid secrets found in %s", filename)

		return nil
	}

	log.Info("Loading %d secrets from %s...", len(secrets), filename)

	cfg, err := secretsLoadConfig(environment, log)
	if err != nil {
		return err
	}

	// Serverless targets have no pinned Server Actions key: set the lines as
	// `secrets set` does.
	if strings.EqualFold(cfg.ResolveTargetType(""), targetServerless) {
		return runSecretAction(secretsActionSet, secrets, environment, deps)
	}

	values := secretArgValues(secrets)

	err = checkSecretValues(values)
	if err != nil {
		log.Error("%v; nothing was set", err)

		return exitWith(1)
	}

	return secretsWriteVPS(cfg, values, opts, log, deps)
}

// secretsWriteVPS writes values to the chosen server, or to every server
// with --all, keeping a pinned Server Actions key unless opts says otherwise.
func secretsWriteVPS(
	cfg *config.NextDeployConfig, values map[string]string, opts secretsWriteOptions, log *shared.Logger,
	deps remoteCommandDeps,
) error {
	if deps.allServers {
		return secretsSyncFleet(cfg, values, opts, log, deps)
	}

	return secretsSyncVPS(cfg.App.Name, values, opts, log, deps)
}

// secretsParseEnvLines returns the KEY=VALUE pairs of a .env file in file
// order, skipping DOPPLER_* keys. The file is read whole, as dotenv reads it
// (quotes stripped, `export` and inline comments dropped, a quoted value may
// span lines), so the app gets the same value `next dev` or Doppler would
// give it and a multi-line key is not cut at its first line.
func secretsParseEnvLines(data string) []string {
	var secrets []string

	for _, pair := range envstore.Pairs(data) {
		if strings.HasPrefix(pair[0], "DOPPLER_") {
			continue
		}

		secrets = append(secrets, pair[0]+"="+pair[1])
	}

	return secrets
}

func runSecretsSync(environment string, opts secretsWriteOptions, deps remoteCommandDeps) error {
	log := secretsLogger()

	cfg, err := secretsLoadConfig(environment, log)
	if err != nil {
		return err
	}

	target := strings.ToLower(cfg.ResolveTargetType(""))

	local, err := secretsLoadLocal(context.Background(), cfg, log)
	if err != nil {
		return err
	}

	if len(local) == 0 {
		log.Warn("No secrets found to sync from local sources or Doppler")

		return nil
	}

	err = checkSecretValues(local)
	if err != nil {
		log.Error("%v; nothing was synced", err)

		return exitWith(1)
	}

	if target == targetVPS {
		return secretsWriteVPS(cfg, local, opts, log, deps)
	}

	if deps.allServers {
		log.Error("%v", errFleetNeedsVPS)

		return exitWith(1)
	}

	if target != targetServerless {
		log.Error("`secrets sync` is supported for serverless and vps targets (got: %s)", target)

		return exitWith(1)
	}

	return secretsSyncServerless(cfg, local, log, deps)
}

func secretsSyncVPS(
	appName string, local map[string]string, opts secretsWriteOptions, log *shared.Logger, deps remoteCommandDeps,
) error {
	log.Info("Syncing %d secret(s) to VPS NextDeploy Daemon...", len(local))

	store, err := secretsConnectVPS(log, deps, appName)
	if err != nil {
		return err
	}
	defer secretsCloseSSH(store.srv, log)

	ctx, cancel := context.WithTimeout(context.Background(), secretsVPSSyncTimeout)
	defer cancel()

	failed := store.sync(ctx, local, opts, log)
	if failed > 0 {
		// It used to print "All secrets synced" and exit 0 here even when
		// keys failed, which a CI job would read as success.
		log.Error("%d of %d secret(s) failed to sync to %s", failed, len(local), store.host)

		return exitWith(1)
	}

	log.Success("All secrets synced to VPS successfully")

	return nil
}

// sync writes every local secret to the store, in key order, and returns
// how many failed. A Server Actions key is only written when
// allowActionsKeyWrite says so.
func (s secretsVPSStore) sync(
	ctx context.Context, local map[string]string, opts secretsWriteOptions, log *shared.Logger,
) int {
	res := s.write(ctx, local, opts, "", log)

	for _, key := range res.written {
		log.Success("Secret %s synced to VPS", key)
	}

	if len(res.unchanged) > 0 {
		log.Info("Already up to date on %s (%d): %s", s.host, len(res.unchanged), strings.Join(res.unchanged, ", "))
	}

	return res.failed
}

// secretsWriteResult is what writing a set of secrets to one server did:
// the keys written, the keys the server already held with the same value,
// and how many failed. Failures are already logged, by name only.
type secretsWriteResult struct {
	written   []string
	unchanged []string
	failed    int
}

// write sets every value in key order. Each value goes to the daemon on
// stdin, so no value is ever on a remote command line (visible in `ps` on
// the server). A Server Actions key is only written when
// allowActionsKeyWrite says so. setFlags is appended to every daemon set
// command: daemonDeferRestartFlag makes the daemon only store the values, so
// the running release is not restarted and the next release starts with them.
func (s secretsVPSStore) write(
	ctx context.Context, values map[string]string, opts secretsWriteOptions, setFlags string, log *shared.Logger,
) secretsWriteResult {
	var res secretsWriteResult

	for _, key := range slices.Sorted(maps.Keys(values)) {
		value := values[key]

		if key == fleet.ActionsKeyEnv {
			write, ok := s.allowActionsKeyWrite(ctx, value, opts, log)
			if !ok {
				res.failed++
			}

			if !write {
				continue
			}
		}

		daemonCmd := strings.TrimSpace(secretsDaemonSetCmd(s.appName, key) + " " + setFlags)

		out, err := s.srv.ExecuteCommandWithStdin(ctx, s.host, daemonCmd, strings.NewReader(value), nil)

		switch {
		case err != nil:
			log.Error("Failed to set secret %s on %s: %v", key, s.host, err)

			res.failed++
		case lastOutputLine(out) == "secret "+key+" unchanged":
			res.unchanged = append(res.unchanged, key)
		default:
			res.written = append(res.written, key)
		}
	}

	return res
}

func secretsSyncServerless(
	cfg *config.NextDeployConfig, local map[string]string, log *shared.Logger, deps remoteCommandDeps,
) error {
	ctx := context.Background()

	store, err := secretsOpenStore(ctx, cfg, log, deps)
	if err != nil {
		return err
	}

	log.Info("Syncing %d secret(s) to %s...", len(local), secretsProviderName(cfg))

	failed := 0

	for key, value := range local {
		err = store.provider.SetSecret(ctx, store.appName, key, value)
		if err != nil {
			log.Error("Failed to set secret %s: %v", key, err)

			failed++
		} else {
			log.Success("Secret %s synced", key)
		}
	}

	if failed > 0 {
		log.Error("%d of %d secret(s) failed to sync", failed, len(local))

		return exitWith(1)
	}

	log.Success("All secrets synced successfully")

	return nil
}
