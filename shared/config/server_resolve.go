package config

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aynaash/nextdeploy/v3/shared/credstore"
)

var (
	// Matches ${VAR} or ${VAR:-default}.
	bracedVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)
	// Matches a whole-value $VAR placeholder (used only on selected fields so
	// passwords or arbitrary strings containing $ aren't accidentally expanded).
	bareVarPattern = regexp.MustCompile(`^\$([A-Za-z_][A-Za-z0-9_]*)$`)
)

// varNameGroup is the submatch index of the variable name in both
// bracedVarPattern and bareVarPattern.
const varNameGroup = 1

// genericCredKey is the credstore entry shared by every server, written by
// `nextdeploy creds set vps`.
const genericCredKey = "vps"

// envLookup resolves an environment-style variable name. ok is false when the
// variable is unset or empty.
type envLookup func(name string) (value string, ok bool)

// credLoader loads one credstore entry. credstore.Load satisfies it; tests
// pass a fake so they never touch the real encrypted store.
type credLoader func(key string) (map[string]string, error)

// readDotEnvFile parses a dotenv file if it exists. Missing files return an
// empty map without error so callers can treat .env and .nextdeploy/.env as optional.
func readDotEnvFile(path string) map[string]string {
	out := make(map[string]string)

	data, err := os.ReadFile(path) // #nosec G304 -- path is strictly ".env" or ".nextdeploy/.env" under cwd.
	if err != nil {
		return out
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		key, val, ok := parseDotEnvLine(scanner.Text())
		if ok {
			out[key] = val
		}
	}

	return out
}

// parseDotEnvLine parses one KEY=VALUE line. Blank lines, comments, and lines
// without a key report ok=false. A leading "export " is accepted.
func parseDotEnvLine(raw string) (key, val string, ok bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}

	if after, found := strings.CutPrefix(line, "export "); found {
		line = strings.TrimSpace(after)
	}

	name, value, found := strings.Cut(line, "=")
	key = strings.TrimSpace(name)

	if !found || key == "" {
		return "", "", false
	}

	return key, dotEnvValue(strings.TrimSpace(value)), true
}

// dotEnvValue strips one layer of matching quotes, or, for an unquoted value,
// an inline comment (e.g. VPS_HOST=203.0.113.10 # prod).
func dotEnvValue(val string) string {
	if isQuoted(val) {
		return val[1 : len(val)-1]
	}

	for i := range len(val) {
		if val[i] == '#' && (i == 0 || val[i-1] == ' ' || val[i-1] == '\t') {
			return strings.TrimSpace(val[:i])
		}
	}

	return val
}

func isQuoted(val string) bool {
	if len(val) < len(`""`) {
		return false
	}

	first, last := val[0], val[len(val)-1]

	return first == last && (first == '"' || first == '\'')
}

// buildEnvLookup resolves variable names in strict precedence without mutating
// process env: process environment -> <cwd>/.nextdeploy/.env -> <cwd>/.env.
func buildEnvLookup(cwd string) envLookup {
	var (
		once          sync.Once
		nextdeployEnv map[string]string
		rootEnv       map[string]string
	)

	loadFiles := func() {
		once.Do(func() {
			nextdeployEnv = readDotEnvFile(filepath.Join(cwd, ".nextdeploy", ".env"))
			rootEnv = readDotEnvFile(filepath.Join(cwd, ".env"))
		})
	}

	return func(name string) (string, bool) {
		if v, ok := os.LookupEnv(name); ok && v != "" {
			return v, true
		}

		loadFiles()

		if v, ok := nextdeployEnv[name]; ok && v != "" {
			return v, true
		}

		if v, ok := rootEnv[name]; ok && v != "" {
			return v, true
		}

		return "", false
	}
}

// expandVarsAllowBare is expandBracedVars plus whole-value $VAR placeholders.
// It is used only for fields where a literal leading $ is never meaningful
// (host, username, key_path).
func expandVarsAllowBare(raw string, lookup envLookup) string {
	m := bareVarPattern.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return expandBracedVars(raw, lookup)
	}

	if val, ok := lookup(m[varNameGroup]); ok {
		return val
	}

	return raw
}

// expandBracedVars substitutes ${VAR} and ${VAR:-default} using lookup. Unset
// variables without a default are preserved verbatim so downstream validation
// can report the exact missing name.
func expandBracedVars(raw string, lookup envLookup) string {
	return bracedVarPattern.ReplaceAllStringFunc(raw, func(match string) string {
		sub := bracedVarPattern.FindStringSubmatchIndex(match)
		if val, ok := lookup(match[sub[2]:sub[3]]); ok {
			return val
		}

		if sub[4] != -1 {
			return match[sub[4]:sub[5]]
		}

		// Preserve unresolved ${VAR} so validation names the missing env var.
		return match
	})
}

// ExtractUnresolvedVars returns the variable names referenced by any remaining
// ${VAR}, ${VAR:-...}, or whole-value $VAR placeholders in s.
func ExtractUnresolvedVars(value string) []string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}

	if m := bareVarPattern.FindStringSubmatch(trimmed); m != nil {
		return []string{m[varNameGroup]}
	}

	var out []string

	for _, m := range bracedVarPattern.FindAllStringSubmatch(value, -1) {
		if name := m[varNameGroup]; !slices.Contains(out, name) {
			out = append(out, name)
		}
	}

	return out
}

