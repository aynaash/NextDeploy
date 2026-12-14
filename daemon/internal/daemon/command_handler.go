package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v3/daemon/internal/wire"
	"github.com/aynaash/nextdeploy/v3/shared"
	caddyconf "github.com/aynaash/nextdeploy/v3/shared/caddy"
	"github.com/aynaash/nextdeploy/v3/shared/config"
	sharedfs "github.com/aynaash/nextdeploy/v3/shared/fs"
	"github.com/aynaash/nextdeploy/v3/shared/health"
	"github.com/aynaash/nextdeploy/v3/shared/hostsec"
	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
	"github.com/aynaash/nextdeploy/v3/shared/updater"
)

const (
	baseDir       = "/opt/nextdeploy"
	nextdeployDir = ".nextdeploy"
)

// Command types the daemon accepts. They are the "type" field of the signed
// wire command, so their values must never change.
const (
	commandTypeSetupCaddy    = "setupCaddy"
	commandTypeStopDaemon    = "stopdaemon"
	commandTypeRestartDaemon = "restartDaemon"
	commandTypeShip          = "ship"
	commandTypeStage         = "stage"
	commandTypeActivate      = "activate"
	commandTypeRollback      = "rollback"
	commandTypeSecrets       = "secrets"
	commandTypeStatus        = "status"
	commandTypeLogs          = "logs"
	commandTypeDestroy       = "destroy"
	commandTypeStop          = "stop"
)

// Secrets actions whose successful responses carry secret material, so the
// audit log records a fixed summary instead of the response message.
const (
	auditedSecretsActionGet  = "get"
	auditedSecretsActionList = "list"
)

const (
	// defaultCommandRateLimit and defaultCommandRateBurst apply when the
	// daemon config leaves rate_limit_rate or rate_limit_burst at zero.
	defaultCommandRateLimit = 10 // requests per second.
	defaultCommandRateBurst = 20
	// commandReplayWindow is how far a command timestamp may drift from now.
	commandReplayWindow = 5 * time.Minute
	// daemonRestartGracePeriod lets the replacement daemon bind the socket
	// before this one shuts down.
	daemonRestartGracePeriod = 100 * time.Millisecond
	// daemonRestartIdleWait is how long a requested restart waits for running
	// deploys. It stays under the client's 10-minute command deadline.
	daemonRestartIdleWait = 5 * time.Minute
	// setupCaddyTargetPath is where setupCaddy installs the operator's Caddyfile.
	setupCaddyTargetPath = "/etc/caddy/Caddyfile"
	// setupCaddyfileMode keeps the installed Caddyfile root-only.
	setupCaddyfileMode = 0o600
	// releaseDirMode is used for app, release and work directories.
	releaseDirMode = 0o750
	// sharedStaticDirMode lets Caddy traverse the shared static directory.
	sharedStaticDirMode = 0o755
	// staticFileMode is a published static asset: public, read-only.
	staticFileMode = 0o644
	// portFileMode keeps port files readable by the services that need them.
	portFileMode = 0o644
	// candidateHealthTimeout bounds how long a new release may take to serve.
	candidateHealthTimeout = 5 * time.Minute
	// restoreNodeBindTimeout bounds how long startup restore waits for an
	// app's Node.js to either serve or report its port taken.
	restoreNodeBindTimeout = 20 * time.Second
	// retainedReleaseCount is how many releases (and their static assets)
	// survive pruning after a deploy.
	retainedReleaseCount = 5
	// minReleasesForRollback is the active release plus one to return to.
	minReleasesForRollback = 2
	// releaseShortShaLength is the git SHA prefix used in release IDs.
	releaseShortShaLength = 7
	// maxTCPPort is the highest valid TCP port number.
	maxTCPPort = 65535
)

// Health probe tuning for waitForHealthy.
const (
	healthProbeRequestTimeout = 3 * time.Second
	healthProbeDialTimeout    = 1 * time.Second
	healthProbeInitialBackoff = 100 * time.Millisecond
	healthProbeMaxBackoff     = 2 * time.Second
	healthProbeBackoffFactor  = 2
	// healthProbeScheme is plain HTTP on purpose: the probe never leaves loopback.
	healthProbeScheme = "http"
)

var (
	errSidecarRestoreWarnings        = errors.New("sidecar restore warnings")
	errRestoreReleaseOutsideReleases = errors.New("current release is outside releases directory")
	errRestoredNodePortInvalid       = errors.New("invalid Node.js port")
	errCommandNotAllowed             = errors.New("command not allowed")
	errMissingTarballArg             = errors.New("missing 'tarball' argument")
	errTarballOutsideUploads         = errors.New("security error: tarball path must be within uploads directory")
	errMissingAppNameArg             = errors.New("missing 'appName' argument")
	errRollbackSelectorsExclusive    = errors.New("--toCommit and --steps are mutually exclusive")
	errNotEnoughReleases             = errors.New("not enough releases to rollback")
	errRollbackCommitNotFound        = errors.New("not found in release history (retention window may have pruned it)")
	errReleaseMetadataNotFound       = errors.New("metadata.json not found in tarball")
	errUnexpectedListenerAddr        = errors.New("unexpected listener address type")
	errAppNotHealthy                 = errors.New("app did not become healthy")
	errNodePortTaken                 = errors.New("node port is held by another process")
	errSharedStaticNotDirectory      = errors.New("is not a real directory")
	errSharedStaticMissing           = errors.New("shared static directory does not exist")
)

// The server directories the handler works in.
const (
	defaultAppsDir    = "/opt/nextdeploy/apps"
	defaultUploadsDir = "/opt/nextdeploy/uploads"
	defaultWorkTmpDir = "/opt/nextdeploy/tmp"
	// defaultContainerLogDir is a legacy log location destroy still sweeps.
	defaultContainerLogDir = "/var/log/containers"
)

// daemonPaths are the directories a CommandHandler reads and writes. Tests
// point them at a temp tree; production uses defaultDaemonPaths.
type daemonPaths struct {
	apps          string
	uploads       string
	workTmp       string
	containerLogs string
}

func defaultDaemonPaths() *daemonPaths {
	return &daemonPaths{
		apps:          defaultAppsDir,
		uploads:       defaultUploadsDir,
		workTmp:       defaultWorkTmpDir,
		containerLogs: defaultContainerLogDir,
	}
}

// CommandHandler authorizes daemon commands and runs them: ship, rollback,
// destroy, stop, secrets, status and logs, plus daemon lifecycle commands.
type CommandHandler struct {
	config         *wire.DaemonConfig
	caddyManager   *CaddyManager
	processManager *ProcessManager
	sidecarManager *SidecarManager
	stateManager   *StateManager
	auditLogger    *AuditLogger
	rateLimiter    *RateLimiter
	replayGuard    *ReplayGuard
	deployLocks    *appLocker
	// paths are the server directories the handler works in. Nil means
	// defaultDaemonPaths.
	paths *daemonPaths
	// secretsDir is the per-app secret store. Empty means defaultSecretsDir;
	// tests point it at a temp dir.
	secretsDir string
	// selfUpdate installs a newer daemon release over the running binary,
	// without restarting it, and reports whether it installed one
	// (updater.InstallDaemonUpdate in production). Nil skips the check.
	selfUpdate func(version string) (installed bool, err error)
	// serviceOwner overrides the nextdeploy account releases are given to.
	// Nil means look it up (tests set it to the current user).
	serviceOwner *serviceOwner
	// restartUnit queues a systemd restart of the daemon's unit. Nil means
	// queueDaemonUnitRestart; tests pass a fake.
	restartUnit func(ctx context.Context) error
	// restartIdleWait bounds how long a restart (restartDaemon, or
	// restartIntoUpdate after a self-update) waits for running deploys. Zero
	// means daemonRestartIdleWait.
	restartIdleWait time.Duration
	// lockdownWarnings names apps a Cloudflare- or proxies-only firewall may cut off,
	// for status. Nil reports none.
	lockdownWarnings func() []string
}

// appLocker serializes mutating operations (ship, rollback, destroy) per app so
// two overlapping operations for the same app cannot interleave their `current`
// symlink flips or persisted port writes. The rate limiter throttles request
// rate but does not serialize mutations — this does. Operations fail fast with a
// clear message rather than queueing, so the operator never waits on a silent stall.
//
// It also tells a daemon restart when it may go ahead: closeAndDrainWithin
// refuses new operations and waits for every held lock to be released, so
// the restart never lands in the middle of a deploy.
type appLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// held counts the locks taken and not yet released; idle is broadcast
	// when it drops to zero.
	held int
	idle *sync.Cond
	// closed is set once a daemon restart is about to be queued, and
	// closedMessage is what a refused operation is told: why it is restarting.
	closed        bool
	closedMessage string
}

func newAppLocker() *appLocker {
	locker := &appLocker{
		mu:            sync.Mutex{},
		locks:         make(map[string]*sync.Mutex),
		held:          0,
		idle:          nil,
		closed:        false,
		closedMessage: "",
	}
	locker.idle = sync.NewCond(&locker.mu)

	return locker
}

// tryAcquire grabs the per-app lock without blocking. The returned release func
// is nil and ok is false if another operation already holds the lock, or the
// daemon is restarting (see refusal).
func (a *appLocker) tryAcquire(app string) (release func(), ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return nil, false
	}

	appLock, exists := a.locks[app]
	if !exists {
		appLock = &sync.Mutex{}
		a.locks[app] = appLock
	}

	if !appLock.TryLock() {
		return nil, false
	}

	a.held++

	return func() {
		appLock.Unlock()

		a.mu.Lock()
		defer a.mu.Unlock()

		a.held--
		if a.held == 0 {
			a.idle.Broadcast()
		}
	}, true
}

// refusal is the message for a tryAcquire that failed on appName.
func (a *appLocker) refusal(appName string) string {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return a.closedMessage
	}

	return appOperationBusyMessage(appName)
}

// closeAndDrainWithin refuses new operations at once, telling them message,
// then waits up to wait
// for the running ones to release their locks. It reports true, still
// closed, once none is held. If one is still held after wait it reopens and
// reports false. Closing first is what bounds the wait: while new operations
// could still start, a busy host could keep a lock held forever.
func (a *appLocker) closeAndDrainWithin(wait time.Duration, message string) bool {
	deadline := time.Now().Add(wait)

	// Wake the loop below at the deadline even if no lock is released.
	timer := time.AfterFunc(wait, func() {
		a.mu.Lock()
		defer a.mu.Unlock()

		a.idle.Broadcast()
	})
	defer timer.Stop()

	a.mu.Lock()
	defer a.mu.Unlock()

	a.closed = true
	a.closedMessage = message

	for a.held > 0 {
		if !time.Now().Before(deadline) {
			a.closed = false
			a.closedMessage = ""

			return false
		}

		a.idle.Wait()
	}

	return true
}

// reopen accepts operations again, after a restart that could not be queued.
func (a *appLocker) reopen() {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.closed = false
	a.closedMessage = ""
}

// NewCommandHandler builds a handler from the daemon config. State lives under
// /var/lib/nextdeployd as root and under ~/.nextdeploy otherwise.
func NewCommandHandler(cfg *wire.DaemonConfig) *CommandHandler {
	auditPath := filepath.Join(cfg.LogDir, "audit.log")
	rate, burst := commandRateLimits(cfg)
	paths := defaultDaemonPaths()

	return &CommandHandler{
		config:         cfg,
		caddyManager:   NewCaddyManager(),
		processManager: NewProcessManager(),
		sidecarManager: newSidecarManagerAt(paths.apps),
		stateManager:   NewStateManager(defaultStatePath(os.Geteuid())),
		auditLogger:    NewAuditLogger(auditPath),
		rateLimiter:    NewRateLimiter(rate, burst),
		replayGuard: NewPersistentReplayGuard(commandReplayWindow,
			filepath.Join(filepath.Dir(defaultStatePath(os.Geteuid())), replayNonceFileName)),
		deployLocks:  newAppLocker(),
		paths:        paths,
		secretsDir:   defaultSecretsDir,
		selfUpdate:   updater.InstallDaemonUpdate,
		serviceOwner: nil,
		restartUnit:  queueDaemonUnitRestart,
		// The default, daemonRestartIdleWait.
		restartIdleWait: 0,
		lockdownWarnings: func() []string {
			return hostsec.LockdownWarnings(hostsec.LocalSystem())
		},
	}
}

// commandRateLimits returns the configured command rate and burst, with
// defaults for settings left at zero.
func commandRateLimits(cfg *wire.DaemonConfig) (rate, burst float64) {
	rate = cfg.RateLimitRate
	if rate == 0 {
		rate = defaultCommandRateLimit
	}

	burst = cfg.RateLimitBurst
	if burst == 0 {
		burst = defaultCommandRateBurst
	}

	return rate, burst
}

// defaultStatePath returns where the daemon keeps state for a process running
// as euid: a system path for root, the user's home otherwise.
// replayNonceFileName sits next to the daemon state file and persists the
// replay guard's seen nonces across restarts.
const replayNonceFileName = "replay-nonces.json"

func defaultStatePath(euid int) string {
	if euid == 0 {
		return "/var/lib/nextdeployd/state.json"
	}

	home, err := os.UserHomeDir()
	if err != nil {
		// Same result as before this was checked: a path relative to the
		// working directory. Say so, since it is rarely what anyone wants.
		log.Printf("Warning: cannot resolve home directory for daemon state, using a relative path: %v", err)
	}

	return filepath.Join(home, ".nextdeploy", "state.json")
}

// RestoreSidecars runs at daemon startup. It brings back the Go sidecar and
// Caddy routing for every app whose active release has the sidecar enabled.
// A failure for one app is collected and does not stop the others.
func (ch *CommandHandler) RestoreSidecars() error {
	apps, err := os.ReadDir(ch.dirs().apps)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("read apps directory for sidecar restore: %w", err)
	}

	err = ch.caddyManager.EnsureMainCaddyfile()
	if err != nil {
		return fmt.Errorf("ensure Caddyfile before sidecar restore: %w", err)
	}

	changed, restoreErrors := ch.restoreAllSidecars(apps)
	if changed {
		err = ch.reloadRestoredSidecarCaddy()
		if err != nil {
			return err
		}
	}

	if len(restoreErrors) > 0 {
		return fmt.Errorf("%w: %s", errSidecarRestoreWarnings, strings.Join(restoreErrors, "; "))
	}

	return nil
}

// ValidateCommand rejects any command type not on the allowlist.
func (ch *CommandHandler) ValidateCommand(cmd wire.Command) error {
	_, allowed := ch.commandHandlers()[cmd.Type]
	if !allowed {
		return fmt.Errorf("%w: %s", errCommandNotAllowed, cmd.Type)
	}

	return nil
}

