// Package infrasniff inspects a Next.js project's source tree and package.json
// to infer which Cloudflare resources it needs (D1, R2, KV, Workers AI,
// Hyperdrive, Vectorize, Queues), which server-side secrets it references, and
// whether it has an auth layer worth protecting. It powers the `nextdeploy init`
// "use my existing app" path, prefilling nextdeploy.yml instead of asking the
// user to hand-write bindings.
//
// It is intentionally heuristic and read-only: signals are best-effort hints a
// human reviews, never silent infrastructure mutations.
package infrasniff

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Resource is a Cloudflare resource kind the sniffer can detect.
type Resource string

const (
	// ResD1 is the sniffed d1 database.
	ResD1         Resource = "d1"
	ResR2         Resource = "r2"
	ResKV         Resource = "kv"
	ResAI         Resource = "ai"
	ResHyperdrive Resource = "hyperdrive"
	ResVectorize  Resource = "vectorize"
	ResQueue      Resource = "queue"
	ResDO         Resource = "durable_object"
)

// authSecretEnv is the secret every detected auth library needs.
const authSecretEnv = "AUTH_SECRET"

// Signal is one detected resource need with the evidence behind it.
type Signal struct {
	Resource Resource
	Reason   string // human-readable evidence, e.g. `dep "drizzle-orm/d1"` or `type R2Bucket`.
}

// Result is the full sniff outcome.
type Result struct {
	Signals     []Signal // one per (resource, reason); dedup with Resources().
	Secrets     []string // server-side env var names referenced (NEXT_PUBLIC_* excluded), sorted.
	Auth        bool     // an auth library was detected → suggest a protection.auth block.
	FilesParsed int
	// Wrangler is the parsed wrangler config when the project ships one. Its
	// bindings are authoritative (real names + IDs) and should be preferred
	// over heuristic signals when prefilling nextdeploy.yml.
	Wrangler *WranglerConfig
	// MigrationsDir is an existing SQL migrations directory found on disk
	// (e.g. "migrations" or "drizzle"). Empty when none exists so render
	// doesn't emit a non-existent migrations_dir that breaks `plan`/`apply`.
	MigrationsDir string
	// Warnings collects non-fatal diagnostics (e.g. malformed wrangler config).
	Warnings []string
}

// Resources returns the unique detected resources, sorted.
func (r *Result) Resources() []Resource {
	seen := make(map[Resource]bool)

	var out []Resource

	for _, sig := range r.Signals {
		if !seen[sig.Resource] {
			seen[sig.Resource] = true
			out = append(out, sig.Resource)
		}
	}

	slices.Sort(out)

	return out
}

// sourceSignal is a regex run over source files; presence is the signal.
type sourceSignal struct {
	re       *regexp.Regexp
	resource Resource
	reason   string
}

// newSourceSignals compiles the source-file regexes. Ordered for deterministic
// reason strings. Compiled once per Sniff call rather than held in a global.
func newSourceSignals() []sourceSignal {
	return []sourceSignal{
		{regexp.MustCompile(`\bD1Database\b`), ResD1, "type D1Database"},
		{regexp.MustCompile(`drizzle-orm/d1`), ResD1, `import "drizzle-orm/d1"`},
		{regexp.MustCompile(`\bR2Bucket\b`), ResR2, "type R2Bucket"},
		{regexp.MustCompile(`\bKVNamespace\b`), ResKV, "type KVNamespace"},
		{regexp.MustCompile(`\bVectorizeIndex\b`), ResVectorize, "type VectorizeIndex"},
		{regexp.MustCompile(`\bHyperdrive\b`), ResHyperdrive, "type Hyperdrive"},
		{regexp.MustCompile(`drizzle-orm/postgres-js`), ResHyperdrive, `import "drizzle-orm/postgres-js"`},
		{regexp.MustCompile(`postgres://|postgresql://`), ResHyperdrive, "postgres connection string"},
		{regexp.MustCompile(`@cf/[a-z0-9-]+/`), ResAI, "Workers AI model id (@cf/...)"},
		{regexp.MustCompile(`env\.AI\b`), ResAI, "env.AI usage"},
		{regexp.MustCompile(`\bQueue<|env\.QUEUE\b`), ResQueue, "Queue binding usage"},
		{regexp.MustCompile(`\bextends\s+DurableObject\b`), ResDO, "class extends DurableObject"},
		{regexp.MustCompile(`\bDurableObjectNamespace\b`), ResDO, "type DurableObjectNamespace"},
	}
}

// depSignal maps a package.json dependency name to the resource it implies.
type depSignal struct {
	dep      string
	resource Resource
}

// depSignals are checked against dependency *names*, in this order.
func depSignals() []depSignal {
	return []depSignal{
		{"@libsql/client", ResD1},
		{"@neondatabase/serverless", ResHyperdrive},
		{"postgres", ResHyperdrive},
		{"pg", ResHyperdrive},
		{"mysql2", ResHyperdrive},
		{"@cloudflare/ai", ResAI},
		{"openai", ResAI},
		{"ai", ResAI},
		{"@vectorize/client", ResVectorize},
	}
}

