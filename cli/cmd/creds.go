package cmd

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/AlecAivazis/survey/v2"
	"github.com/spf13/cobra"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/credstore"
)

// credsCmdName is the command's name, shared by Use, the logger and the explain text.
const credsCmdName = "creds"

// credsExitUsage is the exit code for bad input: an unknown or conflicting
// provider, a bad --server name, or a required field left blank.
const credsExitUsage = 2

// credsListUse is the `creds list` subcommand name.
const credsListUse = "list"

var (
	errCredsConflictingProvider = errors.New("conflicting provider argument")
	errCredsProviderRequired    = errors.New(
		"provider is required (cloudflare, aws, vps); e.g. 'nextdeploy creds set vps'")
	errCredsUnknownProvider   = errors.New("unknown provider")
	errCredsServerNeedsVPS    = errors.New(`--server is only supported with provider "vps"`)
	errCredsInvalidServerName = errors.New("invalid server name")
)

type credField struct {
	Key      string
	Label    string
	Required bool
	Hidden   bool
}

// credsSchema returns the fields stored for provider, or nil if the provider
// is unknown.
func credsSchema(provider string) []credField {
	switch provider {
	case providerCloudflare:
		return []credField{
			{Key: "api_token", Label: "Cloudflare API token", Required: true, Hidden: true},
			{Key: "account_id", Label: "Cloudflare account ID", Required: true, Hidden: false},
			{Key: "r2_access_key_id", Label: "R2 access key ID (optional, for R2 uploads)", Required: false, Hidden: false},
			{Key: "r2_secret_key", Label: "R2 secret access key (optional, for R2 uploads)", Required: false, Hidden: true},
		}
	case providerAWS:
		return []credField{
			{Key: "access_key_id", Label: "AWS access key ID", Required: true, Hidden: false},
			{Key: "secret_access_key", Label: "AWS secret access key", Required: true, Hidden: true},
			{Key: "session_token", Label: "AWS session token (optional)", Required: false, Hidden: true},
		}
	case targetVPS:
		return []credField{
			{Key: "host", Label: "VPS host / IP address", Required: true, Hidden: false},
			{Key: "username", Label: "SSH username (optional)", Required: false, Hidden: false},
			{
				Key:      "key_path",
				Label:    "SSH private key path (optional, e.g. ~/.ssh/id_ed25519)",
				Required: false,
				Hidden:   false,
			},
			{Key: "key_passphrase", Label: "SSH key passphrase (optional)", Required: false, Hidden: true},
		}
	default:
		return nil
	}
}

// newCredsCmd returns a fresh `creds` command with its set, clear and list
// subcommands.
func newCredsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   credsCmdName,
		Short: "Manage cloud-provider and VPS credentials in the encrypted credstore",
		Long: `Stores cloud-provider and VPS server credentials in an AES-GCM encrypted file under
~/.nextdeploy/credstore/. Per-machine, mode 0600. Use this instead of
committing keys or VPS IPs to nextdeploy.yml or relying on shell-exported env vars.

Resolution order at runtime: env vars → credstore → nextdeploy.yml.`,
	}

	cmd.AddCommand(newCredsSetCmd())
	cmd.AddCommand(newCredsClearCmd())
	cmd.AddCommand(newCredsListCmd())
	registerExplain(cmd, credsExplanation())

	return cmd
}

func credsLogger() *shared.Logger {
	return shared.PackageLogger(credsCmdName, "🔒 CREDS")
}

// credsAddTargetFlags binds --provider and --server, which set and clear share.
func credsAddTargetFlags(cmd *cobra.Command, providerFlag, serverFlag *string) {
	cmd.Flags().StringVar(providerFlag, "provider", "", "provider name (cloudflare, aws, vps)")
	cmd.Flags().StringVar(serverFlag, "server", "",
		"VPS server name from nextdeploy.yml (for multi-server vps entries)")
}

func resolveCredsTarget(providerFlag, serverFlag string, args []string) (provider, storeKey string, err error) {
	provider, err = credsResolveProvider(providerFlag, args)
	if err != nil {
		return "", "", err
	}

	storeKey, err = credsResolveStoreKey(provider, serverFlag)
	if err != nil {
		return "", "", err
	}

	return provider, storeKey, nil
}

// credsResolveProvider picks the provider from --provider or the positional
// argument. Both may be given only if they agree.
func credsResolveProvider(providerFlag string, args []string) (string, error) {
	flagVal := strings.ToLower(strings.TrimSpace(providerFlag))

	var argVal string
	if len(args) > 0 {
		argVal = strings.ToLower(strings.TrimSpace(args[0]))
	}

	if flagVal != "" && argVal != "" && flagVal != argVal {
		return "", fmt.Errorf("%w %q and --provider %q", errCredsConflictingProvider, argVal, flagVal)
	}

	provider := flagVal
	if provider == "" {
		provider = argVal
	}

	if provider == "" {
		return "", errCredsProviderRequired
	}

	if credsSchema(provider) == nil {
		return "", fmt.Errorf("%w %q (supported: cloudflare, aws, vps)", errCredsUnknownProvider, provider)
	}

	return provider, nil
}

