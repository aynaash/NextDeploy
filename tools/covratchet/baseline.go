package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
)

// baseline is the committed coverage record (.coverage-baseline.json): the
// highest coverage each package and the whole module have reached.
type baseline struct {
	Total    float64            `json:"total"`
	Packages map[string]float64 `json:"packages"`
}

const (
	// slackTotal and slackPkg absorb float noise and goroutine timing, so a
	// drop smaller than this does not fail the build. Because bump never
	// lowers a value, drift can never add up past one slack.
	slackTotal = 0.1
	slackPkg   = 0.5
	// staleTol is how far real coverage may run ahead of the baseline before
	// the check demands a bump. This is what makes the floor keep rising.
	staleTol = 1.0

	// baselinePerm is 0644: the baseline is a committed, world-readable repo
	// file.
	baselinePerm = 0o644
)

// report is the outcome of comparing current coverage to the baseline.
type report struct {
	regressions []string // coverage fell: add tests.
	stale       []string // baseline lags reality: run `mage coverBump`.
}

func (r report) ok() bool { return len(r.regressions) == 0 && len(r.stale) == 0 }

// compare checks current coverage against the baseline.
func compare(base, cur baseline) report {
	var rep report
	if cur.Total < base.Total-slackTotal {
		rep.regressions = append(rep.regressions,
			fmt.Sprintf("total: %.2f%% -> %.2f%%", base.Total, cur.Total))
	} else if cur.Total > base.Total+staleTol {
		rep.stale = append(rep.stale,
			fmt.Sprintf("total: baseline %.2f%%, now %.2f%%", base.Total, cur.Total))
	}

	for _, pkg := range sortedKeys(cur.Packages) {
		now := cur.Packages[pkg]

		floor, known := base.Packages[pkg]
		switch {
		case !known:
			rep.stale = append(rep.stale, fmt.Sprintf("%s: new package at %.2f%%, not in baseline", pkg, now))
		case now < floor-slackPkg:
			rep.regressions = append(rep.regressions, fmt.Sprintf("%s: %.2f%% -> %.2f%%", pkg, floor, now))
		case now > floor+staleTol:
			rep.stale = append(rep.stale, fmt.Sprintf("%s: baseline %.2f%%, now %.2f%%", pkg, floor, now))
		default:
			// Within slack and tolerance: nothing to report.
		}
	}

	for _, pkg := range sortedKeys(base.Packages) {
		if _, ok := cur.Packages[pkg]; !ok {
			rep.stale = append(rep.stale, pkg+": in baseline but gone (deleted or renamed)")
		}
	}

	return rep
}

// bump records current coverage wherever it beats the baseline. It never
// lowers a value: dropping a floor is a deliberate hand edit of the file.
// Packages that no longer exist are removed.
func bump(base, cur baseline) baseline {
	out := baseline{Total: max(base.Total, cur.Total), Packages: map[string]float64{}}
	for pkg, c := range cur.Packages {
		if b, ok := base.Packages[pkg]; ok && b > c {
			c = b
		}

		out.Packages[pkg] = c
	}

	return out
}

func loadBaseline(file string) (baseline, error) {
	base := baseline{Total: 0, Packages: map[string]float64{}}

	data, err := os.ReadFile(file) //nolint:gosec // G304: path is a CLI flag the developer passes on purpose.
	if os.IsNotExist(err) {
		return base, nil
	}

	if err != nil {
		return base, fmt.Errorf("read baseline: %w", err)
	}

	err = json.Unmarshal(data, &base)
	if err != nil {
		return base, fmt.Errorf("%s: %w", file, err)
	}

	if base.Packages == nil {
		base.Packages = map[string]float64{}
	}

	return base, nil
}

func saveBaseline(file string, b baseline) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return fmt.Errorf("encode baseline: %w", err)
	}

	err = os.WriteFile(file, append(data, '\n'), baselinePerm) //nolint:gosec // G306: committed, world-readable repo file.
	if err != nil {
		return fmt.Errorf("write baseline: %w", err)
	}

	return nil
}

func sortedKeys(m map[string]float64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}