// HandleCommand authorizes and dispatches one command. transport says which
// listener accepted the peer, which the caller knows for certain — the two
// transports have different identity models and must not share one authz
// check. Every command is audited, the rejected ones included: forged,
// replayed and over-limit attempts are what an operator most needs to see.
func (ch *CommandHandler) HandleCommand(
	cmd wire.Command, clientIdentity string, transport PeerTransport,
) wire.Response {
	rejection, verified := ch.authorize(cmd, clientIdentity, transport)
	if rejection != "" {
		if verified {
			ch.auditLogger.LogSignedRejection(cmd.Type, clientIdentity, rejection, cmd.Args)
		} else {
			ch.auditLogger.LogRejection(cmd.Type, clientIdentity, rejection)
		}

		return commandHandlerFailure(rejection)
	}

	resp := ch.dispatch(cmd)

	// 4. Audit Logging.
	ch.auditLogger.Log(&AuditEntry{
		Timestamp:      time.Time{}, // Log stamps the entry.
		CommandType:    cmd.Type,
		ClientIdentity: clientIdentity,
		Result:         strconv.FormatBool(resp.Success),
		ErrorDetails:   auditResponseDetails(cmd, resp),
		Args:           sanitizeAuditArgs(cmd.Args),
	})

	return resp
}

// Shutdown sends SIGINT to the daemon's own process so the normal
// signal-driven shutdown path runs.
func (*CommandHandler) Shutdown() {
	log.Println("Shutting down daemon...")

	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		log.Printf("Failed to find own process: %v", err)

		return
	}

	err = proc.Signal(os.Interrupt)
	if err != nil {
		log.Printf("Failed to send interrupt: %v", err)
	}
}

// authorize runs the checks a command must pass before it is dispatched. It
// returns the reason for a rejection ("" when the command may run) and
// whether the command's signature was verified.
func (ch *CommandHandler) authorize(
	cmd wire.Command, clientIdentity string, transport PeerTransport,
) (rejection string, verified bool) {
	// 1. IP allow-listing applies only to networked (TCP) peers. The Unix socket
	// is already gated by filesystem permissions (root + nextdeploy group, 0660)
	// and has no IP at all — running its identity through IsIPAllowed parsed to
	// nil and returned false, so adding ip_whitelist to lock down TCP silently
	// killed every local ship/rollback/status through the primary channel.
	if transport != TransportUnix {
		if !IsIPAllowed(clientIdentity, ch.config.IPWhitelist) {
			return "IP not whitelisted", false
		}
	}

	// 2. Signature Verification, before rate limiting. Every unix-socket peer
	// shares one identity and the app user can reach the socket, so charging
	// unsigned junk to the bucket let the app lock the operator out of a signed
	// rollback. The HMAC check is cheap; only signed commands count.
	payload, err := commandSignaturePayload(cmd)
	if err != nil || !VerifySignature(payload, cmd.Signature, ch.config.SecuritySecret) {
		return "invalid command signature", false
	}

	// 3. Rate Limiting.
	if !ch.rateLimiter.Allow(clientIdentity) {
		return "rate limit exceeded", true
	}

	// 3b. Replay Protection: reject stale or already-seen commands. Because the
	// timestamp and nonce are part of the signed payload above, an attacker
	// cannot alter them without invalidating the signature.
	err = ch.replayGuard.Check(cmd.Timestamp, cmd.Nonce)
	if err != nil {
		return fmt.Sprintf("replay protection: %v", err), true
	}

	return "", true
}

// restoreAllSidecars restores every validly named app directory in apps.
// changed reports whether any Caddy fragment was written; failures holds one
// "app: error" entry per app that could not be restored.
func (ch *CommandHandler) restoreAllSidecars(apps []os.DirEntry) (changed bool, failures []string) {
	names := restorableAppNames(apps)
	moved, recoverErrs := ch.recoverNodePorts(names)

	for index, name := range names {
		appChanged, restoreErr := ch.restoreAppSidecar(name)
		if restoreErr == nil && !appChanged && moved[index] {
			// No sidecar: Caddy proxies straight to Node.js, so it must
			// follow Node.js to its new port.
			appChanged, restoreErr = ch.restoreNodeRouting(name)
		}

		for _, err := range []error{recoverErrs[index], restoreErr} {
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", name, err))
			}
		}

		changed = changed || appChanged
	}

	return changed, failures
}

// restorableAppNames is the validly named app directories in apps.
func restorableAppNames(apps []os.DirEntry) []string {
	var names []string

	for _, app := range apps {
		if app.IsDir() && validateAppName(app.Name()) == nil {
			names = append(names, app.Name())
		}
	}

	return names
}

// recoverNodePorts runs recoverNodePort for every app at once, so apps whose
// Node.js is slow to come up delay startup by one bind timeout in total.
func (ch *CommandHandler) recoverNodePorts(names []string) (moved []bool, errs []error) {
	moved = make([]bool, len(names))
	errs = make([]error, len(names))

	var group sync.WaitGroup

	for index, name := range names {
		group.Go(func() {
			moved[index], errs[index] = ch.recoverNodePort(name)
		})
	}

	group.Wait()

	if slices.Contains(moved, true) {
		err := ch.stateManager.Save()
		if err != nil {
			log.Printf("[restore] Warning: failed to save state: %v", err)
		}
	}

	return moved, errs
}

// nodeRecovery is an active release whose Node.js unit restore checks.
type nodeRecovery struct {
	appDir     string
	releaseDir string
	releaseID  string
	unit       string
	nodePort   int
	healthPath string
}

// nodeRecoveryFor describes appName's active release for recoverNodePort, or
// returns nil when there is nothing to check: no active release, a static
// export, no unit file for the release, or a release that cannot be read
// (restoreAppSidecar reports those).
func (ch *CommandHandler) nodeRecoveryFor(appName string) *nodeRecovery {
	appDir := filepath.Join(ch.dirs().apps, appName)

	releaseDir, meta, err := activeRelease(appDir)
	if err != nil || meta == nil || meta.OutputMode == nextcore.OutputModeExport {
		return nil
	}

	nodePort, err := readRestoredNodePort(appDir, releaseDir)
	if err != nil {
		return nil
	}

	releaseID := filepath.Base(releaseDir)
	unit := releaseServiceName(appName, releaseID)

	_, err = os.Stat(filepath.Join(ch.processManager.systemdDir, unit))
	if err != nil {
		return nil
	}

	return &nodeRecovery{
		appDir:     appDir,
		releaseDir: releaseDir,
		releaseID:  releaseID,
		unit:       unit,
		nodePort:   nodePort,
		healthPath: meta.HealthPath,
	}
}

// recoverNodePort checks that the active release's Node.js unit holds its
// persisted port. After a reboot another process can take that port first;
// Node.js then fails with EADDRINUSE and the app is down. In that case the
// unit moves to a fresh port, which is persisted for the release, the app
// and the state file. moved reports a move; Caddy must then be re-rendered.
func (ch *CommandHandler) recoverNodePort(appName string) (moved bool, err error) {
	target := ch.nodeRecoveryFor(appName)
	if target == nil {
		return false, nil
	}

	processes := ch.processManager

	// Only the unit's current run counts: an EADDRINUSE from an earlier
	// restart this boot that later bound fine must not move an app that is
	// still warming up. Without the activation time, the whole boot is read.
	since, known := processes.UnitActiveSince(target.unit)
	if !known {
		since = time.Time{}
	}

	err = waitForHealthyUnless(target.nodePort, target.healthPath, restoreNodeBindTimeout, func() bool {
		return processes.UnitPortInUse(target.unit, target.nodePort, since)
	})
	if !errors.Is(err, errNodePortTaken) {
		return false, nil
	}

	port, err := moveUnitToFreshPort(processes, target.unit)
	if err != nil {
		return false, fmt.Errorf("move Node.js off taken port %d: %w", target.nodePort, err)
	}

	log.Printf("[restore] Node.js port %d for %s is taken; moved release %s to %d",
		target.nodePort, appName, target.releaseID, port)

	ch.stateManager.SetPort(appName, port)

	return true, errors.Join(
		writeReleasePortIn(target.releaseDir, port),
		writeReleasePort(filepath.Join(target.appDir, "port"), port),
	)
}

// restoreNodeRouting re-renders the Caddy fragment of an app without the
// sidecar, from the Node.js port saved with its active release.
func (ch *CommandHandler) restoreNodeRouting(appName string) (changed bool, err error) {
	appDir := filepath.Join(ch.dirs().apps, appName)

	releaseDir, meta, err := activeRelease(appDir)
	if err != nil || meta == nil {
		return false, err
	}

	nodePort, err := readRestoredNodePort(appDir, releaseDir)
	if err != nil {
		return false, err
	}

	err = ch.caddyManager.GenerateConfig(ch.restoredAppSite(appName, releaseDir, nodePort, 0, meta))
	if err != nil {
		return false, fmt.Errorf("configure Caddy: %w", err)
	}

	return true, nil
}

// reloadRestoredSidecarCaddy validates and reloads Caddy after sidecar restore
// rewrote at least one fragment.
func (ch *CommandHandler) reloadRestoredSidecarCaddy() error {
	err := ch.caddyManager.Validate()
	if err != nil {
		return fmt.Errorf("validate restored sidecar Caddy config: %w", err)
	}

	err = ch.caddyManager.Reload()
	if err != nil {
		return fmt.Errorf("reload restored sidecar Caddy config: %w", err)
	}

	return nil
}

// restoreAppSidecar restores one app's sidecar and Caddy fragment. changed
// reports whether a Caddy fragment was written. An app with no active release,
// or with the sidecar off, returns (false, nil).
func (ch *CommandHandler) restoreAppSidecar(appName string) (changed bool, err error) {
	appDir := filepath.Join(ch.dirs().apps, appName)

	releaseDir, meta, err := activeSidecarRelease(appDir)
	if err != nil || meta == nil {
		return false, err
	}

	nodePort, err := readRestoredNodePort(appDir, releaseDir)
	if err != nil {
		return false, err
	}

	return ch.restoreSidecarRouting(appName, releaseDir, nodePort, meta)
}

// activeSidecarRelease returns the app's active release directory and its
// metadata when that release runs the Go sidecar. With no active release, or
// with the sidecar off, it returns a nil meta and a nil error. Only a missing
// (or dangling) current link means "no active release". Any other failure to
// resolve it, such as a permission error or a symlink loop, is returned so the
// restore loop reports it with its cause instead of silently skipping the app.
func activeSidecarRelease(appDir string) (releaseDir string, meta *nextcore.NextCorePayload, err error) {
	releaseDir, meta, err = activeRelease(appDir)
	if err != nil || meta == nil || !restorableSidecar(meta) {
		return "", nil, err
	}

	return releaseDir, meta, nil
}

// activeRelease returns the app's active release directory and metadata, or
// a nil meta and nil error when the app has no active release.
func activeRelease(appDir string) (releaseDir string, meta *nextcore.NextCorePayload, err error) {
	releaseDir, err = filepath.EvalSymlinks(filepath.Join(appDir, "current"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}

	if err != nil {
		return "", nil, fmt.Errorf("resolve active release: %w", err)
	}

	relative, err := filepath.Rel(filepath.Join(appDir, "releases"), releaseDir)
	if err != nil || !filepath.IsLocal(relative) {
		return "", nil, errRestoreReleaseOutsideReleases
	}

	meta, err = readMetadata(releaseDir)
	if err != nil {
		return "", nil, fmt.Errorf("read active release metadata: %w", err)
	}

	return releaseDir, meta, nil
}

// restorableSidecar reports whether a release's metadata enables the Go
// sidecar in an output mode that has a Node.js server behind it.
func restorableSidecar(meta *nextcore.NextCorePayload) bool {
	return meta.GoSidecar != nil && meta.GoSidecar.Enabled && meta.OutputMode != nextcore.OutputModeExport
}

// restoreSidecarRouting starts the sidecar for the active release and writes
// its Caddy fragment. If the sidecar fails, or Caddy rejects the sidecar
// fragment, it falls back to routing straight to Node.js.
func (ch *CommandHandler) restoreSidecarRouting(
	appName, releaseDir string, nodePort int, meta *nextcore.NextCorePayload,
) (changed bool, err error) {
	configure := func(sidecarPort int) error {
		return ch.caddyManager.GenerateConfig(ch.restoredAppSite(appName, releaseDir, nodePort, sidecarPort, meta))
	}

	sharedStaticDir := filepath.Join(ch.dirs().apps, appName, "shared_static")

	sidecarPort, upsertErr := ch.sidecarManager.Upsert(appName, releaseDir, sharedStaticDir, nodePort, meta)
	if upsertErr != nil {
		log.Printf("[gosidecar] restore %s failed; configuring Node.js fallback: %v", appName, upsertErr)
	}

	configErr := configure(sidecarPort)
	if configErr == nil {
		return true, nil
	}

	if sidecarPort > 0 {
		stopErr := ch.sidecarManager.Stop(appName)
		if stopErr != nil {
			log.Printf("[gosidecar] restore %s: failed to stop sidecar after Caddy error: %v", appName, stopErr)
		}

		if configure(0) == nil {
			log.Printf("[gosidecar] restore %s Caddy fragment failed; installed Node.js-only config: %v", appName, configErr)

			return true, nil
		}
	}

	return false, fmt.Errorf("configure Caddy: %w", configErr)
}

// restoredAppSite is the Caddy site of an app's active release at restore.
// It carries every AppSite field the deploy path sets, so a restore renders
// the same fragment, DNS-01 token included.
func (ch *CommandHandler) restoredAppSite(
	appName, releaseDir string, nodePort, sidecarPort int, meta *nextcore.NextCorePayload,
) *AppSite {
	dnsProvider, dnsToken := ch.dnsSite(appName, &meta.Config)

	return &AppSite{
		AppName:     appName,
		Domain:      Coalesce(meta.Domain, "localhost"),
		OutputMode:  string(meta.OutputMode),
		Port:        nodePort,
		AppDir:      releaseDir,
		Features:    meta.DetectedFeatures,
		DistDir:     meta.DistDir,
		ExportDir:   meta.ExportDir,
		SidecarPort: sidecarPort,
		HSTS:        meta.Config.HSTS,
		WAF:         meta.Config.WAF,
		CSP:         meta.Config.CSP,
		OriginCA:    meta.Config.OriginCA,
		DNSProvider: dnsProvider,
		DNSToken:    dnsToken,
	}
}

// readRestoredNodePort reads the Node.js port saved with the release, falling
// back to the app-level port file that releases from older daemons used.
func readRestoredNodePort(appDir, releaseDir string) (int, error) {
	portData, err := os.ReadFile(filepath.Clean(filepath.Join(releaseDir, nextdeployDir, "node.port")))
	if os.IsNotExist(err) {
		portData, err = os.ReadFile(filepath.Clean(filepath.Join(appDir, "port")))
	}

	if err != nil {
		return 0, fmt.Errorf("read Node.js port: %w", err)
	}

	nodePort, err := strconv.Atoi(strings.TrimSpace(string(portData)))
	if err != nil || nodePort < 1 || nodePort > maxTCPPort {
		return 0, errRestoredNodePortInvalid
	}

	return nodePort, nil
}

// commandHandlers maps every allowed command type to its handler. It is the
// single source of truth for both the allowlist and dispatch.
func (ch *CommandHandler) commandHandlers() map[string]func(map[string]any) wire.Response {
	return map[string]func(map[string]any) wire.Response{
		commandTypeSetupCaddy:    ch.setUpCaddy,
		commandTypeStopDaemon:    ch.stopDaemon,
		commandTypeRestartDaemon: ch.restartDaemon,
		commandTypeShip:          ch.handleShip,
		commandTypeStage:         ch.handleStage,
		commandTypeActivate:      ch.handleActivate,
		commandTypeRollback:      ch.handleRollback,
		commandTypeSecrets:       ch.handleSecrets,
		commandTypeStatus:        ch.handleStatus,
		commandTypeLogs:          ch.handleLogs,
		commandTypeDestroy:       ch.handleDestroy,
		commandTypeStop:          ch.handleStopApp,
	}
}

// dispatch runs an already-authorized command.
func (ch *CommandHandler) dispatch(cmd wire.Command) wire.Response {
	handler, known := ch.commandHandlers()[cmd.Type]
	if !known {
		return commandHandlerFailure("unknown command: " + cmd.Type)
	}

	return handler(cmd.Args)
}

// commandSignaturePayload is the JSON the client signs: type, args, timestamp
// and nonce. These four fields must match exactly what client.go signs.
func commandSignaturePayload(cmd wire.Command) ([]byte, error) {
	payload, err := json.Marshal(map[string]any{
		"type":      cmd.Type,
		"args":      cmd.Args,
		"timestamp": cmd.Timestamp,
		"nonce":     cmd.Nonce,
	})
	if err != nil {
		return nil, fmt.Errorf("encode signed command payload: %w", err)
	}

	return payload, nil
}

// commandHandlerFailure is a failed command response.
func commandHandlerFailure(message string) wire.Response {
	return wire.Response{Success: false, Message: message, Data: nil}
}

// commandHandlerSuccess is a successful command response with no data.
func commandHandlerSuccess(message string) wire.Response {
	return wire.Response{Success: true, Message: message, Data: nil}
}

// appOperationBusyMessage tells the operator another mutating operation holds
// the app's lock.
func appOperationBusyMessage(appName string) string {
	return fmt.Sprintf("another deploy or rollback for %q is already in progress", appName)
}

// daemonRestartingMessage refuses an operation that arrives while the daemon
// waits to restart into an update it installed itself.
const daemonRestartingMessage = "nextdeployd is restarting into an update it just installed; " +
	"retry in a few seconds"

// daemonManualRestartMessage refuses an operation that arrives while a
// requested restart (`nextdeployd restart`, which upgrade-daemon runs) waits
// for running deploys.
const daemonManualRestartMessage = "nextdeployd is restarting; retry in a few seconds"

// requireAppNameArg returns the validated "appName" argument.
func requireAppNameArg(args map[string]any) (string, error) {
	appName, present := StringArg(args, "appName")
	if !present {
		return "", errMissingAppNameArg
	}

	err := validateAppName(appName)
	if err != nil {
		return "", err
	}

	return appName, nil
}

// isRedactedAuditArg reports whether an argument holds secret material that
// must never reach the audit log. The match ignores case.
func isRedactedAuditArg(key string) bool {
	switch strings.ToLower(key) {
	case "value", "dopplertoken", "token", "secret", "password":
		return true
	default:
		return false
	}
}

func auditResponseDetails(cmd wire.Command, resp wire.Response) string {
	if cmd.Type == commandTypeSecrets && resp.Success {
		action, _ := StringArg(cmd.Args, "action")
		switch action {
		case auditedSecretsActionGet:
			return "secret value retrieved"
		case auditedSecretsActionList:
			return "secret keys listed"
		default:
		}
	}

	return resp.Message
}

func sanitizeAuditArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}

	sanitized := make(map[string]any, len(args))
	for key, value := range args {
		if isRedactedAuditArg(key) {
			continue
		}

		sanitized[key] = value
	}

	return sanitized
}

