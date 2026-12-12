package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/aynaash/nextdeploy/v2/shared/caddy"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	sharedfs "github.com/aynaash/nextdeploy/v2/shared/fs"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	// defaultCaddyFragmentDir is where per-app fragments live on a server.
	defaultCaddyFragmentDir = "/etc/caddy/nextdeploy.d"
	// caddyFragmentExt is the suffix the main Caddyfile's import glob matches.
	caddyFragmentExt = ".caddy"
	// caddyFragmentDirPerm lets the caddy user traverse the fragment dir.
	caddyFragmentDirPerm os.FileMode = 0o755
	// caddyFragmentFilePerm lets the caddy user read a fragment.
	caddyFragmentFilePerm os.FileMode = 0o644
	// mainCaddyfilePerm is the mode the daemon writes the main Caddyfile with.
	// The packaged caddy.service runs both ExecStart and ExecReload
	// (`caddy reload --config /etc/caddy/Caddyfile`) as User=caddy, so a file
	// only root can read makes every `systemctl reload caddy` fail and stops
	// Caddy from starting at all after a reboot. It holds global options and
	// import lines, nothing secret; the package itself ships it 0644.
	mainCaddyfilePerm os.FileMode = 0o644
	// readableByCaddy is the group and other read bits: without either, the
	// caddy user cannot read a root-owned file.
	readableByCaddy os.FileMode = 0o044
)

// errCaddySiteAddressClaimed marks a pre-flight failure caused by another
// app's fragment declaring the same site address.
var errCaddySiteAddressClaimed = errors.New("site address already served by another app")

// defaultMainCaddyfilePath is the server's main Caddyfile.
const defaultMainCaddyfilePath = "/etc/caddy/Caddyfile"

// defaultTLSDir holds the certificates `nextdeploy ingress apply` installs
// (ingress.tls_challenge: origin_ca), as <app>.crt and <app>.key.
const defaultTLSDir = "/etc/nextdeploy/tls"

type CaddyManager struct {
	configDir string
	// mainCaddyfile is the main Caddyfile that imports the fragments. Empty
	// means defaultMainCaddyfilePath; tests point it into a temp tree.
	mainCaddyfile string
	// tlsDir is defaultTLSDir; tests point it into a temp tree.
	tlsDir string
	// dnsTokenDir holds DNS-01 token files; empty means caddy.DNSTokenDir.
	dnsTokenDir string
	// lookupCaddyGID resolves the caddy group; nil looks it up on the host.
	lookupCaddyGID func() (int, error)
	// lockPath is the host-wide Caddy lock file; empty means
	// defaultCaddyLockPath. Tests point it into a temp tree.
	lockPath string

	// superseded holds, per app, the other apps' fragments its
	// GenerateConfig removed because they claimed its site address. A failed
	// activation puts them back (RestoreSupersededFragments). It is a
	// pointer so a held-lock view (WithCaddyLockHeld) shares it.
	superseded *supersededRegistry

	// lockHeld marks a view made by WithCaddyLockHeld: the caller already
	// holds the host-wide Caddy lock, so withCaddyLock runs its function
	// directly instead of waiting for a lock it can never get.
	lockHeld bool
	// onLockTaken, when set, is called each time the host-wide lock is
	// taken. Tests use it to count holds; production leaves it nil.
	onLockTaken func()
}

// supersededRegistry is CaddyManager.superseded: what each app's
// GenerateConfig superseded since its last forgetSuperseded.
type supersededRegistry struct {
	mu    sync.Mutex
	byApp map[string][]supersededFragment
}

// newSupersededRegistry returns an empty registry.
func newSupersededRegistry() *supersededRegistry {
	return &supersededRegistry{mu: sync.Mutex{}, byApp: make(map[string][]supersededFragment)}
}

// supersededFragment is another app's fragment as it was before GenerateConfig
// removed it.
type supersededFragment struct {
	app     string
	content []byte
}

func NewCaddyManager() *CaddyManager {
	return newCaddyManagerAt(defaultCaddyFragmentDir)
}

// newCaddyManagerAt prepares dir as the fragment directory and returns a
// manager for it. Failures are logged, not fatal: the constructor has no error
// result, and a missing dir surfaces later as a clear commit error.
func newCaddyManagerAt(dir string) *CaddyManager {
	err := os.MkdirAll(dir, caddyFragmentDirPerm)
	if err != nil {
		log.Printf("[caddy] Warning: create fragment dir %s: %v", dir, err)
	}

	// MkdirAll is subject to the umask and leaves an existing dir alone, so
	// set the mode explicitly. The caddy user must be able to traverse it.
	err = os.Chmod(dir, caddyFragmentDirPerm)
	if err != nil {
		log.Printf("[caddy] Warning: chmod fragment dir %s: %v", dir, err)
	}

	return &CaddyManager{
		configDir: dir, mainCaddyfile: defaultMainCaddyfilePath, tlsDir: defaultTLSDir,
		dnsTokenDir: "", lookupCaddyGID: nil, lockPath: defaultCaddyLockPath,
		superseded: newSupersededRegistry(), lockHeld: false, onLockTaken: nil,
	}
}

