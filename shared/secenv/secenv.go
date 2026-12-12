// Package secenv enforces a secure split between non-sensitive *vars* and
// *secrets*, and provides commit-safety + redaction helpers. It encodes one
// rule: anything not explicitly public is treated as a secret. Vars become
// plain_text Worker bindings (visible); secrets become secret_text (encrypted
// in the Worker) and are registered for log redaction.
//
// It composes with the existing shared/secrets (encryption at rest, Doppler)
// and shared/sensitive (log scrubbing) packages rather than replacing them.
package secenv

import (
	"path"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

// PublicPrefix marks env vars that are intentionally public (Next.js inlines
// these into the client bundle, so they are never secret).
const PublicPrefix = "NEXT_PUBLIC_"

// secretHints returns case-insensitive substrings that strongly imply a value
// is sensitive. Used only for *warnings* (e.g. a hinted key sitting in
// plaintext YAML) — classification itself defaults unknown keys to secret
// regardless.
func secretHints() []string {
	return []string{
		"SECRET", "TOKEN", "PASSWORD", "PASSWD", "PRIVATE",
		"CREDENTIAL", "APIKEY", "API_KEY", "ACCESS_KEY", "DATABASE_URL", "DSN",
	}
}

// Warning texts. Split only to keep source lines short.
const (
	plaintextSecretAdvice = " is set in plaintext — move it to an encrypted store " +
		"(Doppler, the credstore, or CF Secret Store)"
	envNotIgnoredWarning = ".env exists but is not gitignored — " +
		"add \".env*\" to .gitignore so secrets aren't committed"
	managedStoreTip = "tip: prefer Doppler or Cloudflare Secret Store over plaintext/.env for secrets " +
		"(safer rotation + audit; for CF use bindings.secrets_store)"
)

// Classify splits env into vars (public) and secrets. A key is a var iff it has
// the NEXT_PUBLIC_ prefix or is listed in publicKeys; everything else is a
// secret. Secure-by-default: an unrecognized key is treated as a secret, not
// leaked as a visible plain_text binding. Returned maps are never nil.
func Classify(env map[string]string, publicKeys []string) (vars, secrets map[string]string) {
	pub := make(map[string]bool, len(publicKeys))
	for _, k := range publicKeys {
		pub[k] = true
	}

	vars = map[string]string{}
	secrets = map[string]string{}

	for k, v := range env {
		if strings.HasPrefix(k, PublicPrefix) || pub[k] {
			vars[k] = v
		} else {
			secrets[k] = v
		}
	}

	return vars, secrets
}

// RegisterSecrets registers every secret value with the sensitive package so it
// is scrubbed from any logged output. Call before any deploy logging.
//
// The map mixes real credentials with ordinary settings (anything not public
// counts as a secret here), so a value is redacted at any length only when its
// key names a credential (IsLikelySecret: DB_PASSWORD, STRIPE_KEY, ...).
// Every other value keeps the 12-character floor, so a setting such as
// APP_ENV=production does not scrub the word "production" from every log.
// Values from a secrets store should go through RegisterCredentials instead.
func RegisterSecrets(secrets map[string]string) {
	vals := make([]string, 0, len(secrets))
	for key, value := range secrets {
		if IsLikelySecret(key) {
			sensitive.RegisterCredential(value)

			continue
		}

		vals = append(vals, value)
	}

	sensitive.Register(vals...)
}

// RegisterCredentials registers values that came from a secrets store
// (Doppler, the managed store written by `nextdeploy secrets set`) as
// credentials: each is redacted at any length from 4 characters up, as a
// whole word when shorter than 12.
func RegisterCredentials(secrets map[string]string) {
	for _, value := range secrets {
		sensitive.RegisterCredential(value)
	}
}

// IsLikelySecret reports whether a key name looks sensitive (used for
// commit-safety warnings, not classification).
func IsLikelySecret(key string) bool {
	if strings.HasPrefix(key, PublicPrefix) {
		return false
	}

	upper := strings.ToUpper(key)
	for _, h := range secretHints() {
		if strings.Contains(upper, h) {
			return true
		}
	}
	// A trailing _KEY (e.g. STRIPE_KEY) is sensitive; a leading KEY_ (KEY_PATH)
	// is not necessarily. Check word boundary at the end.
	return strings.HasSuffix(upper, "_KEY") || upper == "KEY"
}

// PlaintextSecretWarnings flags keys in an inline (e.g. committed-YAML) map that
// look like secrets and therefore should not be stored in plaintext. Returns
// sorted human-readable warnings.
func PlaintextSecretWarnings(inline map[string]string) []string {
	var keys []string

	for k, v := range inline {
		if v != "" && IsLikelySecret(k) {
			keys = append(keys, k)
		}
	}

	if len(keys) == 0 {
		return nil
	}

	slices.Sort(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, "secret-looking key "+k+plaintextSecretAdvice)
	}

	return out
}

