package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aynaash/nextdeploy/daemon/internal/types"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
	"github.com/aynaash/nextdeploy/shared/hostsec"
	"github.com/aynaash/nextdeploy/shared/nextcore"
	"github.com/aynaash/nextdeploy/shared/updater"
)

const (
	baseDir       = "/opt/nextdeploy"
	nextdeployDir = ".nextdeploy"
)

// These are vars (not consts) so tests can point them at temp dirs, as with
// secretsDir. Nothing else assigns them.
var (
	appsDir    = "/opt/nextdeploy/apps"    //nolint:gochecknoglobals // test seam, see above.
	uploadsDir = "/opt/nextdeploy/uploads" //nolint:gochecknoglobals // test seam, see above.
	workTmpDir = "/opt/nextdeploy/tmp"     //nolint:gochecknoglobals // test seam, see above.
	// containerLogDir is a legacy log location destroy still sweeps.
	containerLogDir = "/var/log/containers" //nolint:gochecknoglobals // test seam, see above.
)

// CommandHandler authorizes daemon commands and runs them: ship, rollback,
// destroy, stop, secrets, status and logs, plus daemon lifecycle commands.
type CommandHandler struct {
	config         *types.DaemonConfig
	caddyManager   *CaddyManager
	processManager *ProcessManager
	sidecarManager *SidecarManager
	stateManager   *StateManager
	auditLogger    *AuditLogger
	rateLimiter    *RateLimiter
	replayGuard    *ReplayGuard
	deployLocks    *appLocker
}

// appLocker serializes mutating operations (ship, rollback, destroy) per app so
// two overlapping operations for the same app cannot interleave their `current`
// symlink flips or persisted port writes. The rate limiter throttles request
// rate but does not serialize mutations — this does. Operations fail fast with a
// clear message rather than queueing, so the operator never waits on a silent stall.
type appLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newAppLocker() *appLocker {
	return &appLocker{locks: make(map[string]*sync.Mutex)}
}

// tryAcquire grabs the per-app lock without blocking. The returned release func
// is nil and ok is false if another operation already holds the lock.
func (a *appLocker) tryAcquire(app string) (release func(), ok bool) {
	a.mu.Lock()

	m, exists := a.locks[app]
	if !exists {
		m = &sync.Mutex{}
		a.locks[app] = m
	}
	a.mu.Unlock()

	if !m.TryLock() {
		return nil, false
	}

	return m.Unlock, true
}

// NewCommandHandler builds a handler from the daemon config. State lives under
// /var/lib/nextdeployd as root and under ~/.nextdeploy otherwise.
func NewCommandHandler(cfg *types.DaemonConfig) *CommandHandler {
	statePath := "/var/lib/nextdeployd/state.json"

	if os.Geteuid() != 0 {
		home, _ := os.UserHomeDir()
		statePath = filepath.Join(home, ".nextdeploy", "state.json")
	}

	auditPath := filepath.Join(cfg.LogDir, "audit.log")

	rate := cfg.RateLimitRate
	if rate == 0 {
		rate = 10 // default 10 requests per second.
	}

	burst := cfg.RateLimitBurst
	if burst == 0 {
		burst = 20
	}

	return &CommandHandler{
		config:         cfg,
		caddyManager:   NewCaddyManager(),
		processManager: NewProcessManager(),
		sidecarManager: NewSidecarManager(),
		stateManager:   NewStateManager(statePath),
		auditLogger:    NewAuditLogger(auditPath),
		rateLimiter:    NewRateLimiter(rate, burst),
		replayGuard:    NewReplayGuard(5 * time.Minute),
		deployLocks:    newAppLocker(),
	}
}

// RestoreSidecars runs at daemon startup. It brings back the Go sidecar and
// Caddy routing for every app whose active release has the sidecar enabled.
// A failure for one app is collected and does not stop the others.
func (ch *CommandHandler) RestoreSidecars() error {
	apps, err := os.ReadDir(appsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("read apps directory for sidecar restore: %w", err)
	}

	if err := ch.caddyManager.EnsureMainCaddyfile(); err != nil {
		return fmt.Errorf("ensure Caddyfile before sidecar restore: %w", err)
	}

	var restoreErrors []string

	changed := false

	for _, app := range apps {
		if !app.IsDir() || validateAppName(app.Name()) != nil {
			continue
		}

		appChanged, restoreErr := ch.restoreAppSidecar(app.Name())
		if restoreErr != nil {
			restoreErrors = append(restoreErrors, fmt.Sprintf("%s: %v", app.Name(), restoreErr))
		}

		changed = changed || appChanged
	}

	if changed {
		err := ch.caddyManager.Validate()
		if err != nil {
			return fmt.Errorf("validate restored sidecar Caddy config: %w", err)
		}

		err = ch.caddyManager.Reload()
		if err != nil {
			return fmt.Errorf("reload restored sidecar Caddy config: %w", err)
		}
	}

	if len(restoreErrors) > 0 {
		return fmt.Errorf("sidecar restore warnings: %s", strings.Join(restoreErrors, "; "))
	}

	return nil
}

// restoreAppSidecar restores one app's sidecar and Caddy fragment. changed
// reports whether a Caddy fragment was written. An app with no active release,
// or with the sidecar off, returns (false, nil).
func (ch *CommandHandler) restoreAppSidecar(appName string) (changed bool, err error) {
	appDir := filepath.Join(appsDir, appName)

	releaseDir, linkErr := filepath.EvalSymlinks(filepath.Join(appDir, "current"))
	if linkErr != nil {
		return false, nil //nolint:nilerr // no active release yet: nothing to restore
	}

	relative, err := filepath.Rel(filepath.Join(appDir, "releases"), releaseDir)
	if err != nil || !filepath.IsLocal(relative) {
		return false, errors.New("current release is outside releases directory")
	}

	meta, err := readMetadata(releaseDir)
	if err != nil {
		return false, fmt.Errorf("read active release metadata: %w", err)
	}

	if meta.GoSidecar == nil || !meta.GoSidecar.Enabled || meta.OutputMode == nextcore.OutputModeExport {
		return false, nil
	}

	nodePort, err := readRestoredNodePort(appDir, releaseDir)
	if err != nil {
		return false, err
	}

	configure := func(sidecarPort int) error {
		return ch.caddyManager.GenerateConfig(
			appName, Coalesce(meta.Domain, "localhost"), string(meta.OutputMode), nodePort,
			releaseDir, meta.DetectedFeatures, meta.DistDir, meta.ExportDir, sidecarPort,
		)
	}

	sidecarPort, upsertErr := ch.sidecarManager.Upsert(appName, releaseDir, filepath.Join(appDir, "shared_static"), nodePort, meta)
	if upsertErr != nil {
		log.Printf("[gosidecar] restore %s failed; configuring Node.js fallback: %v", appName, upsertErr)
	}

	configErr := configure(sidecarPort)
	if configErr == nil {
		return true, nil
	}

	if sidecarPort > 0 {
		_ = ch.sidecarManager.Stop(appName)
		if configure(0) == nil {
			log.Printf("[gosidecar] restore %s Caddy fragment failed; installed Node.js-only config: %v", appName, configErr)

			return true, nil
		}
	}

	return false, fmt.Errorf("configure Caddy: %w", configErr)
}