// AppSite is everything GenerateConfig needs to render one app's fragment.
type AppSite struct {
	AppName    string
	Domain     string
	OutputMode string
	// Port is the Node.js server's loopback port.
	Port     int
	AppDir   string
	Features *nextcore.DetectedFeatures
	DistDir  string
	// ExportDir is the static export directory; empty means "out".
	ExportDir string
	// SidecarPort routes through the Go sidecar first when > 0; 0 means no
	// sidecar.
	SidecarPort int
	// HSTS is app.hsts (nil: max-age only, no includeSubDomains/preload).
	HSTS *config.HSTSConfig
	// WAF is app.waf (nil: detect).
	WAF *config.WAFConfig
	// CSP is app.csp (nil: report-only, no extra sources).
	CSP *config.CSPConfig
	// OriginCA is ingress.tls_challenge: origin_ca. The site then serves the
	// certificate `nextdeploy ingress apply` installed instead of asking
	// Let's Encrypt.
	OriginCA bool
	// DNSProvider and DNSToken switch the certificate to a DNS-01 challenge
	// (ssl_config.dns_provider and the app's NEXTDEPLOY_DNS_API_TOKEN). The
	// token goes to a file Caddy reads, never into the fragment.
	DNSProvider string
	DNSToken    string
}

// GenerateConfig renders the site's fragment and commits it after
// validation, superseding any other app's fragment that claims the same site
// address. On an error the live fragments are left as they were.
func (cm *CaddyManager) GenerateConfig(site *AppSite) error {
	appName := site.AppName

	err := sanitizeAppName(appName)
	if err != nil {
		return err
	}

	dnsProvider, dnsToken := cm.dnsChallenge(site)

	tokenFile, err := cm.syncDNSToken(appName, dnsProvider, dnsToken)
	if err != nil {
		return err
	}

	caddyConfig := caddy.GenerateCaddyfile(&caddy.SiteSpec{
		Domain:       site.Domain,
		OutputMode:   site.OutputMode,
		AppDir:       site.AppDir,
		ExportDir:    site.ExportDir,
		Features:     site.Features,
		Port:         site.Port,
		SidecarPort:  site.SidecarPort,
		DistDir:      site.DistDir,
		HSTS:         caddy.HSTSFromConfig(site.HSTS),
		WAF:          caddy.WAFModeFromConfig(site.WAF),
		CSP:          caddy.CSPFromConfig(site.CSP),
		DNSProvider:  dnsProvider,
		DNSTokenFile: tokenFile,
	})
	caddyConfig = cm.withOriginCert(site, caddyConfig)

	err = cm.withCaddyLock(func() error {
		return cm.commitSuperseding(context.Background(), appName, []byte(caddyConfig))
	})
	if err != nil {
		return err
	}

	log.Printf("Caddy config generated for %s at %s", appName, cm.fragmentPath(appName))

	return nil
}

// EnsureMainCaddyfile makes sure the main Caddyfile has the global options
// block and imports the fragments. Daemon startup has no app config, so an
// existing generated block keeps its Cloudflare trust (UpgradeGlobalOptions).
func (cm *CaddyManager) EnsureMainCaddyfile() error {
	return cm.withCaddyLock(cm.ensureMainCaddyfileLocked)
}

// EnsureMainCaddyfileAndReload is EnsureMainCaddyfile then Reload under one
// hold of the host-wide Caddy lock, so no deploy changes the config between
// the two (`nextdeployd caddy-ban reload`).
func (cm *CaddyManager) EnsureMainCaddyfileAndReload() error {
	return cm.withCaddyLock(func() error {
		err := cm.ensureMainCaddyfileLocked()
		if err != nil {
			return fmt.Errorf("main Caddyfile: %w", err)
		}

		err = cm.reloadCaddy(context.Background())
		if err != nil {
			return fmt.Errorf("reload Caddy: %w", err)
		}

		return nil
	})
}

