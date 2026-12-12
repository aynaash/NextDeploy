package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// newProcessFixtureLimits builds a resource block with every field spelled out.
func newProcessFixtureLimits(cpuQuota, memoryMax, memoryHigh string) *config.ResourceLimits {
	return &config.ResourceLimits{CPUQuota: cpuQuota, MemoryMax: memoryMax, MemoryHigh: memoryHigh}
}

// processFixtureResult is the scripted answer for one command verb.
type processFixtureResult struct {
	out string
	err error
}

var errProcessFixtureCommandFailed = errors.New("exit status 1")

// fakeProcessCommandRunner records every command and answers by verb (the
// first argument, e.g. "start" or "kill").
type fakeProcessCommandRunner struct {
	mu      sync.Mutex
	calls   []string
	results map[string]processFixtureResult
}

func newFakeProcessCommandRunner(results map[string]processFixtureResult) *fakeProcessCommandRunner {
	return &fakeProcessCommandRunner{mu: sync.Mutex{}, calls: nil, results: results}
}

func (f *fakeProcessCommandRunner) CombinedOutput(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, filepath.Base(name)+" "+strings.Join(args, " "))

	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}

	result := f.results[verb]

	return []byte(result.out), result.err
}

func (f *fakeProcessCommandRunner) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.calls...)
}

func newProcessFixtureManager(t *testing.T, runner *fakeProcessCommandRunner) *ProcessManager {
	t.Helper()

	return &ProcessManager{
		systemdDir:       t.TempDir(),
		envDir:           "",
		serviceName:      "nextdeploy.service",
		runner:           runner.CombinedOutput,
		skipReloadSettle: true,
	}
}

func TestRenderResourceLimits(t *testing.T) {
	tests := []struct {
		name           string
		limits         *config.ResourceLimits
		expectContains []string
		expectAbsent   []string
	}{
		{
			name:           "nil limits (default off)",
			limits:         nil,
			expectContains: nil,
			expectAbsent:   []string{"CPUQuota=", "MemoryMax=", "MemoryHigh="},
		},
		{
			name:           "empty block (default off)",
			limits:         newProcessFixtureLimits("", "", ""),
			expectContains: nil,
			expectAbsent:   []string{"CPUQuota=", "MemoryMax=", "MemoryHigh="},
		},
		{
			name:           "memory only",
			limits:         newProcessFixtureLimits("", "512M", ""),
			expectContains: []string{"MemoryAccounting=true", "MemoryMax=512M"},
			expectAbsent:   []string{"CPUQuota=", "MemoryHigh="},
		},
		{
			name:           "full throttle",
			limits:         newProcessFixtureLimits("50%", "2G", "1.6G"),
			expectContains: []string{"CPUQuota=50%", "MemoryMax=2G", "MemoryHigh=1.6G", "CPUAccounting=true"},
			expectAbsent:   nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out := renderResourceLimits(test.limits)
			for _, want := range test.expectContains {
				if !strings.Contains(out, want) {
					t.Errorf("expected %q in rendered block, got:\n%s", want, out)
				}
			}

			for _, absent := range test.expectAbsent {
				if strings.Contains(out, absent) {
					t.Errorf("unexpected %q leaked into rendered block, got:\n%s", absent, out)
				}
			}
		})
	}
}

func TestResolveExecStartUsesNodeForBunManagedProjects(t *testing.T) {
	tests := []struct {
		name       string
		outputMode string
		want       string
	}{
		{
			name:       "default output uses npm start",
			outputMode: "default",
			want:       resolveBinary("npm") + " start -- --hostname 127.0.0.1",
		},
		{
			name:       "standalone output uses node",
			outputMode: "standalone",
			want:       resolveBinary("node") + " server.js",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveExecStart(test.outputMode, "bun", "")
			if err != nil {
				t.Fatalf("resolveExecStart: %v", err)
			}

			if got != test.want {
				t.Errorf("resolveExecStart = %q, want %q", got, test.want)
			}

			if strings.Contains(got, "bun") {
				t.Errorf("Bun-managed app should run on Node, got %q", got)
			}
		})
	}
}

