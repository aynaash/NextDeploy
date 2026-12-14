package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/aynaash/nextdeploy/v3/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v3/shared/caddy"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	sharedfs "github.com/aynaash/nextdeploy/v3/shared/fs"
)

const (
	errMissingKey  = "missing 'key' argument"
	errLoadSecrets = "failed to load secrets: %v"
	// secretsMsgMissingAppName is the wire message for a secrets call with no app.
	secretsMsgMissingAppName = "missing 'appName' argument"
	// renderedEnvFileName is where older daemons rendered each release's
	// EnvironmentFile= (inside the release dir). Only removed now.
	renderedEnvFileName = ".env.nextdeploy"
	// secretsDirPerm keeps the secret store readable by root only.
	secretsDirPerm os.FileMode = 0o700
	// secretsFilePerm keeps secret files and rendered env files root-only.
	secretsFilePerm os.FileMode = 0o600
	// defaultSecretsDir is the root-only secret store on a server. A handler
	// whose secretsDir is empty uses it.
	defaultSecretsDir = "/opt/nextdeploy/secrets" // #nosec G101 -- a directory path, not a credential.
	// envFileOwner is the service account that runs apps and owns releases.
	envFileOwner = "nextdeploy"
	// dopplerTokenEnv carries the ship-time Doppler service token to the
	// app's `doppler run` wrapper through the rendered env file.
	dopplerTokenEnv = "DOPPLER_TOKEN"
	// legacyEnvMaxBytes bounds reading a legacy <release>/.env.nextdeploy file.
	legacyEnvMaxBytes = 1 << 20
	// argDeferRestart ("true") makes a set or unset only change the store:
	// the running release keeps its env file and is not restarted, and the
	// change applies when the next release starts. `nextdeploy ship` writes
	// secrets this way just before it activates the new release.
	argDeferRestart = "deferRestart"
)

var errLegacyEnvNotRegular = errors.New("legacy env file is not a regular file")

// Secrets actions accepted by handleSecrets; the names are the wire values.
const (
	secretsActionSet   = "set"
	secretsActionGet   = "get"
	secretsActionUnset = "unset"
	secretsActionList  = "list"
	// secretsActionChecksum returns a SHA-256 of the app's secrets (names
	// and values) and never the values themselves. `nextdeploy secrets
	// --all` compares it across servers to catch one that missed a change.
	secretsActionChecksum = "checksum"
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
	case secretsActionSet, secretsActionUnset:
		return ch.changeSecret(appName, action, args)
	case secretsActionGet:
		return ch.getSecret(appName, args)
	case secretsActionList:
		return ch.listSecrets(appName)
	case secretsActionChecksum:
		return ch.checksumSecrets(appName, args)
	default:
		return secretsFailure("unknown secrets action: " + action)
	}
}

// changeSecret runs a set or unset under the app's deploy lock. Both rewrite
// the store, re-render the current release's env file and restart its unit:
// run during a ship they could restart the release being replaced, or lose
// the write to the env file activation renders. get, list and checksum only
// read, so they stay lock-free.
func (ch *CommandHandler) changeSecret(appName, action string, args map[string]any) wire.Response {
	release, acquired := ch.deployLocks.tryAcquire(appName)
	if !acquired {
		return secretsFailure(ch.deployLocks.refusal(appName))
	}
	defer release()

	if action == secretsActionSet {
		return ch.setSecret(appName, args)
	}

	return ch.unsetSecret(appName, args)
}

// renderedEnvDirName is the subdirectory of the secret store that holds the
// rendered per-release env files.
const renderedEnvDirName = "rendered"

// renderedEnvPath is the systemd EnvironmentFile= for one release:
// <secret store>/rendered/<app>/<releaseID>.env. It sits in the root-only
// secret store, outside anything the app user can write. systemd reads it as
// root before dropping privileges, so the app never needs to read it.
func (ch *CommandHandler) renderedEnvPath(appName, releaseID string) string {
	return renderedEnvPathIn(ch.secretsStoreDir(), appName, releaseID)
}

// renderedEnvPathIn is renderedEnvPath for a given secret store.
func renderedEnvPathIn(secretsDir, appName, releaseID string) string {
	return filepath.Join(secretsDir, renderedEnvDirName, appName, releaseID+".env")
}

