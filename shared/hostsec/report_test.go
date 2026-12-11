package hostsec

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func newFinding(sev Severity, check, title string) Finding {
	return Finding{Severity: sev, Check: check, Title: title, Detail: nil, Fix: ""}
}

func newReport(findings ...Finding) *Report {
	return &Report{
		GeneratedAt:      time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
		Hostname:         "",
		BaselineAt:       time.Time{},
		BaselineCreated:  false,
		BaselineAccepted: false,
		Verdict:          "",
		Counts:           nil,
		Findings:         findings,
		WAF:              nil,
	}
}

func TestSeverityRank(t *testing.T) {
	t.Parallel()

	tests := []struct {
		sev  Severity
		want int
	}{
		{Critical, 0},
		{High, 1},
		{Medium, 2},
		{Info, 3},
		{OK, 4},
		{Severity("bogus"), 0}, // unknown sorts with critical, as before.
	}
	for _, test := range tests {
		t.Run(string(test.sev), func(t *testing.T) {
			t.Parallel()

			if got := test.sev.rank(); got != test.want {
				t.Errorf("rank(%q) = %d, want %d", test.sev, got, test.want)
			}
		})
	}
}

func TestFinalizeVerdictAndExitCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		sevs     []Severity
		verdict  string
		exitCode int
	}{
		{"empty", nil, "no-signs-found", 0},
		{"ok and info", []Severity{OK, Info}, "no-signs-found", 0},
		{"medium", []Severity{OK, Medium}, "needs-attention", 0},
		{"high", []Severity{Medium, High}, "at-risk", 2},
		{"critical", []Severity{High, Critical, OK}, "possible-compromise", 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			rep := newReport()
			for _, sev := range test.sevs {
				rep.Findings = append(rep.Findings, newFinding(sev, "x", string(sev)))
			}

			rep.Finalize()

			if rep.Verdict != test.verdict || rep.ExitCode() != test.exitCode {
				t.Errorf("verdict=%s exit=%d, want %s %d", rep.Verdict, rep.ExitCode(), test.verdict, test.exitCode)
			}

			for i := 1; i < len(rep.Findings); i++ {
				if rep.Findings[i-1].Severity.rank() > rep.Findings[i].Severity.rank() {
					t.Errorf("findings not sorted: %+v", rep.Findings)
				}
			}
		})
	}
}

func TestFinalizeIsStable(t *testing.T) {
	t.Parallel()

	rep := newReport(newFinding(High, "a", "first"), newFinding(Critical, "b", "crit"), newFinding(High, "c", "second"))
	rep.Finalize()

	got := []string{rep.Findings[0].Title, rep.Findings[1].Title, rep.Findings[2].Title}
	if strings.Join(got, ",") != "crit,first,second" {
		t.Errorf("order = %v", got)
	}

	if rep.Counts[High] != 2 || rep.Counts[Critical] != 1 {
		t.Errorf("counts = %v", rep.Counts)
	}
}

func TestSeverityLabelAndVerdictSummary(t *testing.T) {
	t.Parallel()

	for _, sev := range []Severity{Critical, High, Medium, Info, OK} {
		if label := severityLabel(sev); len([]rune(label)) != 10 {
			t.Errorf("label %q for %s is not 10 columns wide", label, sev)
		}
	}

	if severityLabel("bogus") != "" {
		t.Error("unknown severity should have no label")
	}

	for _, verdict := range []string{"possible-compromise", "at-risk", "needs-attention", "no-signs-found"} {
		if verdictSummary(verdict) == "" {
			t.Errorf("no summary for %s", verdict)
		}
	}

	if verdictSummary("bogus") != "" {
		t.Error("unknown verdict should have no summary")
	}
}

