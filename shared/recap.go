package shared

import (
	"strings"
	"sync"
	"unicode/utf8"
)

// recapMaxRunes caps one recap entry: the recap points at a problem, the log
// above has the whole message.
const recapMaxRunes = 240

// recap collects the WARN and ERROR lines every Logger writes while a command
// runs, so the command can repeat them at the end. A long deploy log buries
// the few lines that need action (a failed cache purge, an outdated
// compatibility_date); the recap brings them back.
type recap struct {
	mu      sync.Mutex
	active  bool
	entries []string
	seen    map[string]struct{}
}

//nolint:gochecknoglobals // one recap per process: every package's Logger feeds it.
var processRecap = &recap{mu: sync.Mutex{}, active: false, entries: nil, seen: nil}

// StartRecap starts collecting WARN and ERROR lines from every Logger,
// dropping anything collected before.
func StartRecap() {
	processRecap.mu.Lock()
	defer processRecap.mu.Unlock()

	processRecap.active = true
	processRecap.entries = nil
	processRecap.seen = make(map[string]struct{})
}

// StopRecap stops collecting and returns the lines collected since
// StartRecap, in order, each once.
func StopRecap() []string {
	processRecap.mu.Lock()
	defer processRecap.mu.Unlock()

	processRecap.active = false
	entries := processRecap.entries
	processRecap.entries = nil
	processRecap.seen = nil

	return entries
}

// record adds the first line of a WARN or ERROR message, trimmed and capped,
// unless it is already there. msg is already scrubbed of secrets.
func (r *recap) record(level LogLevel, msg string) {
	if level < LevelWarn {
		return
	}

	entry := recapEntry(msg)
	if entry == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.active {
		return
	}

	if _, dup := r.seen[entry]; dup {
		return
	}

	r.seen[entry] = struct{}{}
	r.entries = append(r.entries, entry)
}

// recapEntry is msg's first non-blank line, trimmed, cut to recapMaxRunes.
func recapEntry(msg string) string {
	for line := range strings.SplitSeq(msg, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		if utf8.RuneCountInString(line) <= recapMaxRunes {
			return line
		}

		runes := []rune(line)

		return string(runes[:recapMaxRunes]) + "…"
	}

	return ""
}
