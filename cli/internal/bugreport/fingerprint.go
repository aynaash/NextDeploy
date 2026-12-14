package bugreport

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// FingerprintPrefix starts every fingerprint, so a GitHub search for one
// matches only reports, not a hash that happens to appear in a log.
const FingerprintPrefix = "nd-fp-"

// fingerprintHexLen is how many hex digits of the SHA-256 a fingerprint
// keeps: 64 bits, plenty to tell bugs apart, short enough to search for.
const fingerprintHexLen = 16

// majorMinorParts is how many version parts a fingerprint keeps: a bug
// fixed in a minor release gets a new fingerprint when it comes back.
const majorMinorParts = 2

// What normalizeError strips, so the same bug hit at another time, in
// another folder, or on another release id, gets the same fingerprint.
var (
	timestampPattern = regexp.MustCompile(
		`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	pathPattern   = regexp.MustCompile(`(?:[A-Za-z]:)?(?:[~.]{0,2}/[^\s/:'"()]+)+/?`)
	hexPattern    = regexp.MustCompile(`\b(?:0x)?[0-9a-f]{6,}\b`)
	digitsPattern = regexp.MustCompile(`\d+`)
	spacePattern  = regexp.MustCompile(`\s+`)
)

// errorWords mark the line of an excerpt that states the error.
func errorWords() []string {
	return []string{"panic", "fatal", "error", "failed", "refus"}
}

// Fingerprint identifies a bug across reports: the failed step, the error
// with everything run-specific stripped, and the NextDeploy major.minor
// version. excerpt should already be scrubbed, so per-user hosts are gone.
func Fingerprint(failedStep, excerpt, version string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(failedStep)) + "\n" +
		normalizeError(excerpt) + "\n" + majorMinor(version)))

	return FingerprintPrefix + hex.EncodeToString(sum[:])[:fingerprintHexLen]
}

// normalizeError keeps the line of excerpt that states the error (the first
// one naming an error, else the first non-blank one) and strips timestamps,
// paths, hex and digits from it.
func normalizeError(excerpt string) string {
	line := errorLine(excerpt)
	line = timestampPattern.ReplaceAllString(line, "")
	line = pathPattern.ReplaceAllString(line, "")
	line = strings.ToLower(line)
	line = hexPattern.ReplaceAllString(line, "")
	line = digitsPattern.ReplaceAllString(line, "")

	return strings.TrimSpace(spacePattern.ReplaceAllString(line, " "))
}

// errorLine picks the line of excerpt that states the error.
func errorLine(excerpt string) string {
	first := ""

	for line := range strings.SplitSeq(excerpt, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		if first == "" {
			first = line
		}

		lower := strings.ToLower(line)
		for _, word := range errorWords() {
			if strings.Contains(lower, word) {
				return line
			}
		}
	}

	return first
}

// majorMinor returns "3.4" for "v3.4.1"; a version without a dot ("dev")
// is returned as it is.
func majorMinor(version string) string {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(version), "v"), ".")
	if len(parts) < majorMinorParts {
		return strings.Join(parts, ".")
	}

	return strings.Join(parts[:majorMinorParts], ".")
}
