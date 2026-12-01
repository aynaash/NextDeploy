package daemon

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	appsDir       = "/opt/nextdeploy/apps"
	uploadsDir    = "/opt/nextdeploy/uploads"
	workTmpDir    = "/opt/nextdeploy/tmp"
	nextdeployDir = ".nextdeploy"
)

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

func NewCommandHandler(config *types.DaemonConfig) *CommandHandler {
	statePath := "/var/lib/nextdeployd/state.json"
	if os.Geteuid() != 0 {
		home, _ := os.UserHomeDir()
		statePath = filepath.Join(home, ".nextdeploy", "state.json")
	}

	auditPath := filepath.Join(config.LogDir, "audit.log")

	rate := config.RateLimitRate
	if rate == 0 {
		rate = 10 // default 10 requests per second
	}
	burst := config.RateLimitBurst
	if burst == 0 {
		burst = 20
	}

	return &CommandHandler{
		config:         config,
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
		appDir := filepath.Join(appsDir, app.Name())
		current := filepath.Join(appDir, "current")
		releaseDir, err := filepath.EvalSymlinks(current)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(filepath.Join(appDir, "releases"), releaseDir)
		if err != nil || !filepath.IsLocal(relative) {
			restoreErrors = append(restoreErrors, fmt.Sprintf("%s: current release is outside releases directory", app.Name()))
			continue
		}
		meta, err := readMetadata(releaseDir)
		if err != nil {
			restoreErrors = append(restoreErrors, fmt.Sprintf("%s: read active release metadata: %v", app.Name(), err))
			continue
		}
		if meta.GoSidecar == nil || !meta.GoSidecar.Enabled || meta.OutputMode == nextcore.OutputModeExport {
			continue
		}
		portData, err := os.ReadFile(filepath.Join(releaseDir, ".nextdeploy", "node.port"))
		if os.IsNotExist(err) {
			portData, err = os.ReadFile(filepath.Join(appDir, "port"))
		}
		if err != nil {
			restoreErrors = append(restoreErrors, fmt.Sprintf("%s: read Node.js port: %v", app.Name(), err))
			continue
		}
		nodePort, err := strconv.Atoi(strings.TrimSpace(string(portData)))
		if err != nil || nodePort < 1 || nodePort > 65535 {
			restoreErrors = append(restoreErrors, fmt.Sprintf("%s: invalid Node.js port", app.Name()))
			continue
		}
		sharedStaticDir := filepath.Join(appDir, "shared_static")
		sidecarPort, err := ch.sidecarManager.Upsert(app.Name(), releaseDir, sharedStaticDir, nodePort, meta)
		if err != nil {
			log.Printf("[gosidecar] restore %s failed; configuring Node.js fallback: %v", app.Name(), err)
		}
		if err := ch.caddyManager.GenerateConfig(
			app.Name(), Coalesce(meta.Domain, "localhost"), string(meta.OutputMode), nodePort,
			releaseDir, meta.DetectedFeatures, meta.DistDir, meta.ExportDir, sidecarPort,
		); err != nil {
			if sidecarPort > 0 {
				_ = ch.sidecarManager.Stop(app.Name())
				if fallbackErr := ch.caddyManager.GenerateConfig(
					app.Name(), Coalesce(meta.Domain, "localhost"), string(meta.OutputMode), nodePort,
					releaseDir, meta.DetectedFeatures, meta.DistDir, meta.ExportDir, 0,
				); fallbackErr == nil {
					log.Printf("[gosidecar] restore %s Caddy fragment failed; installed Node.js-only config: %v", app.Name(), err)
					changed = true
					continue
				}
			}
			restoreErrors = append(restoreErrors, fmt.Sprintf("%s: configure Caddy: %v", app.Name(), err))
			continue
		}
		changed = true
	}

	if changed {
		if err := ch.caddyManager.Validate(); err != nil {
			return fmt.Errorf("validate restored sidecar Caddy config: %w", err)
		}
		if err := ch.caddyManager.Reload(); err != nil {
			return fmt.Errorf("reload restored sidecar Caddy config: %w", err)
		}
	}
	if len(restoreErrors) > 0 {
		return fmt.Errorf("sidecar restore warnings: %s", strings.Join(restoreErrors, "; "))
	}
	return nil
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
	// 1. Rate Limiting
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
	payload, _ := json.Marshal(map[string]interface{}{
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
	if err := ch.replayGuard.Check(cmd.Timestamp, cmd.Nonce); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("replay protection: %v", err)}
	}

	var resp types.Response
	switch cmd.Type {
	case "setupCaddy":
		resp = ch.setUpCaddy(cmd.Args)
	case "stopdaemon":
		resp = ch.stopDaemon(cmd.Args)
	case "restartDaemon":
		resp = ch.restartDaemon(cmd.Args)
	case "ship":
		resp = ch.handleShip(cmd.Args)
	case "rollback":
		resp = ch.handleRollback(cmd.Args)
	case "secrets":
		resp = ch.handleSecrets(cmd.Args)
	case "status":
		resp = ch.handleStatus(cmd.Args)
	case "logs":
		resp = ch.handleLogs(cmd.Args)
	case "destroy":
		resp = ch.handleDestroy(cmd.Args)
	case "stop":
		resp = ch.handleStopApp(cmd.Args)
	default:
		resp = types.Response{
			Success: false,
			Message: fmt.Sprintf("unknown command: %s", cmd.Type),
		}
	}

	// 4. Audit Logging
	ch.auditLogger.Log(AuditEntry{
		CommandType:    cmd.Type,
		ClientIdentity: clientIdentity,
		Result:         fmt.Sprintf("%v", resp.Success),
		ErrorDetails:   auditResponseDetails(cmd, resp),
		Args:           sanitizeAuditArgs(cmd.Args),
	})

	return resp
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

func sanitizeAuditArgs(args map[string]interface{}) map[string]interface{} {
	if len(args) == 0 {
		return nil
	}
	sanitized := make(map[string]interface{}, len(args))
	for k, v := range args {
		if _, redact := redactedAuditArgKeys[strings.ToLower(k)]; redact {
			continue
		}
		sanitized[k] = v
	}
	return sanitized
}

func (ch *CommandHandler) stopDaemon(args map[string]interface{}) types.Response {
	log.Println("Stopping daemon...")
	ch.Shutdown()
	return types.Response{Success: true, Message: "daemon stopped"}
}

func (ch *CommandHandler) restartDaemon(args map[string]interface{}) types.Response {
	log.Println("Restarting daemon...")

	execPath, err := os.Executable()
	if err != nil {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to resolve executable path: %v", err),
		}
	}

	// #nosec G204
	cmd := exec.Command(execPath, "--foreground=true", "--config="+ch.config.ConfigPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to start new daemon process: %v", err),
		}
	}

	log.Printf("New daemon process started (pid %d), shutting down current...", cmd.Process.Pid)

	// Minimal delay to let the new process bind the socket if necessary
	time.Sleep(100 * time.Millisecond)
	ch.Shutdown()

	return types.Response{Success: true, Message: "daemon restarted"}
}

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

