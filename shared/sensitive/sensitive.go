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
package sensitive

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
)

const (
	// minRedactLen is the shortest registered value we will scrub. Anything
	// shorter is too likely to cause false positives in normal log output.
	minRedactLen = 12
	// redaction is the replacement token. Short on purpose so log lines stay
	// scannable.
	redaction = "***"
)

// registry is a concurrency-safe set of secret values.
type registry struct {
	mu     sync.RWMutex
	values map[string]struct{}
}

// secrets is the process-wide redaction set.
//
//nolint:gochecknoglobals // the package is a process-wide registry by design: every logger must see every Register.
var secrets = &registry{mu: sync.RWMutex{}, values: map[string]struct{}{}}

// Register adds value to the global redaction set. Safe for concurrent use.
// Values shorter than minRedactLen are silently ignored (avoids redacting
// short identifiers and breaking unrelated logs).
func Register(values ...string) {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()

	for _, v := range values {
		if len(v) < minRedactLen {
			continue
		}

		secrets.values[v] = struct{}{}
	}
}

// Clear empties the registry. Intended for tests.
func Clear() {
	secrets.mu.Lock()
	defer secrets.mu.Unlock()

	secrets.values = map[string]struct{}{}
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

	for v := range secrets.values {
		if v == "" {
			continue
		}

		out = strings.ReplaceAll(out, v, redaction)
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
