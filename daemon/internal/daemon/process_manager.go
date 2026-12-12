package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	processOutputModeStandalone = "standalone"
	processOutputModeDefault    = "default"
	processOutputModeExport     = "export"

	processPackageManagerYarn = "yarn"
	processPackageManagerPNPM = "pnpm"

	// systemdUnitDirPerm and systemdUnitFilePerm match what systemd expects
	// for /etc/systemd/system and its unit files.
	systemdUnitDirPerm  = 0o750
	systemdUnitFilePerm = 0o644
	// systemdReloadSettleDelay gives systemd a moment to pick up a freshly
	// reloaded unit before it is enabled and started.
	systemdReloadSettleDelay = 500 * time.Millisecond

	// systemdNotLoadedMarker is what systemctl prints for a unit it does not
	// know; stopping or disabling such a unit is not an error for us.
	systemdNotLoadedMarker = "not loaded"
)

var errUnknownOutputMode = errors.New("unknown output mode")

// systemdServiceUnitTemplate is the systemd unit for one release. Its
// arguments are, in order: app name, project dir, ExecStart, port, env file,
// resource block, project dir (ReadWritePaths). Node listens on loopback only
// (HOSTNAME for standalone server.js, --hostname for next start); Caddy and the
// sidecar reach it on 127.0.0.1.
const systemdServiceUnitTemplate = `[Unit]
Description=NextDeploy Next.js Application (%s)
After=network.target

[Service]
Type=simple
User=nextdeploy
Group=nextdeploy
WorkingDirectory=%s
ExecStart=%s
Restart=on-failure
RestartSec=5s

# Lifecycle: guarantee fast, complete port release on rollout. A hung Node
# process (unclosed pool, stuck async) is SIGKILLed after the timeout, and
# KillMode=control-group reaps the whole cgroup so no child lingers on the port.
TimeoutStopSec=10s
KillMode=control-group
KillSignal=SIGTERM
FinalKillSignal=SIGKILL
OOMPolicy=stop
Environment=NODE_ENV=production
Environment=PORT=%d
Environment=HOSTNAME=127.0.0.1
EnvironmentFile=-%s
%s
# Security Sandboxing
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
ProtectControlGroups=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
RestrictNamespaces=yes
RestrictRealtime=yes
LockPersonality=yes
ReadWritePaths=%s

[Install]
WantedBy=multi-user.target
`

// processAlive reports whether a PID still refers to a live process. Signal 0
// performs existence/permission checks without delivering a signal: nil means
// alive, EPERM means alive-but-not-ours, ESRCH means gone.
func processAlive(pidStr string) bool {
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 0 {
		return false
	}

	err = syscall.Kill(pid, 0)

	return err == nil || errors.Is(err, syscall.EPERM)
}

// processCommandFunc runs one external command (systemctl, kill) and returns
// its combined output. Tests swap in a fake.
type processCommandFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

// runExecProcessCommand is the os/exec processCommandFunc.
func runExecProcessCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	// #nosec G204 -- name is a resolved system tool and args are fixed verbs
	// plus unit names built from validated app names and release IDs.
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w", filepath.Base(name), strings.Join(args, " "), err)
	}

	return out, nil
}

// ProcessManager writes, starts, stops and removes the systemd units that run
// each release's Node.js server.
type ProcessManager struct {
	systemdDir string
	// envDir is the secret store's rendered/ dir holding each release's
	// EnvironmentFile=. Empty means defaultSecretsDir/rendered.
	envDir      string
	serviceName string
	// runner executes systemctl and kill; nil means os/exec.
	runner processCommandFunc
	// skipReloadSettle drops the post-daemon-reload pause (tests only).
	skipReloadSettle bool
}

// NewProcessManager returns a manager for /etc/systemd/system.
func NewProcessManager() *ProcessManager {
	return &ProcessManager{
		systemdDir:       "/etc/systemd/system/",
		envDir:           "",
		serviceName:      "nextdeploy.service",
		runner:           runExecProcessCommand,
		skipReloadSettle: false,
	}
}