func (ch *CommandHandler) stopDaemon(_ map[string]any) wire.Response {
	log.Println("Stopping daemon...")
	ch.Shutdown()

	return commandHandlerSuccess("daemon stopped")
}

// daemonUnitName is the systemd unit prepare installs for the daemon.
const daemonUnitName = "nextdeployd.service"

// restartDaemon replaces the running daemon, once no deploy holds a lock: the
// same wait a daemon update makes before its restart, so `nextdeploy
// upgrade-daemon` never kills a deploy halfway through. New operations are
// refused while it waits, so a busy host cannot hold the restart off. A
// deploy still running after restartIdleWait fails the command, operations
// are accepted again and nothing is restarted. Under
// systemd it asks systemd to restart the unit; run by hand, it starts a
// replacement and stops this one.
func (ch *CommandHandler) restartDaemon(_ map[string]any) wire.Response {
	log.Println("Restarting daemon once no deploy is running...")

	locks := ch.deployLocks
	if locks != nil && !locks.closeAndDrainWithin(ch.restartIdleWaitOrDefault(), daemonManualRestartMessage) {
		return commandHandlerFailure(daemonRestartBusyMessage(ch.restartIdleWaitOrDefault()))
	}

	var resp wire.Response

	// systemd sets INVOCATION_ID in every service it starts.
	if os.Getenv("INVOCATION_ID") != "" {
		resp = ch.restartDaemonViaSystemd()
	} else {
		resp = ch.restartDaemonDetached()
	}

	if !resp.Success && locks != nil {
		locks.reopen()
	}

	return resp
}

// restartIdleWaitOrDefault is restartIdleWait, or daemonRestartIdleWait when unset.
func (ch *CommandHandler) restartIdleWaitOrDefault() time.Duration {
	if ch.restartIdleWait > 0 {
		return ch.restartIdleWait
	}

	return daemonRestartIdleWait
}

// daemonRestartBusyMessage refuses a restart because a deploy, rollback or
// destroy still held its lock after wait.
func daemonRestartBusyMessage(wait time.Duration) string {
	return fmt.Sprintf("a deploy is still running after %s, so the daemon was not restarted; "+
		"run the restart again once it has finished", wait)
}

// restartDaemonViaSystemd queues a restart of the daemon's unit. A replacement
// spawned from here would share this unit's cgroup: when this process then
// exits cleanly, systemd marks the unit stopped and kills the whole cgroup,
// replacement included, and Restart=on-failure never brings it back. With
// --no-block, systemctl returns at once and systemd itself stops and starts
// the daemon after this reply is sent.
func (ch *CommandHandler) restartDaemonViaSystemd() wire.Response {
	restart := ch.restartUnit
	if restart == nil {
		restart = queueDaemonUnitRestart
	}

	err := restart(context.Background())
	if err != nil {
		return commandHandlerFailure(fmt.Sprintf("failed to queue a restart of %s: %v", daemonUnitName, err))
	}

	return commandHandlerSuccess("daemon restart queued with systemd")
}

// queueDaemonUnitRestart runs `systemctl --no-block restart nextdeployd.service`.
//
//coverage:ignore restarts the host's real daemon; restartDaemonViaSystemd is tested with a fake.
func queueDaemonUnitRestart(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "systemctl", "--no-block", "restart", daemonUnitName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl restart: %w: %s", err, strings.TrimSpace(string(out)))
	}

	return nil
}

// restartDaemonDetached starts a replacement daemon, then stops this one.
// For a daemon run by hand, outside systemd.
func (ch *CommandHandler) restartDaemonDetached() wire.Response {
	execPath, err := os.Executable()
	if err != nil {
		return commandHandlerFailure(fmt.Sprintf("failed to resolve executable path: %v", err))
	}

	// The new daemon must outlive this request, so it gets a context that is never canceled.
	// #nosec G204
	cmd := exec.CommandContext(context.Background(), execPath, "--foreground=true", "--config="+ch.config.ConfigPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err = cmd.Start()
	if err != nil {
		return commandHandlerFailure(fmt.Sprintf("failed to start new daemon process: %v", err))
	}

	log.Printf("New daemon process started (pid %d), shutting down current...", cmd.Process.Pid)

	// Reap the replacement if it exits while this process is still running,
	// so it never lingers as a zombie, and say why it stopped.
	go func() {
		waitErr := cmd.Wait()
		if waitErr != nil {
			log.Printf("Replacement daemon (pid %d) exited: %v", cmd.Process.Pid, waitErr)
		}
	}()

	// Minimal delay to let the new process bind the socket if necessary.
	time.Sleep(daemonRestartGracePeriod)
	ch.Shutdown()

	return commandHandlerSuccess("daemon restarted")
}

func (*CommandHandler) setUpCaddy(args map[string]any) wire.Response {
	setup, isBool := args["setup"].(bool)
	if !isBool || !setup {
		return commandHandlerFailure("setupCaddy requires 'setup: true'")
	}

	caddyfileContent, err := readOperatorCaddyfile()
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	// The destination is a fixed path. Only the content comes from the operator's own Caddyfile.
	err = os.WriteFile(setupCaddyTargetPath, caddyfileContent, setupCaddyfileMode) // #nosec G703
	if err != nil {
		return commandHandlerFailure(fmt.Sprintf("failed to write %s: %v", setupCaddyTargetPath, err))
	}

	err = reloadOrStartCaddy(context.Background(), "caddy", resolveTool("systemctl"))
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	log.Println("Caddy configured and running.")

	return commandHandlerSuccess("Caddy configured and running")
}

// readOperatorCaddyfile reads ~/app/.nextdeploy/caddy/Caddyfile, the file
// setupCaddy installs.
func readOperatorCaddyfile() ([]byte, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve home directory: %w", err)
	}

	caddyfilePath := filepath.Join(homeDir, "app", nextdeployDir, "caddy", "Caddyfile")

	log.Printf("Reading Caddyfile from: %s", caddyfilePath)

	content, err := os.ReadFile(filepath.Clean(caddyfilePath))
	if err != nil {
		return nil, fmt.Errorf("failed to read Caddyfile at %s: %w", caddyfilePath, err)
	}

	return content, nil
}

// reloadOrStartCaddy reloads the running Caddy with the installed Caddyfile
// and, if that fails, starts the Caddy service instead. caddyBin and
// systemctlBin name the binaries to run.
func reloadOrStartCaddy(ctx context.Context, caddyBin, systemctlBin string) error {
	// #nosec G204 -- fixed binaries chosen by the daemon, constant arguments
	out, err := exec.CommandContext(ctx, caddyBin, "reload", "--config", setupCaddyTargetPath).CombinedOutput()
	if err == nil {
		return nil
	}

	log.Printf("caddy reload failed (%v: %s), attempting systemctl start...", err, string(out))

	// #nosec G204
	startOut, startErr := exec.CommandContext(ctx, systemctlBin, "start", "caddy").CombinedOutput()
	if startErr != nil {
		return fmt.Errorf("failed to start Caddy service: %w — %s", startErr, string(startOut))
	}

	return nil
}

// selfUpdateInBackground checks for a newer daemon on every ship so servers
// pick up releases without a separate upgrade step. The returned channel is
// closed when the check, and any restart it queued, has finished; ship does
// not wait for it. A handler without a selfUpdate func (one not built by
// NewCommandHandler) skips the check.
func (ch *CommandHandler) selfUpdateInBackground() <-chan struct{} {
	done := make(chan struct{})
	if ch.selfUpdate == nil {
		close(done)

		return done
	}

	go func() {
		defer close(done)

		ch.updateDaemon("[ship]")
	}()

	return done
}

// updateDaemon installs a newer daemon if there is one, then restarts into
// it once no deploy holds a lock. The update used to restart the service
// itself, at once: a ship that triggered it, or any deploy running when the
// hourly check found a release, was killed halfway through activation.
func (ch *CommandHandler) updateDaemon(logPrefix string) {
	installed, err := ch.selfUpdate(shared.Version)

	switch {
	case err != nil:
		if !strings.Contains(err.Error(), "up to date") {
			log.Printf("%s Warning: auto-update check failed: %v", logPrefix, err)
		}

		return
	case !installed:
		return
	default:
		ch.restartIntoUpdate(logPrefix)
	}
}

// restartIntoUpdate stops accepting new operations, waits (up to
// restartIdleWait) for running ones to finish, then queues a restart of the
// daemon's unit. If one is still running after the wait it accepts
// operations again and leaves the restart to the operator. Outside systemd
// there is no unit to restart: it says so and leaves the new binary for the
// next start.
func (ch *CommandHandler) restartIntoUpdate(logPrefix string) {
	// systemd sets INVOCATION_ID in every service it starts.
	if os.Getenv("INVOCATION_ID") == "" {
		log.Printf("%s Daemon update installed; not running under systemd, so it takes effect "+
			"when nextdeployd is next started.", logPrefix)

		return
	}

	log.Printf("%s Daemon update installed; refusing new operations and restarting once "+
		"no deploy is running.", logPrefix)

	locks := ch.deployLocks
	if locks != nil && !locks.closeAndDrainWithin(ch.restartIdleWaitOrDefault(), daemonRestartingMessage) {
		log.Printf("%s Warning: a deploy was still running after %s, so the daemon did not restart "+
			"into the update; run: sudo systemctl restart %s", logPrefix, ch.restartIdleWaitOrDefault(), daemonUnitName)

		return
	}

	restart := ch.restartUnit
	if restart == nil {
		restart = queueDaemonUnitRestart
	}

	err := restart(context.Background())
	if err != nil {
		log.Printf("%s Warning: could not queue the restart into the update (%v); "+
			"run: sudo systemctl restart %s", logPrefix, err, daemonUnitName)

		if locks != nil {
			locks.reopen()
		}
	}
}

// removeFileBestEffort removes one file or symlink (never a tree) and logs any
// failure other than the path already being gone.
func removeFileBestEffort(logPrefix, path string) {
	err := os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		log.Printf("%s Warning: failed to remove %s: %v", logPrefix, path, err)
	}
}

// removeTreeBestEffort removes path and everything under it, logging failure.
func removeTreeBestEffort(logPrefix, path string) {
	err := os.RemoveAll(path)
	if err != nil {
		log.Printf("%s Warning: failed to remove %s: %v", logPrefix, path, err)
	}
}

// installRelease moves the unpacked tree into releaseDir. If uploads and apps
// are on different filesystems, it copies the tree instead.
func installRelease(tmpDir, releaseDir string) error {
	err := os.Rename(tmpDir, releaseDir)
	if err == nil {
		return nil
	}

	if !isCrossDevice(err) {
		return fmt.Errorf("failed to move release: %w", err)
	}

	log.Print("[ship] Cross-device rename, falling back to copy...")

	err = copyDir(tmpDir, releaseDir)
	if err != nil {
		return fmt.Errorf("failed to copy release: %w", err)
	}

	removeTreeBestEffort("[ship]", tmpDir)

	return nil
}