// EnsureMainCaddyfileFor is EnsureMainCaddyfile on ship: the generated
// global block is converged to the client IP settings of the apps on the
// host (app.behind_cloudflare, ingress.trusted_proxies; see hostClientIP).
func (cm *CaddyManager) EnsureMainCaddyfileFor(clientIP caddy.ClientIP) error {
	return cm.withCaddyLock(func() error {
		return cm.syncMainCaddyfile(caddy.GlobalOptionsForClientIP(clientIP), func(content string) string {
			converged, _ := caddy.ConvergeClientIP(content, clientIP)

			return converged
		})
	})
}

func (cm *CaddyManager) Reload() error {
	return cm.withCaddyLock(func() error { return cm.reloadCaddy(context.Background()) })
}

func (cm *CaddyManager) Validate() error {
	return cm.withCaddyLock(func() error { return cm.validateMainCaddyfile(context.Background()) })
}

func (cm *CaddyManager) RemoveConfig(appName string) error {
	err := sanitizeAppName(appName)
	if err != nil {
		return err
	}

	configPath := cm.fragmentPath(appName)

	err = cm.withCaddyLock(func() error { return removeIfExists(configPath) })
	if err != nil {
		return fmt.Errorf("failed to remove caddy config for %s: %w", appName, err)
	}

	return cm.removeDNSToken(appName)
}

func (cm *CaddyManager) ReadConfigFragment(appName string) (content []byte, existed bool, err error) {
	err = sanitizeAppName(appName)
	if err != nil {
		return nil, false, err
	}

	data, err := os.ReadFile(filepath.Clean(cm.fragmentPath(appName)))
	if os.IsNotExist(err) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("read caddy config for %s: %w", appName, err)
	}

	return data, true, nil
}

// RestoreConfigFragment re-commits a fragment captured by ReadConfigFragment.
// When ReadConfigFragment reported no fragment, call RemoveConfig instead.
func (cm *CaddyManager) RestoreConfigFragment(appName string, content []byte) error {
	err := sanitizeAppName(appName)
	if err != nil {
		return err
	}

	err = cm.withCaddyLock(func() error { return cm.commitFragmentSafely(context.Background(), appName, content) })
	if err != nil {
		return fmt.Errorf("restore caddy config for %s: %w", appName, err)
	}

	return nil
}

// commitSuperseding commits appName's fragment in place of every other app's
// fragment claiming one of its site addresses.
//
// Fragments are keyed by app name, but Caddy routes on the SITE ADDRESS, and
// a site address may only appear in one block. Shipping the same domain under
// a new app name therefore leaves the old fragment claiming it, and the
// combined config fails to adapt with "ambiguous site definition". App name is
// our primary key; the domain is Caddy's.
//
// The order keeps a failure harmless: the sandbox validates the config with
// the claiming fragments left out, and only then are they removed (recorded
// for RestoreSupersededFragments) and the new fragment installed. A failed
// validation or install leaves every other app's fragment in place.
func (cm *CaddyManager) commitSuperseding(ctx context.Context, appName string, content []byte) error {
	claiming, err := cm.fragmentsClaiming(siteAddrs(content), appName)
	if err != nil {
		return err
	}

	err = cm.validateInSandbox(ctx, appName, content, claiming)
	if err != nil {
		return err
	}

	superseded, err := cm.supersedeFragments(claiming)
	if err != nil {
		return err
	}

	err = installCaddyFragment(cm.configDir, appName, content)
	if err != nil {
		return errors.Join(err, cm.reinstallFragments(superseded))
	}

	cm.recordSuperseded(appName, superseded)

	for _, old := range superseded {
		log.Print(supersededWarning(appName, old.app))
	}

	return nil
}

// ensureMainCaddyfileLocked is EnsureMainCaddyfile; the caller holds the
// Caddy lock.
func (cm *CaddyManager) ensureMainCaddyfileLocked() error {
	return cm.syncMainCaddyfile(caddy.GlobalOptions(), func(content string) string { return content })
}

// mainCaddyfilePath returns the main Caddyfile this manager reads, writes and
// validates. A zero CaddyManager uses the server's.
func (cm *CaddyManager) mainCaddyfilePath() string {
	if cm.mainCaddyfile == "" {
		return defaultMainCaddyfilePath
	}

	return cm.mainCaddyfile
}

// banFilePath is the fail2ban ban file, next to the main Caddyfile.
func (cm *CaddyManager) banFilePath() string {
	return filepath.Join(filepath.Dir(cm.mainCaddyfilePath()), caddy.BanFileName)
}