func (ch *CommandHandler) setUpCaddy(args map[string]interface{}) types.Response {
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

	if err := os.WriteFile("/etc/caddy/Caddyfile", caddyfileContent, 0o600); err != nil {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("failed to write /etc/caddy/Caddyfile: %v", err),
		}
	}

	systemctl := resolveTool("systemctl")
	if out, err := exec.Command("caddy", "reload", "--config", "/etc/caddy/Caddyfile").CombinedOutput(); err != nil {
		log.Printf("caddy reload failed (%v: %s), attempting systemctl start...", err, string(out))
		// #nosec G204
		if out2, err2 := exec.Command(systemctl, "start", "caddy").CombinedOutput(); err2 != nil {
			return types.Response{
				Success: false,
				Message: fmt.Sprintf("failed to start Caddy service: %v — %s", err2, string(out2)),
			}
		}
	}

	log.Println("Caddy configured and running.")
	return types.Response{Success: true, Message: "Caddy configured and running"}
}

func (ch *CommandHandler) handleShip(args map[string]any) types.Response {
	// Auto-update check before processing deployment
	// This ensures the daemon updates itself when a new version is available
	go func() {
		// INFO: this might be a bad idea but we will see
		if err := updater.SelfUpdateDaemon(shared.Version); err != nil {
			if !strings.Contains(err.Error(), "up to date") {
				log.Printf("[ship] Warning: auto-update check failed: %v", err)
			}
		}
	}()

	tarballPath, ok := StringArg(args, "tarball")
	if !ok {
		return types.Response{Success: false, Message: "missing 'tarball' argument"}
	}

	// Path sanitization
	tarballPath = filepath.Clean(tarballPath)
	if !strings.HasPrefix(tarballPath, uploadsDir) {
		return types.Response{Success: false, Message: "security error: tarball path must be within uploads directory"}
	}

	log.Printf("[ship] Starting deployment from: %s", tarballPath)

	// Ensure workTmpDir exists
	if err := os.MkdirAll(workTmpDir, 0o750); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to ensure tmp dir: %v", err)}
	}

	tmpDir, err := os.MkdirTemp(workTmpDir, "unpack-*")
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to create temp dir in %s: %v", workTmpDir, err)}
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	log.Printf("[ship] Extracting to %s...", tmpDir)
	if er := shared.ExtractTarGz(tarballPath, tmpDir); er != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("extraction failed: %v", err)}
	}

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

	// Ensure the app directory is owned by nextdeploy
	ch.ensureAppDirOwnership(appName)

	log.Printf("[ship] Moving %s -> %s", tmpDir, releaseDir)
	if err := os.Rename(tmpDir, releaseDir); err != nil {
		if isCrossDevice(err) {
			log.Printf("[ship] Cross-device rename, falling back to copy...")
			if er := copyDir(tmpDir, releaseDir); er != nil {
				return types.Response{Success: false, Message: fmt.Sprintf("failed to copy release: %v", err)}
			}
			_ = os.RemoveAll(tmpDir)
		} else {
			return types.Response{Success: false, Message: fmt.Sprintf("failed to move release: %v", err)}
		}
	}
	cleanupTmp = false

	// Fix permissions and ownership for the release directory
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
	return ch.activateRelease(ctx)
}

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