// PreflightInput aggregates what the secret-hygiene check needs. All fields are
// optional; zero values simply skip the corresponding check.
type PreflightInput struct {
	Gitignore        string            // .gitignore content ("" if absent).
	HasEnvFile       bool              // a .env file exists on disk.
	PlainText        map[string]string // declared plain_text bindings (name→value).
	UsingDoppler     bool              // Doppler is configured/active.
	UsingSecretStore bool              // a CF Secret Store binding is declared.
}

// Preflight returns non-fatal security warnings about secret hygiene: a
// committable .env, secret-looking values stored in plaintext, and (when
// neither a managed store is in use) a nudge toward Doppler or Cloudflare
// Secret Store. Empty slice means all clear.
func Preflight(input PreflightInput) []string {
	var warnings []string
	if input.HasEnvFile && !GitignoreCovered(input.Gitignore) {
		warnings = append(warnings, envNotIgnoredWarning)
	}

	warnings = append(warnings, PlaintextSecretWarnings(input.PlainText)...)
	if !input.UsingDoppler && !input.UsingSecretStore {
		warnings = append(warnings, managedStoreTip)
	}

	return warnings
}

// envFileName is the env file the .gitignore check protects.
const envFileName = ".env"

// GitignoreCovered reports whether the given root .gitignore content ignores
// the root `.env` file. Accepts the raw file content; returns false when
// `.env` could be committed (so the caller can warn).
//
// Each pattern is matched against the name `.env` the way git does: only
// patterns that actually match it count (`.env`, `/.env`, `.env*`, `*.env`,
// `**/.env`, `*`), so `.env.local` or `.env.*` do not; a directory-only
// pattern (`.env/`) cannot match a file; and the last matching line wins, so
// a later `!.env` re-includes it.
func GitignoreCovered(gitignore string) bool {
	ignored := false

	for line := range strings.SplitSeq(gitignore, "\n") {
		pattern, negated, ok := gitignorePattern(line)
		if !ok || !gitignoreMatchesRootEnv(pattern) {
			continue
		}

		ignored = !negated
	}

	return ignored
}

// gitignorePattern parses one .gitignore line into its pattern and whether it
// is a `!` negation. ok is false for blank lines and comments.
func gitignorePattern(line string) (pattern string, negated, ok bool) {
	pattern = strings.TrimRight(line, "\r")
	if !strings.HasSuffix(pattern, "\\ ") {
		pattern = strings.TrimRight(pattern, " \t")
	}

	if pattern == "" || strings.HasPrefix(pattern, "#") {
		return "", false, false
	}

	if rest, found := strings.CutPrefix(pattern, "!"); found {
		pattern, negated = rest, true
	}

	// A leading backslash escapes a literal `#` or `!`.
	pattern = strings.TrimPrefix(pattern, "\\")

	return pattern, negated, pattern != ""
}

// gitignoreMatchesRootEnv reports whether a .gitignore pattern (already
// stripped of `!`) matches the file `.env` next to the .gitignore.
func gitignoreMatchesRootEnv(pattern string) bool {
	// A trailing slash matches directories only, never the .env file.
	if strings.HasSuffix(pattern, "/") {
		return false
	}

	// A leading slash anchors the pattern to this directory, which is where
	// .env lives; a leading `**/` matches in every directory, this one too.
	pattern = strings.TrimPrefix(pattern, "/")
	for {
		rest, found := strings.CutPrefix(pattern, "**/")
		if !found {
			break
		}

		pattern = rest
	}

	// Any other slash names a path below this directory.
	if strings.Contains(pattern, "/") {
		return false
	}

	matched, err := path.Match(pattern, envFileName)

	return err == nil && matched
}