// releaseServiceName is the systemd unit that runs one release's Node.js.
func releaseServiceName(appName, releaseID string) string {
	return fmt.Sprintf("nextdeploy-%s-%s.service", appName, releaseID)
}

// GenerateServiceFile writes and loads the unit for one release. It returns
// the unit name and whether a unit was generated; export builds need none.
func (pm *ProcessManager) GenerateServiceFile(
	appName, projectDir, outputMode, dopplerToken string,
	port int,
	packageManager, releaseID string,
	limits *config.ResourceLimits,
) (serviceName string, generated bool, err error) {
	serviceName = releaseServiceName(appName, releaseID)
	servicePath := filepath.Join(pm.systemdDir, serviceName)

	log.Printf("[process] Generating service file: %s (mode=%s, dir=%s, port=%d, pkg=%s)",
		servicePath, outputMode, projectDir, port, packageManager)

	execStart, err := resolveExecStart(outputMode, packageManager, dopplerToken)
	if err != nil {
		return "", false, err
	}

	if execStart == "" { // Export mode.
		log.Printf("[process] Export mode detected for %s; no systemd service needed.", appName)

		return "", false, nil
	}

	// Validate before any value reaches the unit file — a crafted resource
	// string must never be able to inject extra directives.
	err = limits.Validate()
	if err != nil {
		return "", false, fmt.Errorf("invalid resource limits for %s: %w", appName, err)
	}

	envFile := renderedEnvPathIn(filepath.Dir(pm.renderedEnvDir()), appName, releaseID)
	serviceContent := renderServiceUnit(appName, projectDir, execStart, port, envFile, renderResourceLimits(limits))

	err = writeServiceUnit(servicePath, serviceContent)
	if err != nil {
		return "", false, err
	}

	log.Printf("[process] Created systemd service file %s for %s", serviceName, appName)

	err = pm.reloadDaemon(context.Background())
	if err != nil {
		return "", false, fmt.Errorf("daemon-reload after writing %s: %w", serviceName, err)
	}

	if !pm.skipReloadSettle {
		time.Sleep(systemdReloadSettleDelay)
	}

	return serviceName, true, nil
}

// StartService enables (best effort) and starts a unit.
func (pm *ProcessManager) StartService(serviceName string) error {
	ctx := context.Background()
	systemctl := resolveTool("systemctl")

	log.Printf("[process] Enabling service %s", serviceName)

	out, err := pm.runCommand(ctx, systemctl, "enable", serviceName)
	if err != nil {
		log.Printf("[process] Warning: failed to enable service %s: %v - %s", serviceName, err, string(out))
	}

	log.Printf("[process] Starting service %s", serviceName)

	out, err = pm.runCommand(ctx, systemctl, "start", serviceName)
	if err != nil {
		return fmt.Errorf("failed to start service %s: %w - %s", serviceName, err, string(out))
	}

	log.Printf("[process] Started systemd service %s", serviceName)

	return nil
}

// StopService stops and disables a unit. A unit systemd does not know is not
// an error.
func (pm *ProcessManager) StopService(serviceName string) error {
	ctx := context.Background()
	systemctl := resolveTool("systemctl")

	// Get MainPID before stopping.
	pidStr := ""

	pidOut, err := pm.runCommand(ctx, systemctl, "show", "-p", "MainPID", "--value", serviceName)
	if err == nil {
		pidStr = strings.TrimSpace(string(pidOut))
	}

	// systemctl stop blocks until the unit is fully stopped. With the unit's
	// TimeoutStopSec/KillSignal=SIGTERM, systemd sends SIGTERM first and gives
	// Node a grace window to drain in-flight requests (streaming, SSE, slow
	// uploads), only escalating to SIGKILL itself after the timeout. So after a
	// successful stop the process is already gone — no manual kill needed.
	stopFailed := false

	out, err := pm.runCommand(ctx, systemctl, "stop", serviceName)
	if err != nil && !strings.Contains(string(out), systemdNotLoadedMarker) {
		stopFailed = true

		log.Printf("[process] Warning: systemctl stop %s failed: %v - %s", serviceName, err, string(out))
	}

	// Last resort: only force-kill if the graceful stop failed AND the process
	// is somehow still alive. Under normal operation this never fires; it guards
	// against a wedged systemctl that returned an error without reaping the unit.
	if stopFailed && pidStr != "" && pidStr != "0" && processAlive(pidStr) {
		log.Printf("[process] Graceful stop failed; force-killing process %s for service %s", pidStr, serviceName)
		pm.forceKill(ctx, pidStr)
	}

	out, err = pm.runCommand(ctx, systemctl, "disable", serviceName)
	if err != nil && !strings.Contains(string(out), systemdNotLoadedMarker) {
		return fmt.Errorf("failed to disable service %s: %w - %s", serviceName, err, string(out))
	}

	return nil
}