func (ch *CommandHandler) activateRelease(ctx ReleaseContext) types.Response {
	// Host runtime drift: records the baseline on first deploy; on later deploys
	// warns loudly if Node/glibc/arch changed out from under the compiled
	// artifact (e.g. an apt upgrade). Streams to the operator's CLI.
	for _, w := range CheckRuntimeDrift(ch.stateManager) {
		log.Printf("[drift] ⚠️  Host environment drift detected — %s. The artifact was compiled against a different runtime and may misbehave; re-prepare or rebuild if it crashes.", w)
	}

	currentSymlink := filepath.Join(appsDir, ctx.AppName, "current")
	appDir := filepath.Join(appsDir, ctx.AppName)
	previousTarget, hadCurrent, err := readSymlinkTarget(currentSymlink)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to inspect current release link: %v", err)}
	}
	previousReleaseDir := ""
	if hadCurrent {
		previousReleaseDir = previousTarget
	}
	previousPort := ch.stateManager.GetPort(ctx.AppName)
	portFilePath := filepath.Join(appDir, "port")
	previousPortFile, hadPortFile, err := readOptionalFile(portFilePath)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to inspect current app port file: %v", err)}
	}
	var serviceName string
	var serviceGenerated bool
	var portAcquired int

	// Port selection with persistence
	port := previousPort
	var cleanupPort func() error
	if port == 0 || !isPortAvailable(port) {
		p, closePort, er := findFreePort()
		if er != nil {
			return types.Response{Success: false, Message: fmt.Sprintf("failed to allocate port: %v", err)}
		}
		cleanupPort = closePort
		portAcquired = p
		port = p
		ch.stateManager.SetPort(ctx.AppName, port)
		if er := ch.stateManager.Save(); er != nil {
			log.Printf("[activate] Warning: failed to save state: %v", err)
		}
		// Defer port cleanup in case of failure
		defer func() {
			if portAcquired != 0 && cleanupPort != nil {
				_ = cleanupPort()
			}
		}()
	}

	log.Printf("[activate] Allocated port %d for release %s", port, ctx.ReleaseID)
	sidecarPrepared := false
	activationCommitted := false
	pointerMoved := false
	var oldFragment []byte
	var hadOldFragment bool
	fragmentChanged := false
	defer func() {
		if activationCommitted {
			return
		}
		// The release pointer moves before Caddy does. If we bail out after
		// that rename, put current back so a failed reload cannot leave the
		// symlink naming a release Caddy is not serving.
		if pointerMoved {
			if linkErr := restoreSymlink(currentSymlink, previousTarget, hadCurrent); linkErr != nil {
				log.Printf("[activate] failed to restore current symlink for %s: %v", ctx.AppName, linkErr)
			}
		}
		if fragmentChanged {
			if restoreErr := ch.rollbackCaddyActivation(ctx.AppName, oldFragment, hadOldFragment); restoreErr != nil {
				log.Printf("[activate] failed to restore prior Caddy routing for %s: %v", ctx.AppName, restoreErr)
			}
		}
		if sidecarPrepared {
			if stopErr := ch.sidecarManager.StopRelease(ctx.AppName, ctx.ReleaseDir); stopErr != nil {
				log.Printf("[gosidecar] failed to stop candidate sidecar for %s: %v", ctx.AppName, stopErr)
			}
		}
		if serviceGenerated && serviceName != "" {
			if removeErr := ch.processManager.RemoveService(serviceName); removeErr != nil {
				log.Printf("[activate] failed to remove candidate service %s: %v", serviceName, removeErr)
			}
		}
		ch.stateManager.SetPort(ctx.AppName, previousPort)
		if saveErr := ch.stateManager.Save(); saveErr != nil {
			log.Printf("[activate] failed to restore app port state for %s: %v", ctx.AppName, saveErr)
		}
		if restoreErr := restoreOptionalFile(portFilePath, previousPortFile, hadPortFile); restoreErr != nil {
			log.Printf("[activate] failed to restore app port file for %s: %v", ctx.AppName, restoreErr)
		}
	}()

	// Persisted secrets: render the store into this release's EnvironmentFile
	// before the unit exists. Fail hard — starting a release without its known
	// secrets is exactly the failure mode this prevents.
	if er := ch.renderEnvFile(ctx.AppName, ctx.ReleaseDir, map[string]string{
		"DOPPLER_TOKEN": ctx.DopplerToken,
	}); er != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to render secrets env file: %v", err)}
	}

	serviceName, serviceGenerated, err = ch.processManager.GenerateServiceFile(
		ctx.AppName, ctx.ReleaseDir, ctx.OutputMode, ctx.DopplerToken, port, ctx.PackageManager, ctx.ReleaseID, ctx.Resources,
	)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to generate service file: %v", err)}
	}

	if serviceGenerated {
		// Port release: we must close our listener BEFORE starting the service so it can bind to the port
		if portAcquired != 0 && cleanupPort != nil {
			log.Printf("[activate] Releasing reserved port %d before starting service", port)
			_ = cleanupPort()
			portAcquired = 0 // Mark as released
		}

		if er := ch.processManager.StartService(serviceName); er != nil {
			_ = ch.processManager.RemoveService(serviceName)
			return types.Response{Success: false, Message: fmt.Sprintf("failed to start service: %v", err)}
		}
	}

	log.Printf("[activate] Waiting for app to become healthy on port %d...", port)
	if er := waitForHealthy(port, ctx.HealthPath, 5*time.Minute); er != nil {
		log.Printf("[activate] Health check failed on port %d, cleaning up...", port)
		return types.Response{Success: false, Message: fmt.Sprintf("health check failed after 5m: %v", err)}
	}

	// Port is now in use by the healthy service - close our listener if it was still open
	if portAcquired != 0 && cleanupPort != nil {
		_ = cleanupPort()
		portAcquired = 0 // Mark as released
	}

	// Persist the candidate's port with its release. Startup can then recover
	// the correct port even if the daemon restarts during the symlink handoff.
	releaseStateDir := filepath.Join(ctx.ReleaseDir, ".nextdeploy")
	if err := os.MkdirAll(releaseStateDir, 0o750); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to create release state directory: %v", err)}
	}
	if err := writeReleasePort(filepath.Join(releaseStateDir, "node.port"), port); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to persist candidate release port: %v", err)}
	}

	// Persistent Static Assets Sync
	// We sync .next/static to a shared directory so old client sessions don't break when Caddy switches roots
	sharedStaticDir := filepath.Join(appsDir, ctx.AppName, "shared_static")
	sourceStaticDir := filepath.Join(ctx.ReleaseDir, ctx.DistDir, "static")
	if _, err := os.Stat(sourceStaticDir); err == nil {
		// #nosec G301 -- static assets dir is served by Caddy, needs group/other traversal
		if err := os.MkdirAll(sharedStaticDir, 0o755); err != nil {
			return types.Response{Success: false, Message: fmt.Sprintf("failed to create shared static directory: %v", err)}
		} else {
			// Use cp -R to copy assets, overwriting existing ones to ensure newest versions are served
			cpPath := resolveTool("cp")
			// #nosec G204
			cmd := exec.Command(cpPath, "-R", sourceStaticDir+string(filepath.Separator)+".", sharedStaticDir)
			if out, err := cmd.CombinedOutput(); err != nil {
				return types.Response{Success: false, Message: fmt.Sprintf("failed to sync shared static assets: %v - %s", err, string(out))}
			} else {
				log.Printf("[activate] Synced static assets to %s", sharedStaticDir)
				_ = exec.Command(resolveTool("chown"), "-R", "nextdeploy:nextdeploy", sharedStaticDir).Run()
			}
		}
	}

	sidecarPort := 0
	sidecarEnabled := false
	var sidecarConfig *config.GoSidecarConfig
	if ctx.Metadata != nil {
		sidecarConfig = ctx.Metadata.GoSidecar
	}
	if ctx.OutputMode != string(nextcore.OutputModeExport) && sidecarConfig != nil && sidecarConfig.Enabled {
		sidecarEnabled = true
		sidecarPort, err = ch.sidecarManager.Upsert(ctx.AppName, ctx.ReleaseDir, sharedStaticDir, port, ctx.Metadata)
		if err != nil {
			sidecarEnabled = false
			log.Printf("[gosidecar] failed to start sidecar for %s release %s; continuing with Node.js fallback: %v", ctx.AppName, ctx.ReleaseID, err)
		} else {
			sidecarPrepared = true
		}
	}

	if err := ch.caddyManager.EnsureMainCaddyfile(); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to update main Caddyfile: %v", err)}
	}

	oldFragment, hadOldFragment, err = ch.caddyManager.ReadConfigFragment(ctx.AppName)
	if err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to snapshot existing Caddy config: %v", err)}
	}
	if err := ch.caddyManager.GenerateConfig(ctx.AppName, ctx.Domain, ctx.OutputMode, port, ctx.ReleaseDir, ctx.DetectedFeatures, ctx.DistDir, ctx.ExportDir, sidecarPort); err != nil {
		return types.Response{Success: false, Message: fmt.Sprintf("failed to configure Caddy: %v", err)}
	}
	fragmentChanged = true

	if err := ch.caddyManager.Validate(); err != nil {
		rollbackErr := ch.rollbackCaddyActivation(ctx.AppName, oldFragment, hadOldFragment)
		fragmentChanged = false
		return types.Response{Success: false, Message: activationError("Caddy validation failed", err, rollbackErr)}
	}
	if err := ch.caddyManager.Reload(); err != nil {
		rollbackErr := ch.rollbackCaddyActivation(ctx.AppName, oldFragment, hadOldFragment)
		fragmentChanged = false
		return types.Response{Success: false, Message: activationError("failed to reload Caddy", err, rollbackErr)}
	}

	tmpSymlink := currentSymlink + ".tmp"
	_ = os.Remove(tmpSymlink)
	if err := os.Symlink(ctx.ReleaseDir, tmpSymlink); err != nil {
		rollbackErr := ch.rollbackCaddyActivation(ctx.AppName, oldFragment, hadOldFragment)
		fragmentChanged = false
		return types.Response{Success: false, Message: activationError("failed to create candidate current symlink", err, rollbackErr)}
	}
	if err := os.Rename(tmpSymlink, currentSymlink); err != nil {
		_ = os.Remove(tmpSymlink)
		rollbackErr := ch.rollbackCaddyActivation(ctx.AppName, oldFragment, hadOldFragment)
		fragmentChanged = false
		return types.Response{Success: false, Message: activationError("failed to switch current symlink", err, rollbackErr)}
	}
	if err := writeReleasePort(portFilePath, port); err != nil {
		linkErr := restoreSymlink(currentSymlink, previousTarget, hadCurrent)
		rollbackErr := ch.rollbackCaddyActivation(ctx.AppName, oldFragment, hadOldFragment)
		fragmentChanged = false
		if linkErr != nil {
			if rollbackErr != nil {
				rollbackErr = fmt.Errorf("%v; restore current symlink: %w", rollbackErr, linkErr)
			} else {
				rollbackErr = fmt.Errorf("restore current symlink: %w", linkErr)
			}
		}
		return types.Response{Success: false, Message: activationError("failed to persist active app port", err, rollbackErr)}
	}
	activationCommitted = true

	if hadCurrent && previousReleaseDir != ctx.ReleaseDir {
		if err := ch.sidecarManager.StopRelease(ctx.AppName, previousReleaseDir); err != nil {
			log.Printf("[gosidecar] failed to retire prior release %s for %s: %v", previousReleaseDir, ctx.AppName, err)
		}
	}
	if !sidecarEnabled {
		if err := ch.sidecarManager.StopRelease(ctx.AppName, ctx.ReleaseDir); err != nil {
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

	if err := pruneReleases(ctx.AppName, 5); err != nil {
		log.Printf("[activate] Warning: failed to prune releases: %v", err)
	} else if err := pruneSharedStatic(ctx.AppName, 5); err != nil {
		log.Printf("[activate] Warning: failed to prune shared static assets: %v", err)
	}

	if ctx.TarballPath != "" {
		_ = os.Remove(ctx.TarballPath)
	}

	return types.Response{
		Success: true,
		Message: fmt.Sprintf("Successfully activated release %s for %s", ctx.ReleaseID, ctx.AppName),
	}
}

func (ch *CommandHandler) rollbackCaddyActivation(appName string, previousFragment []byte, fragmentExisted bool) error {
	if err := ch.caddyManager.RestoreConfigFragment(appName, previousFragment, fragmentExisted); err != nil {
		return fmt.Errorf("restore previous fragment: %w", err)
	}
	if err := ch.caddyManager.Validate(); err != nil {
		return fmt.Errorf("validate restored fragment: %w", err)
	}
	if err := ch.caddyManager.Reload(); err != nil {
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

func readSymlinkTarget(path string) (string, bool, error) {
	target, err := os.Readlink(path)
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

func readOptionalFile(path string) ([]byte, bool, error) {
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
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return writeAtomicPort(path, content)
}

func writeReleasePort(path string, port int) error {
	return writeAtomicPort(path, []byte(fmt.Sprintf("%d\n", port)))
}

func writeAtomicPort(path string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".restore-port-*")
	if err != nil {
		return fmt.Errorf("create temporary port file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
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
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	tmp := path + ".rollback"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("create rollback symlink: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("restore current symlink: %w", err)
	}
	return nil
}

func (ch *CommandHandler) handleRollback(args map[string]interface{}) types.Response {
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
	return ch.activateRelease(ctx)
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

// ExtractTarGz is now handled universally by shared.ExtractTarGz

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
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func findFreePort() (int, func() error, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, fmt.Errorf("failed to find free port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	return port, ln.Close, nil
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
	deadline := time.Now().Add(timeout)

	client := &http.Client{Timeout: 3 * time.Second}
	backoff := 100 * time.Millisecond
	maxBackoff := 2 * time.Second

	for time.Now().Before(deadline) {
		// Gate 1: TCP dial — cheap liveness while the process is still binding.
		conn, err := net.DialTimeout("tcp", addr, 1*time.Second)
		if err == nil {
			_ = conn.Close()

			// Gate 2: HTTP probe — require the app to actually serve a non-5xx
			// response before we consider it healthy.
			resp, herr := client.Get(url)
			if herr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode < 500 {
					return nil
				}
				log.Printf("[activate] %s returned %d, still waiting for a healthy response...", url, resp.StatusCode)
			}
		}

		time.Sleep(backoff)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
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
		if err := os.RemoveAll(path); err != nil {
			log.Printf("[prune] Warning: failed to remove %s: %v", path, err)
		}
	}
	return nil
}

func pruneSharedStatic(appName string, keep int) error {
	if err := validateAppName(appName); err != nil {
		return err
	}
	return pruneSharedStaticAt(filepath.Join(appsDir, appName), keep)
}

func pruneSharedStaticAt(appDir string, keep int) error {
	releasesDir := filepath.Join(appDir, "releases")
	entries, err := os.ReadDir(releasesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read releases for static cleanup: %w", err)
	}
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
		meta, err := readMetadata(releaseDir)
		if err != nil {
			return fmt.Errorf("read retained release %s metadata before static cleanup: %w", releaseID, err)
		}
		distDir := meta.DistDir
		if distDir == "" {
			distDir = ".next"
		}
		staticDir := filepath.Join(releaseDir, distDir, "static")
		walkErr := filepath.WalkDir(staticDir, func(file string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) && file == staticDir {
					return nil
				}
				return walkErr
			}
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			relative, err := filepath.Rel(staticDir, file)
			if err != nil {
				return err
			}
			needed[filepath.Clean(relative)] = struct{}{}
			return nil
		})
		if walkErr != nil {
			return fmt.Errorf("collect static files from release %s: %w", releaseID, walkErr)
		}
	}

	sharedDir := filepath.Join(appDir, "shared_static")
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

	var dirs []string
	if err := filepath.WalkDir(sharedDir, func(file string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			if file != sharedDir {
				dirs = append(dirs, file)
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(sharedDir, file)
		if err != nil {
			return err
		}
		if _, ok := needed[filepath.Clean(relative)]; ok {
			return nil
		}
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove unreferenced shared static file %s: %w", file, err)
		}
		log.Printf("[prune] Removed unreferenced shared static asset %s", file)
		return nil
	}); err != nil {
		return fmt.Errorf("walk shared static directory: %w", err)
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil && !os.IsNotExist(err) && !os.IsExist(err) {
			return fmt.Errorf("remove empty shared static directory %s: %w", dirs[i], err)
		}
	}
	return nil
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

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			// #nosec G301 G703
			return os.MkdirAll(target, 0o750)
		}
		if d.Type()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return fmt.Errorf("readlink %s: %w", path, err)
			}
			// #nosec G301 G703
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		return copyFile(path, target)
	})
}