// unpackUpload checks that the "tarball" arg is a file inside the uploads dir, then
// extracts it into a fresh directory under the work tmp dir. The caller must remove
// tmpDir. If extraction fails, unpackUpload removes it itself.
func (ch *CommandHandler) unpackUpload(args map[string]any) (tarballPath, tmpDir string, err error) {
	tarballPath, present := StringArg(args, "tarball")
	if !present {
		return "", "", errMissingTarballArg
	}
	// Require the separator: a bare prefix check would also accept a sibling
	// directory such as /opt/nextdeploy/uploads-other.
	tarballPath = filepath.Clean(tarballPath)
	if !strings.HasPrefix(tarballPath, ch.dirs().uploads+string(filepath.Separator)) {
		return "", "", errTarballOutsideUploads
	}

	log.Printf("[ship] Starting deployment from: %s", tarballPath)

	err = os.MkdirAll(ch.dirs().workTmp, releaseDirMode)
	if err != nil {
		return "", "", fmt.Errorf("failed to ensure tmp dir: %w", err)
	}

	tmpDir, err = os.MkdirTemp(ch.dirs().workTmp, "unpack-*")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp dir in %s: %w", ch.dirs().workTmp, err)
	}

	log.Printf("[ship] Extracting to %s...", tmpDir)

	err = shared.ExtractTarGz(tarballPath, tmpDir)
	if err != nil {
		removeTreeBestEffort("[ship]", tmpDir)

		return "", "", fmt.Errorf("extraction failed: %w", err)
	}

	return tarballPath, tmpDir, nil
}

func (ch *CommandHandler) handleShip(args map[string]any) wire.Response {
	// ship = stage + activate under one lock, so a single-server deploy (and
	// an older CLI that only knows ship) behaves exactly as before. A fleet
	// deploy runs the two halves separately: see release_stage.go.
	staged, unlock, err := ch.stageRelease(args)

	// Checked once this ship holds its lock (or has already failed), so an
	// update the check installs restarts the daemon only after the ship.
	ch.selfUpdateInBackground()

	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	defer unlock()

	log.Printf("[ship] %s extracted to %s, activating...", staged.AppName, staged.ReleaseDir)

	return ch.activateRelease(staged)
}

// newShipReleaseID builds a release ID: {unix-timestamp}-{shortSha}. The
// leading timestamp keeps lexicographic ordering aligned with chronological
// ordering (so the existing sort.Strings rollback walk still works), while the
// trailing short SHA gives a human-readable identity for operators and lets
// --toCommit lookups avoid reading every metadata.json. Falls back to "nogit"
// when the build had no git context (e.g. CI without a checkout).
func newShipReleaseID(deployedAt time.Time, gitCommit string) string {
	return fmt.Sprintf("%d-%s", deployedAt.Unix(), shortSha(gitCommit))
}

// placeShipRelease moves the unpacked upload in tmpDir to the app's releases
// directory and fixes ownership and permissions. It returns the release
// directory. On error, tmpDir may still exist and is the caller's to remove.
func (ch *CommandHandler) placeShipRelease(appName, releaseID, tmpDir string) (string, error) {
	releaseDir := filepath.Join(ch.dirs().apps, appName, "releases", releaseID)

	// #nosec G301 G703
	err := os.MkdirAll(filepath.Dir(releaseDir), releaseDirMode)
	if err != nil {
		return "", fmt.Errorf("failed to create releases dir: %w", err)
	}

	// The app dir and releases dir belong to root (group nextdeploy): the app
	// may read its releases but never rename or replace them.
	owner := ch.releaseOwner()

	err = secureAppDirs(filepath.Join(ch.dirs().apps, appName), owner)
	if err != nil {
		return "", err
	}

	log.Printf("[ship] Moving %s -> %s", tmpDir, releaseDir)

	err = installRelease(tmpDir, releaseDir)
	if err != nil {
		return "", err
	}

	// Give the fresh release (and only it) to the service account, without
	// following any symlink in it.
	ensureReleasePermissions(releaseDir, owner)

	return releaseDir, nil
}

// fingerprintShipRelease fingerprints the release BEFORE it runs, into a
// root-only directory the app can't write: `nextdeploy security check`
// compares against it to catch app files modified in place (webshells,
// backdoored node_modules). Best-effort: a failure here must not block a deploy.
// integrityDir is hostsec.DefaultIntegrityDir outside tests.
func (ch *CommandHandler) fingerprintShipRelease(integrityDir, appName, releaseID, releaseDir string) {
	err := hostsec.WriteReleaseManifest(integrityDir, ch.dirs().apps, appName, releaseID, releaseDir)
	if err != nil {
		log.Printf("[ship] Warning: could not fingerprint release for tamper detection: %v", err)
	}
}

// newReleaseContext describes a release on disk for activateRelease. Ship
// passes the uploaded tarball so it is deleted after a successful activation;
// rollback passes "".
func newReleaseContext(
	appName, domain, releaseDir, releaseID, dopplerToken, tarballPath string, meta *nextcore.NextCorePayload,
) *ReleaseContext {
	return &ReleaseContext{
		AppName:          appName,
		Domain:           domain,
		ReleaseDir:       releaseDir,
		ReleaseID:        releaseID,
		OutputMode:       string(meta.OutputMode),
		DopplerToken:     dopplerToken,
		PackageManager:   meta.PackageManager,
		TarballPath:      tarballPath,
		DetectedFeatures: meta.DetectedFeatures,
		DistDir:          meta.DistDir,
		ExportDir:        meta.ExportDir,
		Resources:        meta.Resources,
		HealthPath:       meta.HealthPath,
		Metadata:         meta,
	}
}

// ReleaseContext describes one release to activate. ship builds it from a
// fresh upload; rollback builds it from a release already on disk.
type ReleaseContext struct {
	AppName          string
	Domain           string
	ReleaseDir       string
	ReleaseID        string
	OutputMode       string
	DopplerToken     string
	PackageManager   string
	TarballPath      string
	DetectedFeatures *nextcore.DetectedFeatures
	DistDir          string
	ExportDir        string
	Resources        *config.ResourceLimits
	HealthPath       string
	Metadata         *nextcore.NextCorePayload
}

// runtimeDriftWarningFormat streams a host runtime drift warning to the
// operator's CLI through the daemon log.
const runtimeDriftWarningFormat = "[drift] ⚠️  Host environment drift detected — %s. " +
	"The artifact was compiled against a different runtime and may misbehave; " +
	"re-prepare or rebuild if it crashes."

func (ch *CommandHandler) activateRelease(ctx *ReleaseContext) wire.Response {
	// Host runtime drift: records the baseline on first deploy; on later deploys
	// warns loudly if Node/glibc/arch changed out from under the compiled
	// artifact (e.g. an apt upgrade). Streams to the operator's CLI.
	for _, warning := range CheckRuntimeDrift(ch.stateManager) {
		log.Printf(runtimeDriftWarningFormat, warning)
	}

	activation, err := ch.newActivation(ctx)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}
	// Defers run last-in first-out: undo first, then close any port
	// reservation that is still open.
	defer activation.freePortReservation()
	defer func() {
		if !activation.committed {
			activation.undo()
		}
	}()

	log.Printf("[activate] Allocated port %d for release %s", activation.port, ctx.ReleaseID)

	steps := []func() error{activation.startCandidate, activation.prepareCandidate, activation.switchTraffic}
	for _, step := range steps {
		stepErr := step()
		if stepErr != nil {
			return commandHandlerFailure(stepErr.Error())
		}
	}

	activation.committed = true

	// The release has been live: it is history now, never a stale stage.
	clearStagedMarker(filepath.Join(ch.dirs().apps, ctx.AppName), ctx.ReleaseID)

	activation.retirePreviousRelease()

	return commandHandlerSuccess(fmt.Sprintf("Successfully activated release %s for %s", ctx.ReleaseID, ctx.AppName))
}

// releaseActivation holds the state of one activation: what was live before
// it started, the candidate's port, and which steps have run. If the
// activation fails, undo uses that record to put things back.
type releaseActivation struct {
	ch  *CommandHandler
	ctx *ReleaseContext

	// What was live before this activation.
	currentSymlink   string
	portFilePath     string
	previousTarget   string // "" when the app had no current release.
	hadCurrent       bool
	previousPort     int
	previousPortFile []byte
	hadPortFile      bool

	port        int
	releasePort func() error // closes our port reservation; nil once closed.

	// Steps that have run, so undo knows what to revert.
	serviceName      string
	serviceGenerated bool
	sidecarPort      int
	sidecarStarted   bool
	oldFragment      []byte
	hadOldFragment   bool
	fragmentChanged  bool
	// caddyBefore is the main Caddyfile and DNS token before this
	// activation changed them; rollback puts them back with the fragment.
	caddyBefore caddySnapshot
	committed   bool
	// caddy is the held-lock view of the Caddy manager while
	// routeCaddyToCandidate or rollbackCaddy holds the host-wide Caddy lock
	// (see withCaddyHeld); nil otherwise.
	caddy *CaddyManager
}

// newActivation records what is live now and reserves a port for the
// candidate. It reuses the app's previous port when that port is still free.
func (ch *CommandHandler) newActivation(ctx *ReleaseContext) (*releaseActivation, error) {
	appDir := filepath.Join(ch.dirs().apps, ctx.AppName)
	activation := &releaseActivation{
		ch:               ch,
		ctx:              ctx,
		currentSymlink:   filepath.Join(appDir, "current"),
		portFilePath:     filepath.Join(appDir, "port"),
		previousTarget:   "",
		hadCurrent:       false,
		previousPort:     ch.stateManager.GetPort(ctx.AppName),
		previousPortFile: nil,
		hadPortFile:      false,
		port:             0,
		releasePort:      nil,
		serviceName:      "",
		serviceGenerated: false,
		sidecarPort:      0,
		sidecarStarted:   false,
		oldFragment:      nil,
		hadOldFragment:   false,
		fragmentChanged:  false,
		committed:        false,
		caddy:            nil,
		caddyBefore: caddySnapshot{
			mainBefore: nil, hadMain: false, mainWritten: nil, tokenBefore: nil, hadToken: false, tokenTaken: false,
		},
	}

	var err error

	activation.previousTarget, activation.hadCurrent, err = readSymlinkTarget(activation.currentSymlink)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect current release link: %w", err)
	}

	activation.previousPortFile, activation.hadPortFile, err = readOptionalFile(activation.portFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect current app port file: %w", err)
	}

	activation.port = activation.previousPort
	if activation.port != 0 && isPortAvailable(activation.port) {
		return activation, nil
	}

	port, release, err := findFreePort()
	if err != nil {
		return nil, fmt.Errorf("failed to allocate port: %w", err)
	}

	activation.port, activation.releasePort = port, release
	ch.stateManager.SetPort(ctx.AppName, port)

	err = ch.stateManager.Save()
	if err != nil {
		log.Printf("[activate] Warning: failed to save state: %v", err)
	}

	return activation, nil
}

// freePortReservation closes the listener holding the candidate's port, if
// one is open. It is safe to call more than once.
func (a *releaseActivation) freePortReservation() {
	if a.releasePort == nil {
		return
	}

	err := a.releasePort()
	if err != nil {
		log.Printf("[activate] Warning: failed to close reservation for port %d: %v", a.port, err)
	}

	a.releasePort = nil
}

// startCandidate renders secrets, installs and starts the release's systemd
// unit, and waits for it to serve a non-5xx response.
func (a *releaseActivation) startCandidate() error {
	handler, ctx := a.ch, a.ctx
	// Persisted secrets: render the store into this release's EnvironmentFile
	// before the unit exists. Fail hard — starting a release without its known
	// secrets is exactly the failure mode this prevents.
	// The Doppler token is the one this ship or rollback was given, else the
	// app's stored runtime token (secrets.doppler.runtime): with one, the
	// unit runs the app under `doppler run`.
	dopplerToken, err := handler.runtimeDopplerToken(ctx.AppName, ctx.DopplerToken)
	if err != nil {
		return fmt.Errorf("failed to render secrets env file: %w", err)
	}

	overrides := map[string]string{dopplerTokenEnv: dopplerToken}

	err = handler.renderEnvFile(ctx.AppName, ctx.ReleaseDir, overrides)
	if err != nil {
		return fmt.Errorf("failed to render secrets env file: %w", err)
	}

	a.serviceName, a.serviceGenerated, err = handler.processManager.GenerateServiceFile(
		ctx.AppName, ctx.ReleaseDir, ctx.OutputMode, dopplerToken, a.port,
		ctx.PackageManager, ctx.ReleaseID, ctx.Resources,
	)
	if err != nil {
		return fmt.Errorf("failed to generate service file: %w", err)
	}

	started := time.Now()

	if a.serviceGenerated {
		err = a.startCandidateService(handler.processManager)
		if err != nil {
			return err
		}
	}

	log.Printf("[activate] Waiting for app to become healthy on port %d...", a.port)

	err = a.waitForCandidate(started)
	if err != nil {
		log.Printf("[activate] Health check failed on port %d, cleaning up...", a.port)

		return fmt.Errorf("health check failed after 5m: %w", err)
	}
	// The healthy service owns the port now; close our listener if still open.
	a.freePortReservation()

	return nil
}

// waitForCandidate waits for the candidate to serve. The port reservation
// must close before Node can bind, so another process can take the port in
// between; Node then fails with EADDRINUSE. When the unit's journal shows
// that, the candidate moves to a fresh port once and is waited on again.
func (a *releaseActivation) waitForCandidate(started time.Time) error {
	healthPath := a.ctx.HealthPath
	if !a.serviceGenerated {
		return waitForHealthy(a.port, healthPath, candidateHealthTimeout)
	}

	processes := a.ch.processManager
	taken := a.port

	err := waitForHealthyUnless(taken, healthPath, candidateHealthTimeout, func() bool {
		return processes.UnitPortInUse(a.serviceName, taken, started)
	})
	if !errors.Is(err, errNodePortTaken) {
		return err
	}

	port, err := moveUnitToFreshPort(processes, a.serviceName)
	if err != nil {
		return fmt.Errorf("move %s off taken port %d: %w", a.ctx.AppName, taken, err)
	}

	log.Printf("[activate] port %d for %s was taken before Node bound it; moved release %s to %d",
		taken, a.ctx.AppName, a.ctx.ReleaseID, port)

	a.port = port
	a.ch.stateManager.SetPort(a.ctx.AppName, port)

	err = a.ch.stateManager.Save()
	if err != nil {
		log.Printf("[activate] Warning: failed to save state: %v", err)
	}

	return waitForHealthy(port, healthPath, candidateHealthTimeout)
}

// moveUnitToFreshPort points serviceName at a fresh loopback port and
// restarts it. The port stays reserved until just before the restart.
func moveUnitToFreshPort(processes *ProcessManager, serviceName string) (int, error) {
	port, release, err := findFreePort()
	if err != nil {
		return 0, err
	}

	err = processes.SetUnitPort(serviceName, port)

	releaseErr := release()
	if err != nil || releaseErr != nil {
		return 0, errors.Join(err, releaseErr)
	}

	err = processes.RestartService(serviceName)
	if err != nil {
		return 0, err
	}

	return port, nil
}

// candidateServiceRunner is the part of ProcessManager that starts a
// candidate's systemd unit, so tests can stand in for systemctl.
type candidateServiceRunner interface {
	StartService(serviceName string) error
	RemoveService(serviceName string) error
}