// ensureBanFile writes an empty ban file when there is none. An existing one
// is left alone: `nextdeployd caddy-ban` owns its content.
func (cm *CaddyManager) ensureBanFile() error {
	path := cm.banFilePath()

	_, err := os.Stat(path)
	if err == nil {
		return nil
	}

	if !os.IsNotExist(err) {
		return fmt.Errorf("check %s: %w", path, err)
	}

	// Atomic, as an empty ban file left by a crash would never be rewritten
	// here and would break every site that imports the snippet.
	err = sharedfs.WriteFileAtomic(path, []byte(caddy.BanSnippet(nil)), caddyFragmentFilePerm,
		sharedfs.AtomicOptions{TempPattern: "", Prepare: nil, Check: nil})
	if err != nil {
		return fmt.Errorf("ban file: %w", err)
	}

	return nil
}

// fragmentPath is where appName's fragment lives in the live import dir.
// Callers must have run sanitizeAppName on appName first.
func (cm *CaddyManager) fragmentPath(appName string) string {
	return filepath.Join(cm.configDir, appName+caddyFragmentExt)
}

// fragmentsClaiming returns the app names (excluding self) whose fragment
// declares any of addrs. This is the information the operator needs and the
// daemon already has — without it, a collision surfaces only as raw Caddy JSON
// and a grep hunt on the server.
func (cm *CaddyManager) fragmentsClaiming(addrs []string, self string) ([]string, error) {
	want := make(map[string]bool, len(addrs))
	for _, addr := range addrs {
		want[addr] = true
	}

	entries, err := os.ReadDir(cm.configDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("failed to read caddy fragment dir: %w", err)
	}

	var claiming []string

	for _, entry := range entries {
		if !isCaddyFragmentEntry(entry) || entry.Name() == self+caddyFragmentExt {
			continue // our own fragment — overwriting it is the expected case.
		}

		// #nosec G304 — path built from a validated dir entry
		data, readErr := os.ReadFile(filepath.Join(cm.configDir, entry.Name()))
		if readErr != nil {
			continue
		}

		if fragmentDeclaresAny(data, want) {
			claiming = append(claiming, strings.TrimSuffix(entry.Name(), caddyFragmentExt))
		}
	}

	return claiming, nil
}

// supersededWarning is the log line for an app whose domain appName took
// over. It names commands that exist: the CLI's destroy reads the app from
// its project's nextdeploy.yml (it has no --appName), and the daemon's
// destroy, run on the server, takes --appName.
func supersededWarning(appName, oldApp string) string {
	return fmt.Sprintf("[caddy] WARNING: app %q now owns a domain previously served by app %q — "+
		"removed stale fragment %s.caddy. If %q is still running, run "+
		"`nextdeploy destroy` from its project, or `sudo nextdeployd destroy --appName=%s` "+
		"on this server, to free its service and port.",
		appName, oldApp, oldApp, oldApp, oldApp)
}

// supersedeFragments removes the named apps' fragments and returns them as
// they were. Policy note: re-deploying an existing site under a new app name
// is the common case, so superseding beats refusing on ergonomics. But it
// DELETES another app's routing, which is why it is never silent, why the log
// points at `destroy` to clean up the superseded app's service and port, and
// why a failed activation puts the fragments back. When a removal fails, the
// fragments already removed are put back and the error returned.
func (cm *CaddyManager) supersedeFragments(apps []string) ([]supersededFragment, error) {
	var superseded []supersededFragment

	for _, other := range apps {
		path := cm.fragmentPath(other)

		data, err := os.ReadFile(filepath.Clean(path))
		if err == nil {
			err = removeIfExists(path)
		}

		if err != nil {
			return nil, errors.Join(fmt.Errorf("failed to remove stale caddy fragment %s: %w", path, err),
				cm.reinstallFragments(superseded))
		}

		superseded = append(superseded, supersededFragment{app: other, content: data})
	}

	return superseded, nil
}

