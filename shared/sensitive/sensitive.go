// Package sensitive holds a process-wide registry of secret values that must
// never appear in any log line, error message, or stdout output.
//
// Usage:
//
//	token := os.Getenv("CLOUDFLARE_API_TOKEN")
//	sensitive.Register(token)            // ← BEFORE token reaches any code path that may log
//	scrubbed := sensitive.Scrub(message) // applied automatically by the shared Logger
//
// Any value passed to Register is replaced with "***" wherever it appears in
// strings passed through Scrub. Values shorter than minRedactLen are ignored
// to avoid scrubbing common short tokens (e.g. account IDs that may legitimately
// appear in URLs).
//
// RegisterCredential is for values known to be credentials (a password, a
// value from a secrets store). Those are redacted down to minCredentialLen
// characters; a short one is replaced only where it stands as a whole word,
// so a 6-character password does not eat the middle of unrelated words.
package sensitive

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
)

const (
	// minRedactLen is the shortest registered value we will scrub. Anything
	// shorter is too likely to cause false positives in normal log output.
	minRedactLen = 12
	// minCredentialLen is the shortest credential RegisterCredential will
	// scrub. Shorter values cannot be told apart from ordinary text.
	minCredentialLen = 4
	// redaction is the replacement token. Short on purpose so log lines stay
	// scannable.
	redaction = "***"
)

// registry is a concurrency-safe set of secret values.
type registry struct {
	mu     sync.RWMutex
	values map[string]struct{}
	// ordered holds the same values longest first, so Scrub replaces a
	// secret before any shorter secret it contains: with "abc…" and
	// "abc…def" registered, the longer one is never left half-redacted.
	ordered []string
	// words holds credentials shorter than minRedactLen, longest first.
	// Scrub replaces them only as whole words.
	words []string
}

// secrets is the process-wide redaction set.
//
//nolint:gochecknoglobals // the package is a process-wide registry by design: every logger must see every Register.
var secrets = &registry{mu: sync.RWMutex{}, values: map[string]struct{}{}, ordered: nil, words: nil}

// Register adds value to the global redaction set. Safe for concurrent use.
// Values shorter than minRedactLen are silently ignored (avoids redacting
// short identifiers and breaking unrelated logs).
func Register(values ...string) {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()

	for _, value := range values {
		if len(value) < minRedactLen {
			continue
		}

		if _, seen := secrets.values[value]; seen {
			continue
		}

		secrets.values[value] = struct{}{}
		secrets.ordered = append(secrets.ordered, value)
	}

	sortLongestFirst(secrets.ordered)
}

// RegisterCredential adds values that are known credentials, such as a
// database password or a value read from a secrets store. A value of
// minRedactLen characters or more is registered exactly as Register does. A
// shorter one, down to minCredentialLen, is scrubbed only where it appears as
// a whole word (not next to a letter, digit or underscore). Use Register, not
// this, for ordinary environment values: a short one such as "production"
// would otherwise vanish from every log line.
func RegisterCredential(values ...string) {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()

	for _, value := range values {
		if len(value) < minCredentialLen {
			continue
		}

		if _, seen := secrets.values[value]; seen {
			continue
		}

		secrets.values[value] = struct{}{}

		if len(value) >= minRedactLen {
			secrets.ordered = append(secrets.ordered, value)
		} else {
			secrets.words = append(secrets.words, value)
		}
	}

	sortLongestFirst(secrets.ordered)
	sortLongestFirst(secrets.words)
}

// replaceWholeWord replaces every occurrence of word in text that is not
// joined to a letter, digit or underscore on either side.
func replaceWholeWord(text, word string) string {
	var out strings.Builder

	copied, from := 0, 0
	for {
		idx := strings.Index(text[from:], word)
		if idx < 0 {
			break
		}

		start := from + idx
		end := start + len(word)

		if (start == 0 || !isWordByte(text[start-1])) && (end == len(text) || !isWordByte(text[end])) {
			out.WriteString(text[copied:start])
			out.WriteString(redaction)

			copied = end
			from = end

			continue
		}

		from = start + 1
	}

	if copied == 0 {
		return text
	}

	out.WriteString(text[copied:])

	return out.String()
}

// isWordByte reports whether b is an ASCII letter, digit or underscore.
func isWordByte(b byte) bool {
	return b == '_' || ('0' <= b && b <= '9') || ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z')
}