// CurrentServiceName is the daemon's own unit name.
func (pm *ProcessManager) CurrentServiceName() string {
	return pm.serviceName
}

// RestartService restarts a unit.
func (pm *ProcessManager) RestartService(serviceName string) error {
	systemctl := resolveTool("systemctl")

	out, err := pm.runCommand(context.Background(), systemctl, "restart", serviceName)
	if err != nil {
		return fmt.Errorf("failed to restart service %s: %w - %s", serviceName, err, out)
	}

	log.Printf("Restarted systemd service %s", serviceName)

	return nil
}

// RemoveService stops the unit (best effort), deletes its file and reloads
// systemd.
func (pm *ProcessManager) RemoveService(serviceName string) error {
	stopErr := pm.StopService(serviceName)
	if stopErr != nil {
		log.Printf("[process] Warning: stopping %s before removal: %v", serviceName, stopErr)
	}

	servicePath := filepath.Join(pm.systemdDir, serviceName)

	err := os.Remove(servicePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove service file %s: %w", servicePath, err)
	}

	return pm.reloadDaemon(context.Background())
}

// unitReleaseIDPattern matches the release-id part of a per-release unit
// name: digits, one hyphen, then letters and digits. That covers today's
// {unix-seconds}-{short sha} (see releaseIDPattern) and the older
// {YYYYMMDD}-{HHMMSS} that units on long-lived servers may still carry.
// App names may contain hyphens, so a bare "nextdeploy-<app>-" prefix match
// would also claim "nextdeploy-<app>-eu-…" units of another app; a release
// id never starts with a letter or holds a second hyphen.
var unitReleaseIDPattern = regexp.MustCompile(`^\d+-[a-z0-9]+$`)

// FindAppServices lists the unit files that belong to appName: one per
// release plus the legacy single-unit name.
//
// A name prefix alone is not enough: app names may contain "-", so
// "nextdeploy-shop-" is also the start of every unit of an app called
// "shop-eu". What follows the prefix must be a release id, or deploying,
// stopping or destroying shop would act on shop-eu's units too.
func (pm *ProcessManager) FindAppServices(appName string) ([]string, error) {
	files, err := os.ReadDir(pm.systemdDir)
	if err != nil {
		return nil, fmt.Errorf("read systemd unit directory %s: %w", pm.systemdDir, err)
	}

	var services []string

	for _, file := range files {
		name := file.Name()
		if isAppServiceName(name, appName) {
			services = append(services, name)
		}
	}

	return services, nil
}

// unitReleaseIDPattern matches the release id inside a unit name. It is
// looser than releaseIDPattern, which checks ids sent by the CLI: daemons
// built between March and April 2026 named releases by timestamp alone, and
// their units must still be found so they can be stopped and removed.
var unitReleaseIDPattern = regexp.MustCompile(`^\d{9,12}(-[a-z0-9]{1,40})?$`)

// isAppServiceName reports whether unitName is appName's legacy unit or
// one of its release units, nextdeploy-{app}-{releaseID}.service.
func isAppServiceName(unitName, appName string) bool {
	if unitName == fmt.Sprintf("nextdeploy-%s.service", appName) {
		return true
	}

	rest, found := strings.CutPrefix(unitName, fmt.Sprintf("nextdeploy-%s-", appName))
	if !found {
		return false
	}

	releaseID, isService := strings.CutSuffix(rest, ".service")

	return isService && unitReleaseIDPattern.MatchString(releaseID)
}

