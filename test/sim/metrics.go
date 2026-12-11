//go:build sim

package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxNotes      = 50
	percent50     = 50
	percent95     = 95
	percent99     = 99
	percentFull   = 100
	msPerSecond   = 1000.0
	timestampForm = "20060102-150405"
	verdictPass   = "PASS"
	verdictFail   = "FAIL"
)

// Recorder collects what visitors saw during a scenario.
type Recorder struct {
	mu           sync.Mutex
	observations []Observation
	notes        []string
}

// NewRecorder returns an empty recorder.
func NewRecorder() *Recorder {
	return &Recorder{mu: sync.Mutex{}, observations: nil, notes: nil}
}

// Record adds one observation.
func (r *Recorder) Record(obs *Observation) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.observations = append(r.observations, *obs)
}

// Notef records a free-form line (capped) for the report.
func (r *Recorder) Notef(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.notes) < maxNotes {
		r.notes = append(r.notes, fmt.Sprintf(format, args...))
	}
}

// Observations returns a copy of everything recorded between from and until
// (a zero time leaves that end open).
func (r *Recorder) Observations(from, until time.Time) []Observation {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]Observation, 0, len(r.observations))

	for i := range r.observations {
		obs := &r.observations[i]
		if (!from.IsZero() && obs.At.Before(from)) || (!until.IsZero() && obs.At.After(until)) {
			continue
		}

		out = append(out, *obs)
	}

	return out
}

// Stats summarizes everything the recorder holds.
func (r *Recorder) Stats() VisitorStats {
	return summarize(r.Observations(time.Time{}, time.Time{}), r.notesCopy())
}

func (r *Recorder) notesCopy() []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Clone(r.notes)
}

// VisitorStats summarizes observations.
type VisitorStats struct {
	Requests  int                      `json:"requests"`
	Classes   map[Class]int            `json:"classes"`
	ByKind    map[string]map[Class]int `json:"by_kind"`
	LatencyMS map[string]float64       `json:"latency_ms"`
	Releases  map[string]ReleaseSeen   `json:"releases"`
	ByOrigin  map[string]int           `json:"by_origin,omitempty"`
	// MixedVersionMS is how long two releases were both being served: from
	// the first answer by any release but the oldest to the last answer by
	// the oldest. 0 when they never overlapped.
	MixedVersionMS float64  `json:"mixed_version_window_ms"`
	Failures       []string `json:"sample_failures,omitempty"`
}

// ReleaseSeen is when a release answered.
type ReleaseSeen struct {
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
	Count int       `json:"count"`
}

func summarize(observations []Observation, notes []string) VisitorStats {
	stats := VisitorStats{
		Requests:       len(observations),
		Classes:        make(map[Class]int),
		ByKind:         make(map[string]map[Class]int),
		LatencyMS:      nil,
		Releases:       make(map[string]ReleaseSeen),
		ByOrigin:       make(map[string]int),
		MixedVersionMS: 0,
		Failures:       notes,
	}

	latencies := make([]time.Duration, 0, len(observations))

	for i := range observations {
		obs := &observations[i]
		latencies = append(latencies, obs.Latency)
		stats.add(obs)
	}

	stats.LatencyMS = latencySummary(latencies)
	stats.MixedVersionMS = mixedWindow(stats.Releases)

	return stats
}

// add counts one observation.
func (s *VisitorStats) add(obs *Observation) {
	s.Classes[obs.Class]++

	if s.ByKind[obs.Kind] == nil {
		s.ByKind[obs.Kind] = make(map[Class]int)
	}

	s.ByKind[obs.Kind][obs.Class]++

	if obs.Origin != "" {
		s.ByOrigin[obs.Origin]++
	}

	if obs.Class != ClassOK && len(s.Failures) < maxNotes {
		s.Failures = append(s.Failures, fmt.Sprintf("%s %s %s -> %d %s",
			obs.At.Format(time.TimeOnly), obs.Kind, obs.Path, obs.Status, obs.Class))
	}

	if obs.Release == "" {
		return
	}

	seen, ok := s.Releases[obs.Release]
	if !ok || obs.At.Before(seen.First) {
		seen.First = obs.At
	}

	if obs.At.After(seen.Last) {
		seen.Last = obs.At
	}

	seen.Count++
	s.Releases[obs.Release] = seen
}

