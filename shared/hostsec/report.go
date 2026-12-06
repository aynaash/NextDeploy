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
	"sort"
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
	OK       Severity = "ok"
)

var severityRank = map[Severity]int{Critical: 0, High: 1, Medium: 2, Info: 3, OK: 4}

// Finding is one result.
type Finding struct {
	Severity Severity `json:"severity"`
	Check    string   `json:"check"` // ssh, firewall, listeners, processes, accounts, ssh-keys, sudoers, cron, services, logins, updates, fail2ban, integrity.
	Title    string   `json:"title"`
	Detail   []string `json:"detail,omitempty"`
	Fix      string   `json:"fix,omitempty"`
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
}

// Finalize sorts findings and computes the verdict.
func (r *Report) Finalize() {
	sort.SliceStable(r.Findings, func(i, j int) bool {
		return severityRank[r.Findings[i].Severity] < severityRank[r.Findings[j].Severity]
	})

	r.Counts = map[Severity]int{}
	for _, f := range r.Findings {
		r.Counts[f.Severity]++
	}

	switch {
	case r.Counts[Critical] > 0:
		r.Verdict = "possible-compromise"
	case r.Counts[High] > 0:
		r.Verdict = "at-risk"
	case r.Counts[Medium] > 0:
		r.Verdict = "needs-attention"
	default:
		r.Verdict = "no-signs-found"
	}
}

// ExitCode is 0 clean/medium, 2 high, 3 critical — so cron/CI can alert.
func (r *Report) ExitCode() int {
	switch {
	case r.Counts[Critical] > 0:
		return 3
	case r.Counts[High] > 0:
		return 2
	}

	return 0
}

var icon = map[Severity]string{Critical: "✖ CRITICAL", High: "▲ HIGH    ", Medium: "● MEDIUM  ", Info: "· info    ", OK: "✓ ok      "}

var verdictText = map[string]string{
	"possible-compromise": "POSSIBLE COMPROMISE — investigate the critical findings now",
	"at-risk":             "No compromise detected, but there are open doors or unexplained changes",
	"needs-attention":     "No signs of compromise; some hardening is missing",
	"no-signs-found":      "No signs of compromise found",
}

// Format renders the report for a terminal.
func Format(w io.Writer, r *Report, showOK bool) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

	host := r.Hostname
	if host == "" {
		host = "server"
	}

	p("\nSecurity check — %s — %s\n", host, r.GeneratedAt.Local().Format("Jan 02 15:04"))
	p("%s\n", verdictText[r.Verdict])
	p("%d critical · %d high · %d medium\n\n", r.Counts[Critical], r.Counts[High], r.Counts[Medium])

	for _, f := range r.Findings {
		if f.Severity == OK && !showOK {
			continue
		}

		p("%s  [%s] %s\n", icon[f.Severity], f.Check, f.Title)

		for i, d := range f.Detail {
			if i >= 12 {
				p("               … %d more\n", len(f.Detail)-i)

				break
			}

			p("               %s\n", d)
		}

		if f.Fix != "" {
			p("               fix: %s\n", f.Fix)
		}
	}

	if !showOK && r.Counts[OK] > 0 {
		p("\n%d checks passed (--verbose to list them).\n", r.Counts[OK])
	}

	switch {
	case r.BaselineCreated:
		p("\nBaseline recorded now. Later checks report changes since this moment, so it assumes the server is clean today.\n")
	case r.BaselineAccepted:
		p("\nBaseline updated: the current users, keys, cron jobs, services and listeners are now the expected state.\n")
	case !r.BaselineAt.IsZero():
		p("\nChanges are compared with the baseline from %s. If they're yours, accept them: nextdeploy security check --accept\n",
			r.BaselineAt.Local().Format("Jan 02 2006 15:04"))
	}

	p("A check that runs on the server can be fooled by an attacker who already has root: this finds the common signs, it can't prove a host is clean.\n")
}
