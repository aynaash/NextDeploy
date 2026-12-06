package infrasniff

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

// WranglerConfig is the subset of a wrangler config the sniffer understands.
// Unlike the heuristic source scan, these bindings are authoritative: the user
// already declared exact names and resource IDs, so init can prefill them
// verbatim instead of guessing.
type WranglerConfig struct {
	Source             string                  // file the config was read from.
	Name               string                  // worker name.
	CompatibilityDate  string                  // compatibility date.
	CompatibilityFlags []string                // compatibility flags.
	D1                 []WranglerBinding       // binding + database_name + database_id.
	KV                 []WranglerBinding       // binding + id.
	R2                 []WranglerBinding       // binding + bucket_name.
	Hyperdrive         []WranglerBinding       // binding + id.
	Vectorize          []WranglerBinding       // binding + index_name.
	Queues             []WranglerBinding       // producer binding + queue.
	QueueConsumers     []WranglerQueueConsumer // consumer queue settings.
	AI                 string                  // AI binding name (empty when absent).
	DurableObjects     []WranglerDOBinding     // durable object bindings.
	Migrations         []WranglerMigration     // durable object SQLite migrations.
	Crons              []string                // cron triggers.
	CustomDomains      []string                // custom domains.
	Vars               []string                // plain-text var names (not secrets).
}

// WranglerBinding is one declared binding. Fields are populated per kind; unused
// ones stay empty (e.g. R2 has Resource=bucket_name, ID empty).
type WranglerBinding struct {
	Name          string // JS binding variable (e.g. "DB").
	Resource      string // database_name / bucket_name / index_name / queue.
	ID            string // database_id / namespace id / hyperdrive id.
	MigrationsDir string // D1 migrations_dir when declared in wrangler config.
}

type WranglerQueueConsumer struct {
	Queue           string
	MaxBatchSize    int
	MaxBatchTimeout int
	MaxRetries      int
	DeadLetterQueue string
}

type WranglerDOBinding struct {
	Name      string
	ClassName string
	Script    string
}

type WranglerMigration struct {
	Tag              string
	NewSQLiteClasses []string
	NewClasses       []string
	DeletedClasses   []string
}

// wranglerFileNames are checked in order; the first present wins. jsonc/json
// are the modern default; toml is the legacy format.
func wranglerFileNames() []string {
	return []string{"wrangler.jsonc", "wrangler.json", "wrangler.toml"}
}

type wBinding struct {
	Binding       string `json:"binding"        toml:"binding"`
	Name          string `json:"name"           toml:"name"`
	DatabaseName  string `json:"database_name"  toml:"database_name"`
	DatabaseID    string `json:"database_id"    toml:"database_id"`
	MigrationsDir string `json:"migrations_dir" toml:"migrations_dir"`
	BucketName    string `json:"bucket_name"    toml:"bucket_name"`
	ID            string `json:"id"             toml:"id"`
	IndexName     string `json:"index_name"     toml:"index_name"`
	Queue         string `json:"queue"          toml:"queue"`
}

func (w *wBinding) getBindingName() string {
	if w.Binding != "" {
		return w.Binding
	}

	return w.Name
}

type wConsumer struct {
	Queue           string `json:"queue"             toml:"queue"`
	MaxBatchSize    int    `json:"max_batch_size"    toml:"max_batch_size"`
	MaxBatchTimeout int    `json:"max_batch_timeout" toml:"max_batch_timeout"`
	MaxRetries      int    `json:"max_retries"       toml:"max_retries"`
	DeadLetterQueue string `json:"dead_letter_queue" toml:"dead_letter_queue"`
}

type wQueues struct {
	Producers []wBinding  `json:"producers" toml:"producers"`
	Consumers []wConsumer `json:"consumers" toml:"consumers"`
}

type wDOBinding struct {
	Name       string `json:"name"        toml:"name"`
	Binding    string `json:"binding"     toml:"binding"`
	ClassName  string `json:"class_name"  toml:"class_name"`
	ScriptName string `json:"script_name" toml:"script_name"`
}

func (d *wDOBinding) getName() string {
	if d.Name != "" {
		return d.Name
	}

	return d.Binding
}

type wDurableObjects struct {
	Bindings []wDOBinding `json:"bindings" toml:"bindings"`
}

type wMigration struct {
	Tag              string   `json:"tag"                toml:"tag"`
	NewSQLiteClasses []string `json:"new_sqlite_classes" toml:"new_sqlite_classes"`
	NewClasses       []string `json:"new_classes"        toml:"new_classes"`
	DeletedClasses   []string `json:"deleted_classes"    toml:"deleted_classes"`
}