// environmentFilePrefix starts the unit line that names the env file.
const environmentFilePrefix = "EnvironmentFile=-"

// MigrateEnvFileLine points an existing unit's EnvironmentFile= at envFile.
// Units written before the env file moved to the secret store read
// <release>/.env.nextdeploy, a path the app user can write. It reports
// whether the unit changed; the caller reloads systemd when it did.
func (pm *ProcessManager) MigrateEnvFileLine(serviceName, envFile string) (bool, error) {
	unitPath := filepath.Join(pm.systemdDir, serviceName)

	data, err := os.ReadFile(filepath.Clean(unitPath))
	if err != nil {
		return false, fmt.Errorf("read unit %s: %w", unitPath, err)
	}

	want := environmentFilePrefix + envFile
	lines := strings.Split(string(data), "\n")
	changed := false

	for i, line := range lines {
		if strings.HasPrefix(line, environmentFilePrefix) && line != want {
			lines[i] = want
			changed = true
		}
	}

	if !changed {
		return false, nil
	}

	err = writeServiceUnit(unitPath, strings.Join(lines, "\n"))
	if err != nil {
		return false, err
	}

	log.Printf("[process] Moved %s's EnvironmentFile= to %s", serviceName, envFile)

	return true, nil
}

// unitPortPrefix starts the unit line that sets Node's PORT.
const unitPortPrefix = "Environment=PORT="

// errUnitHasNoPort means a unit file has no Environment=PORT= line to move.
var errUnitHasNoPort = errors.New("unit has no " + unitPortPrefix + " line")

// SetUnitPort rewrites serviceName's Environment=PORT= line to port and
// reloads systemd. The caller restarts the unit for the move to take effect.
func (pm *ProcessManager) SetUnitPort(serviceName string, port int) error {
	unitPath := filepath.Join(pm.systemdDir, serviceName)

	data, err := os.ReadFile(filepath.Clean(unitPath))
	if err != nil {
		return fmt.Errorf("read unit %s: %w", unitPath, err)
	}

	lines := strings.Split(string(data), "\n")
	found := false

	for i, line := range lines {
		if strings.HasPrefix(line, unitPortPrefix) {
			lines[i] = unitPortPrefix + strconv.Itoa(port)
			found = true
		}
	}

	if !found {
		return fmt.Errorf("%w: %s", errUnitHasNoPort, unitPath)
	}

	err = writeServiceUnit(unitPath, strings.Join(lines, "\n"))
	if err != nil {
		return err
	}

	return pm.reloadDaemon(context.Background())
}

// UnitPortInUse reports whether serviceName's journal shows Node failing to
// listen on port because something else holds it (EADDRINUSE). It reads the
// journal since since, or the whole current boot when since is zero. A
// journal that cannot be read counts as no evidence.
func (pm *ProcessManager) UnitPortInUse(serviceName string, port int, since time.Time) bool {
	args := []string{"-u", serviceName, "--no-pager", "-o", "cat", "-b"}
	if !since.IsZero() {
		args = append(args, "--since", "@"+strconv.FormatInt(since.Unix(), 10))
	}

	out, err := pm.runCommand(context.Background(), resolveTool("journalctl"), args...)
	if err != nil {
		log.Printf("[process] Warning: read journal of %s: %v", serviceName, err)

		return false
	}

	return journalShowsPortInUse(string(out), port)
}

// UnitActiveSince returns when serviceName last entered the active state,
// from `systemctl show --timestamp=unix -p ActiveEnterTimestamp`, which
// prints "@<unix seconds>" (systemd 248 and later). ok is false when systemd
// can't say: an older systemd, a unit that never went active, or a failed
// call. The wall-clock form is used, not ActiveEnterTimestampMonotonic,
// because journalctl --since takes wall-clock time.
func (pm *ProcessManager) UnitActiveSince(serviceName string) (time.Time, bool) {
	out, err := pm.runCommand(context.Background(), resolveTool("systemctl"),
		"show", "--timestamp=unix", "-p", "ActiveEnterTimestamp", "--value", serviceName)
	if err != nil {
		return time.Time{}, false
	}

	return parseUnixTimestamp(string(out))
}

