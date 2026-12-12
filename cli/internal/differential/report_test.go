//go:build differential

package differential

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

type scenarioResult struct {
	Name       string       `json:"name"`
	Reference  *observation `json:"reference"`
	Cloudflare *observation `json:"cloudflare"`
}

// report is a run's result: report.json for tools, report.txt for people,
// and bodies/ with both sides' bodies for every unexplained body difference.
type report struct {
	Scenarios   []scenarioResult `json:"scenarios"`
	Intended    []difference     `json:"intended"`
	KnownBugs   []difference     `json:"knownBugs"`
	Unexplained []difference     `json:"unexplained"`
	Errors      []string         `json:"errors"`
	StaleAllow  []string         `json:"staleAllow"`

	bodies map[string]string
}

func newReport() *report {
	return &report{
		Scenarios: nil, Intended: nil, KnownBugs: nil, Unexplained: nil, Errors: nil, StaleAllow: nil,
		bodies: map[string]string{},
	}
}

// add records one scenario and sorts its differences by what explains them.
func (r *report) add(name string, ref, target *observation, allow *allowList) {
	r.Scenarios = append(r.Scenarios, scenarioResult{Name: name, Reference: ref, Cloudflare: target})

	for _, obs := range []*observation{ref, target} {
		if obs.Err != "" {
			r.Errors = append(r.Errors, fmt.Sprintf("[%s] %s: %s", name, obs.side.name, obs.Err))
		}
	}

	diffs := compare(name, ref, target)
	for i := range diffs {
		diff := &diffs[i]

		entry := allow.explain(diff)
		if entry == nil {
			r.Unexplained = append(r.Unexplained, *diff)
			r.keepBodies(name, diff, ref, target)

			continue
		}

		diff.Kind, diff.Finding, diff.Reason = entry.Kind, entry.Finding, entry.Reason
		if entry.Kind == kindBug {
			r.KnownBugs = append(r.KnownBugs, *diff)
		} else {
			r.Intended = append(r.Intended, *diff)
		}
	}
}

func (r *report) keepBodies(name string, diff *difference, ref, cf *observation) {
	if diff.Field != bodyField {
		return
	}

	for _, obs := range []*observation{ref, cf} {
		for _, prb := range obs.Probes {
			if prb.Label == diff.Probe {
				r.bodies[filepath.Join(safeName(name), safeName(prb.Label)+"."+obs.side.name+".txt")] = prb.Body
			}
		}
	}
}

func safeName(name string) string {
	return strings.Trim(unsafeChars.ReplaceAllString(name, "_"), "_")
}

// write saves report.json, report.txt and bodies/ under outDir.
func (r *report) write(outDir string) error {
	err := writeJSON(filepath.Join(outDir, "report.json"), r)
	if err != nil {
		return err
	}

	bodies := filepath.Join(outDir, "bodies")

	err = os.RemoveAll(bodies)
	if err != nil {
		return fmt.Errorf("clear %s: %w", bodies, err)
	}

	for rel, body := range r.bodies {
		path := filepath.Join(bodies, rel)

		err = os.MkdirAll(filepath.Dir(path), dirPerm)
		if err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
		}

		err = os.WriteFile(path, []byte(body), filePerm)
		if err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}

	err = os.WriteFile(filepath.Join(outDir, "report.txt"), []byte(r.text()), filePerm)
	if err != nil {
		return fmt.Errorf("write report.txt: %w", err)
	}

	return nil
}

func (r *report) text() string {
	var text strings.Builder

	probes := 0
	for _, result := range r.Scenarios {
		probes += len(result.Reference.Probes)
	}

	text.WriteString("NextDeploy differential test: next start (reference) vs NextDeploy's Cloudflare Worker\n")
	fmt.Fprintf(&text, "%d scenarios, %d reference probes: %d unexplained, %d known bugs, %d intended, %d errors\n\n",
		len(r.Scenarios), probes, len(r.Unexplained), len(r.KnownBugs), len(r.Intended), len(r.Errors))

	section := func(title string, items []string) {
		if len(items) == 0 {
			return
		}

		fmt.Fprintf(&text, "== %s (%d)\n", title, len(items))

		for _, item := range items {
			text.WriteString("- " + item + "\n")
		}

		text.WriteString("\n")
	}

	section("UNEXPLAINED", describe(r.Unexplained))
	section("ERRORS", r.Errors)
	section("KNOWN BUGS (md/atlas/differential-findings.json)", explained(r.KnownBugs))
	section("INTENDED", explained(r.Intended))
	section("ALLOW-LIST ENTRIES THAT MATCHED NOTHING", r.StaleAllow)

	return text.String()
}

func describe(diffs []difference) []string {
	out := make([]string, 0, len(diffs))
	for i := range diffs {
		out = append(out, diffs[i].String())
	}

	return out
}

func explained(diffs []difference) []string {
	out := make([]string, 0, len(diffs))
	for i := range diffs {
		out = append(out, diffs[i].String()+"\n    because: "+diffs[i].Reason)
	}

	return out
}