// startCandidateService starts the freshly generated unit. A unit that fails
// to start is removed again.
func (a *releaseActivation) startCandidateService(runner candidateServiceRunner) error {
	// Our listener must close BEFORE the service starts, or it can't bind the port.
	if a.releasePort != nil {
		log.Printf("[activate] Releasing reserved port %d before starting service", a.port)
		a.freePortReservation()
	}

	err := runner.StartService(a.serviceName)
	if err != nil {
		removeErr := runner.RemoveService(a.serviceName)
		if removeErr != nil {
			log.Printf("[activate] failed to remove service %s after failed start: %v", a.serviceName, removeErr)
		}

		return fmt.Errorf("failed to start service: %w", err)
	}

	return nil
}

// prepareCandidate saves the candidate's port with its release, syncs its
// static assets, and starts its Go sidecar if enabled.
func (a *releaseActivation) prepareCandidate() error {
	ctx := a.ctx
	// Persist the candidate's port with its release. Startup can then recover
	// the correct port even if the daemon restarts during the symlink handoff.
	// The release dir is app-writable once it has run (rollback), so the
	// write goes through os.Root and cannot be steered outside it.
	err := writeReleasePortIn(ctx.ReleaseDir, a.port)
	if err != nil {
		return fmt.Errorf("failed to persist candidate release port: %w", err)
	}

	sharedStaticDir := filepath.Join(a.ch.dirs().apps, ctx.AppName, "shared_static")

	err = syncSharedStatic(ctx.ReleaseDir, filepath.Join(ctx.DistDir, "static"), sharedStaticDir)
	if err != nil {
		return err
	}

	a.startSidecar(sharedStaticDir)

	return nil
}

// startSidecar starts the release's Go sidecar when the metadata enables it.
// If the sidecar fails to start, the release is served by Node.js alone.
func (a *releaseActivation) startSidecar(sharedStaticDir string) {
	ctx := a.ctx
	if ctx.Metadata == nil || ctx.Metadata.GoSidecar == nil || !ctx.Metadata.GoSidecar.Enabled ||
		ctx.OutputMode == string(nextcore.OutputModeExport) {
		return
	}

	port, err := a.ch.sidecarManager.Upsert(ctx.AppName, ctx.ReleaseDir, sharedStaticDir, a.port, ctx.Metadata)
	if err != nil {
		log.Printf("[gosidecar] failed to start sidecar for %s release %s; continuing with Node.js fallback: %v",
			ctx.AppName, ctx.ReleaseID, err)

		return
	}

	a.sidecarPort, a.sidecarStarted = port, true
}

// switchTraffic points Caddy at the candidate, then flips `current` and the
// app's port file. Caddy changes before the pointer, so if any step fails the
// previous Caddy fragment is restored and the old release keeps serving.
func (a *releaseActivation) switchTraffic() error {
	err := a.routeCaddyToCandidate()
	if err != nil {
		return err
	}

	return a.pointCurrentAtCandidate()
}

// releaseHSTS is the release's app.hsts; nil without metadata.
func releaseHSTS(meta *nextcore.NextCorePayload) *config.HSTSConfig {
	if meta == nil {
		return nil
	}

	return meta.Config.HSTS
}

// releaseWAF is the release's app.waf; nil (detect) without metadata.
func releaseWAF(meta *nextcore.NextCorePayload) *config.WAFConfig {
	if meta == nil {
		return nil
	}

	return meta.Config.WAF
}

// releaseCSP is the release's app.csp; nil (report-only) without metadata.
func releaseCSP(meta *nextcore.NextCorePayload) *config.CSPConfig {
	if meta == nil {
		return nil
	}

	return meta.Config.CSP
}

// releaseSafeConfig is the release's config, nil without metadata.
func releaseSafeConfig(meta *nextcore.NextCorePayload) *config.SafeConfig {
	if meta == nil {
		return nil
	}

	return &meta.Config
}

// releaseClientIPSource is the release's app.behind_cloudflare as a Caddy
// client IP source; direct without metadata.
func releaseClientIPSource(meta *nextcore.NextCorePayload) caddyconf.ClientIPSource {
	return releaseClientIP(meta).Source
}

// releaseClientIP is where the release wants Caddy to take the visitor IP
// from: app.behind_cloudflare, or ingress.trusted_proxies (ingress.type:
// external). Direct without metadata.
func releaseClientIP(meta *nextcore.NextCorePayload) caddyconf.ClientIP {
	if meta == nil {
		return caddyconf.ClientIP{Source: caddyconf.ClientIPDirect, Proxies: nil, ProxyProtocol: false}
	}

	return caddyconf.ClientIPFromConfig(&meta.Config)
}

// errClientIPConflict means two apps on one server need global Caddy options
// that cannot both hold.
var errClientIPConflict = errors.New("apps on this server disagree on where the visitor IP comes from")

// hostClientIP resolves the host-wide Caddy client IP settings across every
// active app on the VPS. The global block is shared, so shipping one app must
// not strip another's trust: if the shipping release or any other active app
// is behind Cloudflare, Cloudflare stays trusted, and the proxies of every
// app behind a provider load balancer are trusted together. Cloudflare and a
// provider load balancer on one server cannot be combined (the load balancer
// would pass on a CF-Connecting-IP header a visitor sent), and neither can
// load balancers that disagree on the PROXY protocol.
func (ch *CommandHandler) hostClientIP(shippingApp string, shipping caddyconf.ClientIP) (caddyconf.ClientIP, error) {
	settings := map[string]caddyconf.ClientIP{shippingApp: shipping}

	for name, meta := range ch.otherActiveApps(shippingApp) {
		settings[name] = releaseClientIP(meta)
	}

	return mergeClientIP(settings)
}

// otherActiveApps reads the metadata of every app's live release on this
// host, except skip. An app without a readable live release is left out.
func (ch *CommandHandler) otherActiveApps(skip string) map[string]*nextcore.NextCorePayload {
	apps := map[string]*nextcore.NextCorePayload{}

	entries, err := os.ReadDir(ch.dirs().apps)
	if err != nil {
		return apps
	}

	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || name == skip {
			continue
		}

		releaseDir, evalErr := filepath.EvalSymlinks(filepath.Join(ch.dirs().apps, name, "current"))
		if evalErr != nil {
			continue
		}

		meta, metaErr := readMetadata(releaseDir)
		if metaErr == nil {
			apps[name] = meta
		}
	}

	return apps
}

// mergeClientIP combines every app's client IP settings into the one global
// block (see hostClientIP).
func mergeClientIP(settings map[string]caddyconf.ClientIP) (caddyconf.ClientIP, error) {
	cloudflare := appsWithSource(settings, caddyconf.ClientIPCloudflare)
	proxied := appsWithSource(settings, caddyconf.ClientIPProxies)

	switch {
	case len(cloudflare) > 0 && len(proxied) > 0:
		return caddyconf.ClientIP{}, fmt.Errorf("%w: %s behind Cloudflare, %s behind a provider load balancer "+
			"(ingress.type: external); serve them from different servers", errClientIPConflict,
			strings.Join(cloudflare, ", "), strings.Join(proxied, ", "))
	case len(cloudflare) > 0:
		return caddyconf.ClientIP{Source: caddyconf.ClientIPCloudflare, Proxies: nil, ProxyProtocol: false}, nil
	case len(proxied) > 0:
		return mergeProxies(settings, proxied)
	default:
		return caddyconf.ClientIP{Source: caddyconf.ClientIPDirect, Proxies: nil, ProxyProtocol: false}, nil
	}
}

// appsWithSource are the apps whose client IP comes from source, sorted.
func appsWithSource(settings map[string]caddyconf.ClientIP, source caddyconf.ClientIPSource) []string {
	var names []string

	for _, name := range slices.Sorted(maps.Keys(settings)) {
		if settings[name].Source == source {
			names = append(names, name)
		}
	}

	return names
}

// mergeProxies trusts the proxies of every app behind a load balancer.
func mergeProxies(settings map[string]caddyconf.ClientIP, names []string) (caddyconf.ClientIP, error) {
	merged := caddyconf.ClientIP{
		Source: caddyconf.ClientIPProxies, Proxies: nil, ProxyProtocol: settings[names[0]].ProxyProtocol,
	}

	for _, name := range names {
		if settings[name].ProxyProtocol != merged.ProxyProtocol {
			return caddyconf.ClientIP{}, fmt.Errorf("%w: %s and %s disagree on ingress.proxy_protocol",
				errClientIPConflict, names[0], name)
		}

		merged.Proxies = append(merged.Proxies, settings[name].Proxies...)
	}

	slices.Sort(merged.Proxies)
	merged.Proxies = slices.Compact(merged.Proxies)

	return merged, nil
}

// routeCaddyToCandidate snapshots the app's Caddy fragment, the main
// Caddyfile and the app's DNS token, writes the candidate's, and validates
// and reloads Caddy. Until the fragment is committed a failure puts the main
// Caddyfile and token back itself; after, rollbackCaddy restores all three.
//
// The whole step runs under one hold of the host-wide Caddy lock, so a
// `caddy-ban reload` or another app's deploy can't validate or reload a
// config this activation has only half written.
func (a *releaseActivation) routeCaddyToCandidate() error {
	return a.withCaddyHeld(a.routeCaddyToCandidateHeld)
}

// withCaddyHeld runs step with a.caddy set to a held-lock view of the Caddy
// manager. Nested calls (a failed route rolling back) reuse the hold already
// taken instead of waiting for it.
func (a *releaseActivation) withCaddyHeld(step func() error) error {
	if a.caddy != nil {
		return step()
	}

	return a.ch.caddyManager.WithCaddyLockHeld(func(held *CaddyManager) error {
		a.caddy = held

		defer func() { a.caddy = nil }()

		return step()
	})
}

// caddyManager is the held-lock view during withCaddyHeld, otherwise the
// handler's manager (whose methods take the lock per call).
func (a *releaseActivation) caddyManager() *CaddyManager {
	if a.caddy != nil {
		return a.caddy
	}

	return a.ch.caddyManager
}

// candidateSite is the Caddy site of the candidate release.
func (a *releaseActivation) candidateSite() *AppSite {
	ctx := a.ctx
	dnsProvider, dnsToken := a.ch.dnsSite(ctx.AppName, releaseSafeConfig(ctx.Metadata))

	return &AppSite{
		AppName:     ctx.AppName,
		Domain:      ctx.Domain,
		OutputMode:  ctx.OutputMode,
		Port:        a.port,
		AppDir:      ctx.ReleaseDir,
		Features:    ctx.DetectedFeatures,
		DistDir:     ctx.DistDir,
		ExportDir:   ctx.ExportDir,
		SidecarPort: a.sidecarPort,
		HSTS:        releaseHSTS(ctx.Metadata),
		WAF:         releaseWAF(ctx.Metadata),
		CSP:         releaseCSP(ctx.Metadata),
		OriginCA:    ctx.Metadata != nil && ctx.Metadata.Config.OriginCA,
		DNSProvider: dnsProvider,
		DNSToken:    dnsToken,
	}
}

// routeCaddyToCandidateHeld is routeCaddyToCandidate under the Caddy lock.
func (a *releaseActivation) routeCaddyToCandidateHeld() error {
	caddy, ctx := a.caddyManager(), a.ctx

	clientIP, err := a.ch.hostClientIP(ctx.AppName, releaseClientIP(ctx.Metadata))
	if err != nil {
		return fmt.Errorf("failed to update main Caddyfile: %w", err)
	}

	a.oldFragment, a.hadOldFragment, err = caddy.ReadConfigFragment(ctx.AppName)
	if err != nil {
		return fmt.Errorf("failed to snapshot existing Caddy config: %w", err)
	}

	err = a.snapshotCaddyInputs()
	if err != nil {
		return err
	}

	err = caddy.EnsureMainCaddyfileFor(clientIP)

	// Recorded even on failure: a half-written file is restored too.
	a.recordMainCaddyfileWritten()

	if err != nil {
		return activationFailure("failed to update main Caddyfile", err, a.restoreCaddyInputs())
	}

	err = caddy.GenerateConfig(a.candidateSite())
	if err != nil {
		return activationFailure("failed to configure Caddy", err, a.restoreCaddyInputs())
	}

	a.fragmentChanged = true

	err = caddy.Validate()
	if err != nil {
		return a.abortCaddy("Caddy validation failed", err, nil)
	}

	err = caddy.Reload()
	if err != nil {
		return a.abortCaddy("failed to reload Caddy", err, nil)
	}

	return nil
}

// pointCurrentAtCandidate atomically repoints `current` at the candidate and
// records its port in the app's port file.
func (a *releaseActivation) pointCurrentAtCandidate() error {
	tmpSymlink := a.currentSymlink + ".tmp"

	removeFileBestEffort("[activate]", tmpSymlink)

	err := os.Symlink(a.ctx.ReleaseDir, tmpSymlink)
	if err != nil {
		return a.abortCaddy("failed to create candidate current symlink", err, nil)
	}

	err = os.Rename(tmpSymlink, a.currentSymlink)
	if err != nil {
		removeFileBestEffort("[activate]", tmpSymlink)

		return a.abortCaddy("failed to switch current symlink", err, nil)
	}
	// The pointer has moved. If the port file can't follow, move it back
	// before restoring Caddy.
	err = writeReleasePort(a.portFilePath, a.port)
	if err != nil {
		linkErr := a.restoreCurrentSymlink()

		return a.abortCaddy("failed to persist active app port", err, linkErr)
	}

	return nil
}

// abortCaddy restores the previous Caddy fragment at once, so the returned
// error can say whether that worked. It clears fragmentChanged so undo does
// not restore it a second time. linkErr is a failed symlink restore to
// report alongside, or nil.
func (a *releaseActivation) abortCaddy(action string, cause, linkErr error) error {
	caddyErr := a.rollbackCaddy()
	a.fragmentChanged = false

	return activationFailure(action, cause, combineRollbackErrors(caddyErr, linkErr))
}

// combineRollbackErrors merges a failed Caddy restore and a failed symlink
// restore into one error, or nil when both succeeded.
func combineRollbackErrors(caddyErr, linkErr error) error {
	switch {
	case linkErr == nil:
		return caddyErr
	case caddyErr == nil:
		return fmt.Errorf("restore current symlink: %w", linkErr)
	default:
		return fmt.Errorf("%w; restore current symlink: %w", caddyErr, linkErr)
	}
}