// readRestoredNodePort reads the Node.js port saved with the release, falling
// back to the app-level port file that releases from older daemons used.
func readRestoredNodePort(appDir, releaseDir string) (int, error) {
	portData, err := os.ReadFile(filepath.Join(releaseDir, nextdeployDir, "node.port"))
	if os.IsNotExist(err) {
		portData, err = os.ReadFile(filepath.Join(appDir, "port"))
	}

	if err != nil {
		return 0, fmt.Errorf("read Node.js port: %w", err)
	}

	nodePort, err := strconv.Atoi(strings.TrimSpace(string(portData)))
	if err != nil || nodePort < 1 || nodePort > 65535 {
		return 0, errors.New("invalid Node.js port")
	}

	return nodePort, nil
}

var allowedCommands = map[string]struct{}{
	"setupCaddy":    {},
	"stopdaemon":    {},
	"restartDaemon": {},
	"ship":          {},
	"rollback":      {},
	"secrets":       {},
	"status":        {},
	"logs":          {},
	"destroy":       {},
	"stop":          {},
}

// ValidateCommand rejects any command type not on the allowlist.
func (ch *CommandHandler) ValidateCommand(cmd types.Command) error {
	if _, ok := allowedCommands[cmd.Type]; !ok {
		return fmt.Errorf("command not allowed: %s", cmd.Type)
	}

	return nil
}

// HandleCommand authorizes and dispatches one command. isLocal says the peer
// arrived on the Unix socket, which the caller knows from WHICH listener
// accepted it — the two transports have different identity models and must not
// share one authz check.
func (ch *CommandHandler) HandleCommand(cmd types.Command, clientIdentity string, isLocal bool) types.Response {
	// 1. Rate Limiting.
	if !ch.rateLimiter.Allow(clientIdentity) {
		return types.Response{Success: false, Message: "rate limit exceeded"}
	}

	// 2. IP allow-listing applies only to networked (TCP) peers. The Unix socket
	// is already gated by filesystem permissions (root + nextdeploy group, 0660)
	// and has no IP at all — running its identity through IsIPAllowed parsed to
	// nil and returned false, so adding ip_whitelist to lock down TCP silently
	// killed every local ship/rollback/status through the primary channel.
	if !isLocal {
		if !IsIPAllowed(clientIdentity, ch.config.IPWhitelist) {
			return types.Response{Success: false, Message: "IP not whitelisted"}
		}
	}

	// 3. Signature Verification
	// We marshal the type, args, timestamp and nonce to verify the signature.
	// These four fields must match exactly what the client signed in client.go.
	payload, _ := json.Marshal(map[string]any{
		"type":      cmd.Type,
		"args":      cmd.Args,
		"timestamp": cmd.Timestamp,
		"nonce":     cmd.Nonce,
	})
	if !VerifySignature(payload, cmd.Signature, ch.config.SecuritySecret) {
		return types.Response{Success: false, Message: "invalid command signature"}
	}

	// 3b. Replay Protection: reject stale or already-seen commands. Because the
	// timestamp and nonce are part of the signed payload above, an attacker
	// cannot alter them without invalidating the signature.
	err := ch.replayGuard.Check(cmd.Timestamp, cmd.Nonce)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("replay protection: %v", err)}
	}

	resp := ch.dispatch(cmd)

	// 4. Audit Logging.
	ch.auditLogger.Log(AuditEntry{
		CommandType:    cmd.Type,
		ClientIdentity: clientIdentity,
		Result:         strconv.FormatBool(resp.Success),
		ErrorDetails:   auditResponseDetails(cmd, resp),
		Args:           sanitizeAuditArgs(cmd.Args),
	})

	return resp
}

// dispatch runs an already-authorized command.
func (ch *CommandHandler) dispatch(cmd types.Command) types.Response {
	switch cmd.Type {
	case "setupCaddy":
		return ch.setUpCaddy(cmd.Args)
	case "stopdaemon":
		return ch.stopDaemon(cmd.Args)
	case "restartDaemon":
		return ch.restartDaemon(cmd.Args)
	case "ship":
		return ch.handleShip(cmd.Args)
	case "rollback":
		return ch.handleRollback(cmd.Args)
	case "secrets":
		return ch.handleSecrets(cmd.Args)
	case "status":
		return ch.handleStatus(cmd.Args)
	case "logs":
		return ch.handleLogs(cmd.Args)
	case "destroy":
		return ch.handleDestroy(cmd.Args)
	case "stop":
		return ch.handleStopApp(cmd.Args)
	default:
		return types.Response{
			Success: false,
			Message: "unknown command: " + cmd.Type,
		}
	}
}

var redactedAuditArgKeys = map[string]struct{}{
	"value":        {},
	"dopplertoken": {},
	"token":        {},
	"secret":       {},
	"password":     {},
}

func auditResponseDetails(cmd types.Command, resp types.Response) string {
	if cmd.Type == "secrets" && resp.Success {
		action, _ := StringArg(cmd.Args, "action")
		switch action {
		case "get":
			return "secret value retrieved"
		case "list":
			return "secret keys listed"
		}
	}

	return resp.Message
}

func sanitizeAuditArgs(args map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}

	sanitized := make(map[string]any, len(args))
	for k, v := range args {
		if _, redact := redactedAuditArgKeys[strings.ToLower(k)]; redact {
			continue
		}

		sanitized[k] = v
	}

	return sanitized
}

func (ch *CommandHandler) stopDaemon(_ map[string]any) types.Response {
	log.Println("Stopping daemon...")
	ch.Shutdown()

	return types.Response{Success: true, Message: "daemon stopped"}
}

func (ch *CommandHandler) restartDaemon(_ map[string]any) types.Response {
	log.Println("Restarting daemon...")

	execPath, err := os.Executable()
	if err != nil {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to resolve executable path: %v", err),
		}
	}

	// The new daemon must outlive this request, so it gets a context that is never canceled.
	// #nosec G204
	cmd := exec.CommandContext(context.Background(), execPath, "--foreground=true", "--config="+ch.config.ConfigPath)
	cmd.Stdout = os.Stdout

	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to start new daemon process: %v", err),
		}
	}

	log.Printf("New daemon process started (pid %d), shutting down current...", cmd.Process.Pid)

	// Minimal delay to let the new process bind the socket if necessary.
	time.Sleep(100 * time.Millisecond)
	ch.Shutdown()

	return types.Response{Success: true, Message: "daemon restarted"}
}

// Shutdown sends SIGINT to the daemon's own process so the normal
// signal-driven shutdown path runs.
func (ch *CommandHandler) Shutdown() {
	log.Println("Shutting down daemon...")

	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		log.Printf("Failed to find own process: %v", err)

		return
	}

	if err := proc.Signal(os.Interrupt); err != nil {
		log.Printf("Failed to send interrupt: %v", err)
	}
}

