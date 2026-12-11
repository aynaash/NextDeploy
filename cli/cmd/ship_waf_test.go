package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// TestShipNoteWAFMode: ship records app.waf.mode in the report and prints the
// detection-only note once, only in detect mode.
func TestShipNoteWAFMode(t *testing.T) {
	t.Parallel()

	for _, tcase := range []struct {
		waf      *config.WAFConfig
		wantMode string
		wantNote bool
	}{
		{waf: nil, wantMode: config.WAFModeDetect, wantNote: true},
		{waf: &config.WAFConfig{Mode: config.WAFModeDetect}, wantMode: config.WAFModeDetect, wantNote: true},
		{waf: &config.WAFConfig{Mode: config.WAFModeBlock}, wantMode: config.WAFModeBlock, wantNote: false},
		{waf: &config.WAFConfig{Mode: config.WAFModeOff}, wantMode: config.WAFModeOff, wantNote: false},
	} {
		run, logBuf, _ := shipTestRunWith(shipTestNoFlags())
		cfg := shipTestVPSConfig("shop.example")
		cfg.App.WAF = tcase.waf

		run.noteWAFMode(cfg)

		if run.rep.WAFMode != tcase.wantMode {
			t.Errorf("waf %+v: report mode = %q, want %q", tcase.waf, run.rep.WAFMode, tcase.wantMode)
		}

		want := 0
		if tcase.wantNote {
			want = 1
		}

		if got := strings.Count(logBuf.String(), wafDetectNote); got != want {
			t.Errorf("waf %+v: note printed %d times, want %d:\n%s", tcase.waf, got, want, logBuf.String())
		}
	}
}

// TestShipDeployVPSNotesWAFModeOnce: a VPS ship prints the detect note once,
// before it connects, and --json carries the mode even when the ship fails.
func TestShipDeployVPSNotesWAFModeOnce(t *testing.T) {
	rootTestProject(t, "")

	run, logBuf, jsonBuf := shipTestRunWith(shipTestJSONOptions())

	err := run.deployVPS(context.Background(), shipTestVPSConfig(""), shipTestResult("app.tar.gz"))
	if err == nil {
		t.Fatal("deployVPS without servers must fail")
	}

	if got := strings.Count(logBuf.String(), "WAF is in detection-only mode"); got != 1 {
		t.Errorf("note printed %d times:\n%s", got, logBuf.String())
	}

	// The failure already emitted the --json report.
	if !strings.Contains(jsonBuf.String(), `"waf_mode": "detect"`) {
		t.Errorf("--json report lacks waf_mode: %s", jsonBuf.String())
	}
}
