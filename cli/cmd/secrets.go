package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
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
)

// newSecretsCmd returns a fresh `secrets` command tree. --environment is a
// persistent flag on the parent; every subcommand reads it through the same
// pointer once flags are parsed.
func newSecretsCmd() *cobra.Command {
	var environment string

	cmd := &cobra.Command{
		Use:   secretsCmdName,
		Short: "Manage application secrets and environment variables",
		Long: "Allows you to set, get, list, and unset environment variables for your deployed application. " +
			"Secrets are securely synced to the daemon.",
	}

	cmd.PersistentFlags().StringVarP(&environment, "environment", "e", "",
		"Target a named environment (e.g. staging, pr-42)")

	cmd.AddCommand(
		newSecretsSetCmd(&environment),
		newSecretsGetCmd(&environment),
		newSecretsListCmd(&environment),
		newSecretsUnsetCmd(&environment),
		newSecretsLoadCmd(&environment),
		newSecretsSyncCmd(&environment),
		newSecretsPruneCmd(&environment),
	)

	registerExplain(cmd, secretsExplanation())

	return cmd
}

// secretsActionRunE runs one of the set/get/list/unset actions with the
// --environment value parsed for this invocation.
func secretsActionRunE(action string, environment *string) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
		return runSecretAction(action, args, *environment, defaultRemoteCommandDeps())
	}
}

func newSecretsSetCmd(environment *string) *cobra.Command {
	return &cobra.Command{
		Use:   "set KEY=VALUE...",
		Short: "Set one or more secrets",
		Args:  cobra.MinimumNArgs(1),
		RunE:  secretsActionRunE(secretsActionSet, environment),
	}
}

func newSecretsGetCmd(environment *string) *cobra.Command {
	return &cobra.Command{
		Use:   "get KEY",
		Short: "Get a secret value",
		Args:  cobra.ExactArgs(1),
		RunE:  secretsActionRunE(secretsActionGet, environment),
	}
}

func newSecretsListCmd(environment *string) *cobra.Command {
	return &cobra.Command{
		Use:   secretsActionList,
		Short: "List all secret names",
		RunE:  secretsActionRunE(secretsActionList, environment),
	}
}

func newSecretsUnsetCmd(environment *string) *cobra.Command {
	return &cobra.Command{
		Use:   "unset KEY...",
		Short: "Remove one or more secrets",
		Args:  cobra.MinimumNArgs(1),
		RunE:  secretsActionRunE(secretsActionUnset, environment),
	}
}

func newSecretsLoadCmd(environment *string) *cobra.Command {
	return &cobra.Command{
		Use:   "load [FILENAME]",
		Short: "Load secrets from a .env file",
		Long: "Reads a local .env file and uploads all key-value pairs to the daemon or cloud provider. " +
			"Defaults to '.env' if no filename is provided.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			filename := secretsDefaultEnvFile
			if len(args) > 0 {
				filename = args[0]
			}

			return runSecretsLoad(filename, *environment, defaultRemoteCommandDeps())
		},
	}
}

func newSecretsSyncCmd(environment *string) *cobra.Command {
	return &cobra.Command{
		Use:   "sync",
		Short: "Sync secrets from local sources (including Doppler) to remote",
		Long: `Reads secrets from local allowlisted sources (Doppler if active via doppler run,
.env, and secrets.files[]) and updates the remote target (Cloudflare Worker secrets or AWS Secrets Manager).`,
		RunE: func(_ *cobra.Command, _ []string) error {
			return runSecretsSync(*environment, defaultRemoteCommandDeps())
		},
	}
}

// secretsPruneOptions carries the flag values of one `secrets prune` run.
type secretsPruneOptions struct {
	apply       bool
	environment string
}

func newSecretsPruneCmd(environment *string) *cobra.Command {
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
			return runSecretsPrune(secretsPruneOptions{apply: apply, environment: *environment}, defaultRemoteCommandDeps())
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
	if target != targetServerless {
		log.Error("`secrets prune` is only supported for serverless targets (got: %s)", target)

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

	store.deletePruneCandidates(ctx, candidates, log)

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

// deletePruneCandidates deletes each candidate from the remote and reports
// how many went through.
func (s secretsServerlessStore) deletePruneCandidates(ctx context.Context, candidates []string, log *shared.Logger) {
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

	log.Success("Pruned %d secrets (%d failures)", deleted, failed)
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
		return runServerlessSecretAction(action, args, cfg, log, deps)
	case targetVPS:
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

	switch action {
	case secretsActionSet:
		store.set(ctx, args, log)
	case secretsActionGet:
		store.get(ctx, args[0], log)
	case secretsActionList:
		store.list(ctx, log)
	case secretsActionUnset:
		store.unset(ctx, args, log)
	default:
		// Only the four actions above are wired to subcommands.
	}

	return nil
}

func (s secretsServerlessStore) set(ctx context.Context, args []string, log *shared.Logger) {
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			log.Warn("Invalid format for '%s', expected KEY=VALUE", arg)

			continue
		}

		err := s.provider.SetSecret(ctx, s.appName, key, value)
		if err != nil {
			log.Error("Failed to set secret %s: %v", key, err)
		} else {
			log.Success("Secret %s set in %s", key, s.storeName)
		}
	}
}

func (s secretsServerlessStore) get(ctx context.Context, key string, log *shared.Logger) {
	secrets, err := s.provider.GetSecrets(ctx, s.appName)
	if err != nil {
		log.Error("Failed to get secrets: %v", err)

		return
	}

	val, ok := secrets[key]
	if !ok {
		log.Warn("Secret %s not found", key)

		return
	}

	// Intentional plaintext sink: 'secrets get' is the canonical
	// way to retrieve a value. Do NOT route through sensitive.Printf
	// — that would scrub registered values and break the command.
	fmt.Printf("%s=%s\n", key, val)
}