func TestFormat(t *testing.T) {
	t.Parallel()

	many := make([]string, 15)
	for i := range many {
		many[i] = "line"
	}

	crit := newFinding(Critical, "processes", "miner")
	crit.Detail = many
	crit.Fix = "rebuild"

	rep := newReport(crit, newFinding(OK, "ssh", "SSH is keys-only"))
	rep.Hostname = "web-1"
	rep.Finalize()

	tests := []struct {
		name    string
		showOK  bool
		mutate  func(r *Report)
		want    []string
		notWant []string
	}{
		{
			name: "default hides passed checks",
			want: []string{
				"Security check — web-1 — ", "POSSIBLE COMPROMISE", "1 critical · 0 high · 0 medium",
				"✖ CRITICAL  [processes] miner", "… 3 more", "fix: rebuild",
				"1 checks passed (--verbose to list them).", "can't prove a host is clean.",
			},
			showOK:  false,
			mutate:  nil,
			notWant: []string{"SSH is keys-only"},
		},
		{
			name:    "verbose lists passed checks",
			showOK:  true,
			mutate:  nil,
			want:    []string{"✓ ok        [ssh] SSH is keys-only"},
			notWant: []string{"checks passed"},
		},
		{
			name:    "baseline created",
			showOK:  false,
			mutate:  func(r *Report) { r.BaselineCreated = true },
			want:    []string{"Baseline recorded now. Later checks report changes since this moment, so it assumes"},
			notWant: nil,
		},
		{
			name:    "baseline accepted",
			showOK:  false,
			mutate:  func(r *Report) { r.BaselineAccepted = true },
			want:    []string{"Baseline updated: the current users, keys, cron jobs, services and listeners are now"},
			notWant: nil,
		},
		{
			name:    "compared with baseline",
			showOK:  false,
			mutate:  func(r *Report) { r.BaselineAt = time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC) },
			want:    []string{"Changes are compared with the baseline from ", "accept them: nextdeploy security check --accept"},
			notWant: nil,
		},
		{
			name:    "unnamed host",
			showOK:  false,
			mutate:  func(r *Report) { r.Hostname = "" },
			want:    []string{"Security check — server — "},
			notWant: nil,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			local := *rep
			if test.mutate != nil {
				test.mutate(&local)
			}

			var buf strings.Builder
			Format(&buf, &local, FormatOptions{Verbose: test.showOK})

			out := buf.String()
			for _, want := range test.want {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in:\n%s", want, out)
				}
			}

			for _, notWant := range test.notWant {
				if strings.Contains(out, notWant) {
					t.Errorf("unexpected %q in:\n%s", notWant, out)
				}
			}

			if strings.Count(out, "               line\n") != maxDetailLines {
				t.Errorf("detail should be capped at %d lines:\n%s", maxDetailLines, out)
			}
		})
	}
}

var errWriteFailed = errors.New("write failed")

// failingWriter fails every write and counts the attempts.
type failingWriter struct{ calls int }

func (w *failingWriter) Write([]byte) (int, error) {
	w.calls++

	return 0, errWriteFailed
}

func TestFormatStopsAfterFirstWriteError(t *testing.T) {
	t.Parallel()

	writer := &failingWriter{calls: 0}
	rep := newReport(newFinding(High, "ssh", "x"))
	rep.Finalize()

	Format(writer, rep, FormatOptions{Verbose: true})

	if writer.calls != 1 {
		t.Errorf("Format kept writing after an error: %d writes", writer.calls)
	}
}

func TestReportWriterRemembersError(t *testing.T) {
	t.Parallel()

	writer := &failingWriter{calls: 0}
	out := &reportWriter{out: writer, err: nil}
	out.printf("a")
	out.printf("b")

	if !errors.Is(out.err, errWriteFailed) || writer.calls != 1 {
		t.Errorf("err=%v calls=%d", out.err, writer.calls)
	}
}

func TestLocalTimeKeepsInstant(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if got := localTime(at); !got.Equal(at) {
		t.Errorf("localTime changed the instant: %v vs %v", got, at)
	}
}