// hasUnresolved reports whether any value still contains a placeholder.
func hasUnresolved(values ...string) bool {
	for _, v := range values {
		if len(ExtractUnresolvedVars(v)) > 0 {
			return true
		}
	}

	return false
}

// isBlank reports whether v is empty after trimming whitespace.
func isBlank(v string) bool { return strings.TrimSpace(v) == "" }

// needsFill reports whether a field is missing or still holds a placeholder.
func needsFill(v string) bool { return isBlank(v) || hasUnresolved(v) }

// ServerCredstoreKey returns the per-server credstore key ("vps-<normalized>")
// for serverName, or "" if serverName normalizes to empty.
func ServerCredstoreKey(serverName string) string {
	norm := collapseRuns(strings.ToLower(strings.TrimSpace(serverName)), isCredKeyRune, '-')
	if norm == "" {
		return ""
	}

	return genericCredKey + "-" + norm
}

func isCredKeyRune(r rune) bool { return isLowerAlnum(r) || r == '_' }

// ServerEnvNames returns the environment variables that carry base for the
// server named serverName, most specific first: base_<SUFFIX> (web-01 gives
// WEB_01), then base. It is how VPS_HOST_WEB_01 and VPS_HOST are looked up.
func ServerEnvNames(serverName, base string) []string {
	return envCandidates(serverEnvSuffix(serverName), []string{base})
}

func serverEnvSuffix(serverName string) string {
	return collapseRuns(strings.ToUpper(strings.TrimSpace(serverName)), isUpperAlnum, '_')
}