func copyFile(src, dst string) error {
	// #nosec G304
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// #nosec G301 G703
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	// #nosec G304 G703
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	_, err = io.Copy(out, in)
	return err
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

	// Optimization: Skip chown if already correct.
	// #nosec G204
	chownCmd := exec.Command(findPath, root, "(", "!", "-user", "nextdeploy", "-o", "!", "-group", "nextdeploy", ")", "-exec", chownPath, "nextdeploy:nextdeploy", "{}", "+")
	if out, err := chownCmd.CombinedOutput(); err != nil {
		log.Printf("[ship] Warning: optimized chown failed: %v - %s", err, string(out))
		// #nosec G204
		_ = exec.Command(chownPath, "-R", "nextdeploy:nextdeploy", root).Run()
	}

	// #nosec G204
	chmodDirCmd := exec.Command(findPath, root, "-type", "d", "!", "-perm", "0750", "-exec", chmodPath, "0750", "{}", "+")
	if out, err := chmodDirCmd.CombinedOutput(); err != nil {
		log.Printf("[ship] Warning: failed to chmod dirs in %s: %v - %s", root, err, string(out))
	}

	// .env.nextdeploy holds secrets and must stay 0600 — the next ship runs
	// this pass over the whole app dir, so without the exclusion the live
	// release's env file would become world-readable one deploy later.
	//nolint:gosec,noctx // fixed args + resolved system binaries; a deploy-time find/chmod, context cancellation not needed
	chmodFileCmd := exec.Command(findPath, root, "-type", "f", "!", "-name", ".env.nextdeploy", "!", "-perm", "0644", "-exec", chmodPath, "0644", "{}", "+")
	if out, err := chmodFileCmd.CombinedOutput(); err != nil {
		log.Printf("[ship] Warning: failed to chmod files in %s: %v - %s", root, err, string(out))
	}
}