// undo reverts the steps of a failed activation, newest first, so the
// previous release keeps serving as before. Each revert is best-effort and
// only logs its failure.
func (a *releaseActivation) undo() {
	handler, app := a.ch, a.ctx.AppName
	if a.fragmentChanged {
		err := a.rollbackCaddy()
		if err != nil {
			log.Printf("[activate] failed to restore prior Caddy routing for %s: %v", app, err)
		}
	}

	if a.sidecarStarted {
		err := handler.sidecarManager.StopRelease(app, a.ctx.ReleaseDir)
		if err != nil {
			log.Printf("[gosidecar] failed to stop candidate sidecar for %s: %v", app, err)
		}
	}

	if a.serviceGenerated && a.serviceName != "" {
		err := handler.processManager.RemoveService(a.serviceName)
		if err != nil {
			log.Printf("[activate] failed to remove candidate service %s: %v", a.serviceName, err)
		}
	}

	handler.stateManager.SetPort(app, a.previousPort)

	err := handler.stateManager.Save()
	if err != nil {
		log.Printf("[activate] failed to restore app port state for %s: %v", app, err)
	}

	err = a.restorePortFile()
	if err != nil {
		log.Printf("[activate] failed to restore app port file for %s: %v", app, err)
	}
}

// restorePortFile puts the app's port file back as it was before the
// activation: the old content, or no file at all.
func (a *releaseActivation) restorePortFile() error {
	if !a.hadPortFile {
		return removeIfPresent(a.portFilePath)
	}

	return writeAtomicPort(a.portFilePath, a.previousPortFile)
}

// restoreCurrentSymlink points `current` back at the previous release, or
// removes it when the app had no current release.
func (a *releaseActivation) restoreCurrentSymlink() error {
	if !a.hadCurrent {
		return removeIfPresent(a.currentSymlink)
	}

	return replaceSymlink(a.currentSymlink, a.previousTarget)
}

// syncSharedStatic copies a release's static assets into the app's shared
// static directory. Clients still on the old release keep loading their chunks
// after Caddy switches roots. A release with no static directory is skipped.
// Any other failure to open it fails the step: skipping the sync would make
// old clients' chunk loads fail after the switch, with nothing reported.
//
// A rollback re-activates a release the app could write while it was live,
// and shared_static is served publicly. So both sides go through os.Root:
// the static dir must resolve inside the release, symlinks in it are skipped
// (never published), and each file lands in shared_static as a fresh temp
// file renamed into place, which replaces a planted link instead of writing
// through it. shared_static stays root-owned; Caddy reads it as "other".
func syncSharedStatic(releaseDir, staticRel, sharedStaticDir string) error {
	release, err := os.OpenRoot(releaseDir)
	if err != nil {
		return fmt.Errorf("open release %s: %w", releaseDir, err)
	}
	defer closeRootBestEffort(release)

	source, err := release.OpenRoot(staticRel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open release static directory %s: %w", staticRel, err)
	}

	defer closeRootBestEffort(source)

	// #nosec G301 -- static assets dir is served by Caddy, needs group/other traversal
	err = os.MkdirAll(sharedStaticDir, sharedStaticDirMode)
	if err != nil {
		return fmt.Errorf("failed to create shared static directory: %w", err)
	}

	published, err := os.OpenRoot(sharedStaticDir)
	if err != nil {
		return fmt.Errorf("failed to open shared static directory: %w", err)
	}
	defer closeRootBestEffort(published)

	err = fs.WalkDir(source.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		return copyStaticEntry(source, published, name, entry)
	})
	if err != nil {
		return fmt.Errorf("failed to sync shared static assets: %w", err)
	}

	log.Printf("[activate] Synced static assets to %s", sharedStaticDir)

	return nil
}

// copyStaticEntry mirrors one entry of a release's static dir into published.
// Directories are created, regular files copied; symlinks and anything else
// are skipped. fs.WalkDir never descends into a symlinked directory.
func copyStaticEntry(source, published *os.Root, name string, entry fs.DirEntry) error {
	switch {
	case entry.IsDir():
		if name == "." {
			return nil
		}

		err := published.MkdirAll(name, sharedStaticDirMode)
		if err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}

		return nil
	case entry.Type().IsRegular():
		return copyStaticFile(source, published, name)
	default:
		log.Printf("[activate] Skipping non-regular static entry %s", name)

		return nil
	}
}

// copyStaticFile copies one regular file from source to published.
func copyStaticFile(source, published *os.Root, name string) error {
	asset, err := source.Open(name)
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}
	defer closeFileBestEffort(asset)

	// Opening by name follows a link swapped in after the walk; check what
	// was actually opened.
	info, err := asset.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", name, err)
	}

	if !info.Mode().IsRegular() {
		return nil
	}

	return writeFileInRoot(published, name, asset, staticFileMode)
}

// writeFileInRoot writes content to name inside root through a fresh
// O_EXCL temp file renamed into place: whatever sits at name (a symlink
// included) is replaced, never written through, and nothing leaves root.
func writeFileInRoot(root *os.Root, name string, content io.Reader, perm fs.FileMode) error {
	tmpName := filepath.Join(filepath.Dir(name), fmt.Sprintf(".nd-tmp-%d-%s", os.Getpid(), filepath.Base(name)))

	out, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if errors.Is(err, fs.ErrExist) {
		err = root.Remove(tmpName)
		if err == nil {
			out, err = root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		}
	}

	if err != nil {
		return fmt.Errorf("create %s: %w", tmpName, err)
	}

	_, err = io.Copy(out, content)
	if err != nil {
		removeInRootBestEffort(root, tmpName)

		return closeFileAfterError(out, fmt.Errorf("write %s: %w", name, err))
	}

	err = out.Chmod(perm)
	if err != nil {
		removeInRootBestEffort(root, tmpName)

		return closeFileAfterError(out, fmt.Errorf("chmod %s: %w", name, err))
	}

	err = out.Close()
	if err != nil {
		removeInRootBestEffort(root, tmpName)

		return fmt.Errorf("close %s: %w", name, err)
	}

	err = root.Rename(tmpName, name)
	if err != nil {
		removeInRootBestEffort(root, tmpName)

		return fmt.Errorf("rename into %s: %w", name, err)
	}

	return nil
}

// removeInRootBestEffort removes name inside root, logging a failure.
func removeInRootBestEffort(root *os.Root, name string) {
	err := root.Remove(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("[activate] Warning: remove %s: %v", name, err)
	}
}

// closeFileBestEffort closes a file opened only for reading, logging a failure.
func closeFileBestEffort(file *os.File) {
	err := file.Close()
	if err != nil {
		log.Printf("[activate] Warning: close %s: %v", file.Name(), err)
	}
}

// retirePreviousRelease runs after the new release is live. It stops the old
// release's sidecar, removes stale units, prunes old releases and deletes the
// upload. Each step is best-effort: the deploy has already succeeded.
// previousTarget is empty on an app's first deploy. When the new release did
// not start a sidecar, any sidecar still registered for it is stopped.
func (a *releaseActivation) retirePreviousRelease() {
	handler, ctx := a.ch, a.ctx

	if a.previousTarget != "" && a.previousTarget != ctx.ReleaseDir {
		err := handler.sidecarManager.StopRelease(ctx.AppName, a.previousTarget)
		if err != nil {
			log.Printf("[gosidecar] failed to retire prior release %s for %s: %v", a.previousTarget, ctx.AppName, err)
		}
	}

	if !a.sidecarStarted {
		err := handler.sidecarManager.StopRelease(ctx.AppName, ctx.ReleaseDir)
		if err != nil {
			log.Printf("[gosidecar] failed to stop disabled sidecar for %s release %s: %v", ctx.AppName, ctx.ReleaseID, err)
		}
	}

	handler.removeStaleServices(ctx.AppName, a.serviceName)
	handler.pruneAppHistory(ctx.AppName, a.previousReleaseID())

	if ctx.TarballPath != "" {
		removeFileBestEffort("[activate]", ctx.TarballPath)
	}
}

// removeStaleServices removes every unit of the app except keepService.
func (ch *CommandHandler) removeStaleServices(appName, keepService string) {
	services, err := ch.processManager.FindAppServices(appName)
	if err != nil {
		return
	}

	for _, service := range services {
		if service == keepService {
			continue
		}

		log.Printf("[activate] Cleaning up old service: %s", service)

		removeErr := ch.processManager.RemoveService(service)
		if removeErr != nil {
			log.Printf("[activate] Warning: failed to remove old service %s: %v", service, removeErr)
		}
	}
}

// previousReleaseID is the release that was live before this activation,
// "" on an app's first deploy.
func (a *releaseActivation) previousReleaseID() string {
	if a.previousTarget == "" {
		return ""
	}

	return filepath.Base(a.previousTarget)
}

// pruneAppHistory deletes releases beyond the retention window, then the
// shared static files only those releases used. previous, the release live
// a moment ago, is never pruned.
func (ch *CommandHandler) pruneAppHistory(appName, previous string) {
	err := ch.pruneReleases(appName, retainedReleaseCount, previous)
	if err != nil {
		log.Printf("[activate] Warning: failed to prune releases: %v", err)

		return
	}

	err = ch.pruneSharedStatic(appName, retainedReleaseCount, previous)
	if err != nil {
		log.Printf("[activate] Warning: failed to prune shared static assets: %v", err)
	}
}

// rollbackCaddy puts back the main Caddyfile, the app's DNS token and its
// Caddy fragment as they were before this activation, then validates and
// reloads Caddy. The fragment is restored last: its sandbox validation reads
// the main Caddyfile, and its DNS challenge the token.
//
// Like routeCaddyToCandidate it runs under one hold of the Caddy lock, the
// same hold when it is called from inside routeCaddyToCandidate.
func (a *releaseActivation) rollbackCaddy() error {
	return a.withCaddyHeld(a.rollbackCaddyHeld)
}

// rollbackCaddyHeld is rollbackCaddy under the Caddy lock.
func (a *releaseActivation) rollbackCaddyHeld() error {
	inputsErr := a.restoreCaddyInputs()

	err := a.restorePreviousFragment()
	if err != nil {
		return errors.Join(fmt.Errorf("restore previous fragment: %w", err), inputsErr)
	}

	// The fragment is back: reload even if the main Caddyfile or token could
	// not be restored, so Caddy stops routing to the candidate.
	err = a.caddyManager().Validate()
	if err != nil {
		return errors.Join(fmt.Errorf("validate restored fragment: %w", err), inputsErr)
	}

	err = a.caddyManager().Reload()
	if err != nil {
		return errors.Join(fmt.Errorf("reload restored fragment: %w", err), inputsErr)
	}

	return inputsErr
}

// restorePreviousFragment re-commits the fragment captured before this
// activation, or removes the app's fragment when it had none.
func (a *releaseActivation) restorePreviousFragment() error {
	if !a.hadOldFragment {
		return a.caddyManager().RemoveConfig(a.ctx.AppName)
	}

	return a.caddyManager().RestoreConfigFragment(a.ctx.AppName, a.oldFragment)
}

// activationFailure reports a failed activation step and, when restoring the
// previous state also failed, that failure too. Both errors stay wrapped.
func activationFailure(action string, cause, rollbackErr error) error {
	if rollbackErr == nil {
		return fmt.Errorf("%s: %w", action, cause)
	}

	return fmt.Errorf("%s: %w; rollback failed: %w", action, cause, rollbackErr)
}

func readSymlinkTarget(path string) (target string, exists bool, err error) {
	target, err = os.Readlink(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("read symlink %s: %w", path, err)
	}

	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}

	absolute, err := filepath.Abs(target)
	if err != nil {
		return "", false, fmt.Errorf("resolve symlink target %s: %w", target, err)
	}

	return filepath.Clean(absolute), true, nil
}

func readOptionalFile(path string) (content []byte, exists bool, err error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if os.IsNotExist(err) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", path, err)
	}

	return data, true, nil
}

// removeIfPresent removes path, treating an already missing path as success.
func removeIfPresent(path string) error {
	err := os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", path, err)
	}

	return nil
}

func writeReleasePort(path string, port int) error {
	return writeAtomicPort(path, fmt.Appendf(nil, "%d\n", port))
}

// writeReleasePortIn records port in <releaseDir>/.nextdeploy/node.port
// through an os.Root on releaseDir: a symlinked .nextdeploy or node.port
// planted by the app cannot redirect the root daemon's write.
func writeReleasePortIn(releaseDir string, port int) error {
	root, err := os.OpenRoot(releaseDir)
	if err != nil {
		return fmt.Errorf("open release %s: %w", releaseDir, err)
	}
	defer closeRootBestEffort(root)

	err = root.MkdirAll(nextdeployDir, releaseDirMode)
	if err != nil {
		return fmt.Errorf("failed to create release state directory: %w", err)
	}

	return writeFileInRoot(root, filepath.Join(nextdeployDir, "node.port"),
		bytes.NewReader(fmt.Appendf(nil, "%d\n", port)), portFileMode)
}

// writeAtomicPort replaces a release's port file. The temp file is synced
// before the rename and the directory after it, so a crash or power loss
// never leaves an empty port file for the restart to read.
func writeAtomicPort(path string, content []byte) error {
	err := sharedfs.WriteFileAtomic(path, content, portFileMode, sharedfs.AtomicOptions{
		TempPattern: ".restore-port-*", Prepare: nil, Check: nil,
	})
	if err != nil {
		return fmt.Errorf("restore port file: %w", err)
	}

	return nil
}

// closeFileAfterError closes file after cause made the caller give up on it,
// returning cause joined with any close failure.
func closeFileAfterError(file *os.File, cause error) error {
	closeErr := file.Close()
	if closeErr != nil {
		return errors.Join(cause, fmt.Errorf("close %s: %w", file.Name(), closeErr))
	}

	return cause
}

// replaceSymlink atomically points the symlink at path to target.
func replaceSymlink(path, target string) error {
	tmp := path + ".rollback"

	removeFileBestEffort("[rollback]", tmp)

	err := os.Symlink(target, tmp)
	if err != nil {
		return fmt.Errorf("create rollback symlink: %w", err)
	}

	err = os.Rename(tmp, path)
	if err != nil {
		removeFileBestEffort("[rollback]", tmp)

		return fmt.Errorf("restore current symlink: %w", err)
	}

	return nil
}

func (ch *CommandHandler) handleRollback(args map[string]any) wire.Response {
	appName, err := requireAppNameArg(args)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	release, acquired := ch.deployLocks.tryAcquire(appName)
	if !acquired {
		return commandHandlerFailure(ch.deployLocks.refusal(appName))
	}
	defer release()

	selector, err := rollbackSelectors(args)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	releasesDir := filepath.Join(ch.dirs().apps, appName, "releases")

	// The live release comes from the `current` symlink, not from "newest
	// directory": after one rollback, or with a staged release waiting, the
	// newest directory is not live, and a second rollback used to land on the
	// release that was already running.
	active := ch.activeReleaseID(appName)

	previousReleaseID, err := pickRollbackRelease(releasesDir, active, selector)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	previousReleaseDir := filepath.Join(releasesDir, previousReleaseID)

	meta, err := readMetadata(previousReleaseDir)
	if err != nil {
		return commandHandlerFailure(fmt.Sprintf("failed to read metadata of previous release: %v", err))
	}

	dopplerToken, _ := StringArg(args, "dopplerToken")

	log.Printf("[rollback] Reverting %s to release %s (live: %s)", appName, previousReleaseID, Coalesce(active, "unknown"))

	ctx := newReleaseContext(
		appName, Coalesce(meta.Domain, "localhost"), previousReleaseDir, previousReleaseID, dopplerToken, "", meta,
	)

	return ch.activateRelease(ctx)
}