func TestResolveExecStartModesAndPackageManagers(t *testing.T) {
	tests := []struct {
		name           string
		outputMode     string
		packageManager string
		dopplerToken   string
		want           string
		wantErr        error
	}{
		{
			name: "yarn", outputMode: "default", packageManager: "yarn", dopplerToken: "",
			want: resolveBinary("yarn") + " start --hostname 127.0.0.1", wantErr: nil,
		},
		{
			name: "pnpm", outputMode: "default", packageManager: "pnpm", dopplerToken: "",
			want: resolveBinary("pnpm") + " start --hostname 127.0.0.1", wantErr: nil,
		},
		{
			name: "npm", outputMode: "default", packageManager: "npm", dopplerToken: "",
			want: resolveBinary("npm") + " start -- --hostname 127.0.0.1", wantErr: nil,
		},
		{
			name: "export needs no server", outputMode: "export", packageManager: "npm", dopplerToken: "",
			want: "", wantErr: nil,
		},
		{
			name: "doppler wraps the command", outputMode: "standalone", packageManager: "", dopplerToken: "dp.st.x",
			want: resolveBinary("doppler") + " run -- " + resolveBinary("node") + " server.js", wantErr: nil,
		},
		{
			name: "unknown mode", outputMode: "bogus", packageManager: "", dopplerToken: "",
			want: "", wantErr: errUnknownOutputMode,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolveExecStart(test.outputMode, test.packageManager, test.dopplerToken)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("err = %v, want %v", err, test.wantErr)
			}

			if test.wantErr != nil && err.Error() != `unknown output mode: "bogus"` {
				t.Fatalf("error text changed: %q", err.Error())
			}

			if got != test.want {
				t.Fatalf("resolveExecStart = %q, want %q", got, test.want)
			}
		})
	}
}

func TestResourceLimitsValidate(t *testing.T) {
	valid := []*config.ResourceLimits{
		nil,
		newProcessFixtureLimits("", "", ""),
		newProcessFixtureLimits("80%", "", ""),
		newProcessFixtureLimits("150%", "", ""),
		newProcessFixtureLimits("", "1G", "800M"),
		newProcessFixtureLimits("", "512", ""),
	}
	for _, limits := range valid {
		err := limits.Validate()
		if err != nil {
			t.Errorf("expected %+v to be valid, got %v", limits, err)
		}
	}

	// Anything outside the grammar — especially injection of extra directives —
	// must be rejected before it can reach the unit file.
	invalid := []*config.ResourceLimits{
		newProcessFixtureLimits("80", "", ""),                              // missing %.
		newProcessFixtureLimits("0%", "", ""),                              // zero quota.
		newProcessFixtureLimits("80%\nExecStartPre=/bin/rm -rf /", "", ""), // directive injection.
		newProcessFixtureLimits("", "1 Gigabyte", ""),                      // bad unit.
		newProcessFixtureLimits("", "", "lots"),                            // not a size.
		newProcessFixtureLimits("", "1G\nUser=root", ""),                   // directive injection.
	}
	for _, limits := range invalid {
		err := limits.Validate()
		if err == nil {
			t.Errorf("expected %+v to be rejected, but it passed validation", limits)
		}
	}
}

func TestRenderServiceUnitIsByteStable(t *testing.T) {
	want := `[Unit]
Description=NextDeploy Next.js Application (shop)
After=network.target

[Service]
Type=simple
User=nextdeploy
Group=nextdeploy
WorkingDirectory=/opt/nextdeploy/apps/shop/releases/r1
ExecStart=/usr/local/bin/node server.js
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
Environment=PORT=3001
Environment=HOSTNAME=127.0.0.1
EnvironmentFile=-/opt/nextdeploy/secrets/rendered/shop/r1.env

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
ReadWritePaths=/opt/nextdeploy/apps/shop/releases/r1

[Install]
WantedBy=multi-user.target
`

	got := renderServiceUnit("shop", "/opt/nextdeploy/apps/shop/releases/r1", "/usr/local/bin/node server.js", 3001,
		"/opt/nextdeploy/secrets/rendered/shop/r1.env", "")
	if got != want {
		t.Fatalf("unit file changed:\n%s", got)
	}
}

