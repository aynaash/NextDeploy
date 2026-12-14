package shared

import (
	"strings"
	"sync"
	"unicode/utf8"
)

// recapMaxRunes caps one entry of the printed recap (ClipRecapEntry): the
// recap points at a problem, the log above has the whole message.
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

// record adds the first line of a WARN or ERROR message, trimmed, unless it
// is already there. msg is already scrubbed of secrets.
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

// recapEntry is msg's first non-blank line, trimmed and whole: --json
// carries it in full, so no finding is cut short there.
func recapEntry(msg string) string {
	for line := range strings.SplitSeq(msg, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return line
		}
	}

	return ""
}

// ClipRecapEntry cuts a recap entry to recapMaxRunes for the printed recap:
// it points at a problem, the log above has the whole message.
func ClipRecapEntry(entry string) string {
	if utf8.RuneCountInString(entry) <= recapMaxRunes {
		return entry
	}

	runes := []rune(entry)

	return string(runes[:recapMaxRunes]) + "…"
}
