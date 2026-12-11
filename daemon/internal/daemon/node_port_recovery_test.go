package daemon

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// flowJournalPort is the port in a unit's first EADDRINUSE journal line.
func flowJournalPort(t *testing.T, systemd *flowSystemd, unit string) int {
	t.Helper()

	systemd.mu.Lock()
	lines := slices.Clone(systemd.journal[unit])
	systemd.mu.Unlock()

	if len(lines) == 0 {
		t.Fatalf("unit %s never logged EADDRINUSE", unit)
	}

	_, portText, _ := strings.Cut(lines[0].text, "127.0.0.1:")

	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	return port
}

// Another process can take the candidate's port between the daemon closing
// its reservation and Node.js binding it. The activation moves the candidate
// to a fresh port once instead of failing the deploy.
func TestActivationMovesCandidateOffPortTakenBeforeNodeBinds(t *testing.T) {
	installFlowCaddyTools(t, "", 0)

	captured := captureCommandHandlerLog(t)
	handler := newFlowSandbox(t)
	systemd := useFlowSystemd(t, handler, nil)
	systemd.squatNextStart = true
	dirs := writeFlowReleases(t, handler, "100-aaaaaaa", "200-bbbbbbb")

	resp := handler.handleRollback(map[string]any{"appName": commandHandlerTestApp})
	if !resp.Success {
		t.Fatalf("handleRollback = %+v", resp)
	}

	unit := flowUnitName("100-aaaaaaa")
	taken := strconv.Itoa(flowJournalPort(t, systemd, unit))
	appDir := filepath.Join(handler.paths.apps, commandHandlerTestApp)
	port := strings.TrimSpace(readCommandHandlerFile(t, filepath.Join(appDir, "port")))

	if port == taken {
		t.Fatalf("app port file still names the taken port %s", taken)
	}

	unitFile := readCommandHandlerFile(t, filepath.Join(handler.processManager.systemdDir, unit))
	if !strings.Contains(unitFile, unitPortPrefix+port+"\n") {
		t.Errorf("unit does not run on %s:\n%s", port, unitFile)
	}

	if got := strings.TrimSpace(readCommandHandlerFile(t, filepath.Join(dirs[0], nextdeployDir, "node.port"))); got != port {
		t.Errorf("release node.port = %q, want %s", got, port)
	}

	if got := strconv.Itoa(handler.stateManager.GetPort(commandHandlerTestApp)); got != port {
		t.Errorf("state port = %s, want %s", got, port)
	}

	fragment := readCommandHandlerFile(t, filepath.Join(handler.caddyManager.configDir, commandHandlerTestApp+".caddy"))
	if !strings.Contains(fragment, "127.0.0.1:"+port+" ") || strings.Contains(fragment, "127.0.0.1:"+taken+" ") {
		t.Errorf("Caddy fragment does not route to %s only:\n%s", port, fragment)
	}

	if !slices.Contains(systemd.recorded(), "restart "+unit) {
		t.Errorf("systemctl calls = %v, want the unit restarted on its new port", systemd.recorded())
	}

	want := "port " + taken + " for " + commandHandlerTestApp +
		" was taken before Node bound it; moved release 100-aaaaaaa to " + port
	if !strings.Contains(captured.String(), want) {
		t.Errorf("log = %q, want %q", captured.String(), want)
	}
}