// reinstallFragments puts superseded fragments back into the live dir.
func (cm *CaddyManager) reinstallFragments(fragments []supersededFragment) error {
	var errs []error

	for _, frag := range fragments {
		err := installCaddyFragment(cm.configDir, frag.app, frag.content)
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// commitFragmentSafely validates the *resulting* Caddy configuration in a
// sandbox before the fragment is allowed to touch the live import directory.
// Previously a malformed fragment was written straight into configDir and only
// caught by the post-write Validate() — by which point the broken file was
// already live and would also poison the next reload of every other app. Here:
//
//  1. mirror the current live fragments into a temp dir,
//  2. drop in the candidate fragment (replacing this app's, if any),
//  3. validate a candidate main Caddyfile whose import points at the temp dir,
//  4. only on success, atomically rename the fragment into the live dir.
//
// The caller holds the Caddy lock.
func (cm *CaddyManager) commitFragmentSafely(ctx context.Context, appName string, content []byte) error {
	err := cm.validateInSandbox(ctx, appName, content, nil)
	if err != nil {
		return err
	}

	return installCaddyFragment(cm.configDir, appName, content)
}

// validateInSandbox validates the config the live dir would hold with content
// as appName's fragment and the fragments of the apps in without left out.
func (cm *CaddyManager) validateInSandbox(ctx context.Context, appName string, content []byte, without []string) error {
	sandbox, err := os.MkdirTemp("", "nextdeploy-caddy-*")
	if err != nil {
		return fmt.Errorf("failed to provision caddy validation sandbox: %w", err)
	}

	defer removeCaddySandbox(sandbox)

	// Mirror existing live fragments so cross-fragment references and the full
	// import set are validated as a whole, not the candidate in isolation.
	mirrorCaddyFragments(cm.configDir, sandbox, without)

	// Drop in (or overwrite) the candidate fragment.
	// #nosec G306
	err = os.WriteFile(filepath.Join(sandbox, appName+caddyFragmentExt), content, caddyFragmentFilePerm)
	if err != nil {
		return fmt.Errorf("failed to stage candidate caddy fragment: %w", err)
	}

	candidateMain, err := writeCandidateMainCaddyfile(sandbox, cm.configDir, cm.mainCaddyfilePath())
	if err != nil {
		return err
	}

	// #nosec G204
	out, err := exec.CommandContext(ctx, resolveTool("caddy"),
		"validate", "--config", candidateMain, "--adapter", "caddyfile").CombinedOutput()
	if err != nil {
		return cm.preflightError(appName, content, out, err, without)
	}

	return nil
}

// preflightError explains a failed sandbox validation. It names the
// conflicting app rather than handing back raw Caddy JSON for the operator to
// decode. The fragments being superseded (without) were left out of the
// sandbox, so they are not blamed; a hit here means a genuine
// multi-app-one-domain misconfig (or a fragment siteAddrs couldn't parse) —
// exactly the case a human should resolve.
func (cm *CaddyManager) preflightError(appName string, content, out []byte, validateErr error, without []string) error {
	addrs := siteAddrs(content)

	conflicts, claimErr := cm.fragmentsClaiming(addrs, appName)

	conflicts = slices.DeleteFunc(conflicts, func(app string) bool { return slices.Contains(without, app) })
	if claimErr == nil && len(conflicts) > 0 {
		return fmt.Errorf(
			"caddy fragment for %q not committed: %w: site address(es) %v are already served by app(s) %v — "+
				"run `nextdeploy destroy` from that app's project (or `sudo nextdeployd destroy --appName=<that-app>` "+
				"on this server) to release the domain, "+
				"or give this app a different domain (caddy said: %s)",
			appName, errCaddySiteAddressClaimed, addrs, conflicts, strings.TrimSpace(string(out)))
	}

	return fmt.Errorf("caddy pre-flight validation failed for %s (fragment not committed): %w - %s",
		appName, validateErr, string(out))
}

// reloadCaddy validates the live config, then reloads Caddy through systemd,
// falling back to `caddy reload` when systemctl fails.
func (cm *CaddyManager) reloadCaddy(ctx context.Context) error {
	// Validate config before attempting reload to prevent broken configs.
	err := cm.validateMainCaddyfile(ctx)
	if err != nil {
		return fmt.Errorf("config validation failed before reload: %w", err)
	}

	// #nosec G204
	err = exec.CommandContext(ctx, resolveTool("systemctl"), "reload", "caddy").Run()
	if err == nil {
		log.Println("Caddy reloaded successfully via systemctl.")

		return nil
	}

	log.Printf("Warning: systemctl reload caddy failed (%v), falling back to direct caddy reload...", err)

	// #nosec G204
	output, err := exec.CommandContext(ctx, resolveTool("caddy"),
		"reload", "--config", cm.mainCaddyfilePath(), "--adapter", "caddyfile").CombinedOutput()
	if err != nil {
		return fmt.Errorf("caddy reload failed (systemctl and fallback): %w - %s", err, string(output))
	}

	log.Println("Caddy reloaded successfully via direct fallback command.")

	return nil
}

// sanitizeAppName bounds what can become a fragment filename. appName flows into
// filepath.Join(configDir, appName+".caddy"); without this guard a value like
// "../../etc/cron.d/x" would let a fragment escape the import directory.
//
// It delegates to validateAppName (and so the shared rule) rather than
// carrying its own regex. The old local pattern (`^[a-zA-Z0-9_-]+$`) accepted
// uppercase and underscores that validateAppName rejects — two opinions about
// one field is how a name ends up valid in one layer and fatal in the next.
func sanitizeAppName(appName string) error {
	return validateAppName(appName)
}

// siteAddrs extracts the site-address tokens a fragment declares — everything
// before the first "{". Deliberately a dumb text scan rather than a Caddyfile
// parser: it only needs the addresses, and the fragments are generated by
// shared/caddy so the format stays simple. It does NOT understand matchers or
// multi-line site addresses; keep GenerateCaddyfile's output single-line-header
// or this stops seeing collisions.
func siteAddrs(fragment []byte) []string {
	head := string(fragment)
	if i := strings.IndexByte(head, '{'); i >= 0 {
		head = head[:i]
	}

	var out []string

	for _, tok := range strings.FieldsFunc(head, isSiteAddrSeparator) {
		if tok != "" {
			out = append(out, tok)
		}
	}

	return out
}

// isSiteAddrSeparator reports whether char separates site addresses in a
// Caddyfile site header.
func isSiteAddrSeparator(char rune) bool {
	return char == ',' || char == ' ' || char == '\n' || char == '\t' || char == '\r'
}

// isCaddyFragmentEntry reports whether entry is a fragment file the main
// Caddyfile's import glob would load.
func isCaddyFragmentEntry(entry fs.DirEntry) bool {
	return !entry.IsDir() && strings.HasSuffix(entry.Name(), caddyFragmentExt)
}

// fragmentDeclaresAny reports whether fragment's site header names any
// address in want.
func fragmentDeclaresAny(fragment []byte, want map[string]bool) bool {
	for _, addr := range siteAddrs(fragment) {
		if want[addr] {
			return true
		}
	}

	return false
}

// mirrorCaddyFragments copies every fragment in srcDir into dstDir, except
// the fragments of the apps in without. It is best effort: an unreadable
// source dir or file is skipped, as a fragment the daemon cannot read is one
// Caddy would fail on anyway.
func mirrorCaddyFragments(srcDir, dstDir string, without []string) {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if !isCaddyFragmentEntry(entry) || slices.Contains(without, strings.TrimSuffix(entry.Name(), caddyFragmentExt)) {
			continue
		}

		// #nosec G304 -- the name comes from ReadDir of the daemon's own fragment dir.
		data, readErr := os.ReadFile(filepath.Join(srcDir, entry.Name()))
		if readErr != nil {
			continue
		}

		// #nosec G306 G703 -- dst is our own temp dir; the name is a dir entry, not user input.
		writeErr := os.WriteFile(filepath.Join(dstDir, entry.Name()), data, caddyFragmentFilePerm)
		if writeErr != nil {
			log.Printf("[caddy] Warning: mirror fragment %s into sandbox: %v", entry.Name(), writeErr)
		}
	}
}

// writeCandidateMainCaddyfile writes a main Caddyfile into sandbox that
// imports the sandbox instead of liveDir, reusing the real global options
// (e.g. coraza ordering) so the validation matches what reload will actually
// parse. It returns the candidate's path.
func writeCandidateMainCaddyfile(sandbox, liveDir, mainPath string) (string, error) {
	candidateMain := filepath.Join(sandbox, "Caddyfile")

	var mainContent string

	existing, err := os.ReadFile(filepath.Clean(mainPath))
	if err == nil {
		mainContent = strings.ReplaceAll(string(existing), liveDir, sandbox)
	} else {
		mainContent = fmt.Sprintf("import %s/*.caddy\n", sandbox)
	}

	// #nosec G306 G703 -- candidateMain is inside our own temp dir.
	err = os.WriteFile(candidateMain, []byte(mainContent), caddyFragmentFilePerm)
	if err != nil {
		return "", fmt.Errorf("failed to stage candidate Caddyfile: %w", err)
	}

	return candidateMain, nil
}

// installCaddyFragment atomically installs content as appName's fragment in
// dir. CreateTemp in the live dir keeps the temp file on the same filesystem
// so the rename is a true atomic swap (no half-written file is ever visible to
// a reload).
func installCaddyFragment(dir, appName string, content []byte) error {
	finalPath := filepath.Join(dir, appName+caddyFragmentExt)

	tmp, err := os.CreateTemp(dir, "."+appName+".caddy.*")
	if err != nil {
		return fmt.Errorf("failed to create temp caddy fragment: %w", err)
	}

	tmpPath := tmp.Name()

	_, err = tmp.Write(content)
	if err != nil {
		return errors.Join(fmt.Errorf("failed to write temp caddy fragment: %w", err),
			tmp.Close(), removeTempCaddyFragment(tmpPath))
	}

	err = tmp.Close()
	if err != nil {
		return errors.Join(fmt.Errorf("failed to close temp caddy fragment: %w", err),
			removeTempCaddyFragment(tmpPath))
	}

	// #nosec G302
	err = os.Chmod(tmpPath, caddyFragmentFilePerm)
	if err != nil {
		log.Printf("[caddy] Warning: chmod %s: %v", tmpPath, err)
	}

	err = os.Rename(tmpPath, finalPath)
	if err != nil {
		return errors.Join(fmt.Errorf("failed to commit validated caddy fragment for %s: %w", appName, err),
			removeTempCaddyFragment(tmpPath))
	}

	return nil
}

// removeTempCaddyFragment deletes a temp fragment left by a failed install.
func removeTempCaddyFragment(path string) error {
	err := os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove temp caddy fragment %s: %w", path, err)
	}

	return nil
}