func TestGenerateServiceFileWritesUnitAndReloads(t *testing.T) {
	runner := newFakeProcessCommandRunner(nil)
	manager := newProcessFixtureManager(t, runner)

	name, generated, err := manager.GenerateServiceFile(
		"shop", "/srv/shop", "standalone", "", 3001, "npm", "1764700001-r1", newProcessFixtureLimits("", "512M", ""))
	if err != nil || !generated || name != "nextdeploy-shop-1764700001-r1.service" {
		t.Fatalf("GenerateServiceFile = %q, %v, %v", name, generated, err)
	}

	data, err := os.ReadFile(filepath.Clean(filepath.Join(manager.systemdDir, name)))
	if err != nil {
		t.Fatal(err)
	}

	want := renderServiceUnit("shop", "/srv/shop", resolveBinary("node")+" server.js", 3001,
		"/opt/nextdeploy/secrets/rendered/shop/1764700001-r1.env", renderResourceLimits(newProcessFixtureLimits("", "512M", "")))
	if string(data) != want {
		t.Fatalf("unit file = %q, want %q", data, want)
	}

	if calls := runner.recorded(); len(calls) != 1 || calls[0] != "systemctl daemon-reload" {
		t.Fatalf("systemctl calls = %v, want one daemon-reload", calls)
	}
}

func TestGenerateServiceFileRefusals(t *testing.T) {
	t.Run("export mode needs no unit", func(t *testing.T) {
		manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))

		name, generated, err := manager.GenerateServiceFile("shop", "/srv", "export", "", 3001, "npm", "r1", nil)
		if err != nil || generated || name != "" {
			t.Fatalf("export = %q, %v, %v", name, generated, err)
		}
	})

	t.Run("unknown output mode", func(t *testing.T) {
		manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))

		_, _, err := manager.GenerateServiceFile("shop", "/srv", "bogus", "", 3001, "npm", "r1", nil)
		if !errors.Is(err, errUnknownOutputMode) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("injected resource limits", func(t *testing.T) {
		manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))

		_, _, err := manager.GenerateServiceFile(
			"shop", "/srv", "standalone", "", 3001, "npm", "1764700001-r1", newProcessFixtureLimits("", "1G\nUser=root", ""))
		if err == nil || !strings.Contains(err.Error(), "invalid resource limits for shop") {
			t.Fatalf("err = %v", err)
		}

		entries, readErr := os.ReadDir(manager.systemdDir)
		if readErr != nil || len(entries) != 0 {
			t.Fatalf("a unit was written despite invalid limits: %v %v", entries, readErr)
		}
	})

	t.Run("daemon-reload failure", func(t *testing.T) {
		runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
			"daemon-reload": {out: "boom", err: errProcessFixtureCommandFailed},
		})
		manager := newProcessFixtureManager(t, runner)

		_, _, err := manager.GenerateServiceFile("shop", "/srv", "standalone", "", 3001, "npm", "1764700001-r1", nil)
		if err == nil || !strings.Contains(err.Error(), "daemon-reload after writing nextdeploy-shop-1764700001-r1.service") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("unit directory cannot be created", func(t *testing.T) {
		manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))
		blocker := filepath.Join(manager.systemdDir, "file")
		mustWriteSidecarFixture(t, blocker, []byte("x"))
		manager.systemdDir = filepath.Join(blocker, "systemd")

		_, _, err := manager.GenerateServiceFile("shop", "/srv", "standalone", "", 3001, "npm", "1764700001-r1", nil)
		if err == nil || !strings.Contains(err.Error(), "failed to create systemd dir") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestStartService(t *testing.T) {
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"enable": {out: "cannot enable", err: errProcessFixtureCommandFailed},
	})
	manager := newProcessFixtureManager(t, runner)

	err := manager.StartService("unit.service")
	if err != nil {
		t.Fatalf("a failed enable should only warn, got %v", err)
	}

	if calls := runner.recorded(); len(calls) != 2 || calls[1] != "systemctl start unit.service" {
		t.Fatalf("calls = %v", calls)
	}

	failing := newProcessFixtureManager(t, newFakeProcessCommandRunner(map[string]processFixtureResult{
		"start": {out: "no such unit", err: errProcessFixtureCommandFailed},
	}))

	err = failing.StartService("unit.service")
	if err == nil || !strings.Contains(err.Error(), "failed to start service unit.service") ||
		!strings.Contains(err.Error(), "no such unit") {
		t.Fatalf("err = %v", err)
	}
}