type wTriggers struct {
	Crons []string `json:"crons" toml:"crons"`
}

type wranglerRaw struct {
	Name               string                  `json:"name"                toml:"name"`
	CompatibilityDate  string                  `json:"compatibility_date"  toml:"compatibility_date"`
	CompatibilityFlags []string                `json:"compatibility_flags" toml:"compatibility_flags"`
	D1Databases        []wBinding              `json:"d1_databases"        toml:"d1_databases"`
	KVNamespaces       []wBinding              `json:"kv_namespaces"       toml:"kv_namespaces"`
	R2Buckets          []wBinding              `json:"r2_buckets"          toml:"r2_buckets"`
	Hyperdrive         []wBinding              `json:"hyperdrive"          toml:"hyperdrive"`
	Vectorize          []wBinding              `json:"vectorize"           toml:"vectorize"`
	Queues             *wQueues                `json:"queues"              toml:"queues"`
	AI                 any                     `json:"ai"                  toml:"ai"`
	DurableObjects     *wDurableObjects        `json:"durable_objects"     toml:"durable_objects"`
	Migrations         []wMigration            `json:"migrations"          toml:"migrations"`
	Triggers           *wTriggers              `json:"triggers"            toml:"triggers"`
	Routes             any                     `json:"routes"              toml:"routes"`
	Vars               map[string]any          `json:"vars"                toml:"vars"`
	Env                map[string]*wranglerRaw `json:"env"                 toml:"env"`
}

// errNoWranglerConfig reports that no wrangler config exists in the project
// directory or its parents. It is not a failure: most Next.js apps have none.
var errNoWranglerConfig = errors.New("no wrangler config found")

// wranglerSearchDepth is how many directories (projectDir, parent,
// grandparent) are searched for a wrangler config, supporting monorepos.
const wranglerSearchDepth = 3

