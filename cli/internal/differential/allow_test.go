//go:build differential

package differential

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const (
	kindIntended = "intended"
	kindBug      = "bug"
)

var (
	errAllowNoReason  = errors.New("allow-list entry has no reason")
	errAllowBadKind   = errors.New(`allow-list entry kind must be "intended" or "bug"`)
	errAllowNoFinding = errors.New("a bug entry names its finding in md/atlas/differential-findings.json")
)

// allowEntry explains one difference. Scenario, Probe and Field are globs
// (* matches anything); Reference and Cloudflare, when set, are regexps the
// two values must match, so an entry only covers the exact difference it
// explains.
//
// Kind "intended" is a difference by design. Kind "bug" is a known
// NextDeploy bug, written up under Finding in
// md/atlas/differential-findings.json: it fails the run unless
// DIFF_ALLOW_KNOWN_BUGS=1, so it cannot be forgotten.
type allowEntry struct {
	Kind       string `json:"kind"`
	Finding    string `json:"finding,omitempty"`
	Scenario   string `json:"scenario"`
	Probe      string `json:"probe"`
	Field      string `json:"field"`
	Reference  string `json:"reference,omitempty"`
	Cloudflare string `json:"cloudflare,omitempty"`
	Reason     string `json:"reason"`

	used     bool
	matchers []*regexp.Regexp
}

type allowList struct {
	Entries []*allowEntry `json:"entries"`
}

func loadAllowList(path string) (*allowList, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- a file in the repo.
	if err != nil {
		return nil, fmt.Errorf("read allow-list: %w", err)
	}

	var list allowList

	err = json.Unmarshal(raw, &list)
	if err != nil {
		return nil, fmt.Errorf("parse allow-list: %w", err)
	}

	for i, entry := range list.Entries {
		err = entry.compile()
		if err != nil {
			return nil, fmt.Errorf("allow-list entry %d (%s / %s / %s): %w", i, entry.Scenario, entry.Probe, entry.Field, err)
		}
	}

	return &list, nil
}

func (e *allowEntry) compile() error {
	switch {
	case strings.TrimSpace(e.Reason) == "":
		return errAllowNoReason
	case e.Kind != kindIntended && e.Kind != kindBug:
		return errAllowBadKind
	case e.Kind == kindBug && e.Finding == "":
		return errAllowNoFinding
	default:
	}

	patterns := []string{globRE(e.Scenario), globRE(e.Probe), globRE(e.Field), e.Reference, e.Cloudflare}
	e.matchers = make([]*regexp.Regexp, len(patterns))

	for index, pattern := range patterns {
		if pattern == "" {
			continue
		}

		re, err := regexp.Compile(pattern)
		if err != nil {
			return fmt.Errorf("pattern %q: %w", pattern, err)
		}

		e.matchers[index] = re
	}

	return nil
}

func globRE(glob string) string {
	if glob == "" {
		glob = "*"
	}

	return "^" + strings.ReplaceAll(regexp.QuoteMeta(glob), `\*`, ".*") + "$"
}

// explain returns the first entry that covers diff, or nil.
func (l *allowList) explain(diff *difference) *allowEntry {
	values := []string{diff.Scenario, diff.Probe, diff.Field, diff.Reference, diff.Cloudflare}

	for _, entry := range l.Entries {
		if entry.matches(values) {
			entry.used = true

			return entry
		}
	}

	return nil
}

func (e *allowEntry) matches(values []string) bool {
	for i, re := range e.matchers {
		if re != nil && !re.MatchString(values[i]) {
			return false
		}
	}

	return true
}