// removeCaddySandbox deletes the validation sandbox, logging a failure: a
// leftover temp dir is not worth failing a deploy over.
func removeCaddySandbox(sandbox string) {
	err := os.RemoveAll(sandbox)
	if err != nil {
		log.Printf("[caddy] Warning: remove validation sandbox %s: %v", sandbox, err)
	}
}

// convergeMainCaddyfile returns content with the default :80 welcome block
// removed, the global options block present (and upgraded), and the fragment
// import directive appended.
func convergeMainCaddyfile(content, globalBlock, importDirective string) string {
	newContent := content

	// Surgically remove the default :80 block if it exists (Welcome to Caddy page).
	if strings.Contains(newContent, ":80 {") && strings.Contains(newContent, "root * /usr/share/caddy") {
		newContent = stripDefaultCaddySiteBlock(newContent)
	}

	// Ensure global options block is at the top.
	if !strings.Contains(newContent, "order coraza_waf") {
		newContent = globalBlock + newContent
	}

	// Upgrade the legacy global block so Caddy logs the real visitor IP behind
	// Cloudflare (see caddy.GlobalOptions). No-op for hand-edited blocks.
	newContent, _ = caddy.UpgradeGlobalOptions(newContent)

	// Ensure import directive is present.
	if !strings.Contains(newContent, importDirective) {
		if newContent != "" && newContent[len(newContent)-1] != '\n' {
			newContent += "\n"
		}

		newContent += importDirective
	}

	return newContent
}