// After a reboot, another process can hold the active release's persisted
// Node.js port. Restore moves the unit to a fresh port, persists it, and
// points Caddy (and the sidecar, when enabled) at it.
func TestRestoreSidecarsMovesNodeOffTakenPort(t *testing.T) {
	for _, sidecar := range []bool{false, true} {
		t.Run("sidecar="+strconv.FormatBool(sidecar), func(t *testing.T) {
			installFlowCaddyTools(t, "", 0)

			captured := captureCommandHandlerLog(t)
			sbx := newSandbox(t)
			systemd := useFlowSystemd(t, sbx.ch, nil)

			meta := enabledSidecarMeta()
			if !sidecar {
				meta.GoSidecar = nil
			}

			releaseDir := sbx.newRelease(t, "r1", meta)
			taken := freePort(t)
			mustWrite(t, filepath.Join(releaseDir, nextdeployDir, "node.port"), strconv.Itoa(taken))
			linkCurrent(t, releaseDir)

			unit, _, err := sbx.ch.processManager.GenerateServiceFile(
				testApp, releaseDir, string(meta.OutputMode), "", taken, "npm", "r1", nil)
			if err != nil {
				t.Fatal(err)
			}

			squatFlowPort(t.Context(), t, taken)
			systemd.logPortInUse(unit, taken)

			err = sbx.ch.RestoreSidecars()
			if err != nil {
				t.Fatalf("RestoreSidecars() = %v", err)
			}

			moved := strings.TrimSpace(readString(t, filepath.Join(releaseDir, nextdeployDir, "node.port")))
			if moved == strconv.Itoa(taken) {
				t.Fatalf("node.port still names the taken port %d", taken)
			}

			unitFile := readString(t, filepath.Join(sbx.ch.processManager.systemdDir, unit))
			if !strings.Contains(unitFile, unitPortPrefix+moved+"\n") {
				t.Errorf("unit does not run on %s:\n%s", moved, unitFile)
			}

			if got := strings.TrimSpace(readString(t, filepath.Join(sbx.ch.paths.apps, testApp, "port"))); got != moved {
				t.Errorf("app port file = %q, want %s", got, moved)
			}

			if got := strconv.Itoa(sbx.ch.stateManager.GetPort(testApp)); got != moved {
				t.Errorf("state port = %s, want %s", got, moved)
			}

			fragment := readString(t, filepath.Join(sbx.ch.caddyManager.configDir, testApp+".caddy"))
			if !strings.Contains(fragment, "127.0.0.1:"+moved+" ") ||
				strings.Contains(fragment, "127.0.0.1:"+strconv.Itoa(taken)+" ") {
				t.Errorf("Caddy fragment does not route to %s only:\n%s", moved, fragment)
			}

			if sidecar != strings.Contains(fragment, "lb_policy first") {
				t.Errorf("fragment routes through the sidecar = %v, want %v:\n%s", !sidecar, sidecar, fragment)
			}

			if sidecar && !sbx.sidecarRunning(releaseDir) {
				t.Error("sidecar not running after restore")
			}

			if !slices.Contains(systemd.recorded(), "restart "+unit) {
				t.Errorf("systemctl calls = %v, want the unit restarted", systemd.recorded())
			}

			want := "[restore] Node.js port " + strconv.Itoa(taken) + " for " + testApp +
				" is taken; moved release r1 to " + moved
			if !strings.Contains(captured.String(), want) {
				t.Errorf("log = %q, want %q", captured.String(), want)
			}
		})
	}
}

// A Node.js that serves on its persisted port stays there, even when an
// earlier attempt this boot logged EADDRINUSE.
func TestRestoreSidecarsKeepsServingNodePort(t *testing.T) {
	installFlowCaddyTools(t, "", 0)

	sbx := newSandbox(t)
	systemd := useFlowSystemd(t, sbx.ch, nil)

	meta := enabledSidecarMeta()
	meta.GoSidecar = nil
	releaseDir := sbx.newRelease(t, "r1", meta)
	port := freePort(t)
	mustWrite(t, filepath.Join(releaseDir, nextdeployDir, "node.port"), strconv.Itoa(port))
	linkCurrent(t, releaseDir)

	unit, _, err := sbx.ch.processManager.GenerateServiceFile(
		testApp, releaseDir, string(meta.OutputMode), "", port, "npm", "r1", nil)
	if err != nil {
		t.Fatal(err)
	}

	systemd.logPortInUse(unit, port)

	err = systemd.serveUnit(t.Context(), unit)
	if err != nil {
		t.Fatal(err)
	}

	err = sbx.ch.RestoreSidecars()
	if err != nil {
		t.Fatalf("RestoreSidecars() = %v", err)
	}

	got := strings.TrimSpace(readString(t, filepath.Join(releaseDir, nextdeployDir, "node.port")))
	if got != strconv.Itoa(port) {
		t.Errorf("node.port = %q, want %d kept", got, port)
	}

	for _, call := range systemd.recorded() {
		if strings.HasPrefix(call, "restart") {
			t.Errorf("a serving unit was restarted: %v", systemd.recorded())
		}
	}
}

func TestJournalShowsPortInUse(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		journal string
		want    bool
	}{
		"node listen error":  {journal: "Error: listen EADDRINUSE: address already in use 127.0.0.1:3000", want: true},
		"quoted address":     {journal: `{"code":"EADDRINUSE","address":"127.0.0.1:3000",}`, want: true},
		"another port":       {journal: "Error: listen EADDRINUSE: address already in use 127.0.0.1:13000", want: false},
		"no EADDRINUSE":      {journal: "listening on 127.0.0.1:3000", want: false},
		"split across lines": {journal: "EADDRINUSE\n127.0.0.1:3000", want: false},
		"empty journal":      {journal: "", want: false},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := journalShowsPortInUse(test.journal, 3000)
			if got != test.want {
				t.Errorf("journalShowsPortInUse(%q) = %v, want %v", test.journal, got, test.want)
			}
		})
	}
}

func TestSetUnitPortRejectsUnitWithoutPort(t *testing.T) {
	sbx := newSandbox(t)
	useFlowSystemd(t, sbx.ch, nil)
	mustWrite(t, filepath.Join(sbx.ch.processManager.systemdDir, "x.service"), "[Service]\n")

	err := sbx.ch.processManager.SetUnitPort("x.service", 4000)
	if err == nil || !strings.Contains(err.Error(), "unit has no Environment=PORT= line") {
		t.Fatalf("SetUnitPort() = %v", err)
	}

	err = sbx.ch.processManager.SetUnitPort("absent.service", 4000)
	if err == nil || !strings.Contains(err.Error(), "read unit") {
		t.Fatalf("SetUnitPort(absent) = %v", err)
	}
}
