//go:build differential

package differential

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	maxShown = 600
	maxLine  = 400

	// Each scenario sends its own client IP, from TEST-NET-2, so the
	// guard's per-IP rate limit never couples two scenarios.
	ipBlockSize  = 250
	ipThirdOctet = 100

	bodyField = "body"
)

// difference is one field that differs between the two sides.
type difference struct {
	Scenario   string `json:"scenario"`
	Probe      string `json:"probe"`
	Field      string `json:"field"`
	Reference  string `json:"reference"`
	Cloudflare string `json:"cloudflare"`
	Kind       string `json:"kind,omitempty"`
	Finding    string `json:"finding,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

func (d *difference) String() string {
	text := fmt.Sprintf("[%s] %s %s: reference=%q cloudflare=%q",
		d.Scenario, d.Probe, d.Field, clip(d.Reference, maxShown), clip(d.Cloudflare, maxShown))
	if d.Finding != "" {
		text += " (finding " + d.Finding + ")"
	}

	return text
}

func clip(text string, limit int) string {
	if len(text) > limit {
		return text[:limit] + "…"
	}

	return text
}

// runScenarios runs every scenario on both sides at once and compares them.
func runScenarios(t *testing.T, env *harnessEnv, ref, target *sideCtx, allow *allowList) *report {
	t.Helper()

	rep := newReport()

	var only *regexp.Regexp
	if env.only != "" {
		only = regexp.MustCompile(env.only)
	}

	for i, scn := range scenarios(env) {
		if only != nil && !only.MatchString(scn.name) {
			continue
		}

		clientIP := fmt.Sprintf("198.51.%d.%d", ipThirdOctet+i/ipBlockSize, 1+i%ipBlockSize)
		refObs := newObservation(ref, clientIP)
		cfObs := newObservation(target, clientIP)

		var group sync.WaitGroup

		for _, obs := range []*observation{refObs, cfObs} {
			group.Go(func() { runOne(&scn, obs) })
		}

		group.Wait()

		t.Logf("%-50s reference %d probes, cloudflare %d probes", scn.name, len(refObs.Probes), len(cfObs.Probes))
		rep.add(scn.name, refObs, cfObs, allow)
	}

	for _, entry := range allow.Entries {
		if !entry.used {
			rep.StaleAllow = append(rep.StaleAllow, fmt.Sprintf("%s / %s / %s: %s", entry.Scenario, entry.Probe, entry.Field, entry.Reason))
		}
	}

	return rep
}

func runOne(scn *scenario, obs *observation) {
	defer func() {
		if recovered := recover(); recovered != nil {
			obs.Err = fmt.Sprintf("scenario panicked: %v", recovered)
		}
	}()

	err := scn.run(obs)
	if err != nil {
		obs.Err = err.Error()
	}
}

// compare lists every field that differs, probe by probe (matched by label).
func compare(name string, ref, target *observation) []difference {
	var out []difference

	add := func(label, field, refValue, cfValue string) {
		if refValue != cfValue {
			out = append(out, difference{
				Scenario: name, Probe: label, Field: field, Reference: refValue, Cloudflare: cfValue,
				Kind: "", Finding: "", Reason: "",
			})
		}
	}

	refProbes, cfProbes := byLabel(ref), byLabel(target)

	for _, label := range unionKeys(refProbes, cfProbes) {
		refPrb, cfPrb := refProbes[label], cfProbes[label]
		if refPrb == nil || cfPrb == nil {
			add(label, "probe", strconv.FormatBool(refPrb != nil), strconv.FormatBool(cfPrb != nil))

			continue
		}

		add(label, "status", strconv.Itoa(refPrb.Status), strconv.Itoa(cfPrb.Status))

		for _, header := range unionKeys(refPrb.Headers, cfPrb.Headers) {
			add(label, "header:"+header, refPrb.Headers[header], cfPrb.Headers[header])
		}

		for _, fact := range unionKeys(refPrb.Facts, cfPrb.Facts) {
			add(label, "fact:"+fact, refPrb.Facts[fact], cfPrb.Facts[fact])
		}

		if refPrb.BodyHash != cfPrb.BodyHash {
			onlyRef, onlyCF := lineDifference(refPrb.Body, cfPrb.Body)
			add(label, bodyField, onlyRef, onlyCF)
		}
	}

	for _, fact := range unionKeys(ref.Facts, target.Facts) {
		add("-", "fact:"+fact, ref.Facts[fact], target.Facts[fact])
	}

	return out
}

func byLabel(obs *observation) map[string]*probe {
	out := make(map[string]*probe, len(obs.Probes))
	for _, prb := range obs.Probes {
		out[prb.Label] = prb
	}

	return out
}

func unionKeys[V any](left, right map[string]V) []string {
	keys := slices.Collect(maps.Keys(left))

	for key := range right {
		if _, ok := left[key]; !ok {
			keys = append(keys, key)
		}
	}

	slices.Sort(keys)

	return keys
}

// lineDifference returns the lines (Flight rows, for pages) only one side
// has, each side's joined by newlines: what an allow-list entry matches.
func lineDifference(refBody, cfBody string) (onlyRef, onlyCF string) {
	refLines, cfLines := countLines(refBody), countLines(cfBody)

	return linesNotIn(refBody, refLines, cfLines), linesNotIn(cfBody, cfLines, refLines)
}

func countLines(body string) map[string]int {
	counts := map[string]int{}
	for line := range strings.SplitSeq(body, "\n") {
		counts[line]++
	}

	return counts
}

// linesNotIn returns body's lines that other has fewer copies of.
func linesNotIn(body string, own, other map[string]int) string {
	remaining := maps.Clone(own)

	var out []string

	for line := range strings.SplitSeq(body, "\n") {
		if other[line] < remaining[line] {
			out = append(out, clip(line, maxLine))
			remaining[line]--
		}
	}

	return strings.Join(out, "\n")
}