// findWranglerFile checks projectDir, then walks up to parent and grandparent
// directories (supporting monorepos like apps/web). It returns the path found
// and the config file's base name, or two empty strings.
func findWranglerFile(projectDir string) (path, name string) {
	dir := projectDir

	for range wranglerSearchDepth {
		for _, candidate := range wranglerFileNames() {
			candidatePath := filepath.Join(dir, candidate)
			if isRegularFile(candidatePath) {
				return candidatePath, candidate
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir || parent == "" {
			break
		}

		dir = parent
	}

	return "", ""
}

// isRegularFile reports whether path exists and is not a directory.
func isRegularFile(path string) bool {
	info, err := os.Stat(path)

	return err == nil && !info.IsDir()
}

// readWrangler finds and parses the first wrangler config in projectDir or its
// parents. Returns errNoWranglerConfig when none is present.
func readWrangler(projectDir string) (*WranglerConfig, error) {
	path, name := findWranglerFile(projectDir)
	if path == "" {
		return nil, errNoWranglerConfig
	}

	data, err := os.ReadFile(path) // #nosec G304 -- the user's own wrangler config.
	if err != nil {
		return nil, fmt.Errorf("read wrangler config: %w", err)
	}

	raw, err := parseWranglerBytes(name, data)
	if err != nil {
		return nil, err
	}

	rel, relErr := filepath.Rel(projectDir, path)

	source := name
	if relErr == nil && rel != "" {
		source = rel
	}

	return wranglerFromRaw(source, raw), nil
}

func parseWranglerBytes(name string, data []byte) (*wranglerRaw, error) {
	var raw wranglerRaw
	if filepath.Ext(name) == ".toml" {
		err := toml.Unmarshal(data, &raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}

		return &raw, nil
	}
	// .json / .jsonc — strip comments + trailing commas before decoding.
	err := json.Unmarshal(stripJSONC(data), &raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	return &raw, nil
}

func wranglerFromRaw(source string, raw *wranglerRaw) *WranglerConfig {
	producers, consumers := queueBindings(raw.Queues)

	cfg := &WranglerConfig{
		Source:             source,
		Name:               raw.Name,
		CompatibilityDate:  raw.CompatibilityDate,
		CompatibilityFlags: raw.CompatibilityFlags,
		D1:                 convertBindings(raw.D1Databases, d1Binding),
		KV:                 convertBindings(raw.KVNamespaces, idBinding),
		R2:                 convertBindings(raw.R2Buckets, r2Binding),
		Hyperdrive:         convertBindings(raw.Hyperdrive, idBinding),
		Vectorize:          convertBindings(raw.Vectorize, vectorizeBinding),
		Queues:             producers,
		QueueConsumers:     consumers,
		AI:                 parseAI(raw.AI),
		DurableObjects:     doBindings(raw.DurableObjects),
		Migrations:         migrations(raw.Migrations),
		Crons:              crons(raw.Triggers),
		CustomDomains:      parseRoutes(raw.Routes),
		Vars:               varNames(raw.Vars),
	}

	if raw.Env != nil {
		mergeEnv(cfg, raw.Env)
	}

	return cfg
}

// convertBindings maps raw bindings through conv. It returns nil for an empty
// input so absent sections stay nil.
func convertBindings(raw []wBinding, conv func(*wBinding) WranglerBinding) []WranglerBinding {
	if len(raw) == 0 {
		return nil
	}

	out := make([]WranglerBinding, 0, len(raw))
	for i := range raw {
		out = append(out, conv(&raw[i]))
	}

	return out
}

func d1Binding(raw *wBinding) WranglerBinding {
	return WranglerBinding{
		Name:          raw.getBindingName(),
		Resource:      raw.DatabaseName,
		ID:            raw.DatabaseID,
		MigrationsDir: raw.MigrationsDir,
	}
}

// idBinding converts a binding identified by an id (KV, Hyperdrive).
func idBinding(raw *wBinding) WranglerBinding {
	return WranglerBinding{Name: raw.getBindingName(), Resource: "", ID: raw.ID, MigrationsDir: ""}
}

func r2Binding(raw *wBinding) WranglerBinding {
	return WranglerBinding{Name: raw.getBindingName(), Resource: raw.BucketName, ID: "", MigrationsDir: ""}
}

func vectorizeBinding(raw *wBinding) WranglerBinding {
	return WranglerBinding{Name: raw.getBindingName(), Resource: raw.IndexName, ID: "", MigrationsDir: ""}
}

func queueProducerBinding(raw *wBinding) WranglerBinding {
	return WranglerBinding{Name: raw.getBindingName(), Resource: raw.Queue, ID: "", MigrationsDir: ""}
}

// queueBindings converts the queues section into producers and consumers.
func queueBindings(raw *wQueues) (producers []WranglerBinding, consumers []WranglerQueueConsumer) {
	if raw == nil {
		return nil, nil
	}

	for i := range raw.Consumers {
		consumers = append(consumers, WranglerQueueConsumer(raw.Consumers[i]))
	}

	return convertBindings(raw.Producers, queueProducerBinding), consumers
}

// doBindings converts durable object bindings, dropping entries without a
// name or class name.
func doBindings(raw *wDurableObjects) []WranglerDOBinding {
	if raw == nil {
		return nil
	}

	var out []WranglerDOBinding

	for i := range raw.Bindings {
		binding := &raw.Bindings[i]

		name := binding.getName()
		if name != "" && binding.ClassName != "" {
			out = append(out, WranglerDOBinding{
				Name:      name,
				ClassName: binding.ClassName,
				Script:    binding.ScriptName,
			})
		}
	}

	return out
}

func migrations(raw []wMigration) []WranglerMigration {
	if len(raw) == 0 {
		return nil
	}

	out := make([]WranglerMigration, 0, len(raw))
	for i := range raw {
		out = append(out, WranglerMigration(raw[i]))
	}

	return out
}

func crons(raw *wTriggers) []string {
	if raw == nil {
		return nil
	}

	return append([]string(nil), raw.Crons...)
}

func varNames(raw map[string]any) []string {
	if len(raw) == 0 {
		return nil
	}

	out := make([]string, 0, len(raw))
	for name := range raw {
		out = append(out, name)
	}

	return out
}

func parseAI(raw any) string {
	if name, isString := raw.(string); isString {
		return name
	}

	if table, isMap := raw.(map[string]any); isMap {
		if binding, isString := table["binding"].(string); isString {
			return binding
		}
	}

	return ""
}

// parseRoutes extracts custom domains / zone hosts from a wrangler routes
// value (a list of strings or {pattern, custom_domain} tables).
func parseRoutes(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}

	var domains []string

	for _, item := range arr {
		if domain, found := routeDomain(item); found {
			domains = append(domains, domain)
		}
	}

	return domains
}

// routeDomain returns the domain one routes entry contributes, if any.
func routeDomain(item any) (string, bool) {
	switch route := item.(type) {
	case string:
		return patternHost(route)
	case map[string]any:
		pattern, isString := route["pattern"].(string)
		if !isString || pattern == "" {
			return "", false
		}

		isCustom, isBool := route["custom_domain"].(bool)
		if isBool && isCustom {
			return pattern, true
		}

		return patternHost(pattern)
	default:
		return "", false
	}
}

// patternHost returns the host part of a route pattern ("*.ex.com/*" →
// "ex.com"), reporting false when it is not a dotted host.
func patternHost(pattern string) (string, bool) {
	host, _, _ := strings.Cut(pattern, "/")

	host = strings.TrimPrefix(host, "*.")
	if host != "" && strings.Contains(host, ".") {
		return host, true
	}

	return "", false
}

// productionEnv returns env.production, falling back to env.prod, or nil.
func productionEnv(envRaw map[string]*wranglerRaw) *wranglerRaw {
	if prod := envRaw["production"]; prod != nil {
		return prod
	}

	return envRaw["prod"]
}

// mergeEnv fills sections the top-level config left empty from the production
// environment.
func mergeEnv(cfg *WranglerConfig, envRaw map[string]*wranglerRaw) {
	prodEnv := productionEnv(envRaw)
	if prodEnv == nil {
		return
	}

	if len(cfg.CustomDomains) == 0 {
		cfg.CustomDomains = parseRoutes(prodEnv.Routes)
	}

	if len(cfg.Crons) == 0 {
		cfg.Crons = crons(prodEnv.Triggers)
	}

	if len(cfg.DurableObjects) == 0 {
		cfg.DurableObjects = doBindings(prodEnv.DurableObjects)
	}

	if len(cfg.Migrations) == 0 {
		cfg.Migrations = migrations(prodEnv.Migrations)
	}
}

// jsonStringState tracks whether a byte scanner is inside a JSON string
// literal, honoring backslash escapes.
type jsonStringState struct {
	inString bool
	escaped  bool
}

// step advances the state by one byte and reports whether that byte belongs
// to a string literal (including its opening and closing quotes).
func (st *jsonStringState) step(char byte) bool {
	if !st.inString {
		st.inString = char == '"'

		return st.inString
	}

	switch {
	case st.escaped:
		st.escaped = false
	case char == '\\':
		st.escaped = true
	case char == '"':
		st.inString = false
	default:
	}

	return true
}

// stripJSONC removes // line comments, /* */ block comments, and trailing
// commas, producing parseable JSON. String contents (and escapes) are
// preserved so a "//" inside a string literal is left intact.
func stripJSONC(src []byte) []byte {
	out := make([]byte, 0, len(src))

	var state jsonStringState

	for pos := 0; pos < len(src); pos++ {
		char := src[pos]
		if state.step(char) {
			out = append(out, char)

			continue
		}

		switch commentMarker(src, pos) {
		case '/':
			pos = skipLineComment(src, pos)
			if pos < len(src) {
				out = append(out, '\n')
			}
		case '*':
			pos = skipBlockComment(src, pos)
		default:
			out = append(out, char)
		}
	}

	return removeTrailingCommas(out)
}

// commentMarker returns the byte following a '/' at pos — '/' or '*' when a
// comment starts there — or 0 when pos does not hold a '/' with a successor.
func commentMarker(src []byte, pos int) byte {
	if src[pos] != '/' || pos+1 >= len(src) {
		return 0
	}

	return src[pos+1]
}

// skipLineComment returns the index of the newline ending the line comment
// that starts at pos, or len(src) when the comment runs to end of input.
func skipLineComment(src []byte, pos int) int {
	for pos < len(src) && src[pos] != '\n' {
		pos++
	}

	return pos
}

// skipBlockComment returns the index of the '/' closing the block comment that
// starts at pos (the caller's loop increment moves past it). An unterminated
// comment runs to the end of input.
func skipBlockComment(src []byte, pos int) int {
	pos += 2
	for pos+1 < len(src) && (src[pos] != '*' || src[pos+1] != '/') {
		pos++
	}

	return pos + 1
}

// removeTrailingCommas drops a comma that is immediately followed (ignoring
// whitespace) by a closing } or ]. Respects string literals.
func removeTrailingCommas(src []byte) []byte {
	out := make([]byte, 0, len(src))

	var state jsonStringState

	for pos, char := range src {
		if !state.step(char) && char == ',' && closesAfterWhitespace(src, pos+1) {
			continue // drop the comma.
		}

		out = append(out, char)
	}

	return out
}

// closesAfterWhitespace reports whether the first non-whitespace byte at or
// after pos is a closing } or ].
func closesAfterWhitespace(src []byte, pos int) bool {
	for pos < len(src) && isJSONSpace(src[pos]) {
		pos++
	}

	return pos < len(src) && (src[pos] == '}' || src[pos] == ']')
}

func isJSONSpace(char byte) bool {
	return char == ' ' || char == '\t' || char == '\n' || char == '\r'
}
