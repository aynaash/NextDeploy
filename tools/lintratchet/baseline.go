package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
)

var errBadBaseline = errors.New("bad lint baseline")

// baselinePerm is world-readable: the baseline is a committed repo file.
const baselinePerm = 0o644

// baseline is the committed lint record (.lint-baseline.json): the fewest
// findings each (package, linter) pair has had. Total is the sum, kept so a
// reviewer sees the size of the backlog at a glance.
type baseline struct {
	Total    int    `json:"total"`
	Packages counts `json:"packages"`
}

// report is the outcome of comparing a lint run to the baseline.
type report struct {
	regressions []string // more findings than the baseline: fix them.
	stale       []string // fewer findings: run `mage lintBump`.
}

func (r *report) ok() bool { return len(r.regressions) == 0 && len(r.stale) == 0 }

// compare checks current counts against the baseline. A package or linter
// missing on either side counts as 0.
func compare(base, cur counts) report {
	var res report

	for _, pkg := range unionKeys(base, cur) {
		for _, linter := range unionKeys(base[pkg], cur[pkg]) {
			was, now := base[pkg][linter], cur[pkg][linter]

			switch {
			case now > was:
				res.regressions = append(res.regressions, fmt.Sprintf("%s %s: %d -> %d", pkg, linter, was, now))
			case now < was:
				res.stale = append(res.stale, fmt.Sprintf("%s %s: %d -> %d", pkg, linter, was, now))
			default:
				// Unchanged.
			}
		}
	}

	return res
}

// bump lowers the baseline to the current counts and never raises it. A
// pair that reached zero is dropped, so the file only lists real debt.
func bump(base, cur counts) baseline {
	out := counts{}

	for pkg, linters := range base {
		for linter, was := range linters {
			now := min(was, cur[pkg][linter])
			if now == 0 {
				continue
			}

			if out[pkg] == nil {
				out[pkg] = map[string]int{}
			}

			out[pkg][linter] = now
		}
	}

	return baseline{Total: out.total(), Packages: out}
}

// record takes the current counts as the new baseline, up or down. It is
// only for a golangci-lint upgrade or a .golangci.yml change, where the set
// of findings changes for reasons no code change caused.
func record(cur counts) baseline {
	out := counts{}

	for pkg, linters := range cur {
		for linter, now := range linters {
			if now == 0 {
				continue
			}

			if out[pkg] == nil {
				out[pkg] = map[string]int{}
			}

			out[pkg][linter] = now
		}
	}

	return baseline{Total: out.total(), Packages: out}
}

func loadBaseline(file string) (baseline, error) {
	empty := baseline{Total: 0, Packages: counts{}}

	data, err := os.ReadFile(file) //nolint:gosec // G304: path is a CLI flag the developer passes on purpose.
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}

	if err != nil {
		return empty, fmt.Errorf("read baseline: %w", err)
	}

	var base baseline

	err = json.Unmarshal(data, &base)
	if err != nil {
		return empty, fmt.Errorf("%w: %s: %w", errBadBaseline, file, err)
	}

	if base.Packages == nil {
		base.Packages = counts{}
	}

	if base.Total != base.Packages.total() {
		return empty, fmt.Errorf("%w: %s says total %d but its counts add up to %d",
			errBadBaseline, file, base.Total, base.Packages.total())
	}

	return base, nil
}

// saveBaseline writes the baseline. encoding/json sorts map keys, so the
// file is stable and diffs show only what changed.
func saveBaseline(file string, base baseline) error {
	data, err := json.MarshalIndent(base, "", "  ")
	if err != nil {
		return fmt.Errorf("encode baseline: %w", err)
	}

	err = os.WriteFile(file, append(data, '\n'), baselinePerm) //nolint:gosec // G306: see baselinePerm.
	if err != nil {
		return fmt.Errorf("write baseline: %w", err)
	}

	return nil
}

// unionKeys returns the sorted keys present in either map.
func unionKeys[V any](left, right map[string]V) []string {
	keys := make([]string, 0, len(left)+len(right))

	for key := range left {
		keys = append(keys, key)
	}

	for key := range right {
		if _, seen := left[key]; !seen {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	return keys
}
