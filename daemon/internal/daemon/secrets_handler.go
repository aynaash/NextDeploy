package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
)

const (
	errMissingKey  = "missing 'key' argument"
	errLoadSecrets = "failed to load secrets: %v"
	// secretsMsgMissingAppName is the wire message for a secrets call with no app.
	secretsMsgMissingAppName = "missing 'appName' argument"
	// renderedEnvFileName is the systemd EnvironmentFile= the daemon renders per release.
	renderedEnvFileName = ".env.nextdeploy"
	// secretsDirPerm keeps the secret store readable by root only.
	secretsDirPerm os.FileMode = 0o700
	// secretsFilePerm keeps secret files and rendered env files root-only.
	secretsFilePerm os.FileMode = 0o600
)

// Secrets actions accepted by handleSecrets; the names are the wire values.
const (
	secretsActionSet   = "set"
	secretsActionGet   = "get"
	secretsActionUnset = "unset"
	secretsActionList  = "list"
)

// secretsDir is a var (not const) so tests can point the store at a temp dir.
// #nosec G101
var secretsDir = "/opt/nextdeploy/secrets" //nolint:gochecknoglobals // test seam: tests point the store at a temp dir.

func (ch *CommandHandler) handleSecrets(args map[string]any) types.Response {
	action, found := StringArg(args, "action")
	if !found {
		return secretsFailure("missing 'action' argument")
	}

	appName, found := StringArg(args, "appName")
	if !found {
		return secretsFailure(secretsMsgMissingAppName)
	}

	err := validateAppName(appName)
	if err != nil {
		return secretsFailure(err.Error())
	}

	switch action {
	case secretsActionSet:
		return ch.setSecret(appName, args)
	case secretsActionGet:
		return ch.getSecret(appName, args)
	case secretsActionUnset:
		return ch.unsetSecret(appName, args)
	case secretsActionList:
		return ch.listSecrets(appName)
	default:
		return secretsFailure("unknown secrets action: " + action)
	}
}

func (ch *CommandHandler) renderEnvFile(appName, dir string, extra map[string]string) error {
	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return fmt.Errorf("load secrets for %s: %w", appName, err)
	}

	for key, value := range extra {
		if value != "" {
			secrets[key] = value
		}
	}

	if len(secrets) == 0 {
		return nil
	}

	envPath := filepath.Join(dir, renderedEnvFileName)

	err = os.WriteFile(envPath, []byte(formatEnvFile(secrets)), secretsFilePerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", envPath, err)
	}

	// The app runs as nextdeploy and must read its env file. A failed chown is
	// logged, not fatal: systemd reads EnvironmentFile= as root before dropping
	// privileges, so the service still starts.
	//nolint:gosec // G204: fixed ownership argument and a resolved system chown binary.
	chownErr := exec.CommandContext(context.Background(), resolveTool("chown"), "nextdeploy:nextdeploy", envPath).Run()
	if chownErr != nil {
		log.Printf("[secrets] Warning: chown %s: %v", envPath, chownErr)
	}

	return nil
}

func (ch *CommandHandler) syncAppSecrets(appName string) error {
	currentLink := filepath.Join(appsDir, appName, "current")

	_, err := os.Stat(currentLink)
	if os.IsNotExist(err) {
		return nil
	}

	releaseDir, err := filepath.EvalSymlinks(currentLink)
	if err != nil {
		releaseDir = currentLink
	}

	err = ch.renderEnvFile(appName, releaseDir, nil)
	if err != nil {
		return err
	}
	// Units are named nextdeploy-{app}-{releaseID}.service — resolve via
	// findActiveService instead of restarting the bare app name.
	serviceName, err := ch.findActiveService(appName)
	if err != nil {
		return fmt.Errorf("no active service for %s: %w", appName, err)
	}

	log.Printf("[secrets] Updated %s/.env.nextdeploy, restarting %s...", releaseDir, serviceName)

	return ch.processManager.RestartService(serviceName)
}