func (ch *CommandHandler) handleDestroy(args map[string]interface{}) types.Response {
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

	var errors []string
	log.Printf("[destroy] Destroying app: %s", appName)
	if err := ch.sidecarManager.Stop(appName); err != nil {
		errors = append(errors, fmt.Sprintf("failed to stop Go sidecar: %v", err))
	}

	// 1. Stop and remove services
	services, err := ch.processManager.FindAppServices(appName)
	if err != nil {
		errors = append(errors, fmt.Sprintf("failed to find app services: %v", err))
	} else {
		for _, s := range services {
			log.Printf("[destroy] Removing service: %s", s)
			if err := ch.processManager.RemoveService(s); err != nil {
				errors = append(errors, fmt.Sprintf("failed to remove service %s: %v", s, err))
			}
		}
	}

	// 2. Remove Caddy configuration
	if err := ch.caddyManager.RemoveConfig(appName); err != nil {
		log.Printf("[destroy] Warning: failed to remove Caddy config: %v", err)
		errors = append(errors, fmt.Sprintf("failed to remove Caddy config: %v", err))
	}
	if err := ch.caddyManager.Reload(); err != nil {
		errors = append(errors, fmt.Sprintf("failed to reload Caddy: %v", err))
	}

	// 3. Remove application files
	appDir := filepath.Join(appsDir, appName)
	if _, err := os.Stat(appDir); err == nil {
		if err := os.RemoveAll(appDir); err != nil {
			log.Printf("[destroy] Warning: failed to remove app directory %s: %v", appDir, err)
			errors = append(errors, fmt.Sprintf("failed to remove app directory: %v", err))
		}
	}

	// 4. Remove uploads
	if entries, err := os.ReadDir(uploadsDir); err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), appName) {
				path := filepath.Join(uploadsDir, entry.Name())
				log.Printf("[destroy] Removing upload artifact: %s", path)
				_ = os.Remove(path)
			}
		}
	}

	// 5. Remove logs
	// We check common log locations
	logPaths := []string{
		fmt.Sprintf("/var/log/containers/%s.log", appName),
		filepath.Join("/var/log/containers", appName),
	}
	for _, lp := range logPaths {
		if _, err := os.Stat(lp); err == nil {
			log.Printf("[destroy] Removing log artifact: %s", lp)
			if err := os.RemoveAll(lp); err != nil {
				log.Printf("[destroy] Warning: failed to remove log %s: %v", lp, err)
			}
		}
	}

	// 6. Clean up state
	ch.stateManager.SetPort(appName, 0)
	if err := ch.stateManager.Save(); err != nil {
		errors = append(errors, fmt.Sprintf("failed to save state: %v", err))
	}

	if len(errors) > 0 {
		msg := fmt.Sprintf("App %s destruction completed with warnings:\n- %s", appName, strings.Join(errors, "\n- "))
		log.Printf("[destroy] %s", msg)
		return types.Response{Success: true, Message: msg}
	}

	log.Printf("[destroy] App %s successfully destroyed with deep cleanup", appName)
	return types.Response{Success: true, Message: fmt.Sprintf("app %s successfully destroyed with deep cleanup", appName)}
}

func (ch *CommandHandler) handleStopApp(args map[string]interface{}) types.Response {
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
		return types.Response{Success: false, Message: fmt.Sprintf("no services found for app %s", appName)}
	}

	var errors []string
	for _, s := range services {
		log.Printf("[stop] Stopping service: %s", s)
		if err := ch.processManager.StopService(s); err != nil {
			errors = append(errors, fmt.Sprintf("failed to stop service %s: %v", s, err))
		}
	}

	if len(errors) > 0 {
		return types.Response{
			Success: false,
			Message: fmt.Sprintf("Failed to stop some services for %s:\n- %s", appName, strings.Join(errors, "\n- ")),
		}
	}

	return types.Response{Success: true, Message: fmt.Sprintf("App %s stopped successfully", appName)}
}