func (ch *CommandHandler) setUpCaddy(args map[string]any) types.Response {
	setup, ok := args["setup"].(bool)
	if !ok || !setup {
		return types.Response{
			Success: false,
			Message: "setupCaddy requires 'setup: true'",
		}
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to resolve home directory: %v", err),
		}
	}

	caddyfilePath := filepath.Join(homeDir, "app", nextdeployDir, "caddy", "Caddyfile")

	log.Printf("Reading Caddyfile from: %s", caddyfilePath)
	// #nosec G304
	caddyfileContent, err := os.ReadFile(caddyfilePath)
	if err != nil {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to read Caddyfile at %s: %v", caddyfilePath, err),
		}
	}

	// The destination is a fixed path. Only the content comes from the operator's own Caddyfile.
	if err := os.WriteFile("/etc/caddy/Caddyfile", caddyfileContent, 0o600); err != nil { // #nosec G703
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to write /etc/caddy/Caddyfile: %v", err),
		}
	}

	systemctl := resolveTool("systemctl")

	ctx := context.Background()
	if out, err := exec.CommandContext(ctx, "caddy", "reload", "--config", "/etc/caddy/Caddyfile").CombinedOutput(); err != nil {
		log.Printf("caddy reload failed (%v: %s), attempting systemctl start...", err, string(out))
		// #nosec G204
		if out2, err2 := exec.CommandContext(ctx, systemctl, "start", "caddy").CombinedOutput(); err2 != nil {
			return types.Response{
				Success: false,
				Message: fmt.Sprintf("failed to start Caddy service: %v — %s", err2, string(out2)),
			}
		}
	}

	log.Println("Caddy configured and running.")

	return types.Response{Success: true, Message: "Caddy configured and running"}
}

// selfUpdateDaemon is a var so tests can stand in for the real updater,
// which downloads a release and replaces the running binary. Nothing else
// assigns it.
var selfUpdateDaemon = updater.SelfUpdateDaemon //nolint:gochecknoglobals // test seam, see above.

// selfUpdateInBackground checks for a newer daemon on every ship so servers
// pick up releases without a separate upgrade step. The returned channel is
// closed when the check has finished; ship does not wait for it.
func selfUpdateInBackground() <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// INFO: this might be a bad idea but we will see.
		err := selfUpdateDaemon(shared.Version)
		if err != nil {
			if !strings.Contains(err.Error(), "up to date") {
				log.Printf("[ship] Warning: auto-update check failed: %v", err)
			}
		}
	}()

	return done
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

	log.Printf("[ship] Cross-device rename, falling back to copy...")

	if err := copyDir(tmpDir, releaseDir); err != nil {
		return fmt.Errorf("failed to copy release: %w", err)
	}

	_ = os.RemoveAll(tmpDir)

	return nil
}

// unpackUpload checks that the "tarball" arg is a file inside uploadsDir, then
// extracts it into a fresh directory under workTmpDir. The caller must remove
// tmpDir. If extraction fails, unpackUpload removes it itself.
func unpackUpload(args map[string]any) (tarballPath, tmpDir string, err error) {
	tarballPath, ok := StringArg(args, "tarball")
	if !ok {
		return "", "", errors.New("missing 'tarball' argument")
	}
	// Require the separator: a bare prefix check would also accept a sibling
	// directory such as /opt/nextdeploy/uploads-other.
	tarballPath = filepath.Clean(tarballPath)
	if !strings.HasPrefix(tarballPath, uploadsDir+string(filepath.Separator)) {
		return "", "", errors.New("security error: tarball path must be within uploads directory")
	}

	log.Printf("[ship] Starting deployment from: %s", tarballPath)

	err = os.MkdirAll(workTmpDir, 0o750)
	if err != nil {
		return "", "", fmt.Errorf("failed to ensure tmp dir: %w", err)
	}

	tmpDir, err = os.MkdirTemp(workTmpDir, "unpack-*")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp dir in %s: %w", workTmpDir, err)
	}

	log.Printf("[ship] Extracting to %s...", tmpDir)

	err = shared.ExtractTarGz(tarballPath, tmpDir)
	if err != nil {
		_ = os.RemoveAll(tmpDir)

		return "", "", fmt.Errorf("extraction failed: %w", err)
	}

	return tarballPath, tmpDir, nil
}

func (ch *CommandHandler) handleShip(args map[string]any) types.Response {
	selfUpdateInBackground()

	tarballPath, tmpDir, err := unpackUpload(args)
	if err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	meta, err := readMetadata(tmpDir)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("metadata error: %v", err)}
	}

	appName := Coalesce(meta.AppName, "default-app")
	if err := validateAppName(appName); err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	// Serialize mutating ops per app: a concurrent ship/rollback/destroy for the
	// same app must not interleave symlink flips or port writes.
	release, ok := ch.deployLocks.tryAcquire(appName)
	if !ok {
		return types.Response{Success: false, Message: fmt.Sprintf("another deploy or rollback for %q is already in progress", appName)}
	}
	defer release()

	domain := Coalesce(meta.Domain, "localhost")
	if err := validateDomain(domain); err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	outputMode := string(meta.OutputMode)

	log.Printf("[ship] App=%s domain=%s mode=%s pkg=%s", appName, domain, outputMode, meta.PackageManager)

	// Release IDs are {unix-timestamp}-{shortSha}. The leading timestamp keeps
	// lexicographic ordering aligned with chronological ordering (so the existing
	// sort.Strings rollback walk still works), while the trailing short SHA gives
	// a human-readable identity for operators and lets --toCommit lookups avoid
	// reading every metadata.json. Falls back to "nogit" when the build had no
	// git context (e.g. CI without a checkout).
	timestamp := time.Now().Unix()
	releaseID := fmt.Sprintf("%d-%s", timestamp, shortSha(meta.GitCommit))
	releaseDir := filepath.Join(appsDir, appName, "releases", releaseID)

	// #nosec G301 G703
	if err := os.MkdirAll(filepath.Dir(releaseDir), 0o750); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to create releases dir: %v", err)}
	}

	// Ensure the app directory is owned by nextdeploy.
	ch.ensureAppDirOwnership(appName)

	log.Printf("[ship] Moving %s -> %s", tmpDir, releaseDir)

	if err := installRelease(tmpDir, releaseDir); err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	cleanupTmp = false

	// Fix permissions and ownership for the release directory.
	ch.ensureDirPermissions(releaseDir)

	// Fingerprint the release BEFORE it runs, into a root-only directory the
	// app can't write: `nextdeploy security check` compares against it to
	// catch app files modified in place (webshells, backdoored node_modules).
	// Best-effort: a failure here must not block a deploy.
	if err := hostsec.WriteReleaseManifest(hostsec.DefaultIntegrityDir, appsDir, appName, releaseID, releaseDir); err != nil {
		log.Printf("[ship] Warning: could not fingerprint release for tamper detection: %v", err)
	}

	dopplerToken, _ := StringArg(args, "dopplerToken")

	log.Printf("[ship] %s extracted to %s, activating...", appName, releaseDir)

	ctx := ReleaseContext{
		AppName:          appName,
		Domain:           domain,
		ReleaseDir:       releaseDir,
		ReleaseID:        releaseID,
		OutputMode:       outputMode,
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

	return ch.activateRelease(&ctx)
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

func (ch *CommandHandler) activateRelease(ctx *ReleaseContext) types.Response {
	// Host runtime drift: records the baseline on first deploy; on later deploys
	// warns loudly if Node/glibc/arch changed out from under the compiled
	// artifact (e.g. an apt upgrade). Streams to the operator's CLI.
	for _, w := range CheckRuntimeDrift(ch.stateManager) {
		log.Printf("[drift] ⚠️  Host environment drift detected — %s. The artifact was compiled against a different runtime and may misbehave; re-prepare or rebuild if it crashes.", w)
	}

	a, err := ch.newActivation(ctx)
	if err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}
	// Defers run last-in first-out: undo first, then close any port
	// reservation that is still open.
	defer a.freePortReservation()
	defer func() {
		if !a.committed {
			a.undo()
		}
	}()

	log.Printf("[activate] Allocated port %d for release %s", a.port, ctx.ReleaseID)

	for _, step := range []func() error{a.startCandidate, a.prepareCandidate, a.switchTraffic} {
		err := step()
		if err != nil {
			return types.Response{Success: false, Message: err.Error()}
		}
	}

	a.committed = true

	ch.retirePreviousRelease(ctx, a.previousTarget, a.serviceName, a.sidecarStarted)

	return types.Response{
		Success: true,
		Message: fmt.Sprintf("Successfully activated release %s for %s", ctx.ReleaseID, ctx.AppName),
	}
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
	committed        bool
}