// authDeps are dependencies that imply an auth layer (→ protection.auth + AUTH_SECRET).
func authDeps() []string {
	return []string{"better-auth", "next-auth", "@auth/core", "@clerk/nextjs", "lucia"}
}

// envRef matches process.env.X and env.X identifiers (uppercase snake names).
var envRef = regexp.MustCompile(`(?:process\.env|env)\.([A-Z][A-Z0-9_]+)`)

// isBindingName reports whether an env.X identifier is a Worker binding, not a
// secret, so it's excluded from the secrets list.
func isBindingName(name string) bool {
	switch name {
	case "DB", "ASSETS", "AI", "KV", "CACHE",
		"QUEUE", "VECTORIZE", "HYPERDRIVE", "RATE_LIMIT":
		return true
	default:
		return false
	}
}

// isSourceExt reports whether a lower-cased file extension is scanned.
func isSourceExt(ext string) bool {
	switch ext {
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return true
	default:
		return false
	}
}

// isSkippedDir reports whether a directory holds generated or vendored code
// that must not be scanned.
func isSkippedDir(name string) bool {
	switch name {
	case "node_modules", ".next", ".git", "dist",
		"build", "out", ".vercel", ".turbo",
		".yarn": // Yarn Berry cache/runtime — generated, not app code.
		return true
	default:
		return false
	}
}

// isInfraEnvVar reports whether an env-var name is package-manager/runtime
// plumbing rather than an application secret the user needs to set.
//
// The prefixes are owned by package managers or the JS runtime, never
// application secrets. They leak in when scanning generated files like Yarn
// PnP's .pnp.cjs and must not be suggested as secrets to set.
func isInfraEnvVar(name string) bool {
	switch name {
	case "NODE_ENV", "NODE_OPTIONS", "NODE_DEBUG",
		"NODE_NO_WARNINGS", "NODE_PATH",
		"NEXT_RUNTIME", "NEXT_TELEMETRY_DISABLED",
		"CI", "PATH", "PWD", "HOME", "SHELL", "TERM":
		return true
	default:
		return hasInfraEnvPrefix(name)
	}
}

