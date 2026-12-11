// Package hostsec looks for signs that a NextDeploy VPS has been compromised:
// things an intruder leaves behind (new SSH keys, accounts, cron jobs,
// services, listeners, processes running from /tmp, modified app files) and
// gaps that make a break-in likely (password SSH, no firewall, no updates).
//
// It is honest about its limits: a check that runs on the machine can be lied
// to by an attacker who already has root. A clean report means "none of the
// common signs", not proof of a clean host.
package hostsec

import (
	"fmt"
	"io"
	"slices"
	"time"
)

// Severity orders findings. Critical = likely compromise; High = a door is
// open or something changed that an attacker would change; Medium = weaker
// posture; Info = context; OK = a passed check.
type Severity string

// Severity levels, most to least serious.
const (
	Critical Severity = "critical"
	High     Severity = "high"
	Medium   Severity = "medium"
	Info     Severity = "info"
	//nolint:varnamelen // exported API: the five levels mirror their JSON values; "OK" is the natural name.
	OK Severity = "ok"
)

// Verdicts, part of the JSON contract (Report.Verdict).
const (
	verdictPossibleCompromise = "possible-compromise"
	verdictAtRisk             = "at-risk"
	verdictNeedsAttention     = "needs-attention"
	verdictNoSignsFound       = "no-signs-found"
)

// Exit codes returned by Report.ExitCode.
const (
	exitClean    = 0
	exitHigh     = 2
	exitCritical = 3
)

// maxDetailLines caps the detail lines Format prints per finding.
const maxDetailLines = 12

// rank orders severities from most (0) to least serious. An unknown severity
// ranks with Critical, as the original map lookup's zero value did.
func (s Severity) rank() int {
	return max(slices.Index([]Severity{Critical, High, Medium, Info, OK}, s), 0)
}

// Finding is one result.
type Finding struct {
	Severity Severity `json:"severity"`
	// Check is one of: ssh, firewall, listeners, processes, accounts, ssh-keys,
	// sudoers, cron, services, logins, updates, fail2ban, waf, integrity.
	Check  string   `json:"check"`
	Title  string   `json:"title"`
	Detail []string `json:"detail,omitempty"`
	Fix    string   `json:"fix,omitempty"`
}

// Report is the JSON contract of `nextdeployd security-check --json` and
// `nextdeploy security check --json`. Add fields; don't rename them.
type Report struct {
	GeneratedAt      time.Time        `json:"generated_at"`
	Hostname         string           `json:"hostname,omitempty"`
	BaselineAt       time.Time        `json:"baseline_at,omitzero"`
	BaselineCreated  bool             `json:"baseline_created,omitempty"`
	BaselineAccepted bool             `json:"baseline_accepted,omitempty"`
	Verdict          string           `json:"verdict"`
	Counts           map[Severity]int `json:"counts"`
	Findings         []Finding        `json:"findings"`
	// WAF is the Coraza WAF mode of each app on the host (app.waf.mode as
	// Caddy runs it). Absent from daemons older than app.waf.
	WAF []AppWAF `json:"waf,omitempty"`
}

// Finalize sorts findings and computes the verdict.
func (r *Report) Finalize() {
	slices.SortStableFunc(r.Findings, func(a, b Finding) int {
		return a.Severity.rank() - b.Severity.rank()
	})

	r.Counts = make(map[Severity]int)
	for i := range r.Findings {
		r.Counts[r.Findings[i].Severity]++
	}

	switch {
	case r.Counts[Critical] > 0:
		r.Verdict = verdictPossibleCompromise
	case r.Counts[High] > 0:
		r.Verdict = verdictAtRisk
	case r.Counts[Medium] > 0:
		r.Verdict = verdictNeedsAttention
	default:
		r.Verdict = verdictNoSignsFound
	}
}

// ExitCode is 0 clean/medium, 2 high, 3 critical — so cron/CI can alert.
func (r *Report) ExitCode() int {
	switch {
	case r.Counts[Critical] > 0:
		return exitCritical
	case r.Counts[High] > 0:
		return exitHigh
	default:
		return exitClean
	}
}

