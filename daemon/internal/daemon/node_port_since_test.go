package daemon

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRestoreSidecarsIgnoresAnEarlierRunsPortInUse is finding 8: an earlier
// restart this boot logged EADDRINUSE, then the unit restarted and bound its
// port. It is still warming up when restore checks it. Reading the whole
// boot's journal, restore saw the old line and moved a healthy app; only the
// current run, since the unit last went active, counts.
func TestRestoreSidecarsIgnoresAnEarlierRunsPortInUse(t *testing.T) {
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

	now := time.Now()
	systemd.logPortInUseAt(unit, port, now.Add(-time.Minute))

	systemd.mu.Lock()
	systemd.activeSince[unit] = now.Add(-10 * time.Second)
	systemd.mu.Unlock()

	// Node.js finishes warming up a moment into the restore.
	warm := time.AfterFunc(500*time.Millisecond, func() {
		serveErr := systemd.serveUnit(t.Context(), unit)
		if serveErr != nil {
			t.Error(serveErr)
		}
	})

	t.Cleanup(func() { warm.Stop() })

	err = sbx.ch.RestoreSidecars()
	if err != nil {
		t.Fatalf("RestoreSidecars() = %v", err)
	}

	got := strings.TrimSpace(readString(t, filepath.Join(releaseDir, nextdeployDir, "node.port")))
	if got != strconv.Itoa(port) {
		t.Errorf("node.port = %q, want %d kept: the EADDRINUSE was from an earlier run", got, port)
	}

	for _, call := range systemd.recorded() {
		if strings.HasPrefix(call, "restart") {
			t.Errorf("a warming unit was restarted: %v", systemd.recorded())
		}
	}

	if !strings.Contains(strings.Join(systemd.recorded(), "\n"), "show --timestamp=unix -p ActiveEnterTimestamp --value "+unit) {
		t.Errorf("restore did not ask systemd when the unit went active: %v", systemd.recorded())
	}
}

func TestParseUnixTimestamp(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]int64{
		"@1765335804\n":    1765335804,
		"@1765335804.25":   1765335804,
		"":                 0,
		"\n":               0,
		"n/a":              0,
		"@0":               0,
		"@abc":             0,
		"Thu 2026-12-10 1": 0,
	} {
		got, ok := parseUnixTimestamp(value)
		if ok != (want != 0) || (ok && got.Unix() != want) {
			t.Errorf("parseUnixTimestamp(%q) = %v, %v; want %d", value, got, ok, want)
		}
	}
}

func TestUnitActiveSinceFailure(t *testing.T) {
	sbx := newSandbox(t)
	useFlowSystemd(t, sbx.ch, map[string]error{"show": errFlowSystemctl})

	_, ok := sbx.ch.processManager.UnitActiveSince("nextdeploy-x.service")
	if ok {
		t.Error("a failed systemctl show reported a time")
	}
}