// newActivation records what is live now and reserves a port for the
// candidate. It reuses the app's previous port when that port is still free.
func (ch *CommandHandler) newActivation(ctx *ReleaseContext) (*releaseActivation, error) {
	appDir := filepath.Join(appsDir, ctx.AppName)
	a := &releaseActivation{
		ch:             ch,
		ctx:            ctx,
		currentSymlink: filepath.Join(appDir, "current"),
		portFilePath:   filepath.Join(appDir, "port"),
		previousPort:   ch.stateManager.GetPort(ctx.AppName),
	}

	var err error

	a.previousTarget, a.hadCurrent, err = readSymlinkTarget(a.currentSymlink)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect current release link: %w", err)
	}

	a.previousPortFile, a.hadPortFile, err = readOptionalFile(a.portFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect current app port file: %w", err)
	}

	a.port = a.previousPort
	if a.port != 0 && isPortAvailable(a.port) {
		return a, nil
	}

	port, release, err := findFreePort()
	if err != nil {
		return nil, fmt.Errorf("failed to allocate port: %w", err)
	}

	a.port, a.releasePort = port, release
	ch.stateManager.SetPort(ctx.AppName, port)

	if err := ch.stateManager.Save(); err != nil {
		log.Printf("[activate] Warning: failed to save state: %v", err)
	}

	return a, nil
}

// freePortReservation closes the listener holding the candidate's port, if
// one is open. It is safe to call more than once.
func (a *releaseActivation) freePortReservation() {
	if a.releasePort != nil {
		_ = a.releasePort()
		a.releasePort = nil
	}
}

// startCandidate renders secrets, installs and starts the release's systemd
// unit, and waits for it to serve a non-5xx response.
func (a *releaseActivation) startCandidate() error {
	ch, ctx := a.ch, a.ctx
	// Persisted secrets: render the store into this release's EnvironmentFile
	// before the unit exists. Fail hard — starting a release without its known
	// secrets is exactly the failure mode this prevents.
	if err := ch.renderEnvFile(ctx.AppName, ctx.ReleaseDir, map[string]string{
		"DOPPLER_TOKEN": ctx.DopplerToken,
	}); err != nil {
		return fmt.Errorf("failed to render secrets env file: %w", err)
	}

	var err error

	a.serviceName, a.serviceGenerated, err = ch.processManager.GenerateServiceFile(
		ctx.AppName, ctx.ReleaseDir, ctx.OutputMode, ctx.DopplerToken, a.port, ctx.PackageManager, ctx.ReleaseID, ctx.Resources,
	)
	if err != nil {
		return fmt.Errorf("failed to generate service file: %w", err)
	}

	if a.serviceGenerated {
		// Our listener must close BEFORE the service starts, or it can't bind the port.
		if a.releasePort != nil {
			log.Printf("[activate] Releasing reserved port %d before starting service", a.port)
			a.freePortReservation()
		}

		err := ch.processManager.StartService(a.serviceName)
		if err != nil {
			_ = ch.processManager.RemoveService(a.serviceName)

			return fmt.Errorf("failed to start service: %w", err)
		}
	}

	log.Printf("[activate] Waiting for app to become healthy on port %d...", a.port)

	if err := waitForHealthy(a.port, ctx.HealthPath, 5*time.Minute); err != nil {
		log.Printf("[activate] Health check failed on port %d, cleaning up...", a.port)

		return fmt.Errorf("health check failed after 5m: %w", err)
	}
	// The healthy service owns the port now; close our listener if still open.
	a.freePortReservation()

	return nil
}

// prepareCandidate saves the candidate's port with its release, syncs its
// static assets, and starts its Go sidecar if enabled.
func (a *releaseActivation) prepareCandidate() error {
	ctx := a.ctx
	// Persist the candidate's port with its release. Startup can then recover
	// the correct port even if the daemon restarts during the symlink handoff.
	releaseStateDir := filepath.Join(ctx.ReleaseDir, nextdeployDir)
	err := os.MkdirAll(releaseStateDir, 0o750)
	if err != nil {
		return fmt.Errorf("failed to create release state directory: %w", err)
	}

	err = writeReleasePort(filepath.Join(releaseStateDir, "node.port"), a.port)
	if err != nil {
		return fmt.Errorf("failed to persist candidate release port: %w", err)
	}

	sharedStaticDir := filepath.Join(appsDir, ctx.AppName, "shared_static")
	err = syncSharedStatic(filepath.Join(ctx.ReleaseDir, ctx.DistDir, "static"), sharedStaticDir)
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
		log.Printf("[gosidecar] failed to start sidecar for %s release %s; continuing with Node.js fallback: %v", ctx.AppName, ctx.ReleaseID, err)

		return
	}

	a.sidecarPort, a.sidecarStarted = port, true
}