// rollbackSelector is what a rollback asks for: N steps back from the live
// release (the default, 1), the newest release built from a commit, or one
// exact release id (a fleet rollback, so every server lands on one build).
type rollbackSelector struct {
	steps     int
	toCommit  string
	toRelease string
}

// rollbackSelectors reads the optional "steps", "toCommit" and "toRelease"
// arguments. JSON-over-socket decodes numbers as float64; a missing or
// non-positive steps means one step back.
func rollbackSelectors(args map[string]any) (rollbackSelector, error) {
	selector := rollbackSelector{steps: 1, toCommit: "", toRelease: ""}
	if requested, isNumber := args["steps"].(float64); isNumber && requested > 0 {
		selector.steps = int(requested)
	}

	selector.toCommit, _ = StringArg(args, "toCommit")
	selector.toRelease, _ = StringArg(args, argToRelease)

	if selector.toRelease != "" {
		if selector.toCommit != "" || selector.steps != 1 {
			return rollbackSelector{steps: 0, toCommit: "", toRelease: ""}, errRollbackReleaseCombos
		}

		err := validateReleaseID(selector.toRelease)
		if err != nil {
			return rollbackSelector{steps: 0, toCommit: "", toRelease: ""}, err
		}
	}

	if selector.toCommit != "" && selector.steps != 1 {
		return rollbackSelector{steps: 0, toCommit: "", toRelease: ""}, errRollbackSelectorsExclusive
	}

	return selector, nil
}

// pickRollbackRelease lists the release directories under releasesDir and
// returns the ID to roll back to. active is the live release ("" when the
// app has no `current` link, as on very old installs: the newest release is
// then taken to be live, the rule before staging existed).
func pickRollbackRelease(releasesDir, active string, selector rollbackSelector) (string, error) {
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return "", fmt.Errorf("failed to read releases: %w", err)
	}

	// Lex sort works because releaseID is {unix-ts}-{shortSha}; the timestamp
	// prefix preserves chronological order. Legacy bare-timestamp release dirs
	// from older daemon versions still sort correctly because they share the
	// same numeric leading segment.
	releases := releaseDirNames(entries)
	slices.Sort(releases)

	if selector.toRelease != "" {
		return exactRollbackRelease(releases, active, selector.toRelease)
	}

	history, err := rollbackHistory(releases, active)
	if err != nil {
		return "", err
	}

	return resolveRollbackTarget(releasesDir, history, selector.steps, selector.toCommit)
}

// rollbackHistory returns the sorted releases up to and including the live
// one, so the live release is the last entry, as resolveRollbackTarget
// expects. Releases newer than the live one (staged by a fleet deploy that
// never switched, or left behind by an earlier rollback) are not history and
// are never picked by --steps or --toCommit.
func rollbackHistory(releases []string, active string) ([]string, error) {
	if active == "" {
		return releases, nil
	}

	idx := slices.Index(releases, active)
	if idx < 0 {
		return nil, fmt.Errorf("live release %s %w", active, errLiveReleaseNotListed)
	}

	return releases[:idx+1], nil
}

// exactRollbackRelease checks that releaseID is on disk and not already live.
// It may be newer than the live release: that is how a fleet rollback that
// overshot is undone.
func exactRollbackRelease(releases []string, active, releaseID string) (string, error) {
	if !slices.Contains(releases, releaseID) {
		return "", fmt.Errorf("release %s %w", releaseID, errReleaseNotFound)
	}

	if releaseID == active {
		return "", fmt.Errorf("release %s %w", releaseID, errReleaseAlreadyActive)
	}

	return releaseID, nil
}

// releaseDirNames returns the names of the directories among entries.
func releaseDirNames(entries []os.DirEntry) []string {
	var names []string

	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}

	return names
}

// shortSha returns a 7-char prefix of a git commit hash, or "nogit" when the
// commit is unavailable. Kept identical in spirit to the AWS-side helper so
// release identifiers are consistent across deploy targets.
func shortSha(full string) string {
	if len(full) >= releaseShortShaLength {
		return full[:releaseShortShaLength]
	}

	if full == "" {
		return "nogit"
	}

	return full
}

// resolveRollbackTarget picks the release directory to roll back to. The
// `releases` slice must already be sorted oldest-first. The active deployment
// is the last entry; it is never returned.
//
//   - toCommit (full or short SHA): walks releases newest-first, matching by
//     release-dir suffix first (cheap, no I/O), then by reading each
//     metadata.json (covers legacy releases). Errors if not found within the
//     retention window.
//   - steps (default 1): returns the entry `steps` positions before the active
//     one. Errors if `steps` exceeds available history.
func resolveRollbackTarget(releasesDir string, releases []string, steps int, toCommit string) (string, error) {
	if len(releases) < minReleasesForRollback {
		return "", fmt.Errorf("%w (found %d, need at least 2)", errNotEnoughReleases, len(releases))
	}

	if toCommit != "" {
		return findReleaseByCommit(releasesDir, releases, toCommit)
	}

	if steps <= 0 {
		steps = 1
	}

	if len(releases) < steps+1 {
		return "", fmt.Errorf("%w %d step(s) (found %d, need at least %d)",
			errNotEnoughReleases, steps, len(releases), steps+1)
	}

	return releases[len(releases)-1-steps], nil
}

// findReleaseByCommit walks releases newest-first, skipping the active
// deployment (last entry), and returns the first one built from toCommit.
func findReleaseByCommit(releasesDir string, releases []string, toCommit string) (string, error) {
	needle := strings.ToLower(strings.TrimSpace(toCommit))

	for _, releaseID := range slices.Backward(releases[:len(releases)-1]) {
		if releaseMatchesCommit(releasesDir, releaseID, needle) {
			return releaseID, nil
		}
	}

	return "", fmt.Errorf("commit %q %w", toCommit, errRollbackCommitNotFound)
}

// releaseMatchesCommit reports whether a release was built from a commit
// whose SHA starts with needle (lower-case). Fast path: releaseID is
// "{ts}-{shortSha}", so a suffix match avoids touching disk. Fallback: legacy
// bare-timestamp releases are checked through their metadata.json.
func releaseMatchesCommit(releasesDir, releaseID, needle string) bool {
	if dash := strings.LastIndex(releaseID, "-"); dash >= 0 {
		if strings.HasPrefix(strings.ToLower(releaseID[dash+1:]), needle) {
			return true
		}
	}

	meta, err := readMetadata(filepath.Join(releasesDir, releaseID))

	return err == nil && strings.HasPrefix(strings.ToLower(meta.GitCommit), needle)
}

// ExtractTarGz is now handled universally by shared.ExtractTarGz.

func readMetadata(unpackDir string) (*nextcore.NextCorePayload, error) {
	candidates := []string{
		filepath.Join(unpackDir, nextdeployDir, "metadata.json"),
		filepath.Join(unpackDir, "metadata.json"),
	}
	for _, path := range candidates {
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			continue
		}

		var meta nextcore.NextCorePayload

		err = json.Unmarshal(data, &meta)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}

		return &meta, nil
	}

	return nil, fmt.Errorf("%w (checked %v)", errReleaseMetadataNotFound, candidates)
}

// isPortAvailable reports whether a loopback listener can bind port right now.
func isPortAvailable(port int) bool {
	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}

	// A listener that will not close may still hold the port: treat it as taken.
	return listener.Close() == nil
}

// findFreePort reserves a loopback port. The caller holds the listener open,
// so no one else can take the port, until it calls release.
func findFreePort() (port int, release func() error, err error) {
	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, fmt.Errorf("failed to find free port: %w", err)
	}

	addr, isTCP := listener.Addr().(*net.TCPAddr)
	if !isTCP {
		addrErr := fmt.Errorf("%w %T", errUnexpectedListenerAddr, listener.Addr())

		closeErr := listener.Close()
		if closeErr != nil {
			return 0, nil, errors.Join(addrErr, fmt.Errorf("close listener: %w", closeErr))
		}

		return 0, nil, addrErr
	}

	return addr.Port, listener.Close, nil
}

// healthProbe checks one candidate release over loopback: a TCP dial, then an
// HTTP GET that must answer with a status below 500. Its client follows a
// redirect only while it stays on the candidate's own address: a hop to the
// public URL would be answered by the live release through Caddy.
type healthProbe struct {
	addr   string
	url    string
	dialer *net.Dialer
	client *http.Client
	req    *http.Request
}

// healthy runs one probe and reports whether the app served a non-5xx response.
func (probe *healthProbe) healthy(ctx context.Context) bool {
	// Gate 1: TCP dial — cheap liveness while the process is still binding.
	conn, err := probe.dialer.DialContext(ctx, "tcp", probe.addr)
	if err != nil {
		return false
	}

	closeErr := conn.Close()
	if closeErr != nil {
		log.Printf("[activate] Warning: closing health probe connection to %s: %v", probe.addr, closeErr)
	}

	// Gate 2: HTTP probe — require the app to actually serve a non-5xx
	// response before we consider it healthy.
	resp, err := probe.client.Do(probe.req)
	if err != nil {
		if errors.Is(err, health.ErrRedirectLeavesTarget) {
			log.Printf("[activate] %v; the health check only follows redirects that stay on the new release, "+
				"so set a health path that answers without one", err)
		}

		return false
	}

	closeErr = resp.Body.Close()
	if closeErr != nil {
		log.Printf("[activate] Warning: closing health probe response from %s: %v", probe.url, closeErr)
	}

	if resp.StatusCode < http.StatusInternalServerError {
		return true
	}

	log.Printf("[activate] %s returned %d, still waiting for a healthy response...", probe.url, resp.StatusCode)

	return false
}

// normalizeHealthPath returns healthPath as an absolute URL path, "/" if empty.
func normalizeHealthPath(healthPath string) string {
	if healthPath == "" {
		return "/"
	}

	if !strings.HasPrefix(healthPath, "/") {
		return "/" + healthPath
	}

	return healthPath
}

// waitForHealthy gates the cutover. It first waits for the port to accept a TCP
// connection (fast-fail while the process is still starting), then escalates to
// an HTTP GET on healthPath and requires a status < 500. A Next.js process can
// accept TCP while returning 500 on every request (bad env, failed DB connect,
// broken ISR) — the HTTP probe stops the daemon from flipping `current` onto a
// release that is "up" but serving errors. healthPath defaults to "/".
func waitForHealthy(port int, healthPath string, timeout time.Duration) error {
	return waitForHealthyUnless(port, healthPath, timeout, nil)
}

// waitForHealthyUnless is waitForHealthy that also gives up early, with
// errNodePortTaken, once portTaken (when non-nil) reports that Node could not
// bind port because something else holds it.
func waitForHealthyUnless(port int, healthPath string, timeout time.Duration, portTaken func() bool) error {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	probeURL := (&url.URL{Scheme: healthProbeScheme, Host: addr}).String() + normalizeHealthPath(healthPath)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("build health check request for %s: %w", probeURL, err)
	}

	probe := &healthProbe{
		addr:   addr,
		url:    probeURL,
		dialer: &net.Dialer{Timeout: healthProbeDialTimeout},
		client: &http.Client{Timeout: healthProbeRequestTimeout, CheckRedirect: health.StayOnTarget},
		req:    req,
	}
	backoff := healthProbeInitialBackoff

	for ctx.Err() == nil {
		if probe.healthy(ctx) {
			return nil
		}

		if portTaken != nil && portTaken() {
			return fmt.Errorf("%w: 127.0.0.1:%d", errNodePortTaken, port)
		}

		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}

		backoff = min(backoff*healthProbeBackoffFactor, healthProbeMaxBackoff)
	}

	return fmt.Errorf("%w on %s within %s", errAppNotHealthy, probeURL, timeout)
}

// pruneReleases deletes the releases retention does not keep. previous is
// the release live before this activation ("" when none); it is never pruned.
func (ch *CommandHandler) pruneReleases(appName string, keep int, previous string) error {
	err := validateAppName(appName)
	if err != nil {
		return err
	}

	return pruneReleasesAt(filepath.Join(ch.dirs().apps, appName), keep, previous)
}

func (ch *CommandHandler) pruneSharedStatic(appName string, keep int, previous string) error {
	err := validateAppName(appName)
	if err != nil {
		return err
	}

	return pruneSharedStaticAt(filepath.Join(ch.dirs().apps, appName), keep, previous)
}

// pruneSharedStaticAt deletes files in appDir/shared_static that no release
// retention keeps references: the live and previous releases' assets always
// survive, whatever else is on disk.
func pruneSharedStaticAt(appDir string, keep int, previous string) error {
	releasesDir := filepath.Join(appDir, "releases")

	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("read releases for static cleanup: %w", err)
	}

	retained := releasesToKeep(releaseDirNames(entries), appRetention(appDir, keep, previous))

	needed, err := collectRetainedStatic(releasesDir, retained)
	if err != nil {
		return err
	}

	return removeUnreferencedStatic(filepath.Join(appDir, "shared_static"), needed)
}

// collectRetainedStatic returns the static file paths (relative to each
// release's static dir) used by the retained releases.
func collectRetainedStatic(releasesDir string, retained []string) (map[string]struct{}, error) {
	needed := make(map[string]struct{})

	for _, releaseID := range retained {
		releaseDir := filepath.Join(releasesDir, releaseID)

		meta, metaErr := readMetadata(releaseDir)
		if metaErr != nil {
			return nil, fmt.Errorf("read retained release %s metadata before static cleanup: %w", releaseID, metaErr)
		}

		staticDir := filepath.Join(releaseDir, Coalesce(meta.DistDir, ".next"), "static")

		err := collectStaticFiles(staticDir, needed)
		if err != nil {
			return nil, fmt.Errorf("collect static files from release %s: %w", releaseID, err)
		}
	}

	return needed, nil
}

// collectStaticFiles adds every regular file under staticDir to needed, keyed
// by its path relative to staticDir. A missing staticDir adds nothing.
func collectStaticFiles(staticDir string, needed map[string]struct{}) error {
	err := filepath.WalkDir(staticDir, func(file string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) && file == staticDir {
				return nil
			}

			return walkErr
		}

		if !entry.Type().IsRegular() {
			return nil // directories, symlinks and special files are not assets.
		}

		relative, err := filepath.Rel(staticDir, file)
		if err != nil {
			return fmt.Errorf("relative path of %s: %w", file, err)
		}

		needed[filepath.Clean(relative)] = struct{}{}

		return nil
	})
	if err != nil {
		return fmt.Errorf("walk %s: %w", staticDir, err)
	}

	return nil
}

// removeUnreferencedStatic deletes regular files under sharedDir that are not
// in needed, then removes directories left empty. All deletes go through an
// os.Root, so a symlink swapped in mid-walk cannot send a delete outside
// sharedDir.
func removeUnreferencedStatic(sharedDir string, needed map[string]struct{}) error {
	root, err := openSharedStaticRoot(sharedDir)
	if errors.Is(err, errSharedStaticMissing) {
		return nil
	}

	if err != nil {
		return err
	}

	defer closeRootBestEffort(root)

	dirs, err := removeUnreferencedFiles(root, sharedDir, needed)
	if err != nil {
		return err
	}

	return removeEmptyStaticDirs(root, dirs)
}