func latencySummary(latencies []time.Duration) map[string]float64 {
	summary := make(map[string]float64)
	if len(latencies) == 0 {
		return summary
	}

	slices.Sort(latencies)

	percentile := func(pct int) float64 {
		idx := min(len(latencies)*pct/percentFull, len(latencies)-1)

		return float64(latencies[idx].Microseconds()) / msPerSecond
	}

	summary["p50"] = percentile(percent50)
	summary["p95"] = percentile(percent95)
	summary["p99"] = percentile(percent99)
	summary["max"] = float64(latencies[len(latencies)-1].Microseconds()) / msPerSecond

	return summary
}

// mixedWindow is the overlap between the oldest release's last answer and
// the first answer from any newer release.
func mixedWindow(releases map[string]ReleaseSeen) float64 {
	if len(releases) <= 1 {
		return 0
	}

	ids := make([]string, 0, len(releases))
	for id := range releases {
		ids = append(ids, id)
	}

	slices.SortFunc(ids, func(a, b string) int { return releases[a].First.Compare(releases[b].First) })

	oldest := releases[ids[0]]

	firstNewer := slices.MinFunc(ids[1:], func(a, b string) int {
		return cmp.Compare(releases[a].First.UnixNano(), releases[b].First.UnixNano())
	})

	overlap := oldest.Last.Sub(releases[firstNewer].First)
	if overlap < 0 {
		return 0
	}

	return float64(overlap.Microseconds()) / msPerSecond
}

// Report is one scenario run's metrics file.
type Report struct {
	Scenario string         `json:"scenario"`
	Title    string         `json:"title"`
	Started  time.Time      `json:"started"`
	Finished time.Time      `json:"finished"`
	Seconds  float64        `json:"duration_s"`
	Passed   bool           `json:"passed"`
	Visitors *VisitorStats  `json:"visitors,omitempty"`
	Metrics  map[string]any `json:"metrics"`
	Checks   []Check        `json:"checks"`
	Notes    []string       `json:"notes,omitempty"`
}

// Check is one pass rule and its outcome.
type Check struct {
	Rule   string `json:"rule"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// write saves the report to dir/<scenario>-<timestamp>.json.
func (r *Report) write(dir string) (string, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal report: %w", err)
	}

	path := filepath.Join(dir, r.Scenario+"-"+r.Started.Format(timestampForm)+".json")

	return path, writeFile(path, append(data, '\n'), publicFilePerm)
}

// summary is the one-screen view of the report.
func (r *Report) summary() string {
	var builder strings.Builder

	verdict := verdictPass
	if !r.Passed {
		verdict = verdictFail
	}

	fmt.Fprintf(&builder, "%s %s — %s (%.0fs)\n", verdict, r.Scenario, r.Title, r.Seconds)

	for _, check := range r.Checks {
		mark := "ok  "
		if !check.Passed {
			mark = verdictFail
		}

		fmt.Fprintf(&builder, "  [%s] %s: %s\n", mark, check.Rule, check.Detail)
	}

	keys := make([]string, 0, len(r.Metrics))
	for key := range r.Metrics {
		keys = append(keys, key)
	}

	slices.Sort(keys)

	for _, key := range keys {
		fmt.Fprintf(&builder, "  %s = %v\n", key, r.Metrics[key])
	}

	if r.Visitors != nil {
		fmt.Fprintf(&builder, "  visitors: %d requests, %s, p50 %.1fms p95 %.1fms p99 %.1fms, mixed window %.0fms\n",
			r.Visitors.Requests, formatClasses(r.Visitors.Classes), r.Visitors.LatencyMS["p50"],
			r.Visitors.LatencyMS["p95"], r.Visitors.LatencyMS["p99"], r.Visitors.MixedVersionMS)
	}

	return builder.String()
}