func isUpperAlnum(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func hasGenericVPSHostPlaceholder(raw string) bool {
	for _, v := range ExtractUnresolvedVars(raw) {
		if v == "VPS_HOST" || v == "NEXTDEPLOY_VPS_HOST" {
			return true
		}
	}

	return false
}

func needsServerResolution(servers []ServerConfig) bool {
	for i := range servers {
		if serverNeedsResolution(&servers[i]) {
			return true
		}
	}

	return false
}

func serverNeedsResolution(srv *ServerConfig) bool {
	return isBlank(srv.Host) ||
		isBlank(srv.Username) ||
		isBlank(srv.KeyPath) ||
		srv.KeyPassphrase == "" ||
		hasUnresolved(srv.Host, srv.Username, srv.KeyPath, srv.KeyPassphrase, srv.Password, srv.SSHKey)
}

// resolveServers expands env vars (process env -> .nextdeploy/.env -> .env) and
// resolves missing/placeholder VPS connection fields from the encrypted credstore
// ("vps-<server>" then "vps"). Never fails: unresolved placeholders are left
// intact so ValidateServers can report an actionable error when a VPS command runs.
func resolveServers(cfg *NextDeployConfig) {
	if cfg == nil || len(cfg.Servers) == 0 || !needsServerResolution(cfg.Servers) {
		return
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}

	resolveServersWith(cfg.Servers, buildEnvLookup(cwd), credstore.Load)
}

// resolveServersWith resolves every server in place using the given env lookup
// and credstore loader.
func resolveServersWith(servers []ServerConfig, lookup envLookup, load credLoader) {
	res := &serverResolver{
		lookup: lookup,
		creds:  &credCache{load: load, entries: make(map[string]map[string]string)},
		single: len(servers) == 1,
	}

	for i := range servers {
		res.resolve(&servers[i])
	}
}

// credCache memoizes credstore entries so each key is decrypted at most once
// per resolve, including keys that failed to load.
type credCache struct {
	load    credLoader
	entries map[string]map[string]string
}

// field returns entry[key][field], or "" when the entry or field is missing.
func (c *credCache) field(key, field string) string {
	if key == "" {
		return ""
	}

	entry, cached := c.entries[key]
	if !cached {
		loaded, err := c.load(key)
		if err != nil {
			loaded = nil
		}

		c.entries[key] = loaded
		entry = loaded
	}

	return entry[field]
}

type serverResolver struct {
	lookup envLookup
	creds  *credCache
	single bool
}

// serverKeys are the per-server lookup keys derived from a server's name.
type serverKeys struct {
	cred      string // credstore key, e.g. "vps-production".
	envSuffix string // env var suffix, e.g. "PRODUCTION".
}

func (r *serverResolver) resolve(srv *ServerConfig) {
	keys := serverKeys{cred: ServerCredstoreKey(srv.Name), envSuffix: serverEnvSuffix(srv.Name)}

	srv.Host = r.resolveHost(srv.Host, keys)
	srv.Username = r.resolveField(srv.Username, keys, "username", "VPS_USERNAME", "VPS_USER")
	srv.KeyPath = r.resolveField(srv.KeyPath, keys, "key_path", "VPS_KEY_PATH", "VPS_SSH_KEY_PATH")
	srv.KeyPassphrase = r.resolvePassphrase(srv.KeyPassphrase, keys)
	// Password and ssh_key: braced expansion only, so `ssh_key: ${SSH_PRIVATE_KEY}`
	// reads the key from the same place on a laptop and in CI.
	srv.Password = expandBracedVars(srv.Password, r.lookup)
	srv.SSHKey = expandBracedVars(srv.SSHKey, r.lookup)
}

func (r *serverResolver) resolveHost(host string, keys serverKeys) string {
	host = expandVarsAllowBare(host, r.lookup)

	if isBlank(host) && keys.envSuffix != "" {
		host = r.envOr(host, "VPS_HOST_"+keys.envSuffix)
	}

	if isBlank(host) && r.single {
		host = r.envOr(host, "VPS_HOST")
	}

	if needsFill(host) {
		// The generic "vps" entry may only fill a host when it cannot clobber
		// another server's slot: a single-server config, or an explicit
		// ${VPS_HOST} placeholder.
		if r.single || hasGenericVPSHostPlaceholder(host) {
			return r.credOr(host, keys.cred, "host")
		}

		return r.serverCredOr(host, keys.cred, "host")
	}

	return host
}

// resolveField resolves a username/key_path style field: bare or braced
// expansion, then the first set env var among names (server-suffixed variants
// first), then the credstore.
func (r *serverResolver) resolveField(value string, keys serverKeys, credField string, names ...string) string {
	value = expandVarsAllowBare(value, r.lookup)

	if isBlank(value) {
		value = r.envOr(value, envCandidates(keys.envSuffix, names)...)
	}

	if needsFill(value) {
		value = r.credOr(value, keys.cred, credField)
	}

	return value
}

// resolvePassphrase uses braced expansion only (a passphrase may legitimately
// start with $) and treats whitespace as a real value.
func (r *serverResolver) resolvePassphrase(value string, keys serverKeys) string {
	value = expandBracedVars(value, r.lookup)

	if value == "" {
		value = r.envOr(value, "SSH_KEY_PASSPHRASE")
	}

	if value == "" || hasUnresolved(value) {
		value = r.credOr(value, keys.cred, "key_passphrase")
	}

	return value
}

// envOr returns the first set variable among names, or current if none is set.
func (r *serverResolver) envOr(current string, names ...string) string {
	for _, name := range names {
		if v, ok := r.lookup(name); ok {
			return v
		}
	}

	return current
}

// serverCredOr returns field from the credstore entry credKey, or current if
// the entry does not have it.
func (r *serverResolver) serverCredOr(current, credKey, field string) string {
	if v := r.creds.field(credKey, field); v != "" {
		return v
	}

	return current
}

// credOr is serverCredOr falling back to the generic "vps" entry.
func (r *serverResolver) credOr(current, credKey, field string) string {
	if v := r.creds.field(credKey, field); v != "" {
		return v
	}

	return r.serverCredOr(current, genericCredKey, field)
}

// envCandidates lists the server-suffixed variant of every name first, then
// the bare names: [A_SUFFIX, B_SUFFIX, A, B].
func envCandidates(suffix string, names []string) []string {
	out := make([]string, 0, len(names)+len(names))

	if suffix != "" {
		for _, name := range names {
			out = append(out, name+"_"+suffix)
		}
	}

	return append(out, names...)
}

// unresolvedHint describes one server field checked for leftover placeholders
// and the example value its error message suggests.
type unresolvedHint struct {
	field   string
	value   string
	example string
}

// ValidateServerConfig verifies that a VPS server configuration has a concrete,
// resolved host and no unresolved environment variable placeholders in host,
// username, or key_path.
//
// srv is only read.
func ValidateServerConfig(srv *ServerConfig) error {
	name := strings.TrimSpace(srv.Name)
	if name == "" {
		name = "unnamed"
	}

	if isBlank(srv.Host) {
		return newConfigError(ErrInvalidServerConfig,
			"server %q has no host configured; set servers[].host in nextdeploy.yml, "+
				"export VPS_HOST=203.0.113.10, add VPS_HOST=... to .nextdeploy/.env or .env, "+
				"or run 'nextdeploy creds set vps'",
			name,
		)
	}

	for _, hint := range []unresolvedHint{
		{field: "host", value: srv.Host, example: "203.0.113.10"},
		{field: "username", value: srv.Username, example: "<user>"},
		{field: "key_path", value: srv.KeyPath, example: "<path>"},
	} {
		if vars := ExtractUnresolvedVars(hint.value); len(vars) > 0 {
			v := vars[0]

			return newConfigError(ErrInvalidServerConfig,
				"server %q %s %q references unset environment variable %s; "+
					"export %s=%s, add %s=... to .nextdeploy/.env or .env, or run 'nextdeploy creds set vps'",
				name, hint.field, hint.value, v, v, hint.example, v,
			)
		}
	}

	return nil
}

// ValidateServers ensures at least one VPS server is configured and every
// configured server passes ValidateServerConfig.
func ValidateServers(servers []ServerConfig) error {
	if len(servers) == 0 {
		return ErrNoServers
	}

	for i := range servers {
		err := ValidateServerConfig(&servers[i])
		if err != nil {
			return err
		}
	}

	return nil
}
