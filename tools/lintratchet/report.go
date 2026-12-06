package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

var (
	errBadRun    = errors.New("lint run is not trustworthy")
	errBadReport = errors.New("bad golangci-lint JSON")
)

// minPlausible is the share of the baseline total a run must reach. A real
// burn-down never drops by half in one change; a run that does was cut short.
const minPlausible = 0.5

// lintReport is the part of golangci-lint's JSON output (--output.json.path)
// the ratchet reads.
type lintReport struct {
	Issues []lintIssue `json:"Issues"`
	Report lintSummary `json:"Report"`
}

// lintSummary is the run's Report section: set when the run itself failed.
type lintSummary struct {
	Error    string        `json:"Error"`
	Warnings []lintWarning `json:"Warnings"`
}

type lintWarning struct {
	Tag  string `json:"Tag"`
	Text string `json:"Text"`
}

type lintIssue struct {
	FromLinter string  `json:"FromLinter"`
	Pos        lintPos `json:"Pos"`
}

type lintPos struct {
	Filename string `json:"Filename"`
}

// counts is findings per package directory, then per linter.
type counts map[string]map[string]int

// parseReport reads golangci-lint JSON and counts findings per (package dir,
// linter). It refuses a run that did not finish: an error or warning in the
// Report section, or any typecheck finding. One type error anywhere makes
// golangci-lint skip every other linter and exit 0 with a single finding, so
// a count from such a run would look like the whole backlog was fixed.
func parseReport(data []byte, root string) (counts, error) {
	var rep lintReport

	err := json.Unmarshal(data, &rep)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errBadReport, err)
	}

	if rep.Report.Error != "" {
		return nil, fmt.Errorf("%w: golangci-lint reported: %s", errBadRun, rep.Report.Error)
	}

	if len(rep.Report.Warnings) > 0 {
		warn := rep.Report.Warnings[0]

		return nil, fmt.Errorf("%w: golangci-lint warned (%s): %s", errBadRun, warn.Tag, warn.Text)
	}

	out := counts{}

	for _, issue := range rep.Issues {
		if issue.FromLinter == "typecheck" {
			return nil, fmt.Errorf("%w: %s does not compile, so most linters did not run",
				errBadRun, issue.Pos.Filename)
		}

		dir := packageDir(issue.Pos.Filename, root)
		if out[dir] == nil {
			out[dir] = map[string]int{}
		}

		out[dir][issue.FromLinter]++
	}

	return out, nil
}

// packageDir maps a reported file to its repo-relative directory, with
// forward slashes. Files at the repo root map to ".".
func packageDir(file, root string) string {
	if filepath.IsAbs(file) && root != "" {
		rel, err := filepath.Rel(root, file)
		if err == nil {
			file = rel
		}
	}

	return path.Dir(strings.TrimPrefix(filepath.ToSlash(file), "./"))
}

// total sums every count.
func (c counts) total() int {
	sum := 0

	for _, linters := range c {
		for _, n := range linters {
			sum += n
		}
	}

	return sum
}

// plausible rejects a run whose total is implausibly low next to the
// baseline: the signature of a run that stopped early.
func plausible(cur counts, baseTotal int) error {
	if baseTotal == 0 {
		return nil
	}

	if float64(cur.total()) < float64(baseTotal)*minPlausible {
		return fmt.Errorf("%w: %d findings against a baseline of %d; rerun before trusting it",
			errBadRun, cur.total(), baseTotal)
	}

	return nil
}