func (ch *CommandHandler) setSecret(appName string, args map[string]any) types.Response {
	key, found := StringArg(args, "key")
	if !found {
		return secretsFailure(errMissingKey)
	}

	value, found := StringArg(args, "value")
	if !found {
		return secretsFailure("missing 'value' argument")
	}

	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return secretsFailure(fmt.Sprintf(errLoadSecrets, err))
	}

	secrets[key] = value

	err = ch.saveSecrets(appName, secrets)
	if err != nil {
		return secretsFailure(fmt.Sprintf("failed to save secrets: %v", err))
	}

	err = ch.syncAppSecrets(appName)
	if err != nil {
		return secretsSuccess(fmt.Sprintf("secret set but sync failed: %v", err))
	}

	return secretsSuccess(fmt.Sprintf("secret %s set successfully", key))
}

func (ch *CommandHandler) getSecret(appName string, args map[string]any) types.Response {
	key, found := StringArg(args, "key")
	if !found {
		return secretsFailure(errMissingKey)
	}

	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return secretsFailure(fmt.Sprintf(errLoadSecrets, err))
	}

	value, exists := secrets[key]
	if !exists {
		return secretsFailure(fmt.Sprintf("secret %s not found", key))
	}

	return secretsSuccess(value)
}

func (ch *CommandHandler) unsetSecret(appName string, args map[string]any) types.Response {
	key, found := StringArg(args, "key")
	if !found {
		return secretsFailure(errMissingKey)
	}

	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return secretsFailure(fmt.Sprintf(errLoadSecrets, err))
	}

	if _, exists := secrets[key]; !exists {
		return secretsFailure(fmt.Sprintf("secret %s not found", key))
	}

	delete(secrets, key)

	err = ch.saveSecrets(appName, secrets)
	if err != nil {
		return secretsFailure(fmt.Sprintf("failed to save secrets: %v", err))
	}

	// Hot-reload application environment.
	err = ch.syncAppSecrets(appName)
	if err != nil {
		return secretsSuccess(fmt.Sprintf("secret unset but sync failed: %v", err))
	}

	return secretsSuccess(fmt.Sprintf("secret %s unset successfully", key))
}

func (ch *CommandHandler) listSecrets(appName string) types.Response {
	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return secretsFailure(fmt.Sprintf(errLoadSecrets, err))
	}

	return secretsSuccess(strings.Join(slices.Sorted(maps.Keys(secrets)), "\n"))
}

func (*CommandHandler) loadSecrets(appName string) (map[string]string, error) {
	path := filepath.Join(secretsDir, appName+".json")

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}

		return nil, fmt.Errorf("read secrets for %s: %w", appName, err)
	}

	var secrets map[string]string

	err = json.Unmarshal(data, &secrets)
	if err != nil {
		return nil, fmt.Errorf("parse secrets for %s: %w", appName, err)
	}

	return secrets, nil
}

func (*CommandHandler) saveSecrets(appName string, secrets map[string]string) error {
	err := os.MkdirAll(secretsDir, secretsDirPerm)
	if err != nil {
		return fmt.Errorf("create secrets dir: %w", err)
	}

	path := filepath.Join(secretsDir, appName+".json")

	data, err := json.MarshalIndent(secrets, "", "  ")
	if err != nil {
		return fmt.Errorf("encode secrets for %s: %w", appName, err)
	}

	err = os.WriteFile(path, data, secretsFilePerm)
	if err != nil {
		return fmt.Errorf("write secrets for %s: %w", appName, err)
	}

	return nil
}

// secretsFailure is a failed secrets response carrying message.
func secretsFailure(message string) types.Response {
	return types.Response{Success: false, Message: message, Data: nil}
}

// secretsSuccess is a successful secrets response carrying message.
func secretsSuccess(message string) types.Response {
	return types.Response{Success: true, Message: message, Data: nil}
}

// formatEnvFile renders secrets as sorted KEY="value" lines for systemd.
func formatEnvFile(secrets map[string]string) string {
	var builder strings.Builder

	for _, key := range slices.Sorted(maps.Keys(secrets)) {
		fmt.Fprintf(&builder, "%s=%s\n", key, quoteEnvValue(secrets[key]))
	}

	return builder.String()
}

// quoteEnvValue wraps a secret value so that it is safely consumed by
// systemd's EnvironmentFile= parser. systemd recognizes the escapes \\, \",
// \n and \r inside double-quoted values, so we escape those four characters
// and wrap the result in double quotes.
func quoteEnvValue(value string) string {
	replacer := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"\n", `\n`,
		"\r", `\r`,
	)

	return `"` + replacer.Replace(value) + `"`
}