// renderEnvFile writes the app's secrets (plus non-empty extra values) to the
// release's env file in the secret store. It used to write
// <releaseDir>/.env.nextdeploy with os.WriteFile and os.Chown, both of which
// follow symlinks: the app user, who can write its release dir, could plant
// a link there and have the root daemon write secrets into, truncate and
// chown any file. Now the file is created as a fresh temp file in a
// root-only directory and renamed into place (rename replaces a link, never
// writes through it), and any legacy file or link in the release is unlinked.
func (ch *CommandHandler) renderEnvFile(appName, releaseDir string, extra map[string]string) error {
	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return fmt.Errorf("load secrets for %s: %w", appName, err)
	}

	// The DNS API token is for Caddy only (caddy_dns.go): the app never
	// needs it, so it stays out of the app's environment.
	delete(secrets, caddy.DNSTokenSecret)
	// The Doppler runtime token reaches the app as DOPPLER_TOKEN (an extra
	// from runtimeDopplerToken), never under its store name.
	delete(secrets, config.DopplerRuntimeTokenSecret)

	for key, value := range extra {
		if value != "" {
			secrets[key] = value
		}
	}

	dropUnitReservedKeys(appName, secrets)

	removeLegacyEnvFile(releaseDir)

	envPath := ch.renderedEnvPath(appName, filepath.Base(releaseDir))

	if len(secrets) == 0 {
		// EnvironmentFile=- tolerates absence; a stale file would keep
		// serving secrets that were unset.
		err = os.Remove(envPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove stale %s: %w", envPath, err)
		}

		return nil
	}

	return writeRootOnlyFile(envPath, []byte(formatEnvFile(secrets)))
}

// unitReservedEnvKeys returns the variables the unit sets with Environment=
// (systemdServiceUnitTemplate). systemd lets EnvironmentFile= override
// Environment=, so a secret HOSTNAME=0.0.0.0 would bind Node to every
// interface and bypass Caddy, and a secret PORT would move it off the port
// Caddy and the sidecar route to.
func unitReservedEnvKeys() []string {
	return []string{"PORT", "HOSTNAME"}
}

// dropUnitReservedKeys removes unitReservedEnvKeys from secrets, logging
// each one it drops.
func dropUnitReservedKeys(appName string, secrets map[string]string) {
	for _, key := range unitReservedEnvKeys() {
		_, found := secrets[key]
		if !found {
			continue
		}

		delete(secrets, key)
		log.Printf("[secrets] Ignoring %s's secret %s: the daemon sets it, and it keeps Node on loopback "+
			"behind Caddy", appName, key)
	}
}

// removeLegacyEnvFile unlinks <releaseDir>/.env.nextdeploy left by older
// daemons. Unlink never follows a symlink, so a planted link is removed and
// its target is left alone.
func removeLegacyEnvFile(releaseDir string) {
	legacy := filepath.Join(releaseDir, renderedEnvFileName)

	err := os.Remove(legacy)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("[secrets] Warning: remove legacy %s: %v", legacy, err)
	}
}

// writeRootOnlyFile atomically writes content to path with mode 0600,
// creating missing parent directories 0700. The temp file is created with
// O_EXCL (os.CreateTemp), so it is always a new regular file, and rename(2)
// replaces whatever sits at path (a symlink included) without following it.
func writeRootOnlyFile(path string, content []byte) error {
	dir := filepath.Dir(path)

	err := os.MkdirAll(dir, secretsDirPerm)
	if err != nil {
		return fmt.Errorf("write %s: create %s: %w", path, dir, err)
	}

	// WriteFileAtomic also fsyncs dir after the rename. Without that a power
	// loss could undo the rename and leave the old file (or none) in place.
	err = sharedfs.WriteFileAtomic(path, content, secretsFilePerm, sharedfs.AtomicOptions{
		TempPattern: ".env-*",
		Prepare:     nil,
		Check:       nil,
	})
	if err != nil {
		return fmt.Errorf("write root-only file: %w", err)
	}

	return nil
}

