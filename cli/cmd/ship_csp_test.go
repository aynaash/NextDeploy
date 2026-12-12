package cmd

import (
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// TestShipNoteCSPMode: ship records app.csp.mode in the report and prints the
// report-only note once, only when the mode is not set in nextdeploy.yml.
func TestShipNoteCSPMode(t *testing.T) {
	t.Parallel()

	for _, tcase := range []struct {
		csp      *config.CSPConfig
		wantMode string
		wantNote bool
	}{
		{csp: nil, wantMode: config.CSPModeReportOnly, wantNote: true},
		{csp: &config.CSPConfig{Mode: "", Allow: nil}, wantMode: config.CSPModeReportOnly, wantNote: true},
		{csp: &config.CSPConfig{Mode: config.CSPModeReportOnly, Allow: nil}, wantMode: config.CSPModeReportOnly, wantNote: false},
		{csp: &config.CSPConfig{Mode: config.CSPModeEnforce, Allow: nil}, wantMode: config.CSPModeEnforce, wantNote: false},
	} {
		run, logBuf, _ := shipTestRunWith(shipTestNoFlags())
		cfg := shipTestVPSConfig("shop.example")
		cfg.App.CSP = tcase.csp

		run.noteCSPMode(cfg)

		if run.rep.CSPMode != tcase.wantMode {
			t.Errorf("csp %+v: report mode = %q, want %q", tcase.csp, run.rep.CSPMode, tcase.wantMode)
		}

		want := 0
		if tcase.wantNote {
			want = 1
		}

		if got := strings.Count(logBuf.String(), cspReportOnlyNote); got != want {
			t.Errorf("csp %+v: note printed %d times, want %d:\n%s", tcase.csp, got, want, logBuf.String())
		}
	}
}