// parseUnixTimestamp parses systemd's "@<unix seconds>" timestamp; empty,
// "n/a", zero or anything else is not a time.
func parseUnixTimestamp(value string) (time.Time, bool) {
	seconds, found := strings.CutPrefix(strings.TrimSpace(value), "@")
	if !found {
		return time.Time{}, false
	}

	// Whole seconds are what journalctl --since takes; drop any fraction.
	seconds, _, _ = strings.Cut(seconds, ".")

	unix, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil || unix <= 0 {
		return time.Time{}, false
	}

	return time.Unix(unix, 0), true
}

// journalShowsPortInUse reports whether a journal line records EADDRINUSE
// for port, as Node prints it: "listen EADDRINUSE: address already in use
// 127.0.0.1:3000".
func journalShowsPortInUse(journal string, port int) bool {
	needle := ":" + strconv.Itoa(port)

	for line := range strings.SplitSeq(journal, "\n") {
		if strings.Contains(line, "EADDRINUSE") && containsPort(line, needle) {
			return true
		}
	}

	return false
}

// containsPort reports whether line holds needle (":<port>") not followed by
// another digit, so ":3000" does not match ":30000".
func containsPort(line, needle string) bool {
	for rest := line; ; {
		_, after, found := strings.Cut(rest, needle)
		if !found {
			return false
		}

		if after == "" || after[0] < '0' || after[0] > '9' {
			return true
		}

		rest = after
	}
}

// runCommand runs one external command through the configured runner, or
// os/exec when none is set (e.g. a zero-value manager in tests).
func (pm *ProcessManager) runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	run := pm.runner
	if run == nil {
		run = runExecProcessCommand
	}

	return run(ctx, name, args...)
}

func (pm *ProcessManager) reloadDaemon(ctx context.Context) error {
	log.Print("[process] Running systemctl daemon-reload")

	out, err := pm.runCommand(ctx, resolveTool("systemctl"), "daemon-reload")
	if err != nil {
		return fmt.Errorf("failed to reload systemd daemon: %w - %s", err, out)
	}

	log.Print("[process] systemctl daemon-reload succeeded")

	return nil
}

// forceKill SIGKILLs a wedged service's main process and its process group.
// Failures are logged: the process may already be gone.
func (pm *ProcessManager) forceKill(ctx context.Context, pidStr string) {
	for _, target := range []string{pidStr, "-" + pidStr} {
		out, err := pm.runCommand(ctx, "sudo", "kill", "-9", target)
		if err != nil {
			log.Printf("[process] Warning: kill -9 %s failed: %v - %s", target, err, string(out))
		}
	}
}

// renderServiceUnit fills in the systemd unit template.
func renderServiceUnit(appName, projectDir, execStart string, port int, envFile, resourceBlock string) string {
	return fmt.Sprintf(systemdServiceUnitTemplate,
		appName, projectDir, execStart, port, envFile, resourceBlock, projectDir)
}

// renderedEnvDir is the secret store's rendered/ directory.
func (pm *ProcessManager) renderedEnvDir() string {
	if pm.envDir == "" {
		return filepath.Join(defaultSecretsDir, renderedEnvDirName)
	}

	return pm.envDir
}

// writeServiceUnit writes a unit file, creating the unit directory if needed,
// and confirms the file landed.
func writeServiceUnit(servicePath, serviceContent string) error {
	log.Printf("[process] Writing service file to %s", servicePath)

	// #nosec G301 -- systemd unit directory; root-owned, world-readable by design.
	err := os.MkdirAll(filepath.Dir(servicePath), systemdUnitDirPerm)
	if err != nil {
		return fmt.Errorf("failed to create systemd dir: %w", err)
	}

	// #nosec G306 G703 -- systemd reads unit files as root; 0644 is the
	// convention. servicePath is systemdDir plus a unit name the daemon built.
	err = os.WriteFile(servicePath, []byte(serviceContent), systemdUnitFilePerm)
	if err != nil {
		return fmt.Errorf("failed to write systemd service file %s: %w", servicePath, err)
	}

	_, err = os.Stat(servicePath)
	if err != nil {
		return fmt.Errorf("service file written but not found on disk: %w", err)
	}

	return nil
}