func TestStopServiceToleratesUnknownUnits(t *testing.T) {
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"show":    {out: "0\n", err: nil},
		"stop":    {out: "Unit x.service not loaded.", err: errProcessFixtureCommandFailed},
		"disable": {out: "Unit x.service not loaded.", err: errProcessFixtureCommandFailed},
	})
	manager := newProcessFixtureManager(t, runner)

	err := manager.StopService("x.service")
	if err != nil {
		t.Fatalf("StopService = %v", err)
	}

	for _, call := range runner.recorded() {
		if strings.HasPrefix(call, "sudo") || strings.Contains(call, " kill ") {
			t.Fatalf("force kill ran after a clean not-loaded stop: %v", runner.recorded())
		}
	}
}

func TestStopServiceForceKillsWedgedProcess(t *testing.T) {
	// The test's own PID is guaranteed alive; the fake runner never sends the
	// signal.
	pid := strconv.Itoa(os.Getpid())
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"show":    {out: pid + "\n", err: nil},
		"stop":    {out: "Job failed", err: errProcessFixtureCommandFailed},
		"disable": {out: "Failed to disable", err: errProcessFixtureCommandFailed},
	})
	manager := newProcessFixtureManager(t, runner)

	err := manager.StopService("x.service")
	if err == nil || !strings.Contains(err.Error(), "failed to disable service x.service") {
		t.Fatalf("err = %v", err)
	}

	calls := strings.Join(runner.recorded(), "\n")
	if !strings.Contains(calls, "systemctl kill --signal=SIGKILL x.service") {
		t.Errorf("missing the systemd kill in calls:\n%s", calls)
	}

	if strings.Contains(calls, "sudo") {
		t.Errorf("force kill still runs sudo, which the unit's capabilities defeat:\n%s", calls)
	}
}

func TestRestartService(t *testing.T) {
	manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))

	err := manager.RestartService("x.service")
	if err != nil {
		t.Fatal(err)
	}

	failing := newProcessFixtureManager(t, newFakeProcessCommandRunner(map[string]processFixtureResult{
		"restart": {out: "nope", err: errProcessFixtureCommandFailed},
	}))

	err = failing.RestartService("x.service")
	if err == nil || !strings.Contains(err.Error(), "failed to restart service x.service") {
		t.Fatalf("err = %v", err)
	}
}