// syncAppSecrets re-renders the live release's env file from secrets (the
// store just saved) and restarts its unit.
func (ch *CommandHandler) syncAppSecrets(appName string, secrets map[string]string) error {
	currentLink := filepath.Join(ch.dirs().apps, appName, "current")

	_, err := os.Stat(currentLink)
	if os.IsNotExist(err) {
		return nil
	}

	releaseDir, err := filepath.EvalSymlinks(currentLink)
	if err != nil {
		releaseDir = currentLink
	}

	envPath := ch.renderedEnvPath(appName, filepath.Base(releaseDir))

	// DOPPLER_TOKEN is the stored runtime token (secrets.doppler.runtime).
	// A token given with --dopplerToken at ship time is not in the store:
	// activation added it as an extra. Carry that one over from the current
	// file (or from a legacy <release>/.env.nextdeploy left by an older
	// daemon before renderEnvFile unlinks it), or the restart below runs
	// `doppler run` without a token and the app loses its secrets.
	token := secrets[config.DopplerRuntimeTokenSecret]
	if token == "" {
		token = renderedEnvValue(envPath, dopplerTokenEnv)
	}

	if token == "" {
		token = legacyDopplerToken(releaseDir)
	}

	extra := map[string]string{dopplerTokenEnv: token}

	err = ch.renderEnvFile(appName, releaseDir, extra)
	if err != nil {
		return err
	}
	// Units are named nextdeploy-{app}-{releaseID}.service — resolve via
	// findActiveService instead of restarting the bare app name.
	serviceName, err := ch.findActiveService(appName)
	if err != nil {
		return fmt.Errorf("no active service for %s: %w", appName, err)
	}

	// A unit written by an older daemon still reads the env file from the
	// release dir; point it at the secret store before restarting.
	migrated, err := ch.processManager.MigrateEnvFileLine(serviceName, envPath)
	if err != nil {
		return err
	}

	if migrated {
		err = ch.processManager.reloadDaemon(context.Background())
		if err != nil {
			return err
		}
	}

	log.Printf("[secrets] Updated %s, restarting %s...", envPath, serviceName)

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

	stored, exists := secrets[key]
	if exists && stored == value {
		// Nothing to write and nothing to restart. `nextdeploy ship` counts
		// this answer as unchanged.
		return secretsSuccess(fmt.Sprintf("secret %s unchanged", key))
	}

	secrets[key] = value

	err = ch.saveSecrets(appName, secrets)
	if err != nil {
		return secretsFailure(fmt.Sprintf("failed to save secrets: %v", err))
	}

	if deferRestart(args) {
		return secretsSuccess(fmt.Sprintf("secret %s stored; it applies when the next release starts", key))
	}

	err = ch.syncAppSecrets(appName, secrets)
	if err != nil {
		return secretsSuccess(fmt.Sprintf("secret set but sync failed: %v", err))
	}

	return secretsSuccess(fmt.Sprintf("secret %s set successfully", key))
}

// deferRestart reports whether a set or unset asked to leave the running
// release alone (argDeferRestart).
func deferRestart(args map[string]any) bool {
	value, _ := StringArg(args, argDeferRestart)

	return value == "true"
}

// runtimeDopplerToken is the Doppler token a release runs with: explicit
// (the --dopplerToken a ship or rollback was given) when set, else the
// app's stored DopplerRuntimeTokenSecret, else "" (no `doppler run`).
func (ch *CommandHandler) runtimeDopplerToken(appName, explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}

	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return "", fmt.Errorf("load secrets for %s: %w", appName, err)
	}

	return secrets[config.DopplerRuntimeTokenSecret], nil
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

	if deferRestart(args) {
		return secretsSuccess(fmt.Sprintf("secret %s removed from the store; it applies when the next release "+
			"starts", key))
	}

	// Hot-reload application environment.
	err = ch.syncAppSecrets(appName, secrets)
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

// checksumSecrets returns the hex SHA-256 of the app's secrets rendered as
// sorted KEY="value" lines (formatEnvFile). Two servers with the same
// secrets give the same checksum; no value leaves the server. With --key it
// answers for that one secret instead (keyChecksum).
func (ch *CommandHandler) checksumSecrets(appName string, args map[string]any) wire.Response {
	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		return secretsFailure(fmt.Sprintf(errLoadSecrets, err))
	}

	key, _ := StringArg(args, "key")
	if key != "" {
		return secretsSuccess(keyChecksum(secrets, key))
	}

	sum := sha256.Sum256([]byte(formatEnvFile(secrets)))

	return secretsSuccess(hex.EncodeToString(sum[:]))
}

