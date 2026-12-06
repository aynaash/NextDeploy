package prepare

import (
	"fmt"
	"io"
	"strings"
)

// Step is one idempotent unit of provisioning.
//
// Done is the check-before-change Ansible gave us for free and we now write by
// hand: it must be cheap, side-effect free, and honest. A Done that returns
// true when the state is only partially there is worse than no Done at all —
// the runner will skip the repair.
type Step struct {
	Name string
	// Done reports the step's effect is already in place. nil means "always
	// apply" (only correct for steps that are inherently idempotent).
	Done func(Host) bool
	// Apply performs the change.
	Apply func(Host) error
	// Optional marks a step whose failure degrades the install but must not
	// abort it (e.g. fail2ban hardening on a host without fail2ban).
	Optional bool
}

// Status is the outcome of one step.
type Status string

const (
	StatusOK      Status = "ok"      // applied successfully.
	StatusSkipped Status = "skipped" // already satisfied.
	StatusWarned  Status = "warn"    // optional step failed.
	StatusFailed  Status = "failed"  // required step failed.
)

// Result records what happened to one step.
type Result struct {
	Name   string
	Status Status
	Err    error
}

// Report is the outcome of a whole run.
type Report struct {
	Results []Result
}

// Tally counts a run's results by status.
type Tally struct {
	OK      int
	Skipped int
	Warned  int
	Failed  int
}

// Failed reports whether any required step failed.
func (r *Report) Failed() bool {
	for _, res := range r.Results {
		if res.Status == StatusFailed {
			return true
		}
	}

	return false
}

// Counts summarizes the run for a one-line ending.
func (r *Report) Counts() Tally {
	var tally Tally

	for _, res := range r.Results {
		switch res.Status {
		case StatusOK:
			tally.OK++
		case StatusSkipped:
			tally.Skipped++
		case StatusWarned:
			tally.Warned++
		case StatusFailed:
			tally.Failed++
		default:
			// An unknown status is not counted, matching Summary, which does
			// not print it.
		}
	}

	return tally
}

// Summary renders the run as a human-readable block.
func (r *Report) Summary() string {
	var builder strings.Builder

	for _, res := range r.Results {
		builder.WriteString(summaryLine(res))
	}

	tally := r.Counts()
	fmt.Fprintf(&builder, "\n%d applied, %d already satisfied, %d warnings, %d failed\n",
		tally.OK, tally.Skipped, tally.Warned, tally.Failed)

	return builder.String()
}

// summaryLine renders one result for Summary, or "" for an unknown status.
func summaryLine(res Result) string {
	switch res.Status {
	case StatusSkipped:
		return fmt.Sprintf("  [skip] %s (already satisfied)\n", res.Name)
	case StatusOK:
		return fmt.Sprintf("  [ ok ] %s\n", res.Name)
	case StatusWarned:
		return fmt.Sprintf("  [warn] %s: %v\n", res.Name, res.Err)
	case StatusFailed:
		return fmt.Sprintf("  [FAIL] %s: %v\n", res.Name, res.Err)
	default:
		return ""
	}
}

// progress writes the live per-step lines. Output is best-effort: a broken
// stdout must not abort provisioning halfway through (a half-provisioned host
// is worse than a quiet one), so the first write error only stops further
// writes and the run carries on. The Report still records every outcome.
type progress struct {
	out io.Writer
	err error
}

func newProgress(out io.Writer) *progress {
	return &progress{out: out, err: nil}
}

func (p *progress) printf(format string, args ...any) {
	if p.err != nil {
		return
	}

	_, p.err = fmt.Fprintf(p.out, format, args...)
}

func (p *progress) print(text string) {
	if p.err != nil {
		return
	}

	_, p.err = io.WriteString(p.out, text)
}

// failureTag is the live-progress label for a failed step.
func failureTag(status Status) string {
	if status == StatusWarned {
		return "warn"
	}

	return "FAIL"
}

// RunSteps executes steps in order, skipping satisfied ones and stopping at the
// first required failure. Optional failures are recorded and the run continues.
//
// Stopping at the first required failure is deliberate: later steps assume
// earlier ones landed (the app user must exist before its directories are
// chowned), so pressing on would turn one clear error into a cascade of
// confusing ones.
func RunSteps(host Host, steps []Step, out io.Writer) *Report {
	report := &Report{Results: nil}
	live := newProgress(out)

	for _, step := range steps {
		res := runStep(host, step, live)
		report.Results = append(report.Results, res)

		if res.Status == StatusFailed {
			return report
		}
	}

	return report
}

// runStep runs one step and reports what happened to it.
func runStep(host Host, step Step, live *progress) Result {
	if step.Done != nil && step.Done(host) {
		live.printf("  [skip] %s\n", step.Name)

		return Result{Name: step.Name, Status: StatusSkipped, Err: nil}
	}

	live.printf("  [ .. ] %s\n", step.Name)

	err := step.Apply(host)
	if err != nil {
		status := StatusFailed
		if step.Optional {
			status = StatusWarned
		}

		live.printf("  [%s] %s: %v\n", failureTag(status), step.Name, err)

		return Result{Name: step.Name, Status: status, Err: err}
	}

	live.printf("  [ ok ] %s\n", step.Name)

	return Result{Name: step.Name, Status: StatusOK, Err: nil}
}
