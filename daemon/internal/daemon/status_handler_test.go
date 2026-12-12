package daemon

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// newStatusFixtureHandler returns a handler whose systemd directory holds
// the given unit files and whose systemctl answers come from runner.
func newStatusFixtureHandler(t *testing.T, runner *fakeProcessCommandRunner, units ...string) *CommandHandler {
	t.Helper()

	manager := newProcessFixtureManager(t, runner)
	for _, unit := range units {
		mustWriteSidecarFixture(t, filepath.Join(manager.systemdDir, unit), nil)
	}

	handler := new(CommandHandler)
	handler.processManager = manager

	return handler
}

func TestHandleStatusReportsServiceState(t *testing.T) {
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"is-active": {out: "active\n", err: nil},
		"show":      {out: "ActiveState=active\nMainPID=4242\nMemoryCurrent=52428800\nSubState=running\n", err: nil},
	})
	handler := newStatusFixtureHandler(t, runner, "nextdeploy-shop-1733900001-abc1234.service")

	resp := handler.handleStatus(map[string]any{"appName": "shop"})
	if !resp.Success || resp.Message != "Status: Online\nPID: 4242\nMemory: 50.00MB" {
		t.Fatalf("status = %+v", resp)
	}

	data, ok := resp.Data.(map[string]any)
	if !ok || data["status"] != "Online" || data["pid"] != "4242" || data["memory"] != "50.00MB" {
		t.Fatalf("status data = %#v", resp.Data)
	}
}

// TestHandleStatusWarnsAboutTheCloudflareLockdown: an app a Cloudflare-only
// firewall may cut off is named in status, which still succeeds.
func TestHandleStatusWarnsAboutTheCloudflareLockdown(t *testing.T) {
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"is-active": {out: "active\n", err: nil},
		"show":      {out: "ActiveState=active\nMainPID=4242\nMemoryCurrent=52428800\nSubState=running\n", err: nil},
	})
	handler := newStatusFixtureHandler(t, runner, "nextdeploy-shop-1733900001-abc1234.service")
	handler.lockdownWarnings = func() []string { return []string{"blog (blog.example.com) is not behind_cloudflare"} }

	resp := handler.handleStatus(map[string]any{"appName": "shop"})
	if !resp.Success || resp.Message != "Status: Online\nPID: 4242\nMemory: 50.00MB\n"+
		"Warning: blog (blog.example.com) is not behind_cloudflare" {
		t.Fatalf("status = %+v", resp)
	}

	data, ok := resp.Data.(map[string]any)
	if !ok || !reflect.DeepEqual(data["warnings"], []string{"blog (blog.example.com) is not behind_cloudflare"}) {
		t.Fatalf("status data = %#v", resp.Data)
	}

	handler.lockdownWarnings = func() []string { return nil }

	resp = handler.handleStatus(map[string]any{"appName": "shop"})
	if strings.Contains(resp.Message, "Warning") {
		t.Errorf("no lockdown, but status = %q", resp.Message)
	}
}

func TestHandleStatusFailures(t *testing.T) {
	t.Run("missing app name", func(t *testing.T) {
		resp := new(CommandHandler).handleStatus(map[string]any{})
		if resp.Success || resp.Message != "missing 'appName' argument" {
			t.Fatalf("status = %+v", resp)
		}
	})

	t.Run("invalid app name", func(t *testing.T) {
		resp := new(CommandHandler).handleStatus(map[string]any{"appName": "../etc"})
		if resp.Success || resp.Message == "" {
			t.Fatalf("status = %+v", resp)
		}
	})

	t.Run("systemctl show fails", func(t *testing.T) {
		runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
			"show": {out: "", err: errProcessFixtureCommandFailed},
		})
		handler := newStatusFixtureHandler(t, runner, "nextdeploy-shop-1733900001-abc1234.service")

		resp := handler.handleStatus(map[string]any{"appName": "shop"})
		if resp.Success || !strings.HasPrefix(resp.Message, "failed to get service status: ") {
			t.Fatalf("status = %+v", resp)
		}
	})
}

func TestHandleStatusWithoutUnits(t *testing.T) {
	handler := newStatusFixtureHandler(t, newFakeProcessCommandRunner(nil))
	handler.paths = sandboxPaths(t.TempDir())

	resp := handler.handleStatus(map[string]any{"appName": "shop"})

	data, ok := resp.Data.(map[string]any)
	if !resp.Success || !ok || data["status"] != "Decommissioned" {
		t.Fatalf("destroyed app status = %+v", resp)
	}

	mustMkdirSidecarFixture(t, filepath.Join(handler.paths.apps, "shop"))

	resp = handler.handleStatus(map[string]any{"appName": "shop"})
	if resp.Success || !strings.Contains(resp.Message, "has not been deployed yet") {
		t.Fatalf("undeployed app status = %+v", resp)
	}
}

