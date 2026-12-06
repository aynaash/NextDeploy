package daemon

import (
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aynaash/nextdeploy/v2/daemon/internal/wire"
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
	// defaultSecretsDir is the root-only secret store on a server. A handler
	// whose secretsDir is empty uses it.
	defaultSecretsDir = "/opt/nextdeploy/secrets" // #nosec G101 -- a directory path, not a credential.
	// envFileOwner is the service user that must read the rendered env file.
	envFileOwner = "nextdeploy"
)

// Secrets actions accepted by handleSecrets; the names are the wire values.
const (
	secretsActionSet   = "set"
	secretsActionGet   = "get"
	secretsActionUnset = "unset"
	secretsActionList  = "list"
)

// secretsStoreDir is where this handler keeps per-app secret files.
func (ch *CommandHandler) secretsStoreDir() string {
	if ch.secretsDir == "" {
		return defaultSecretsDir
	}

	return ch.secretsDir
}

func (ch *CommandHandler) handleSecrets(args map[string]any) wire.Response {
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
	chownErr := chownToUser(envPath, envFileOwner)
	if chownErr != nil {
		log.Printf("[secrets] Warning: %v", chownErr)
	}

	return nil
}

func (ch *CommandHandler) syncAppSecrets(appName string) error {
	currentLink := filepath.Join(ch.dirs().apps, appName, "current")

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

func (ch *CommandHandler) setSecret(appName string, args map[string]any) wire.Response {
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

func (ch *CommandHandler) getSecret(appName string, args map[string]any) wire.Response {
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

func (ch *CommandHandler) unsetSecret(appName string, args map[string]any) wire.Response {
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

func (ch *CommandHandler) listSecrets(appName string) wire.Response {
	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return secretsFailure(fmt.Sprintf(errLoadSecrets, err))
	}

	return secretsSuccess(strings.Join(slices.Sorted(maps.Keys(secrets)), "\n"))
}

// chownToUser gives path to username and that user's primary group, the
// equivalent of `chown user:group path` for a user whose group shares its
// name. It looks the user up instead of running a chown binary, so it does not
// depend on PATH, and its error says which step failed.
func chownToUser(path, username string) error {
	owner, err := user.Lookup(username)
	if err != nil {
		return fmt.Errorf("chown %s: look up user %s: %w", path, username, err)
	}

	uid, gid, err := numericOwner(owner)
	if err != nil {
		return fmt.Errorf("chown %s: %w", path, err)
	}

	err = os.Chown(path, uid, gid)
	if err != nil {
		return fmt.Errorf("chown %s to %s: %w", path, username, err)
	}

	return nil
}

// numericOwner parses a looked-up user's uid and primary gid.
func numericOwner(owner *user.User) (uid, gid int, err error) {
	uid, err = strconv.Atoi(owner.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("user %s has a non-numeric uid %q: %w", owner.Username, owner.Uid, err)
	}

	gid, err = strconv.Atoi(owner.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("user %s has a non-numeric gid %q: %w", owner.Username, owner.Gid, err)
	}

	return uid, gid, nil
}

func (ch *CommandHandler) loadSecrets(appName string) (map[string]string, error) {
	path := filepath.Join(ch.secretsStoreDir(), appName+".json")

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

func (ch *CommandHandler) saveSecrets(appName string, secrets map[string]string) error {
	dir := ch.secretsStoreDir()

	err := os.MkdirAll(dir, secretsDirPerm)
	if err != nil {
		return fmt.Errorf("create secrets dir: %w", err)
	}

	path := filepath.Join(dir, appName+".json")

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
func secretsFailure(message string) wire.Response {
	return wire.Response{Success: false, Message: message, Data: nil}
}

// secretsSuccess is a successful secrets response carrying message.
func secretsSuccess(message string) wire.Response {
	return wire.Response{Success: true, Message: message, Data: nil}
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