const (
	// keyChecksumPrefix starts a one-key checksum. A daemon from before
	// --key answers with the bare whole-file checksum, which the CLI can
	// tell apart and treat as "cannot compare".
	keyChecksumPrefix = "key-sha256:"
	// keyChecksumAbsent is the answer for a key the app does not have.
	keyChecksumAbsent = "key-absent"
)

// keyChecksum is "key-sha256:<hex SHA-256 of the value>", or "key-absent".
// `ship --all` compares it across servers to catch two servers holding
// different values for a secret that must match everywhere (the Server
// Actions key, the shared cache's Redis URL) without the value leaving
// either server.
func keyChecksum(secrets map[string]string, key string) string {
	value, ok := secrets[key]
	if !ok {
		return keyChecksumAbsent
	}

	sum := sha256.Sum256([]byte(value))

	return keyChecksumPrefix + hex.EncodeToString(sum[:])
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
	path := filepath.Join(ch.secretsStoreDir(), appName+".json")

	data, err := json.MarshalIndent(secrets, "", "  ")
	if err != nil {
		return fmt.Errorf("encode secrets for %s: %w", appName, err)
	}

	// Atomic, so a crash mid-write cannot leave a truncated store that
	// every later load fails to parse.
	err = writeRootOnlyFile(path, data)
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

// renderedEnvValue reads key from an env file written by formatEnvFile and
// returns its unquoted value, or "" when the file or key is absent. It
// reverses quoteEnvValue; an unquoted value is returned as is.
func renderedEnvValue(path, key string) string {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return ""
	}

	return parseRenderedEnvValue(data, key)
}

// legacyDopplerToken reads DOPPLER_TOKEN from a legacy
// <releaseDir>/.env.nextdeploy written by an older daemon, without ever
// following a symlink (the release dir is writable by the app user). Returns
// "" when absent, non-regular, or unreadable.
func legacyDopplerToken(releaseDir string) string {
	data, err := readLegacyEnvFile(releaseDir)
	if err != nil {
		return ""
	}

	return parseRenderedEnvValue(data, dopplerTokenEnv)
}

// readLegacyEnvFile reads <releaseDir>/.env.nextdeploy through os.Root,
// refusing symlinks and non-regular files.
func readLegacyEnvFile(releaseDir string) ([]byte, error) {
	root, err := os.OpenRoot(releaseDir)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", releaseDir, err)
	}
	defer closeRootBestEffort(root)

	linkInfo, err := root.Lstat(renderedEnvFileName)
	if err != nil {
		return nil, fmt.Errorf("lstat %s: %w", renderedEnvFileName, err)
	}

	if !linkInfo.Mode().IsRegular() {
		return nil, errLegacyEnvNotRegular
	}

	file, err := root.Open(renderedEnvFileName)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", renderedEnvFileName, err)
	}
	defer closeFileBestEffort(file)

	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", renderedEnvFileName, err)
	}

	if !info.Mode().IsRegular() || !os.SameFile(info, linkInfo) {
		return nil, errLegacyEnvNotRegular
	}

	data, err := io.ReadAll(io.LimitReader(file, legacyEnvMaxBytes))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", renderedEnvFileName, err)
	}

	return data, nil
}

// parseRenderedEnvValue extracts key from bytes written by formatEnvFile.
func parseRenderedEnvValue(data []byte, key string) string {
	for line := range strings.SplitSeq(string(data), "\n") {
		name, value, found := strings.Cut(line, "=")
		if !found || name != key {
			continue
		}

		if len(value) >= 2 && strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) {
			return unquoteEnvValue(value[1 : len(value)-1])
		}

		return value
	}

	return ""
}

// unquoteEnvValue undoes quoteEnvValue's escapes on a value without its
// surrounding quotes.
func unquoteEnvValue(quoted string) string {
	var builder strings.Builder

	escaped := false

	for _, char := range quoted {
		if !escaped {
			if char == '\\' {
				escaped = true
			} else {
				builder.WriteRune(char)
			}

			continue
		}

		escaped = false

		switch char {
		case 'n':
			builder.WriteByte('\n')
		case 'r':
			builder.WriteByte('\r')
		default:
			builder.WriteRune(char)
		}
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
