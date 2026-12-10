package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// DNS-01 token files (see shared/caddy/dns.go). The site block reads the
// token with {file.<path>}, so the Caddyfile holds a path, never the token.
// The file is root:caddy 0640 in a root:caddy 0750 directory: Caddy, which
// runs as the caddy user, reads it; the app user cannot.
const (
	dnsTokenDirPerm  os.FileMode = 0o750
	dnsTokenFilePerm os.FileMode = 0o640
	caddyGroupName               = "caddy"
)

// errCaddyDNSModule marks a Caddy that cannot load the DNS provider module.
var errCaddyDNSModule = errors.New("caddy has no DNS provider module for ssl_config.dns_provider; " +
	"run `nextdeploy prepare` on this server to install it")

// dnsTokenDirPath is where token files go: caddy.DNSTokenDir's name next to
// the fragment dir, which is caddy.DNSTokenDir itself on a server and a temp
// tree in tests.
func (cm *CaddyManager) dnsTokenDirPath() string {
	switch {
	case cm.dnsTokenDir != "":
		return cm.dnsTokenDir
	case cm.configDir != "":
		return filepath.Join(filepath.Dir(cm.configDir), filepath.Base(caddy.DNSTokenDir))
	default:
		return caddy.DNSTokenDir
	}
}

func (cm *CaddyManager) dnsTokenPath(appName string) string {
	return filepath.Join(cm.dnsTokenDirPath(), appName+".token")
}

// caddyGID is the caddy group's id, which may read the token.
func (cm *CaddyManager) caddyGID() (int, error) {
	if cm.lookupCaddyGID != nil {
		return cm.lookupCaddyGID()
	}

	group, err := user.LookupGroup(caddyGroupName)
	if err != nil {
		return 0, fmt.Errorf("look up the %s group: %w", caddyGroupName, err)
	}

	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return 0, fmt.Errorf("the %s group's id %q: %w", caddyGroupName, group.Gid, err)
	}

	return gid, nil
}

// syncDNSToken writes the app's DNS API token where its fragment reads it,
// or removes a stale one, and returns the path the fragment should use ("" for
// the HTTP challenge).
func (cm *CaddyManager) syncDNSToken(appName, provider, token string) (string, error) {
	token = strings.TrimSpace(token)
	if !caddy.DNSProviderSupported(provider) || token == "" {
		return "", cm.removeDNSToken(appName)
	}

	gid, err := cm.caddyGID()
	if err != nil {
		return "", err
	}

	dir := cm.dnsTokenDirPath()

	err = os.MkdirAll(dir, dnsTokenDirPerm)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", dir, err)
	}

	// MkdirAll leaves an existing dir as it was; converge its mode and group.
	err = os.Chmod(dir, dnsTokenDirPerm)
	if err == nil {
		err = os.Chown(dir, -1, gid)
	}

	if err != nil {
		return "", fmt.Errorf("secure %s: %w", dir, err)
	}

	path := cm.dnsTokenPath(appName)

	err = writeFileAtomic(path, []byte(token+"\n"), dnsTokenFilePerm, gid)
	if err != nil {
		return "", fmt.Errorf("write the DNS API token for %s: %w", appName, err)
	}

	return path, nil
}

func (cm *CaddyManager) removeDNSToken(appName string) error {
	return removeIfExists(cm.dnsTokenPath(appName))
}

// writeFileAtomic writes data to a temp file in path's directory, sets its
// mode and group, and renames it over path, so Caddy never reads a partial
// token and a planted link at path is replaced rather than written through.
func writeFileAtomic(path string, data []byte, perm os.FileMode, gid int) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}

	tmpName := tmp.Name()

	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(perm)
	}

	if err == nil {
		err = tmp.Chown(-1, gid)
	}

	closeErr := tmp.Close()
	if err == nil {
		err = closeErr
	}

	if err == nil {
		err = os.Rename(tmpName, path)
	}

	if err != nil {
		return errors.Join(fmt.Errorf("write %s: %w", path, err), removeIfExists(tmpName))
	}

	return nil
}

// removeIfExists removes path; a path that is already gone is not an error.
func removeIfExists(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

// explainDNSModuleError adds the fix to a Caddy error about a missing DNS
// provider module: prepare installs it.
func explainDNSModuleError(err error) error {
	if err == nil || !strings.Contains(err.Error(), "dns.providers.") {
		return err
	}

	return fmt.Errorf("%w: %w", errCaddyDNSModule, err)
}

// dnsSite is the release's DNS provider and the app's token for it. Without
// a supported provider both are empty. A supported provider without the
// token secret is logged: that server keeps the HTTP challenge.
func (ch *CommandHandler) dnsSite(appName string, safe *config.SafeConfig) (provider, token string) {
	if safe == nil || !caddy.DNSProviderSupported(safe.DNSProvider) {
		return "", ""
	}

	secrets, err := ch.loadSecrets(appName)
	if err != nil {
		log.Printf("[caddy] %s: cannot read secrets for the DNS-01 token, using the HTTP challenge: %v", appName, err)

		return safe.DNSProvider, ""
	}

	token = secrets[caddy.DNSTokenSecret]
	if token == "" {
		log.Printf("[caddy] %s: ssl_config.dns_provider is %s but the %s secret is not set; "+
			"using the HTTP challenge", appName, safe.DNSProvider, caddy.DNSTokenSecret)
	}

	return safe.DNSProvider, token
}