func (s secretsServerlessStore) list(ctx context.Context, log *shared.Logger) {
	secrets, err := s.provider.GetSecrets(ctx, s.appName)
	if err != nil {
		log.Error("Failed to list secrets: %v", err)

		return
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
}

func (s secretsServerlessStore) unset(ctx context.Context, keys []string, log *shared.Logger) {
	for _, key := range keys {
		err := s.provider.UnsetSecret(ctx, s.appName, key)
		if err != nil {
			log.Error("Failed to unset secret %s: %v", key, err)
		} else {
			log.Success("Secret %s removed from %s", key, s.storeName)
		}
	}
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
	srv, err := deps.openSSH()
	if err != nil {
		log.Error("Failed to initialize server connection: %v", err)

		return secretsVPSStore{srv: nil, host: "", appName: appName}, exitWith(1)
	}

	deploymentServer, err := srv.GetDeploymentServer()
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

	switch action {
	case secretsActionSet:
		store.set(ctx, args, log)
	case secretsActionGet:
		store.get(ctx, args[0], log)
	case secretsActionList:
		store.list(ctx, log)
	case secretsActionUnset:
		store.unset(ctx, args, log)
	default:
		// Only the four actions above are wired to subcommands.
	}

	return nil
}

func (s secretsVPSStore) set(ctx context.Context, args []string, log *shared.Logger) {
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			log.Warn("Invalid format for '%s', expected KEY=VALUE", arg)

			continue
		}

		daemonCmd := secretsDaemonSetCmd(s.appName, key)

		output, err := s.srv.ExecuteCommandWithStdin(ctx, s.host, daemonCmd, strings.NewReader(value), nil)
		if err != nil {
			log.Error("Failed to set secret %s: %v\nOutput: %s", key, err, output)
		} else {
			log.Success(" Secret %s set", key)
		}
	}
}

func (s secretsVPSStore) get(ctx context.Context, key string, log *shared.Logger) {
	daemonCmd := secretsDaemonKeyCmd(secretsActionGet, s.appName, key)

	output, err := s.srv.ExecuteCommand(ctx, s.host, daemonCmd, nil)
	if err != nil {
		log.Error("Failed to get secret %s: %v\nOutput: %s", key, err, output)

		return
	}

	fmt.Printf("%s=%s\n", key, strings.TrimSpace(output))
}

func (s secretsVPSStore) list(ctx context.Context, log *shared.Logger) {
	daemonCmd := secretsDaemonCmd(secretsActionList, s.appName)

	output, err := s.srv.ExecuteCommand(ctx, s.host, daemonCmd, nil)
	if err != nil {
		log.Error("Failed to list secrets: %v\nOutput: %s", err, output)

		return
	}

	fmt.Printf("Secrets for %s:\n%s\n", s.appName, output)
}

func (s secretsVPSStore) unset(ctx context.Context, keys []string, log *shared.Logger) {
	for _, key := range keys {
		daemonCmd := secretsDaemonKeyCmd(secretsActionUnset, s.appName, key)

		output, err := s.srv.ExecuteCommand(ctx, s.host, daemonCmd, nil)
		if err != nil {
			log.Error("Failed to unset secret %s: %v\nOutput: %s", key, err, output)
		} else {
			log.Success("✅ Secret %s removed", key)
		}
	}
}

func runSecretsLoad(filename, environment string, deps remoteCommandDeps) error {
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

	return runSecretAction(secretsActionSet, secrets, environment, deps)
}

// secretsParseEnvLines keeps the KEY=VALUE lines of a .env file, skipping
// blanks, comments and DOPPLER_* keys.
func secretsParseEnvLines(data string) []string {
	var secrets []string

	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Handle basic KEY=VALUE parsing.
		key, _, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}

		if strings.HasPrefix(strings.TrimSpace(key), "DOPPLER_") {
			continue
		}

		secrets = append(secrets, line)
	}

	return secrets
}

func runSecretsSync(environment string, deps remoteCommandDeps) error {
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

	if target == targetVPS {
		return secretsSyncVPS(cfg.App.Name, local, log, deps)
	}

	if target != targetServerless {
		log.Error("`secrets sync` is supported for serverless and vps targets (got: %s)", target)

		return exitWith(1)
	}

	return secretsSyncServerless(cfg, local, log, deps)
}

func secretsSyncVPS(appName string, local map[string]string, log *shared.Logger, deps remoteCommandDeps) error {
	log.Info("Syncing %d secret(s) to VPS NextDeploy Daemon...", len(local))

	store, err := secretsConnectVPS(log, deps, appName)
	if err != nil {
		return err
	}
	defer secretsCloseSSH(store.srv, log)

	ctx, cancel := context.WithTimeout(context.Background(), secretsVPSSyncTimeout)
	defer cancel()

	for key, value := range local {
		daemonCmd := secretsDaemonSetCmd(appName, key)

		_, err = store.srv.ExecuteCommandWithStdin(ctx, store.host, daemonCmd, strings.NewReader(value), nil)
		if err != nil {
			log.Error("Failed to set secret %s: %v", key, err)
		} else {
			log.Success("Secret %s synced to VPS", key)
		}
	}

	log.Success("All secrets synced to VPS successfully")

	return nil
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

	for key, value := range local {
		err = store.provider.SetSecret(ctx, store.appName, key, value)
		if err != nil {
			log.Error("Failed to set secret %s: %v", key, err)
		} else {
			log.Success("Secret %s synced", key)
		}
	}

	log.Success("All secrets synced successfully")

	return nil
}