// switchTraffic points Caddy at the candidate, then flips `current` and the
// app's port file. Caddy changes before the pointer, so if any step fails the
// previous Caddy fragment is restored and the old release keeps serving.
func (a *releaseActivation) switchTraffic() error {
	ch, ctx := a.ch, a.ctx
	if err := ch.caddyManager.EnsureMainCaddyfile(); err != nil {
		return fmt.Errorf("failed to update main Caddyfile: %w", err)
	}

	var err error

	a.oldFragment, a.hadOldFragment, err = ch.caddyManager.ReadConfigFragment(ctx.AppName)
	if err != nil {
		return fmt.Errorf("failed to snapshot existing Caddy config: %w", err)
	}

	if err := ch.caddyManager.GenerateConfig(ctx.AppName, ctx.Domain, ctx.OutputMode, a.port, ctx.ReleaseDir, ctx.DetectedFeatures, ctx.DistDir, ctx.ExportDir, a.sidecarPort); err != nil {
		return fmt.Errorf("failed to configure Caddy: %w", err)
	}

	a.fragmentChanged = true

	if err := ch.caddyManager.Validate(); err != nil {
		return a.abortCaddy("Caddy validation failed", err, nil)
	}

	if err := ch.caddyManager.Reload(); err != nil {
		return a.abortCaddy("failed to reload Caddy", err, nil)
	}

	tmpSymlink := a.currentSymlink + ".tmp"

	_ = os.Remove(tmpSymlink)
	if err := os.Symlink(ctx.ReleaseDir, tmpSymlink); err != nil {
		return a.abortCaddy("failed to create candidate current symlink", err, nil)
	}

	if err := os.Rename(tmpSymlink, a.currentSymlink); err != nil {
		_ = os.Remove(tmpSymlink)

		return a.abortCaddy("failed to switch current symlink", err, nil)
	}
	// The pointer has moved. If the port file can't follow, move it back
	// before restoring Caddy.
	if err := writeReleasePort(a.portFilePath, a.port); err != nil {
		linkErr := restoreSymlink(a.currentSymlink, a.previousTarget, a.hadCurrent)

		return a.abortCaddy("failed to persist active app port", err, linkErr)
	}

	return nil
}

// abortCaddy restores the previous Caddy fragment at once, so the returned
// error can say whether that worked. It clears fragmentChanged so undo does
// not restore it a second time. linkErr is a failed symlink restore to
// report alongside, or nil.
func (a *releaseActivation) abortCaddy(action string, cause, linkErr error) error {
	rollbackErr := a.ch.rollbackCaddyActivation(a.ctx.AppName, a.oldFragment, a.hadOldFragment)
	a.fragmentChanged = false

	switch {
	case linkErr != nil && rollbackErr != nil:
		rollbackErr = fmt.Errorf("%w; restore current symlink: %w", rollbackErr, linkErr)
	case linkErr != nil:
		rollbackErr = fmt.Errorf("restore current symlink: %w", linkErr)
	}

	return errors.New(activationError(action, cause, rollbackErr))
}

// undo reverts the steps of a failed activation, newest first, so the
// previous release keeps serving as before. Each revert is best-effort and
// only logs its failure.
func (a *releaseActivation) undo() {
	ch, app := a.ch, a.ctx.AppName
	if a.fragmentChanged {
		err := ch.rollbackCaddyActivation(app, a.oldFragment, a.hadOldFragment)
		if err != nil {
			log.Printf("[activate] failed to restore prior Caddy routing for %s: %v", app, err)
		}
	}

	if a.sidecarStarted {
		err := ch.sidecarManager.StopRelease(app, a.ctx.ReleaseDir)
		if err != nil {
			log.Printf("[gosidecar] failed to stop candidate sidecar for %s: %v", app, err)
		}
	}

	if a.serviceGenerated && a.serviceName != "" {
		err := ch.processManager.RemoveService(a.serviceName)
		if err != nil {
			log.Printf("[activate] failed to remove candidate service %s: %v", a.serviceName, err)
		}
	}

	ch.stateManager.SetPort(app, a.previousPort)

	err := ch.stateManager.Save()
	if err != nil {
		log.Printf("[activate] failed to restore app port state for %s: %v", app, err)
	}

	err = restoreOptionalFile(a.portFilePath, a.previousPortFile, a.hadPortFile)
	if err != nil {
		log.Printf("[activate] failed to restore app port file for %s: %v", app, err)
	}
}

// syncSharedStatic copies a release's static assets into the app's shared
// static directory. Clients still on the old release keep loading their chunks
// after Caddy switches roots. A release with no static directory is skipped.
func syncSharedStatic(sourceStaticDir, sharedStaticDir string) error {
	if _, err := os.Stat(sourceStaticDir); err != nil {
		return nil //nolint:nilerr // a release without static assets has nothing to sync
	}
	// #nosec G301 -- static assets dir is served by Caddy, needs group/other traversal
	err := os.MkdirAll(sharedStaticDir, 0o755)
	if err != nil {
		return fmt.Errorf("failed to create shared static directory: %w", err)
	}
	// cp -R overwrites existing files, so the newest versions are served.
	ctx := context.Background()
	// #nosec G204 -- resolved system binary, paths built from validated app name
	cmd := exec.CommandContext(ctx, resolveTool("cp"), "-R", sourceStaticDir+string(filepath.Separator)+".", sharedStaticDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to sync shared static assets: %w - %s", err, string(out))
	}

	log.Printf("[activate] Synced static assets to %s", sharedStaticDir)
	// #nosec G204 -- resolved system binary, paths built from validated app name
	_ = exec.CommandContext(ctx, resolveTool("chown"), "-R", "nextdeploy:nextdeploy", sharedStaticDir).Run()

	return nil
}

// retirePreviousRelease runs after the new release is live. It stops the old
// release's sidecar, removes stale units, prunes old releases and deletes the
// upload. Each step is best-effort: the deploy has already succeeded.
// previousReleaseDir is empty on an app's first deploy.
func (ch *CommandHandler) retirePreviousRelease(ctx *ReleaseContext, previousReleaseDir, serviceName string, sidecarEnabled bool) {
	if previousReleaseDir != "" && previousReleaseDir != ctx.ReleaseDir {
		err := ch.sidecarManager.StopRelease(ctx.AppName, previousReleaseDir)
		if err != nil {
			log.Printf("[gosidecar] failed to retire prior release %s for %s: %v", previousReleaseDir, ctx.AppName, err)
		}
	}

	if !sidecarEnabled {
		err := ch.sidecarManager.StopRelease(ctx.AppName, ctx.ReleaseDir)
		if err != nil {
			log.Printf("[gosidecar] failed to stop disabled sidecar for %s release %s: %v", ctx.AppName, ctx.ReleaseID, err)
		}
	}

	if services, err := ch.processManager.FindAppServices(ctx.AppName); err == nil {
		for _, s := range services {
			if s != serviceName {
				log.Printf("[activate] Cleaning up old service: %s", s)
				_ = ch.processManager.RemoveService(s)
			}
		}
	}

	err := pruneReleases(ctx.AppName, 5)
	if err != nil {
		log.Printf("[activate] Warning: failed to prune releases: %v", err)
	} else if err := pruneSharedStatic(ctx.AppName, 5); err != nil {
		log.Printf("[activate] Warning: failed to prune shared static assets: %v", err)
	}

	if ctx.TarballPath != "" {
		_ = os.Remove(ctx.TarballPath)
	}
}

func (ch *CommandHandler) rollbackCaddyActivation(appName string, previousFragment []byte, fragmentExisted bool) error {
	err := ch.caddyManager.RestoreConfigFragment(appName, previousFragment, fragmentExisted)
	if err != nil {
		return fmt.Errorf("restore previous fragment: %w", err)
	}

	err = ch.caddyManager.Validate()
	if err != nil {
		return fmt.Errorf("validate restored fragment: %w", err)
	}

	err = ch.caddyManager.Reload()
	if err != nil {
		return fmt.Errorf("reload restored fragment: %w", err)
	}

	return nil
}