// hasInfraEnvPrefix reports whether name starts with a package-manager or
// runtime-owned prefix.
func hasInfraEnvPrefix(name string) bool {
	for _, prefix := range []string{"PNP_", "YARN_", "NPM_", "BERRY_", "WATCH_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}

	return false
}

// sniffer accumulates a Result while the individual scanners run.
type sniffer struct {
	res          *Result
	signalSet    map[string]bool // dedup "resource|reason".
	secretSet    map[string]bool
	wranglerVars map[string]bool
	sources      []sourceSignal
}

func newSniffer() *sniffer {
	return &sniffer{
		res: &Result{
			Signals:       nil,
			Secrets:       nil,
			Auth:          false,
			FilesParsed:   0,
			Wrangler:      nil,
			MigrationsDir: "",
			Warnings:      nil,
		},
		signalSet:    map[string]bool{},
		secretSet:    map[string]bool{},
		wranglerVars: map[string]bool{},
		sources:      newSourceSignals(),
	}
}

func (s *sniffer) addSignal(res Resource, reason string) {
	key := string(res) + "|" + reason
	if s.signalSet[key] {
		return
	}

	s.signalSet[key] = true

	s.res.Signals = append(s.res.Signals, Signal{Resource: res, Reason: reason})
}

// Sniff scans projectDir and returns the inferred infrastructure. Missing
// files / unreadable entries are skipped, not fatal — partial signal is useful.
func Sniff(projectDir string) (*Result, error) {
	snf := newSniffer()

	// 1. package.json dependencies.
	snf.scanDeps(projectDir)

	// 2. wrangler config — authoritative declared bindings.
	snf.scanWrangler(projectDir)

	// Detect an existing local migrations directory so D1 resource rendering
	// only emits migrations_dir when the directory actually exists on disk.
	snf.res.MigrationsDir = findMigrationsDir(projectDir)

	// 3. Source files.
	err := snf.scanSources(os.DirFS(projectDir))
	if err != nil {
		return nil, fmt.Errorf("scan sources in %s: %w", projectDir, err)
	}

	snf.res.Secrets = sortedKeys(snf.secretSet)

	return snf.res, nil
}

// scanDeps records signals implied by package.json dependencies. A missing or
// malformed package.json yields no signals.
func (s *sniffer) scanDeps(projectDir string) {
	deps, err := readDeps(projectDir)
	if err != nil {
		return
	}

	for _, sig := range depSignals() {
		if deps[sig.dep] {
			s.addSignal(sig.resource, `dep "`+sig.dep+`"`)
		}
	}

	for _, dep := range authDeps() {
		if deps[dep] {
			s.res.Auth = true
			s.secretSet[authSecretEnv] = true
		}
	}
}

// scanWrangler reads the wrangler config (if any) and records its bindings as
// authoritative signals. A malformed config becomes a warning.
func (s *sniffer) scanWrangler(projectDir string) {
	cfg, err := readWrangler(projectDir)
	if errors.Is(err, errNoWranglerConfig) {
		return
	}

	if err != nil {
		s.res.Warnings = append(s.res.Warnings, "failed to parse wrangler config: "+err.Error())

		return
	}

	s.res.Wrangler = cfg
	s.addWranglerSignals(cfg)

	for _, name := range cfg.Vars {
		s.wranglerVars[name] = true
	}
}

// wranglerGroup is one list of wrangler bindings and the label used in its
// signal reason.
type wranglerGroup struct {
	resource Resource
	label    string
	bindings []WranglerBinding
}

func (s *sniffer) addWranglerSignals(cfg *WranglerConfig) {
	groups := []wranglerGroup{
		{ResD1, "d1_databases", cfg.D1},
		{ResKV, "kv_namespaces", cfg.KV},
		{ResR2, "r2_buckets", cfg.R2},
		{ResHyperdrive, "hyperdrive", cfg.Hyperdrive},
		{ResVectorize, "vectorize", cfg.Vectorize},
		{ResQueue, "queues", cfg.Queues},
	}
	for _, group := range groups {
		for _, binding := range group.bindings {
			s.addSignal(group.resource, "wrangler "+group.label+"["+binding.Name+"]")
		}
	}

	for _, consumer := range cfg.QueueConsumers {
		s.addSignal(ResQueue, "wrangler queues.consumers["+consumer.Queue+"]")
	}

	for _, durable := range cfg.DurableObjects {
		s.addSignal(ResDO, "wrangler durable_objects["+durable.Name+"]")
	}

	if cfg.AI != "" {
		s.addSignal(ResAI, "wrangler ai["+cfg.AI+"]")
	}
}

// findMigrationsDir returns the first existing migrations directory under
// projectDir, or "" when there is none.
func findMigrationsDir(projectDir string) string {
	for _, candidate := range []string{"migrations", "drizzle"} {
		info, err := os.Stat(filepath.Join(projectDir, candidate))
		if err == nil && info.IsDir() {
			return candidate
		}
	}

	return ""
}

// scanSources walks fsys and records source-file signals and secrets.
// Unreadable entries are skipped. Walking an fs.FS (os.DirFS in production)
// keeps every path relative to the project root and lets tests use
// fstest.MapFS.
func (s *sniffer) scanSources(fsys fs.FS) error {
	err := fs.WalkDir(fsys, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil //nolint:nilerr // unreadable entries are skipped on purpose; partial signal is useful.
		}

		if entry.IsDir() {
			// The root is "." in an fs.FS, so the project directory itself is
			// never skipped even when it is named e.g. "build" or "out".
			if isSkippedDir(entry.Name()) {
				return fs.SkipDir
			}

			return nil
		}

		if !isScannedFile(path) {
			return nil
		}

		src, ok := readSource(fsys, path)
		if !ok {
			return nil
		}

		s.scanSource(src)

		return nil
	})
	if err != nil {
		return fmt.Errorf("walk project: %w", err)
	}

	return nil
}

// isScannedFile reports whether a file is app source worth scanning.
func isScannedFile(path string) bool {
	if !isSourceExt(strings.ToLower(filepath.Ext(path))) {
		return false
	}
	// Skip generated package-manager runtime files (e.g. Yarn PnP's
	// .pnp.cjs / .pnp.loader.mjs) — they reference dozens of PNP_/YARN_
	// env vars that would otherwise pollute the discovered-secrets list.
	return !strings.HasPrefix(filepath.Base(path), ".pnp")
}

// readSource reads one file, reporting false when it cannot be read.
func readSource(fsys fs.FS, path string) (string, bool) {
	data, err := fs.ReadFile(fsys, path)
	if err != nil {
		return "", false
	}

	return string(data), true
}

// scanSource records the signals and secrets found in one source file.
func (s *sniffer) scanSource(src string) {
	s.res.FilesParsed++

	for _, sig := range s.sources {
		if sig.re.MatchString(src) {
			s.addSignal(sig.resource, sig.reason)
		}
	}

	for _, match := range envRef.FindAllStringSubmatch(src, -1) {
		name := match[1]
		if s.isSecretName(name) {
			s.secretSet[name] = true
		}
	}
}

// isSecretName reports whether an env-var reference is a server secret the
// user must set (not public, not a binding, not plumbing, not a wrangler var).
func (s *sniffer) isSecretName(name string) bool {
	return !strings.HasPrefix(name, "NEXT_PUBLIC_") &&
		!isBindingName(name) &&
		!isInfraEnvVar(name) &&
		!s.wranglerVars[name]
}

func readDeps(projectDir string) (map[string]bool, error) {
	path := filepath.Join(projectDir, "package.json")

	data, err := os.ReadFile(path) // #nosec G304 -- the user's own project package.json.
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}

	err = json.Unmarshal(data, &pkg)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	out := map[string]bool{}
	for name := range pkg.Dependencies {
		out[name] = true
	}

	for name := range pkg.DevDependencies {
		out[name] = true
	}

	return out, nil
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}