// sortLongestFirst orders values by length, longest first; equal lengths sort
// lexically so redaction output is deterministic.
func sortLongestFirst(values []string) {
	slices.SortFunc(values, func(a, b string) int {
		if c := cmp.Compare(len(b), len(a)); c != 0 {
			return c
		}

		return strings.Compare(a, b)
	})
}

// Clear empties the registry. Intended for tests.
func Clear() {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()

	secrets.values = map[string]struct{}{}
	secrets.ordered = nil
	secrets.words = nil
}

// Well-known credential shapes, caught even when the producing code forgot
// to call Register. Defense in depth — Scrub applies them in this order.
var (
	// bearerPattern matches bearer tokens in HTTP-style strings.
	bearerPattern = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._\-]{12,}`)
	// awsAccessKeyPattern matches AWS access key IDs (AKIA/ASIA, exactly 20 chars).
	awsAccessKeyPattern = regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{16}\b`)
	// authorizationPattern matches Authorization header value forms.
	authorizationPattern = regexp.MustCompile(`(?i)(Authorization:\s*)[A-Za-z0-9._\-+=/]{12,}`)
)

// Scrub returns message with every registered value replaced by "***" and
// every well-known credential pattern collapsed. Lines that hold no credential
// shape skip the regexes, whatever is registered.
func Scrub(message string) string {
	secrets.mu.RLock()
	defer secrets.mu.RUnlock()

	out := message

	for _, secret := range secrets.ordered {
		out = strings.ReplaceAll(out, secret, redaction)
	}

	for _, word := range secrets.words {
		out = replaceWholeWord(out, word)
	}

	// Replacing a secret with "***" cannot create a pattern match, so the
	// cheap pre-check on out decides whether the regexes can find anything.
	if !mightContainPattern(out) {
		return out
	}

	out = bearerPattern.ReplaceAllString(out, "${1}"+redaction)
	out = awsAccessKeyPattern.ReplaceAllString(out, redaction)
	out = authorizationPattern.ReplaceAllString(out, "${1}"+redaction)

	return out
}

// mightContainPattern is a fast pre-check so we skip regex work on most
// log lines. It must be true whenever a pattern could match: the bearer
// pattern allows any whitespace after "Bearer" (a tab or newline too), so
// the check is for the word alone. Keep these substrings in lower-case.
func mightContainPattern(message string) bool {
	lower := strings.ToLower(message)

	return strings.Contains(lower, "bearer") ||
		strings.Contains(lower, "authorization:") ||
		strings.Contains(message, "AKIA") ||
		strings.Contains(message, "ASIA")
}

// ── Safe printers ───────────────────────────────────────────────────────────
//
// Use these wherever you'd otherwise call fmt.Print* / fmt.Fprint* with content
// derived from external systems (errors from cloud APIs, subprocess output,
// daemon responses) — anything that might inadvertently echo back a token.
// The raw value is formatted, then Scrub'd, then written.

// Print scrubs and writes to stdout. Mirrors fmt.Print signature.
func Print(a ...any) (int, error) {
	return writeScrubbed(os.Stdout, fmt.Sprint(a...))
}

// Println scrubs and writes to stdout with a trailing newline.
func Println(a ...any) (int, error) {
	return writeScrubbed(os.Stdout, fmt.Sprintln(a...))
}

// Printf scrubs and writes to stdout. Mirrors fmt.Printf signature.
func Printf(format string, a ...any) (int, error) {
	return writeScrubbed(os.Stdout, fmt.Sprintf(format, a...))
}

// Fprint scrubs and writes to w. Mirrors fmt.Fprint signature.
func Fprint(w io.Writer, a ...any) (int, error) {
	return writeScrubbed(w, fmt.Sprint(a...))
}

// Fprintln scrubs and writes to w with a trailing newline.
func Fprintln(w io.Writer, a ...any) (int, error) {
	return writeScrubbed(w, fmt.Sprintln(a...))
}

// Fprintf scrubs and writes to w. Mirrors fmt.Fprintf signature.
func Fprintf(w io.Writer, format string, a ...any) (int, error) {
	return writeScrubbed(w, fmt.Sprintf(format, a...))
}

// writeScrubbed writes the scrubbed form of text to writer.
func writeScrubbed(writer io.Writer, text string) (int, error) {
	written, err := io.WriteString(writer, Scrub(text))
	if err != nil {
		return written, fmt.Errorf("write scrubbed output: %w", err)
	}

	return written, nil
}