func activationError(action string, err, rollbackErr error) string {
	message := fmt.Sprintf("%s: %v", action, err)
	if rollbackErr != nil {
		message += fmt.Sprintf("; rollback failed: %v", rollbackErr)
	}

	return message
}

func readSymlinkTarget(path string) (target string, exists bool, err error) {
	target, err = os.Readlink(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}

	if err != nil {
		return "", false, err
	}

	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}

	target, err = filepath.Abs(target)
	if err != nil {
		return "", false, err
	}

	return filepath.Clean(target), true, nil
}

func readOptionalFile(path string) (content []byte, exists bool, err error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, err
	}

	return data, true, nil
}

func restoreOptionalFile(path string, content []byte, existed bool) error {
	if !existed {
		err := os.Remove(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}

		return nil
	}

	return writeAtomicPort(path, content)
}

func writeReleasePort(path string, port int) error {
	return writeAtomicPort(path, fmt.Appendf(nil, "%d\n", port))
}

func writeAtomicPort(path string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".restore-port-*")
	if err != nil {
		return fmt.Errorf("create temporary port file: %w", err)
	}

	tmpPath := tmp.Name()
	// After a successful rename tmpPath is gone, so this only cleans up failures.
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()

		return fmt.Errorf("set restored port file permissions: %w", err)
	}

	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()

		return fmt.Errorf("write restored port file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close restored port file: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("restore port file: %w", err)
	}

	return nil
}

func restoreSymlink(path, target string, existed bool) error {
	if !existed {
		err := os.Remove(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}

		return nil
	}

	tmp := path + ".rollback"

	_ = os.Remove(tmp)
	err := os.Symlink(target, tmp)
	if err != nil {
		return fmt.Errorf("create rollback symlink: %w", err)
	}

	err = os.Rename(tmp, path)
	if err != nil {
		_ = os.Remove(tmp)

		return fmt.Errorf("restore current symlink: %w", err)
	}

	return nil
}

func (ch *CommandHandler) handleRollback(args map[string]any) types.Response {
	appName, ok := StringArg(args, "appName")
	if !ok {
		return types.Response{Success: false, Message: "missing 'appName' argument"}
	}

	if err := validateAppName(appName); err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	release, ok := ch.deployLocks.tryAcquire(appName)
	if !ok {
		return types.Response{Success: false, Message: fmt.Sprintf("another deploy or rollback for %q is already in progress", appName)}
	}
	defer release()

	// Optional rollback selectors. JSON-over-socket decodes numbers as float64.
	steps := 1
	if v, ok := args["steps"].(float64); ok && v > 0 {
		steps = int(v)
	}

	toCommit, _ := StringArg(args, "toCommit")
	if toCommit != "" && steps != 1 {
		return types.Response{Success: false, Message: "--toCommit and --steps are mutually exclusive"}
	}

	releasesDir := filepath.Join(appsDir, appName, "releases")

	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to read releases: %v", err)}
	}

	var releases []string

	for _, e := range entries {
		if e.IsDir() {
			releases = append(releases, e.Name())
		}
	}

	if len(releases) < 2 {
		return types.Response{Success: false, Message: "not enough releases to rollback"}
	}

	// Lex sort works because releaseID is {unix-ts}-{shortSha}; the timestamp
	// prefix preserves chronological order. Legacy bare-timestamp release dirs
	// from older daemon versions still sort correctly because they share the
	// same numeric leading segment.
	sort.Strings(releases)

	previousReleaseID, err := resolveRollbackTarget(releasesDir, releases, steps, toCommit)
	if err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	previousReleaseDir := filepath.Join(releasesDir, previousReleaseID)

	meta, err := readMetadata(previousReleaseDir)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to read metadata of previous release: %v", err)}
	}

	domain := Coalesce(meta.Domain, "localhost")
	outputMode := string(meta.OutputMode)
	dopplerToken, _ := StringArg(args, "dopplerToken")

	log.Printf("[rollback] Reverting %s to release %s", appName, previousReleaseID)

	ctx := ReleaseContext{
		AppName:          appName,
		Domain:           domain,
		ReleaseDir:       previousReleaseDir,
		ReleaseID:        previousReleaseID,
		OutputMode:       outputMode,
		DopplerToken:     dopplerToken,
		PackageManager:   meta.PackageManager,
		TarballPath:      "",
		DetectedFeatures: meta.DetectedFeatures,
		DistDir:          meta.DistDir,
		ExportDir:        meta.ExportDir,
		Resources:        meta.Resources,
		HealthPath:       meta.HealthPath,
		Metadata:         meta,
	}

	return ch.activateRelease(&ctx)
}

// shortSha returns a 7-char prefix of a git commit hash, or "nogit" when the
// commit is unavailable. Kept identical in spirit to the AWS-side helper so
// release identifiers are consistent across deploy targets.
func shortSha(full string) string {
	if len(full) >= 7 {
		return full[:7]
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
	if len(releases) < 2 {
		return "", fmt.Errorf("not enough releases to rollback (found %d, need at least 2)", len(releases))
	}

	if toCommit != "" {
		needle := strings.ToLower(strings.TrimSpace(toCommit))
		// Walk newest-first, skipping the active deployment (last entry).
		for i := len(releases) - 2; i >= 0; i-- {
			id := releases[i]
			// Fast path: releaseID is "{ts}-{shortSha}" since the rename, so a
			// suffix prefix-match avoids touching disk.
			if dash := strings.LastIndex(id, "-"); dash >= 0 {
				if strings.HasPrefix(strings.ToLower(id[dash+1:]), needle) {
					return id, nil
				}
			}
			// Fallback: legacy bare-timestamp releases — read metadata.json.
			meta, err := readMetadata(filepath.Join(releasesDir, id))
			if err == nil && strings.HasPrefix(strings.ToLower(meta.GitCommit), needle) {
				return id, nil
			}
		}

		return "", fmt.Errorf("commit %q not found in release history (retention window may have pruned it)", toCommit)
	}

	if steps <= 0 {
		steps = 1
	}

	if len(releases) < steps+1 {
		return "", fmt.Errorf("not enough releases to rollback %d step(s) (found %d, need at least %d)", steps, len(releases), steps+1)
	}

	return releases[len(releases)-1-steps], nil
}

// ExtractTarGz is now handled universally by shared.ExtractTarGz.

func readMetadata(unpackDir string) (*nextcore.NextCorePayload, error) {
	candidates := []string{
		filepath.Join(unpackDir, nextdeployDir, "metadata.json"),
		filepath.Join(unpackDir, "metadata.json"),
	}
	for _, path := range candidates {
		// #nosec G304
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}

		var meta nextcore.NextCorePayload
		if err := json.Unmarshal(data, &meta); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}

		return &meta, nil
	}

	return nil, fmt.Errorf("metadata.json not found in tarball (checked %v)", candidates)
}