// stripDefaultCaddySiteBlock drops every line from a ":80 {" line up to and
// including the next "}" line. This is a naive but effective way to strip the
// default block for common Caddy installs.
func stripDefaultCaddySiteBlock(content string) string {
	var kept []string

	inDefaultBlock := false

	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)

		switch {
		case trimmed == ":80 {":
			inDefaultBlock = true
		case inDefaultBlock:
			inDefaultBlock = trimmed != "}"
		default:
			kept = append(kept, line)
		}
	}

	return strings.Join(kept, "\n")
}

// ensureMainCaddyfileReadable repairs a main Caddyfile only root can read,
// which an older daemon created at 0600. A mode the caddy user can already
// read (0644, or 0640 for group caddy) is left alone.
func (cm *CaddyManager) ensureMainCaddyfileReadable() error {
	mainPath := cm.mainCaddyfilePath()

	info, err := os.Stat(mainPath)
	if err != nil {
		return fmt.Errorf("check %s: %w", mainPath, err)
	}

	if info.Mode().Perm()&readableByCaddy != 0 {
		return nil
	}

	// #nosec G302 G703 -- caddy.service reads it as User=caddy; see mainCaddyfilePerm.
	err = os.Chmod(mainPath, mainCaddyfilePerm)
	if err != nil {
		return fmt.Errorf("make %s readable by caddy: %w", mainPath, err)
	}

	return nil
}

// writeMainCaddyfile replaces the main Caddyfile's content. The write is
// atomic (temp file, fsync, rename, dir fsync): a crash or power loss never
// leaves an empty or half-written Caddyfile, which would take every site down
// at Caddy's next start. The new file keeps the old one's mode and owner
// (caddy.service reads it as User=caddy); a new file gets mainCaddyfilePerm.
func (cm *CaddyManager) writeMainCaddyfile(content string) error {
	path := cm.mainCaddyfilePath()
	perm := mainCaddyfilePerm

	var keepOwner func(*os.File) error

	info, err := os.Stat(path)
	if err == nil {
		perm = info.Mode().Perm()
		keepOwner = chownLike(info)
	}

	err = sharedfs.WriteFileAtomic(path, []byte(content), perm,
		sharedfs.AtomicOptions{TempPattern: "", Prepare: keepOwner, Check: nil})
	if err != nil {
		return fmt.Errorf("main Caddyfile: %w", err)
	}

	return nil
}