func TestRemoveServiceDeletesUnitAndReloads(t *testing.T) {
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"disable": {out: "Failed", err: errProcessFixtureCommandFailed},
	})
	manager := newProcessFixtureManager(t, runner)
	unit := filepath.Join(manager.systemdDir, "nextdeploy-shop-1764700001-r1.service")
	mustWriteSidecarFixture(t, unit, []byte("[Unit]"))

	err := manager.RemoveService("nextdeploy-shop-1764700001-r1.service")
	if err != nil {
		t.Fatalf("a failed stop must not block removal: %v", err)
	}

	_, statErr := os.Stat(unit)
	if !os.IsNotExist(statErr) {
		t.Fatalf("unit file still present: %v", statErr)
	}

	calls := runner.recorded()
	if calls[len(calls)-1] != "systemctl daemon-reload" {
		t.Fatalf("removal did not end with daemon-reload: %v", calls)
	}

	// Removing a missing unit is fine.
	err = manager.RemoveService("nextdeploy-shop-1764700001-r1.service")
	if err != nil {
		t.Fatalf("removing a missing unit = %v", err)
	}

	// A path that cannot be removed is reported.
	stuck := filepath.Join(manager.systemdDir, "stuck.service")
	mustMkdirSidecarFixture(t, filepath.Join(stuck, "child"))

	err = manager.RemoveService("stuck.service")
	if err == nil || !strings.Contains(err.Error(), "failed to remove service file") {
		t.Fatalf("err = %v", err)
	}
}

func TestFindAppServices(t *testing.T) {
	manager := newProcessFixtureManager(t, newFakeProcessCommandRunner(nil))

	for _, name := range []string{
		"nextdeploy-shop-1764700001-r1.service",
		"nextdeploy-shop-1764700002-r2.service",
		"nextdeploy-shop-1764700003.service", // timestamp-only id of the March 2026 daemons.
		"nextdeploy-shop.service",
		"nextdeploy-shop-1764700004-r4.timer",
		"nextdeploy-shopfront-1764700001-r1.service",
		// Another app whose name starts with "shop-": every one of these
		// begins with "nextdeploy-shop-" but none is shop's.
		"nextdeploy-shop-eu-1764800001-e1.service",
		"nextdeploy-shop-eu-1764800002.service",
		"nextdeploy-shop-eu.service",
		"caddy.service",
	} {
		mustWriteSidecarFixture(t, filepath.Join(manager.systemdDir, name), nil)
	}

	for app, want := range map[string]string{
		"shop": "nextdeploy-shop-1764700001-r1.service,nextdeploy-shop-1764700002-r2.service," +
			"nextdeploy-shop-1764700003.service,nextdeploy-shop.service",
		"shop-eu": "nextdeploy-shop-eu-1764800001-e1.service,nextdeploy-shop-eu-1764800002.service," +
			"nextdeploy-shop-eu.service",
	} {
		services, err := manager.FindAppServices(app)
		if err != nil {
			t.Fatal(err)
		}

		if got := strings.Join(services, ","); got != want {
			t.Errorf("FindAppServices(%q) = %s, want %s", app, got, want)
		}
	}

	manager.systemdDir = filepath.Join(manager.systemdDir, "missing")

	_, err := manager.FindAppServices("shop")
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "read systemd unit directory") {
		t.Fatalf("err = %v", err)
	}
}

func TestProcessManagerDefaults(t *testing.T) {
	manager := NewProcessManager()
	if manager.CurrentServiceName() != "nextdeploy.service" || manager.systemdDir != "/etc/systemd/system/" {
		t.Fatalf("defaults = %+v", manager)
	}

	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true(1) not available")
	}

	var zero ProcessManager

	_, err = zero.runCommand(t.Context(), trueBin)
	if err != nil {
		t.Fatalf("a zero-value manager does not fall back to os/exec: %v", err)
	}
}

func TestExecProcessCommandRunnerWrapsFailures(t *testing.T) {
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Skip("true(1) not available")
	}

	falseBin, err := exec.LookPath("false")
	if err != nil {
		t.Skip("false(1) not available")
	}

	_, err = runExecProcessCommand(t.Context(), trueBin)
	if err != nil {
		t.Fatalf("true failed: %v", err)
	}

	_, err = runExecProcessCommand(t.Context(), falseBin, "--flag")

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || !strings.HasPrefix(err.Error(), filepath.Base(falseBin)+" --flag: ") {
		t.Fatalf("err = %v, want a wrapped *exec.ExitError", err)
	}
}