func isPortAvailable(port int) bool {
	var lc net.ListenConfig

	ln, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}

	_ = ln.Close()

	return true
}

// findFreePort reserves a loopback port. The caller holds the listener open,
// so no one else can take the port, until it calls release.
func findFreePort() (port int, release func() error, err error) {
	var lc net.ListenConfig

	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, fmt.Errorf("failed to find free port: %w", err)
	}

	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()

		return 0, nil, fmt.Errorf("unexpected listener address type %T", ln.Addr())
	}

	return addr.Port, ln.Close, nil
}

// waitForHealthy gates the cutover. It first waits for the port to accept a TCP
// connection (fast-fail while the process is still starting), then escalates to
// an HTTP GET on healthPath and requires a status < 500. A Next.js process can
// accept TCP while returning 500 on every request (bad env, failed DB connect,
// broken ISR) — the HTTP probe stops the daemon from flipping `current` onto a
// release that is "up" but serving errors. healthPath defaults to "/".
func waitForHealthy(port int, healthPath string, timeout time.Duration) error {
	if healthPath == "" {
		healthPath = "/"
	}

	if !strings.HasPrefix(healthPath, "/") {
		healthPath = "/" + healthPath
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	url := fmt.Sprintf("http://%s%s", addr, healthPath)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("build health check request for %s: %w", url, err)
	}

	client := &http.Client{Timeout: 3 * time.Second}
	dialer := &net.Dialer{Timeout: 1 * time.Second}
	backoff := 100 * time.Millisecond
	maxBackoff := 2 * time.Second

	for ctx.Err() == nil {
		// Gate 1: TCP dial — cheap liveness while the process is still binding.
		if conn, dialErr := dialer.DialContext(ctx, "tcp", addr); dialErr == nil {
			_ = conn.Close()

			// Gate 2: HTTP probe — require the app to actually serve a non-5xx
			// response before we consider it healthy.
			resp, herr := client.Do(req)
			if herr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode < 500 {
					return nil
				}

				log.Printf("[activate] %s returned %d, still waiting for a healthy response...", url, resp.StatusCode)
			}
		}

		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}

		backoff = min(backoff*2, maxBackoff)
	}

	return fmt.Errorf("app did not become healthy on %s within %s", url, timeout)
}

func pruneReleases(appName string, keep int) error {
	releasesDir := filepath.Join(appsDir, appName, "releases")

	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("read releases dir: %w", err)
	}

	// Collect directory names and sort explicitly before trimming. ReadDir
	// returns lexically-sorted names, but relying on that ordering is brittle:
	// a single non-conforming dir name (legacy bare-timestamp, manual dir) could
	// otherwise prune the wrong release. The release-ID scheme {unix-ts}-{sha}
	// makes lexical order == chronological order, so sort.Strings is canonical —
	// mirroring the explicit sort in handleRollback.
	var names []string

	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}

	for _, name := range releasesToPrune(names, keep) {
		path := filepath.Join(releasesDir, name)
		log.Printf("[prune] Removing old release: %s", path)

		err := os.RemoveAll(path)
		if err != nil {
			log.Printf("[prune] Warning: failed to remove %s: %v", path, err)
		}
	}

	return nil
}

func pruneSharedStatic(appName string, keep int) error {
	err := validateAppName(appName)
	if err != nil {
		return err
	}

	return pruneSharedStaticAt(filepath.Join(appsDir, appName), keep)
}

// pruneSharedStaticAt deletes files in appDir/shared_static that none of the
// newest `keep` releases reference.
func pruneSharedStaticAt(appDir string, keep int) error {
	releasesDir := filepath.Join(appDir, "releases")

	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return fmt.Errorf("read releases for static cleanup: %w", err)
	}

	needed, err := collectRetainedStatic(releasesDir, entries, keep)
	if err != nil {
		return err
	}

	return removeUnreferencedStatic(filepath.Join(appDir, "shared_static"), needed)
}

// collectRetainedStatic returns the static file paths (relative to each
// release's static dir) used by the newest `keep` releases.
func collectRetainedStatic(releasesDir string, entries []os.DirEntry, keep int) (map[string]struct{}, error) {
	var releaseIDs []string

	for _, entry := range entries {
		if entry.IsDir() {
			releaseIDs = append(releaseIDs, entry.Name())
		}
	}

	sort.Strings(releaseIDs)

	if keep < 1 {
		keep = 1
	}

	if len(releaseIDs) > keep {
		releaseIDs = releaseIDs[len(releaseIDs)-keep:]
	}

	needed := make(map[string]struct{})

	for _, releaseID := range releaseIDs {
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
	return filepath.WalkDir(staticDir, func(file string, entry os.DirEntry, walkErr error) error {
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
			return err
		}

		needed[filepath.Clean(relative)] = struct{}{}

		return nil
	})
}

// removeUnreferencedStatic deletes regular files under sharedDir that are not
// in needed, then removes directories left empty. All deletes go through an
// os.Root, so a symlink swapped in mid-walk cannot send a delete outside
// sharedDir.
func removeUnreferencedStatic(sharedDir string, needed map[string]struct{}) error {
	info, err := os.Lstat(sharedDir)
	if os.IsNotExist(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("inspect shared static directory: %w", err)
	}

	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("shared static path %s is not a real directory", sharedDir)
	}

	root, err := os.OpenRoot(sharedDir)
	if err != nil {
		return fmt.Errorf("open shared static directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	dirs, err := removeUnreferencedFiles(root, sharedDir, needed)
	if err != nil {
		return err
	}
	// Deepest first, so a parent becomes empty before we try it. A directory
	// that still has files fails with ENOTEMPTY (os.IsExist) and stays.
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

	sorted := append([]string(nil), names...)
	sort.Strings(sorted)

	return sorted[:len(sorted)-keep]
}

// copyDir copies the tree at src into dst. Symlinks are copied as symlinks
// with their targets unchanged. Every write goes through an os.Root scoped to
// dst, so nothing lands outside it.
func copyDir(src, dst string) error {
	// #nosec G301 G703
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}

	root, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("open copy destination %s: %w", dst, err)
	}

	defer func() { _ = root.Close() }()

	return filepath.WalkDir(src, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}

		if d.IsDir() {
			return root.MkdirAll(rel, 0o750)
		}

		if err := root.MkdirAll(filepath.Dir(rel), 0o750); err != nil {
			return err
		}

		if d.Type()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}

			return root.Symlink(linkTarget, rel)
		}

		return copyFileInto(root, path, rel)
	})
}

// copyFileInto copies the file at src to rel inside root.
func copyFileInto(root *os.Root, src, rel string) error {
	// #nosec G304
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := root.Create(rel)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()

		return err
	}

	return out.Close()
}

func isCrossDevice(err error) bool {
	return err != nil && strings.Contains(err.Error(), "invalid cross-device link")
}

func (ch *CommandHandler) ensureAppDirOwnership(appName string) {
	appDir := filepath.Join(appsDir, appName)
	ch.ensureDirPermissions(appDir)
}