// severityLabel is the fixed-width label Format prints before a finding.
func severityLabel(s Severity) string {
	switch s {
	case Critical:
		return "✖ CRITICAL"
	case High:
		return "▲ HIGH    "
	case Medium:
		return "● MEDIUM  "
	case Info:
		return "· info    "
	case OK:
		return "✓ ok      "
	default:
		return ""
	}
}

// verdictSummary is the one-line explanation of a verdict.
func verdictSummary(verdict string) string {
	switch verdict {
	case verdictPossibleCompromise:
		return "POSSIBLE COMPROMISE — investigate the critical findings now"
	case verdictAtRisk:
		return "No compromise detected, but there are open doors or unexplained changes"
	case verdictNeedsAttention:
		return "No signs of compromise; some hardening is missing"
	case verdictNoSignsFound:
		return "No signs of compromise found"
	default:
		return ""
	}
}

// reportWriter remembers the first write error and skips every later write,
// so Format doesn't need an error check after each line.
type reportWriter struct {
	out io.Writer
	err error
}

func (rw *reportWriter) printf(format string, args ...any) {
	if rw.err != nil {
		return
	}

	_, rw.err = fmt.Fprintf(rw.out, format, args...)
}

// localTime renders timestamps in the operator's zone for the terminal view.
func localTime(t time.Time) time.Time {
	return t.In(time.Local) //nolint:gosmopolitan // terminal output is meant for the operator's local clock.
}

func (rw *reportWriter) header(rep *Report) {
	host := rep.Hostname
	if host == "" {
		host = "server"
	}

	rw.printf("\nSecurity check — %s — %s\n", host, localTime(rep.GeneratedAt).Format("Jan 02 15:04"))
	rw.printf("%s\n", verdictSummary(rep.Verdict))
	rw.printf("%d critical · %d high · %d medium\n\n", rep.Counts[Critical], rep.Counts[High], rep.Counts[Medium])
}

func (rw *reportWriter) finding(item *Finding) {
	rw.printf("%s  [%s] %s\n", severityLabel(item.Severity), item.Check, item.Title)

	for i, line := range item.Detail {
		if i >= maxDetailLines {
			rw.printf("               … %d more\n", len(item.Detail)-i)

			break
		}

		rw.printf("               %s\n", line)
	}

	if item.Fix != "" {
		rw.printf("               fix: %s\n", item.Fix)
	}
}

func (rw *reportWriter) baselineNote(rep *Report) {
	switch {
	case rep.BaselineCreated:
		rw.printf("\nBaseline recorded now. Later checks report changes since this moment, " +
			"so it assumes the server is clean today.\n")
	case rep.BaselineAccepted:
		rw.printf("\nBaseline updated: the current users, keys, cron jobs, services and listeners " +
			"are now the expected state.\n")
	case !rep.BaselineAt.IsZero():
		rw.printf("\nChanges are compared with the baseline from %s. "+
			"If they're yours, accept them: nextdeploy security check --accept\n",
			localTime(rep.BaselineAt).Format("Jan 02 2006 15:04"))
	default:
	}
}

// FormatOptions controls what Format prints.
type FormatOptions struct {
	// Verbose lists the checks that passed instead of only counting them
	// (the CLI's and daemon's --verbose).
	Verbose bool
}

// Format renders the report for a terminal. A write error stops the output;
// there is nothing more useful to do with a broken terminal.
func Format(w io.Writer, rep *Report, opts FormatOptions) {
	out := &reportWriter{out: w, err: nil}
	out.header(rep)

	for i := range rep.Findings {
		if rep.Findings[i].Severity == OK && !opts.Verbose {
			continue
		}

		out.finding(&rep.Findings[i])
	}

	if !opts.Verbose && rep.Counts[OK] > 0 {
		out.printf("\n%d checks passed (--verbose to list them).\n", rep.Counts[OK])
	}

	out.baselineNote(rep)
	out.printf("A check that runs on the server can be fooled by an attacker who already has root: " +
		"this finds the common signs, it can't prove a host is clean.\n")
}