// renderResourceLimits emits the systemd cgroup directives for the opt-in
// resource block. Returns "" when nothing is configured so the unit file is
// byte-for-byte identical to the pre-feature output (limits off by default).
// Values are assumed already validated by config.ResourceLimits.Validate.
func renderResourceLimits(limits *config.ResourceLimits) string {
	if limits == nil {
		return ""
	}

	var block strings.Builder
	if limits.CPUQuota != "" {
		// CPUAccounting is implicit on cgroup v2 but harmless and explicit.
		fmt.Fprintf(&block, "CPUAccounting=true\nCPUQuota=%s\n", limits.CPUQuota)
	}

	if limits.MemoryMax != "" {
		fmt.Fprintf(&block, "MemoryAccounting=true\nMemoryMax=%s\n", limits.MemoryMax)
	}

	if limits.MemoryHigh != "" {
		fmt.Fprintf(&block, "MemoryHigh=%s\n", limits.MemoryHigh)
	}

	if block.Len() == 0 {
		return ""
	}

	return "\n# --- Resource limits (cgroup, opt-in via nextdeploy.yml) ---\n" + block.String()
}

// resolveExecStart is the ExecStart command line for an output mode, or ""
// for static exports, which need no server.
func resolveExecStart(outputMode, packageManager, dopplerToken string) (string, error) {
	var cmd string

	switch outputMode {
	case processOutputModeStandalone:
		cmd = resolveBinary("node") + " server.js"
	case processOutputModeDefault:
		cmd = packageManagerStartCommand(packageManager)
	case processOutputModeExport:
		return "", nil
	default:
		return "", fmt.Errorf("%w: %q", errUnknownOutputMode, outputMode)
	}

	if dopplerToken != "" {
		return fmt.Sprintf("%s run -- %s", resolveBinary("doppler"), cmd), nil
	}

	return cmd, nil
}

// loopbackHost is the only interface Node listens on. Caddy and the sidecar
// proxy to it; nothing else on the network may reach the app directly and
// skip Caddy's headers and limits.
const loopbackHost = "127.0.0.1"

// packageManagerStartCommand runs the app's `start` script with
// `--hostname 127.0.0.1` appended, so `next start` binds loopback instead of
// its 0.0.0.0 default (next start ignores HOSTNAME; only standalone
// server.js reads it). npm needs "--" to pass the flag to the script; yarn
// and pnpm pass trailing flags through as-is and would hand a literal "--"
// to next, which then reads "--hostname" as a directory.
func packageManagerStartCommand(packageManager string) string {
	binary := packageManagerStartBinary(packageManager)

	switch packageManager {
	case processPackageManagerYarn, processPackageManagerPNPM:
		return binary + " start --hostname " + loopbackHost
	default:
		return binary + " start -- --hostname " + loopbackHost
	}
}

// packageManagerStartBinary is the binary whose `start` script runs the app.
// Anything other than yarn or pnpm (npm, bun, unknown) runs through npm.
func packageManagerStartBinary(packageManager string) string {
	switch packageManager {
	case processPackageManagerYarn, processPackageManagerPNPM:
		return resolveBinary(packageManager)
	default:
		return resolveBinary("npm")
	}
}

func resolveBinary(name string) string {
	candidates := map[string]string{
		"node":                    "/usr/local/bin/node",
		"npm":                     "/usr/local/bin/npm",
		processPackageManagerYarn: "/usr/local/bin/yarn",
		processPackageManagerPNPM: "/usr/local/bin/pnpm",
		"doppler":                 "/usr/local/bin/doppler",
	}

	if path, ok := candidates[name]; ok {
		_, err := os.Stat(path)
		if err == nil {
			return path
		}
	}

	path, err := exec.LookPath(name)
	if err == nil {
		log.Printf("[process] Resolved %s via PATH: %s", name, path)

		return path
	}

	// Fallback to resolveTool if candidates and PATH fail.
	return resolveTool(name)
}