// openSharedStaticRoot opens sharedDir as an os.Root. It returns
// errSharedStaticMissing when sharedDir does not exist, and an error when
// sharedDir is a symlink or not a directory.
func openSharedStaticRoot(sharedDir string) (*os.Root, error) {
	info, err := os.Lstat(sharedDir)
	if os.IsNotExist(err) {
		return nil, errSharedStaticMissing
	}

	if err != nil {
		return nil, fmt.Errorf("inspect shared static directory: %w", err)
	}

	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("shared static path %s %w", sharedDir, errSharedStaticNotDirectory)
	}

	root, err := os.OpenRoot(sharedDir)
	if err != nil {
		return nil, fmt.Errorf("open shared static directory: %w", err)
	}

	return root, nil
}

// closeRootBestEffort closes an os.Root used only for reads and deletes,
// logging a failure since there is nothing left to flush.
func closeRootBestEffort(root *os.Root) {
	err := root.Close()
	if err != nil {
		log.Printf("Warning: failed to close %s: %v", root.Name(), err)
	}
}

// removeEmptyStaticDirs removes the directories in dirs that are empty,
// deepest first, so a parent becomes empty before we try it. A directory that
// still has files fails with ENOTEMPTY (os.IsExist) and stays.
func removeEmptyStaticDirs(root *os.Root, dirs []string) error {
	for _, dir := range slices.Backward(dirs) {
		err := root.Remove(dir)
		if err != nil && !os.IsNotExist(err) && !os.IsExist(err) {
			return fmt.Errorf("remove empty shared static directory %s: %w", dir, err)
		}
	}

	return nil
}

// removeUnreferencedFiles walks root and deletes regular files not in needed.
// It returns every subdirectory it saw, parents before children.
func removeUnreferencedFiles(root *os.Root, sharedDir string, needed map[string]struct{}) (dirs []string, err error) {
	err = fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() {
			if rel != "." {
				dirs = append(dirs, rel)
			}

			return nil
		}

		if !entry.Type().IsRegular() {
			return nil // leave symlinks and special files alone.
		}

		if _, ok := needed[filepath.FromSlash(rel)]; ok {
			return nil
		}

		rmErr := root.Remove(rel)
		if rmErr != nil && !os.IsNotExist(rmErr) {
			return fmt.Errorf("remove unreferenced shared static file %s: %w", rel, rmErr)
		}

		log.Printf("[prune] Removed unreferenced shared static asset %s", filepath.Join(sharedDir, rel))

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk shared static directory: %w", err)
	}

	return dirs, nil
}

// releasesToPrune returns the release IDs to delete, keeping the newest `keep`
// by release-ID order. Pure and sort-stable so it can be unit-tested
// independently of the filesystem.
func releasesToPrune(names []string, keep int) []string {
	if len(names) <= keep {
		return nil
	}

	sorted := slices.Clone(names)
	slices.Sort(sorted)

	return sorted[:len(sorted)-keep]
}

// copyDir copies the tree at src into dst. Symlinks are copied as symlinks
// with their targets unchanged. Every write goes through an os.Root scoped to
// dst, so nothing lands outside it.
func copyDir(src, dst string) error {
	// #nosec G301 G703
	err := os.MkdirAll(dst, releaseDirMode)
	if err != nil {
		return fmt.Errorf("create copy destination %s: %w", dst, err)
	}

	root, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("open copy destination %s: %w", dst, err)
	}

	defer closeRootBestEffort(root)

	err = filepath.WalkDir(src, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		return copyTreeEntry(root, src, path, entry)
	})
	if err != nil {
		return fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}

	return nil
}

// copyTreeEntry copies one WalkDir entry at path, under src, into root.
func copyTreeEntry(root *os.Root, src, path string, entry fs.DirEntry) error {
	rel, err := filepath.Rel(src, path)
	if err != nil {
		return fmt.Errorf("relative path of %s: %w", path, err)
	}

	if entry.IsDir() {
		err = root.MkdirAll(rel, releaseDirMode)
		if err != nil {
			return fmt.Errorf("create directory %s: %w", rel, err)
		}

		return nil
	}

	err = root.MkdirAll(filepath.Dir(rel), releaseDirMode)
	if err != nil {
		return fmt.Errorf("create parent of %s: %w", rel, err)
	}

	if entry.Type()&os.ModeSymlink == 0 {
		return copyFileInto(root, path, rel)
	}

	linkTarget, err := os.Readlink(path)
	if err != nil {
		return fmt.Errorf("readlink %s: %w", path, err)
	}

	err = root.Symlink(linkTarget, rel)
	if err != nil {
		return fmt.Errorf("create symlink %s: %w", rel, err)
	}

	return nil
}

// copyFileInto copies the file at src, with its permission bits, to rel
// inside root.
func copyFileInto(root *os.Root, src, rel string) error {
	source, err := os.Open(filepath.Clean(src))
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}

	defer func() {
		closeErr := source.Close()
		if closeErr != nil {
			log.Printf("Warning: failed to close %s: %v", src, closeErr)
		}
	}()

	info, err := source.Stat()
	if err != nil {
		return fmt.Errorf("stat %s: %w", src, err)
	}

	// Keep the source's permission bits: root.Create made every file 0666
	// minus umask, so binaries lost their execute bits.
	perm := info.Mode().Perm()

	target, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", rel, err)
	}

	// Chmod as well: OpenFile's mode is masked by umask and ignored for a
	// file that already exists.
	err = target.Chmod(perm)
	if err != nil {
		return closeFileAfterError(target, fmt.Errorf("chmod %s: %w", rel, err))
	}

	_, err = io.Copy(target, source)
	if err != nil {
		return closeFileAfterError(target, fmt.Errorf("copy %s to %s: %w", src, rel, err))
	}

	err = target.Close()
	if err != nil {
		return fmt.Errorf("close %s: %w", rel, err)
	}

	return nil
}

// isCrossDevice reports whether err is EXDEV: a rename across filesystems.
// It used to match Linux's message text, which other platforms word
// differently ("cross-device link" on macOS).
func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

func (ch *CommandHandler) handleDestroy(args map[string]any) wire.Response {
	// Validate the path component BEFORE any filesystem op touches it. destroy
	// runs os.RemoveAll(filepath.Join(the apps dir, appName)), and filepath.Join
	// *cleans* its result — "../../../etc" resolves to "/etc", turning cleanup
	// into an arbitrary recursive delete as the daemon user. RemoveConfig also
	// validates, but its error is only appended to warnings, so execution falls
	// through: a best-effort step is not a security boundary.
	appName, err := requireAppNameArg(args)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	release, acquired := ch.deployLocks.tryAcquire(appName)
	if !acquired {
		return commandHandlerFailure(ch.deployLocks.refusal(appName))
	}
	defer release()

	log.Printf("[destroy] Destroying app: %s", appName)

	warnings := ch.destroyAppResources(appName)

	if len(warnings) > 0 {
		msg := fmt.Sprintf("App %s destruction completed with warnings:\n- %s", appName, strings.Join(warnings, "\n- "))
		log.Printf("[destroy] %s", msg)

		return commandHandlerSuccess(msg)
	}

	log.Printf("[destroy] App %s successfully destroyed with deep cleanup", appName)

	return commandHandlerSuccess(fmt.Sprintf("app %s successfully destroyed with deep cleanup", appName))
}

// destroyAppResources removes everything the daemon created for appName and
// returns one warning per step that failed. Every step runs regardless.
func (ch *CommandHandler) destroyAppResources(appName string) []string {
	var warnings []string

	err := ch.sidecarManager.Stop(appName)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to stop Go sidecar: %v", err))
	}

	// 1. Stop and remove services.
	warnings = append(warnings, ch.removeAppServices(appName)...)

	// 2. Remove Caddy configuration.
	warnings = append(warnings, ch.removeAppCaddyConfig(appName)...)

	// 3. Remove application files.
	appDir := filepath.Join(ch.dirs().apps, appName)

	err = os.RemoveAll(appDir)
	if err != nil {
		log.Printf("[destroy] Warning: failed to remove app directory %s: %v", appDir, err)
		warnings = append(warnings, fmt.Sprintf("failed to remove app directory: %v", err))
	}

	// 4 + 5. Remove uploads and logs (best-effort).
	ch.removeUploadArtifacts(appName)
	ch.removeLogArtifacts(appName)

	// 6. Clean up state.
	ch.stateManager.SetPort(appName, 0)

	err = ch.stateManager.Save()
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to save state: %v", err))
	}

	return warnings
}

// removeAppServices stops and removes every systemd unit of appName.
func (ch *CommandHandler) removeAppServices(appName string) []string {
	var warnings []string

	services, err := ch.processManager.FindAppServices(appName)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to find app services: %v", err))
	}

	for _, service := range services {
		log.Printf("[destroy] Removing service: %s", service)

		removeErr := ch.processManager.RemoveService(service)
		if removeErr != nil {
			warnings = append(warnings, fmt.Sprintf("failed to remove service %s: %v", service, removeErr))
		}
	}

	return warnings
}

// removeAppCaddyConfig deletes the app's Caddy fragment and reloads Caddy.
func (ch *CommandHandler) removeAppCaddyConfig(appName string) []string {
	var warnings []string

	err := ch.caddyManager.RemoveConfig(appName)
	if err != nil {
		log.Printf("[destroy] Warning: failed to remove Caddy config: %v", err)
		warnings = append(warnings, fmt.Sprintf("failed to remove Caddy config: %v", err))
	}

	err = ch.caddyManager.Reload()
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to reload Caddy: %v", err))
	}

	return warnings
}

// removeUploadArtifacts deletes every tarball uploaded for appName.
func (ch *CommandHandler) removeUploadArtifacts(appName string) {
	entries, err := os.ReadDir(ch.dirs().uploads)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if isAppUpload(entry.Name(), appName) {
			path := filepath.Join(ch.dirs().uploads, entry.Name())
			log.Printf("[destroy] Removing upload artifact: %s", path)
			removeFileBestEffort("[destroy]", path)
		}
	}
}

// The CLI uploads each ship's tarball as nextdeploy_<app>_<stamp>.tar.gz
// (uploadRemotePath in cli/cmd/ship.go). The stamp is digits only: Unix
// nanoseconds plus random digits now, Unix seconds from older CLIs, and both
// match. App names are [a-z0-9-], so the underscores delimit the app name
// exactly and one app's uploads never match another's.
const (
	uploadTarballPrefix = "nextdeploy_"
	uploadTarballSuffix = ".tar.gz"

	// staleUploadAge is how long an upload must sit unmodified before a later
	// ship of the same app removes it. An upload still being written keeps
	// a fresh mtime, so it is never mistaken for an abandoned one.
	staleUploadAge = time.Hour
)

// isAppUpload reports whether name is a tarball the CLI uploaded for appName.
func isAppUpload(name, appName string) bool {
	rest, found := strings.CutPrefix(name, uploadTarballPrefix+appName+"_")
	if !found {
		return false
	}

	stamp, found := strings.CutSuffix(rest, uploadTarballSuffix)
	if !found || stamp == "" {
		return false
	}

	for _, digit := range stamp {
		if digit < '0' || digit > '9' {
			return false
		}
	}

	return true
}

// removeStaleUploads deletes appName's uploads that have not been modified
// for staleUploadAge, except keep (the tarball being shipped). They are left
// by uploads the CLI could not clean up itself, e.g. after the connection
// died mid-transfer, and would otherwise accumulate. The caller holds the
// app's deploy lock, so no other ship of this app is reading one of them.
func (ch *CommandHandler) removeStaleUploads(appName, keep string, now time.Time) {
	entries, err := os.ReadDir(ch.dirs().uploads)
	if err != nil {
		return
	}

	keep = filepath.Clean(keep)

	for _, entry := range entries {
		if !entry.Type().IsRegular() || !isAppUpload(entry.Name(), appName) {
			continue
		}

		path := filepath.Join(ch.dirs().uploads, entry.Name())
		if path == keep {
			continue
		}

		info, infoErr := entry.Info()
		if infoErr != nil || now.Sub(info.ModTime()) < staleUploadAge {
			continue
		}

		log.Printf("[ship] Removing stale upload: %s", path)
		removeFileBestEffort("[ship]", path)
	}
}

// removeLogArtifacts deletes the app's logs from the legacy container log location.
func (ch *CommandHandler) removeLogArtifacts(appName string) {
	logPaths := []string{
		filepath.Join(ch.dirs().containerLogs, appName+".log"),
		filepath.Join(ch.dirs().containerLogs, appName),
	}
	for _, logPath := range logPaths {
		_, statErr := os.Stat(logPath)
		if statErr != nil {
			continue
		}

		log.Printf("[destroy] Removing log artifact: %s", logPath)

		err := os.RemoveAll(logPath)
		if err != nil {
			log.Printf("[destroy] Warning: failed to remove log %s: %v", logPath, err)
		}
	}
}

func (ch *CommandHandler) handleStopApp(args map[string]any) wire.Response {
	// Same guard as ship/rollback/destroy: appName feeds systemd unit lookups,
	// so it must be known-safe before it leaves this function.
	appName, err := requireAppNameArg(args)
	if err != nil {
		return commandHandlerFailure(err.Error())
	}

	// Stop takes the deploy lock too: run during a ship it could stop the
	// release being activated, or be undone by the activation's restart.
	release, acquired := ch.deployLocks.tryAcquire(appName)
	if !acquired {
		return commandHandlerFailure(ch.deployLocks.refusal(appName))
	}
	defer release()

	log.Printf("[stop] Stopping app: %s", appName)

	err = ch.sidecarManager.Stop(appName)
	if err != nil {
		return commandHandlerFailure(fmt.Sprintf("failed to stop Go sidecar: %v", err))
	}

	services, err := ch.processManager.FindAppServices(appName)
	if err != nil {
		return commandHandlerFailure(fmt.Sprintf("failed to find app services: %v", err))
	}

	if len(services) == 0 {
		return commandHandlerFailure("no services found for app " + appName)
	}

	var failures []string

	for _, service := range services {
		log.Printf("[stop] Stopping service: %s", service)

		stopErr := ch.processManager.StopService(service)
		if stopErr != nil {
			failures = append(failures, fmt.Sprintf("failed to stop service %s: %v", service, stopErr))
		}
	}

	if len(failures) > 0 {
		return commandHandlerFailure(
			fmt.Sprintf("Failed to stop some services for %s:\n- %s", appName, strings.Join(failures, "\n- ")),
		)
	}

	return commandHandlerSuccess(fmt.Sprintf("App %s stopped successfully", appName))
}

// dirs returns the directories this handler works in: its own paths, or the
// server defaults for a handler built without them.
func (ch *CommandHandler) dirs() *daemonPaths {
	if ch.paths == nil {
		return defaultDaemonPaths()
	}

	return ch.paths
}