func (ch *CommandHandler) ensureDirPermissions(root string) {
	findPath := resolveTool("find")
	chownPath := resolveTool("chown")
	chmodPath := resolveTool("chmod")

	ctx := context.Background()

	// Optimization: Skip chown if already correct.
	// #nosec G204
	chownCmd := exec.CommandContext(ctx, findPath, root, "(", "!", "-user", "nextdeploy", "-o", "!", "-group", "nextdeploy", ")", "-exec", chownPath, "nextdeploy:nextdeploy", "{}", "+")
	if out, err := chownCmd.CombinedOutput(); err != nil {
		log.Printf("[ship] Warning: optimized chown failed: %v - %s", err, string(out))
		// #nosec G204
		_ = exec.CommandContext(ctx, chownPath, "-R", "nextdeploy:nextdeploy", root).Run()
	}

	// #nosec G204
	chmodDirCmd := exec.CommandContext(ctx, findPath, root, "-type", "d", "!", "-perm", "0750", "-exec", chmodPath, "0750", "{}", "+")
	if out, err := chmodDirCmd.CombinedOutput(); err != nil {
		log.Printf("[ship] Warning: failed to chmod dirs in %s: %v - %s", root, err, string(out))
	}

	// .env.nextdeploy holds secrets and must stay 0600 — the next ship runs
	// this pass over the whole app dir, so without the exclusion the live
	// release's env file would become world-readable one deploy later.
	// #nosec G204
	chmodFileCmd := exec.CommandContext(ctx, findPath, root, "-type", "f", "!", "-name", ".env.nextdeploy", "!", "-perm", "0644", "-exec", chmodPath, "0644", "{}", "+")
	if out, err := chmodFileCmd.CombinedOutput(); err != nil {
		log.Printf("[ship] Warning: failed to chmod files in %s: %v - %s", root, err, string(out))
	}
}

func (ch *CommandHandler) handleDestroy(args map[string]any) types.Response {
	appName, ok := StringArg(args, "appName")
	if !ok {
		return types.Response{Success: false, Message: "missing 'appName' argument"}
	}
	// Validate the path component BEFORE any filesystem op touches it. destroy
	// runs os.RemoveAll(filepath.Join(appsDir, appName)), and filepath.Join
	// *cleans* its result — "../../../etc" resolves to "/etc", turning cleanup
	// into an arbitrary recursive delete as the daemon user. RemoveConfig also
	// validates, but its error is only appended to warnings, so execution falls
	// through: a best-effort step is not a security boundary.
	if err := validateAppName(appName); err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	release, ok := ch.deployLocks.tryAcquire(appName)
	if !ok {
		return types.Response{Success: false, Message: fmt.Sprintf("another deploy or rollback for %q is already in progress", appName)}
	}
	defer release()

	var warnings []string

	log.Printf("[destroy] Destroying app: %s", appName)

	if err := ch.sidecarManager.Stop(appName); err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to stop Go sidecar: %v", err))
	}

	// 1. Stop and remove services.
	services, err := ch.processManager.FindAppServices(appName)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to find app services: %v", err))
	}

	for _, s := range services {
		log.Printf("[destroy] Removing service: %s", s)

		err := ch.processManager.RemoveService(s)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("failed to remove service %s: %v", s, err))
		}
	}

	// 2. Remove Caddy configuration.
	if err := ch.caddyManager.RemoveConfig(appName); err != nil {
		log.Printf("[destroy] Warning: failed to remove Caddy config: %v", err)
		warnings = append(warnings, fmt.Sprintf("failed to remove Caddy config: %v", err))
	}

	if err := ch.caddyManager.Reload(); err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to reload Caddy: %v", err))
	}

	// 3. Remove application files.
	appDir := filepath.Join(appsDir, appName)
	if err := os.RemoveAll(appDir); err != nil {
		log.Printf("[destroy] Warning: failed to remove app directory %s: %v", appDir, err)
		warnings = append(warnings, fmt.Sprintf("failed to remove app directory: %v", err))
	}

	// 4 + 5. Remove uploads and logs (best-effort).
	removeUploadArtifacts(appName)
	removeLogArtifacts(appName)

	// 6. Clean up state.
	ch.stateManager.SetPort(appName, 0)

	if err := ch.stateManager.Save(); err != nil {
		warnings = append(warnings, fmt.Sprintf("failed to save state: %v", err))
	}

	if len(warnings) > 0 {
		msg := fmt.Sprintf("App %s destruction completed with warnings:\n- %s", appName, strings.Join(warnings, "\n- "))
		log.Printf("[destroy] %s", msg)

		return types.Response{Success: true, Message: msg}
	}

	log.Printf("[destroy] App %s successfully destroyed with deep cleanup", appName)

	return types.Response{Success: true, Message: fmt.Sprintf("app %s successfully destroyed with deep cleanup", appName)}
}

// removeUploadArtifacts deletes uploaded tarballs whose names start with appName.
func removeUploadArtifacts(appName string) {
	entries, err := os.ReadDir(uploadsDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), appName) {
			path := filepath.Join(uploadsDir, entry.Name())
			log.Printf("[destroy] Removing upload artifact: %s", path)
			_ = os.Remove(path)
		}
	}
}

// removeLogArtifacts deletes the app's logs from the legacy container log location.
func removeLogArtifacts(appName string) {
	logPaths := []string{
		filepath.Join(containerLogDir, appName+".log"),
		filepath.Join(containerLogDir, appName),
	}
	for _, lp := range logPaths {
		if _, err := os.Stat(lp); err != nil {
			continue
		}

		log.Printf("[destroy] Removing log artifact: %s", lp)

		err := os.RemoveAll(lp)
		if err != nil {
			log.Printf("[destroy] Warning: failed to remove log %s: %v", lp, err)
		}
	}
}

func (ch *CommandHandler) handleStopApp(args map[string]any) types.Response {
	appName, ok := StringArg(args, "appName")
	if !ok {
		return types.Response{Success: false, Message: "missing 'appName' argument"}
	}
	// Same guard as ship/rollback/destroy: appName feeds systemd unit lookups,
	// so it must be known-safe before it leaves this function.
	if err := validateAppName(appName); err != nil {
		return types.Response{Success: false, Message: err.Error()}
	}

	log.Printf("[stop] Stopping app: %s", appName)

	if err := ch.sidecarManager.Stop(appName); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to stop Go sidecar: %v", err)}
	}

	services, err := ch.processManager.FindAppServices(appName)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to find app services: %v", err)}
	}

	if len(services) == 0 {
		return types.Response{Success: false, Message: "no services found for app " + appName}
	}

	var failures []string

	for _, s := range services {
		log.Printf("[stop] Stopping service: %s", s)

		err := ch.processManager.StopService(s)
		if err != nil {
			failures = append(failures, fmt.Sprintf("failed to stop service %s: %v", s, err))
		}
	}

	if len(failures) > 0 {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("Failed to stop some services for %s:\n- %s", appName, strings.Join(failures, "\n- ")),
		}
	}

	return types.Response{Success: true, Message: fmt.Sprintf("App %s stopped successfully", appName)}
}