// credsResolveStoreKey returns the credstore key: the provider itself, or a
// per-server key when --server names a VPS server.
func credsResolveStoreKey(provider, serverFlag string) (string, error) {
	srv := strings.TrimSpace(serverFlag)
	if srv == "" {
		return provider, nil
	}

	if provider != targetVPS {
		return "", errCredsServerNeedsVPS
	}

	// ServerCredstoreKey would turn these into "-" anyway. Rejecting them here
	// means "../prod" fails loudly instead of being saved as "vps-prod".
	if strings.Contains(srv, "/") || strings.Contains(srv, `\`) || strings.Contains(srv, "..") {
		return "", fmt.Errorf("%w %q", errCredsInvalidServerName, srv)
	}

	key := config.ServerCredstoreKey(srv)
	if key == "" {
		return "", fmt.Errorf("%w %q", errCredsInvalidServerName, srv)
	}

	return key, nil
}

func newCredsSetCmd() *cobra.Command {
	var providerFlag, serverFlag string

	cmd := &cobra.Command{
		Use:   "set [provider]",
		Short: "Store credentials for a provider or VPS server (interactive)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return runCredsSet(providerFlag, serverFlag, args, promptCredential)
		},
	}
	credsAddTargetFlags(cmd, &providerFlag, &serverFlag)

	return cmd
}

// credsPromptFunc asks for one credential field and returns the trimmed
// answer. promptCredential is the interactive implementation; tests pass fakes.
type credsPromptFunc func(field credField, label string) (string, error)

func runCredsSet(providerFlag, serverFlag string, args []string, ask credsPromptFunc) error {
	log := credsLogger()

	provider, storeKey, err := resolveCredsTarget(providerFlag, serverFlag, args)
	if err != nil {
		log.Error("%v", err)

		return exitWith(credsExitUsage)
	}

	schema := credsSchema(provider)

	fields := credsLoadExisting(log, storeKey)

	err = credsAskFields(log, schema, fields, ask)
	if err != nil {
		return err
	}

	err = credstore.Save(storeKey, fields)
	if err != nil {
		log.Error("save failed: %v", err)

		return exitWith(1)
	}

	log.Success("Stored %d field(s) for %q", len(fields), storeKey)

	return nil
}

// credsLoadExisting returns a copy of the fields already stored under
// storeKey, so `creds set` can keep values the user leaves blank. A missing
// entry starts empty; an unreadable one also starts empty (it is about to be
// overwritten) but is reported, so a corrupt store doesn't vanish silently.
func credsLoadExisting(log *shared.Logger, storeKey string) map[string]string {
	fields := map[string]string{}

	existing, err := credstore.Load(storeKey)
	if err != nil {
		if !errors.Is(err, credstore.ErrNotFound) {
			log.Warn("could not read stored credentials for %q, starting fresh: %v", storeKey, err)
		}

		return fields
	}

	maps.Copy(fields, existing)

	return fields
}

// credsAskFields prompts for every field in schema and writes the answers
// into fields. A blank answer keeps the stored value.
func credsAskFields(log *shared.Logger, schema []credField, fields map[string]string, ask credsPromptFunc) error {
	for _, field := range schema {
		label := field.Label
		if fields[field.Key] != "" {
			label += " (leave blank to keep existing)"
		}

		val, err := ask(field, label)
		if err != nil {
			log.Error("input error: %v", err)

			return exitWith(1)
		}

		// Blank input keeps the stored value.
		if val == "" && fields[field.Key] != "" {
			continue
		}

		if val == "" && field.Required {
			log.Error("%s is required", field.Label)

			return exitWith(credsExitUsage)
		}

		if val != "" {
			fields[field.Key] = val
		}
	}

	return nil
}

func newCredsClearCmd() *cobra.Command {
	var providerFlag, serverFlag string

	cmd := &cobra.Command{
		Use:   "clear [provider]",
		Short: "Remove stored credentials for a provider or VPS server",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return runCredsClear(providerFlag, serverFlag, args)
		},
	}
	credsAddTargetFlags(cmd, &providerFlag, &serverFlag)

	return cmd
}

func runCredsClear(providerFlag, serverFlag string, args []string) error {
	log := credsLogger()

	_, storeKey, err := resolveCredsTarget(providerFlag, serverFlag, args)
	if err != nil {
		log.Error("%v", err)

		return exitWith(credsExitUsage)
	}

	err = credstore.Delete(storeKey)
	if err != nil {
		log.Error("delete failed: %v", err)

		return exitWith(1)
	}

	log.Success("Cleared credentials for %q", storeKey)

	return nil
}

func newCredsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   credsListUse,
		Short: "List providers with stored credentials (names only, never values)",
		RunE: func(_ *cobra.Command, _ []string) error {
			return runCredsList()
		},
	}
}

func runCredsList() error {
	log := credsLogger()

	providers, err := credstore.List()
	if err != nil {
		log.Error("list failed: %v", err)

		return exitWith(1)
	}

	if len(providers) == 0 {
		fmt.Println("(no credentials stored)")

		return nil
	}

	slices.Sort(providers)
	fmt.Println("Stored credentials:")

	for _, provider := range providers {
		var creds map[string]string

		creds, err = credstore.Load(provider)
		if err != nil {
			fmt.Printf("  %s — error: %v\n", provider, err)

			continue
		}

		keys := slices.Sorted(maps.Keys(creds))
		fmt.Printf("  %s: %s\n", provider, strings.Join(keys, ", "))
	}

	return nil
}

// promptCredential asks for one field, masking the input if the field is
// hidden.
func promptCredential(field credField, label string) (string, error) {
	var (
		ans    string
		prompt survey.Prompt
	)
	if field.Hidden {
		prompt = &survey.Password{Message: label}
	} else {
		prompt = &survey.Input{Message: label}
	}

	err := survey.AskOne(prompt, &ans)
	if err != nil {
		return "", fmt.Errorf("prompt %q: %w", field.Key, err)
	}

	return strings.TrimSpace(ans), nil
}
