package bugreport

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v3/shared/sensitive"
)

// Placeholders that replace what a report must never carry.
const (
	redactedValue = "<redacted>"
	redactedHost  = "<redacted-host>"
	projectMarker = "<project>"
	homeMarker    = "~"
)

// Credential shapes redacted even when nobody registered the value. Each
// keeps the text around it, so the error still reads.
var (
	privateKeyPattern = regexp.MustCompile(
		`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----|$)`)
	// assignPattern is KEY=value where the key names a credential.
	assignPattern = regexp.MustCompile(
		`(?i)\b([A-Z0-9_.-]*(?:secret|token|password|passwd|api[_-]?key|access[_-]?key|private[_-]?key|credential)` +
			`[A-Z0-9_.-]*)(\s*=\s*)("[^"]*"|'[^']*'|[^\s"',;&]{4,})`)
	// colonPattern is "key: value" for a credential key whose value looks
	// like a credential (long, no spaces), so "token: not found" stays.
	colonPattern = regexp.MustCompile(
		`(?i)\b([A-Z0-9_.-]*(?:secret|token|password|passwd|api[_-]?key|access[_-]?key|private[_-]?key|credential)` +
			`[A-Z0-9_.-]*)(\s*:\s*)([^\s"',;]{12,})`)
	urlCredsPattern = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s:@]+:[^/\s@]+@`)
	// tokenPattern matches well-known token prefixes: GitHub, Slack,
	// Stripe, Google API keys, JWTs and npm.
	tokenPattern = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b` +
		`|\bgithub_pat_[A-Za-z0-9_]{20,}\b` +
		`|\bxox[abprs]-[A-Za-z0-9-]{10,}` +
		`|\b[sr]k_(?:live|test)_[A-Za-z0-9]{10,}\b` +
		`|\bAIza[0-9A-Za-z_-]{30,}` +
		`|\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}` +
		`|\bnpm_[A-Za-z0-9]{30,}\b`)
	// opaquePattern is a run of 32 or more token characters; redactOpaque
	// decides whether it is a token.
	opaquePattern = regexp.MustCompile(`[A-Za-z0-9_-]{32,}`)
	ipv4Pattern   = regexp.MustCompile(
		`\b(?:25[0-5]|2[0-4]\d|1?\d?\d)(?:\.(?:25[0-5]|2[0-4]\d|1?\d?\d)){3}\b`)
)

// Redactor removes from report text what must not leave the machine: the
// values in the sensitive registry, credential shapes, IPv4 addresses, the
// hosts and domains the project deploys to, and local paths.
type Redactor struct {
	// hostPattern matches any configured host, case-insensitively. Nil when
	// the project names none.
	hostPattern *regexp.Regexp
	// paths are local directories replaced by a marker, longest first.
	paths []pathMarker
}

// pathMarker is a local directory and what replaces it.
type pathMarker struct {
	dir    string
	marker string
}

// NewRedactor builds a Redactor for hosts (server hosts and domains) and the
// project and home directories. Empty values are skipped.
func NewRedactor(hosts []string, projectDir, homeDir string) *Redactor {
	return &Redactor{hostPattern: hostsPattern(hosts), paths: localPaths(projectDir, homeDir)}
}

// hostsPattern compiles hosts into one case-insensitive alternation, longest
// first so a subdomain is replaced before its parent.
func hostsPattern(hosts []string) *regexp.Regexp {
	unique := map[string]bool{}

	quoted := make([]string, 0, len(hosts))
	for _, host := range hosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" || unique[host] {
			continue
		}

		unique[host] = true

		quoted = append(quoted, regexp.QuoteMeta(host))
	}

	if len(quoted) == 0 {
		return nil
	}

	slices.SortFunc(quoted, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })

	return regexp.MustCompile(`(?i)` + strings.Join(quoted, "|"))
}

// localPaths lists the directories to hide, project first: it usually sits
// inside home, and the longer path must be replaced first.
func localPaths(projectDir, homeDir string) []pathMarker {
	var paths []pathMarker

	for _, path := range []pathMarker{{dir: projectDir, marker: projectMarker}, {dir: homeDir, marker: homeMarker}} {
		if len(path.dir) > 1 {
			paths = append(paths, path)
		}
	}

	return paths
}

// Scrub returns text with everything sensitive replaced.
func (r *Redactor) Scrub(text string) string {
	for _, path := range r.paths {
		text = strings.ReplaceAll(text, path.dir, path.marker)
	}

	text = sensitive.Scrub(text)
	text = privateKeyPattern.ReplaceAllString(text, redactedValue)
	text = assignPattern.ReplaceAllString(text, "${1}${2}"+redactedValue)
	text = colonPattern.ReplaceAllString(text, "${1}${2}"+redactedValue)
	text = urlCredsPattern.ReplaceAllString(text, "${1}"+redactedValue+"@")

	text = tokenPattern.ReplaceAllString(text, redactedValue)
	text = opaquePattern.ReplaceAllStringFunc(text, redactOpaque)

	if r.hostPattern != nil {
		text = r.hostPattern.ReplaceAllString(text, redactedHost)
	}

	return ipv4Pattern.ReplaceAllStringFunc(text, redactIPv4)
}

// redactOpaque replaces a long run that mixes upper case, lower case and
// digits: the shape of an API token. Hex digests and words stay.
func redactOpaque(run string) string {
	if !strings.ContainsAny(run, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") ||
		!strings.ContainsAny(run, "abcdefghijklmnopqrstuvwxyz") ||
		!strings.ContainsAny(run, "0123456789") {
		return run
	}

	return redactedValue
}

// redactIPv4 hides an IPv4 address unless it is loopback or the unspecified
// address, which say nothing about the user and help read the error.
func redactIPv4(addr string) string {
	if strings.HasPrefix(addr, "127.") || addr == "0.0.0.0" {
		return addr
	}

	return redactedHost
}