func TestFindActiveServicePrefersNewestRunningUnit(t *testing.T) {
	units := []string{"nextdeploy-shop-1733900001-abc1234.service", "nextdeploy-shop-1733900002-abc1234.service", "nextdeploy-shop-1733900003-abc1234.service"}

	t.Run("activating counts as running even though is-active exits non-zero", func(t *testing.T) {
		runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
			"is-active": {out: "activating\n", err: errProcessFixtureCommandFailed},
		})
		handler := newStatusFixtureHandler(t, runner, units...)

		got, err := handler.findActiveService("shop")
		if err != nil || got != "nextdeploy-shop-1733900003-abc1234.service" {
			t.Fatalf("findActiveService = %q, %v", got, err)
		}
	})

	t.Run("nothing running falls back to the newest unit", func(t *testing.T) {
		runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
			"is-active": {out: "inactive\n", err: errProcessFixtureCommandFailed},
		})
		handler := newStatusFixtureHandler(t, runner, units...)

		got, err := handler.findActiveService("shop")
		if err != nil || got != "nextdeploy-shop-1733900003-abc1234.service" {
			t.Fatalf("findActiveService = %q, %v", got, err)
		}

		if calls := runner.recorded(); len(calls) != len(units) {
			t.Fatalf("expected one is-active probe per unit, got %v", calls)
		}
	})

	t.Run("no units", func(t *testing.T) {
		handler := newStatusFixtureHandler(t, newFakeProcessCommandRunner(nil))

		_, err := handler.findActiveService("shop")
		if !errors.Is(err, errNoAppServices) || err.Error() != "no services found for app shop" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("unreadable unit directory", func(t *testing.T) {
		handler := newStatusFixtureHandler(t, newFakeProcessCommandRunner(nil))
		handler.processManager.systemdDir = filepath.Join(handler.processManager.systemdDir, "missing")

		_, err := handler.findActiveService("shop")
		if err == nil {
			t.Fatal("missing unit directory was not reported")
		}
	})
}

func TestSystemdUnitStateIgnoresSilentFailures(t *testing.T) {
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"is-active": {out: "", err: errProcessFixtureCommandFailed},
	})
	handler := newStatusFixtureHandler(t, runner)

	if state := handler.systemdUnitState(t.Context(), "x.service"); state != "" {
		t.Fatalf("state = %q, want empty", state)
	}
}

func TestHandleLogs(t *testing.T) {
	runner := newFakeProcessCommandRunner(map[string]processFixtureResult{
		"is-active": {out: "active", err: nil},
	})
	handler := newStatusFixtureHandler(t, runner, "nextdeploy-shop-1733900001-abc1234.service")

	resp := handler.handleLogs(map[string]any{"appName": "shop"})
	if !resp.Success || resp.Message != "nextdeploy-shop-1733900001-abc1234.service" {
		t.Fatalf("logs = %+v", resp)
	}

	resp = handler.handleLogs(map[string]any{"appName": "blog"})
	if !resp.Success || resp.Message != "APP_NOT_DEPLOYED" {
		t.Fatalf("logs for an undeployed app = %+v", resp)
	}

	resp = handler.handleLogs(map[string]any{})
	if resp.Success || resp.Message != "missing 'appName' argument" {
		t.Fatalf("logs without app = %+v", resp)
	}
}

func TestDescribeActiveState(t *testing.T) {
	for state, want := range map[string]string{
		"active":       "Online",
		"failed":       "Failed",
		"activating":   "Starting...",
		"inactive":     "Offline",
		"deactivating": "Offline",
		"":             "Offline",
	} {
		if got := describeActiveState(state); got != want {
			t.Errorf("describeActiveState(%q) = %q, want %q", state, got, want)
		}
	}
}

func TestFormatMemoryCurrent(t *testing.T) {
	for raw, want := range map[string]string{
		"":          "0MB",
		"0":         "0MB",
		"[not set]": "0MB",
		"1048576":   "1.00MB",
		"1572864":   "1.50MB",
		"garbage":   "0.00MB",
	} {
		if got := formatMemoryCurrent(raw); got != want {
			t.Errorf("formatMemoryCurrent(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestServiceStatusResponseHidesZeroPID(t *testing.T) {
	resp := serviceStatusResponse(map[string]string{"ActiveState": "inactive", "MainPID": "0"})
	if resp.Message != "Status: Offline\nPID: N/A\nMemory: 0MB" {
		t.Fatalf("message = %q", resp.Message)
	}
}

func TestParseProps(t *testing.T) {
	props := parseProps("A=1\nB=x=y\nnoequals\n\n")
	if len(props) != 2 || props["A"] != "1" || props["B"] != "x=y" {
		t.Fatalf("props = %v", props)
	}
}