// chownLike returns a Prepare step that gives a file info's owner and group,
// or nil when info carries no owner.
func chownLike(info os.FileInfo) func(*os.File) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}

	uid, gid := int(stat.Uid), int(stat.Gid)

	return func(file *os.File) error {
		err := file.Chown(uid, gid)
		if err != nil {
			return fmt.Errorf("keep the owner: %w", err)
		}

		return nil
	}
}

// validateMainCaddyfile runs `caddy validate` on the live main Caddyfile.
func (cm *CaddyManager) validateMainCaddyfile(ctx context.Context) error {
	// #nosec G204
	output, err := exec.CommandContext(ctx, resolveTool("caddy"),
		"validate", "--config", cm.mainCaddyfilePath()).CombinedOutput()
	if err != nil {
		return explainDNSModuleError(fmt.Errorf("caddy validation failed: %w - %s", err, string(output)))
	}

	return nil
}

// syncMainCaddyfile is EnsureMainCaddyfile(For): globalBlock seeds a fresh
// file, and converge adjusts an existing file's generated global block. The
// caller holds the Caddy lock: the read-modify-write would otherwise lose a
// concurrent edit (a deploy's and a caddy-ban reload's).
//
// Every generated site imports the nextdeploy_bans snippet, so the ban file
// is created when missing and imported ahead of the fragments.
func (cm *CaddyManager) syncMainCaddyfile(globalBlock string, converge func(string) string) error {
	importDirective := fmt.Sprintf("import %s/*.caddy\n", cm.configDir)
	banImport := caddy.BanImportDirective(cm.banFilePath())
	corazaGlobal := globalBlock + "\n"

	err := cm.ensureBanFile()
	if err != nil {
		return err
	}

	content, err := os.ReadFile(cm.mainCaddyfilePath())
	if err != nil {
		if os.IsNotExist(err) {
			return cm.writeMainCaddyfile(corazaGlobal + banImport + importDirective)
		}

		return fmt.Errorf("failed to read main Caddyfile: %w", err)
	}

	err = cm.ensureMainCaddyfileReadable()
	if err != nil {
		return err
	}

	newContent := caddy.EnsureBanImport(
		converge(convergeMainCaddyfile(string(content), corazaGlobal, importDirective)),
		banImport, importDirective)

	if newContent == string(content) {
		return nil
	}

	err = cm.writeMainCaddyfile(newContent)
	if err != nil {
		return fmt.Errorf("failed to update main Caddyfile: %w", err)
	}

	return nil
}

// withOriginCert adds the installed Origin CA certificate to the site block
// when the release asks for it (ingress.tls_challenge: origin_ca). Behind a
// load balancer every server must present the same certificate, and an ACME
// HTTP challenge can reach a server other than the one that asked. Without
// the files the site keeps Caddy's own certificate and the log says why.
func (cm *CaddyManager) withOriginCert(site *AppSite, caddyConfig string) string {
	if !site.OriginCA {
		return caddyConfig
	}

	crt, key, ok := cm.originCert(site.AppName)
	if !ok {
		log.Printf("[caddy] WARNING: %s has ingress.tls_challenge: origin_ca but %s has no %s.crt and %s.key; "+
			"Caddy keeps asking Let's Encrypt. Run `nextdeploy ingress apply` to install the certificate.",
			site.AppName, cm.tlsDir, site.AppName, site.AppName)

		return caddyConfig
	}

	return caddy.WithTLSFiles(caddyConfig, crt, key)
}

// dnsChallenge is the DNS provider and token the site's certificate uses.
// An installed Origin CA certificate (ingress.tls_challenge: origin_ca) needs
// no ACME challenge at all, so it wins over ssl_config.dns_provider: the
// fragment then holds one tls directive, and the token file is removed.
func (cm *CaddyManager) dnsChallenge(site *AppSite) (provider, token string) {
	if site.OriginCA {
		_, _, installed := cm.originCert(site.AppName)
		if installed {
			return "", ""
		}
	}

	return site.DNSProvider, site.DNSToken
}

// originCert is the app's installed certificate and key, when both exist and
// are not empty.
func (cm *CaddyManager) originCert(appName string) (crt, key string, ok bool) {
	crt = filepath.Join(cm.tlsDir, appName+".crt")
	key = filepath.Join(cm.tlsDir, appName+".key")

	for _, path := range []string{crt, key} {
		info, err := os.Stat(path)
		if err != nil || info.Size() == 0 {
			return "", "", false
		}
	}

	return crt, key, true
}
