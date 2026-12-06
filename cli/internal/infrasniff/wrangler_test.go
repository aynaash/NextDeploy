package infrasniff

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStripJSONC_RemovesCommentsAndTrailingCommas(t *testing.T) {
	input := []byte(`{
  // line comment
  "name": "app", /* block */
  "url": "https://x/y", // keep the // inside the string above
  "list": [1, 2, 3,],
}`)

	out := stripJSONC(input)
	for _, frag := range []string{`"name": "app"`, `"url": "https://x/y"`, `[1, 2, 3]`} {
		if !containsBytes(out, frag) {
			t.Errorf("stripped JSONC missing %q\n%s", frag, out)
		}
	}

	if containsBytes(out, "line comment") || containsBytes(out, "block") {
		t.Errorf("comments not stripped:\n%s", out)
	}
}

func TestReadWrangler_JSONCBindings(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "wrangler.jsonc", `{
  // worker config
  "name": "my-worker",
  "d1_databases": [
    { "binding": "DB", "database_name": "app-db", "database_id": "uuid-1" },
  ],
  "kv_namespaces": [{ "binding": "CACHE", "id": "kv-1" }],
  "r2_buckets": [{ "binding": "ASSETS", "bucket_name": "app-assets" }],
  "ai": { "binding": "AI" },
  "vars": { "STAGE": "prod" },
}`)

	res := mustSniff(t, dir)

	cfg := res.Wrangler
	if cfg == nil {
		t.Fatal("wrangler config not parsed")
	}

	if cfg.Name != "my-worker" {
		t.Errorf("name: got %q", cfg.Name)
	}

	if len(cfg.D1) != 1 || cfg.D1[0].Name != "DB" || cfg.D1[0].Resource != "app-db" || cfg.D1[0].ID != "uuid-1" {
		t.Errorf("D1 binding wrong: %+v", cfg.D1)
	}

	if len(cfg.R2) != 1 || cfg.R2[0].Resource != "app-assets" {
		t.Errorf("R2 binding wrong: %+v", cfg.R2)
	}

	if cfg.AI != "AI" {
		t.Errorf("AI binding: got %q", cfg.AI)
	}
	// authoritative signals must surface on the result.
	if !hasResource(res, ResD1) || !hasResource(res, ResKV) || !hasResource(res, ResR2) || !hasResource(res, ResAI) {
		t.Errorf("wrangler signals missing: %v", res.Resources())
	}
}

func TestReadWrangler_TOMLBindings(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "wrangler.toml", `name = "toml-worker"

[[d1_databases]]
binding = "DB"
database_name = "t-db"
database_id = "t-uuid"

[[hyperdrive]]
binding = "PG"
id = "hd-1"

[[queues.producers]]
binding = "JOBS"
queue = "jobs-prod"
`)

	res := mustSniff(t, dir)

	cfg := res.Wrangler
	if cfg == nil {
		t.Fatal("toml wrangler not parsed")
	}

	if cfg.Name != "toml-worker" {
		t.Errorf("name: got %q", cfg.Name)
	}

	if len(cfg.D1) != 1 || cfg.D1[0].ID != "t-uuid" {
		t.Errorf("D1 wrong: %+v", cfg.D1)
	}

	if len(cfg.Hyperdrive) != 1 || cfg.Hyperdrive[0].Name != "PG" {
		t.Errorf("hyperdrive wrong: %+v", cfg.Hyperdrive)
	}

	if len(cfg.Queues) != 1 || cfg.Queues[0].Resource != "jobs-prod" {
		t.Errorf("queue producer wrong: %+v", cfg.Queues)
	}

	if !hasResource(res, ResHyperdrive) || !hasResource(res, ResQueue) {
		t.Errorf("toml signals missing: %v", res.Resources())
	}
}

func TestReadWrangler_PrefersJsoncOverToml(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "wrangler.jsonc", `{ "name": "from-jsonc" }`)
	write(t, dir, "wrangler.toml", `name = "from-toml"`)

	res := mustSniff(t, dir)

	if res.Wrangler == nil || res.Wrangler.Name != "from-jsonc" {
		t.Errorf("expected jsonc to win, got %+v", res.Wrangler)
	}
}

func TestReadWrangler_AbsentIsNil(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "app/page.tsx", `export default function P(){return null}`)

	res := mustSniff(t, dir)

	if res.Wrangler != nil {
		t.Errorf("expected nil wrangler, got %+v", res.Wrangler)
	}
}

func TestReadWrangler_FullEnterpriseMonorepoAndEnv(t *testing.T) {
	rootDir := t.TempDir()
	// Place wrangler.json at root.
	write(t, rootDir, "wrangler.json", `{
  "name": "masomolab-web-dev",
  "compatibility_date": "2026-05-01",
  "compatibility_flags": ["nodejs_compat"],
  "durable_objects": {
    "bindings": [{ "name": "COURSE_AUTHORING", "class_name": "CourseAuthoringDO" }]
  },
  "ai": { "binding": "AI" },
  "vectorize": [{ "binding": "VECTORIZE", "index_name": "masomolab-rag-dev" }],
  "kv_namespaces": [{ "binding": "RATE_LIMITS_KV", "id": "kv-id-dev" }],
  "r2_buckets": [{ "binding": "MEDIA_BUCKET", "bucket_name": "masomolab-media-dev" }],
  "queues": {
    "producers": [{ "binding": "INGEST_Q", "queue": "masomolab-processing-dev" }],
    "consumers": [
      {
        "queue": "masomolab-processing-dev",
        "max_batch_size": 10,
        "max_batch_timeout": 30,
        "max_retries": 3,
        "dead_letter_queue": "masomolab-processing-dev-dlq"
      }
    ]
  },
  "migrations": [
    {
      "tag": "v1",
      "new_sqlite_classes": ["CourseAuthoringDO"]
    }
  ],
  "env": {
    "production": {
      "routes": [
        { "pattern": "masomolab.com", "custom_domain": true },
        { "pattern": "www.masomolab.com", "custom_domain": true }
      ],
      "triggers": {
        "crons": ["0 2 * * *"]
      }
    }
  }
}`)

	// Simulate running inside monorepo child app: apps/web.
	appDir := rootDir + "/apps/web"
	write(t, appDir, "app/page.tsx", `export default function Home() { return <div>Masomo</div>; }`)

	res, err := Sniff(appDir)
	if err != nil {
		t.Fatalf("Sniff failed: %v", err)
	}

	cfg := res.Wrangler
	if cfg == nil {
		t.Fatal("wrangler config not found via parent directory traversal")
	}

	if cfg.Name != "masomolab-web-dev" {
		t.Errorf("worker name: got %q", cfg.Name)
	}

	if cfg.CompatibilityDate != "2026-05-01" {
		t.Errorf("compat date: got %q", cfg.CompatibilityDate)
	}

	// Durable Objects.
	if len(cfg.DurableObjects) != 1 || cfg.DurableObjects[0].Name != "COURSE_AUTHORING" || cfg.DurableObjects[0].ClassName != "CourseAuthoringDO" {
		t.Errorf("DurableObjects wrong: %+v", cfg.DurableObjects)
	}

	// Migrations.
	if len(cfg.Migrations) != 1 || len(cfg.Migrations[0].NewSQLiteClasses) != 1 || cfg.Migrations[0].NewSQLiteClasses[0] != "CourseAuthoringDO" {
		t.Errorf("Migrations wrong: %+v", cfg.Migrations)
	}

	// Queue consumers with DLQ.
	if len(cfg.QueueConsumers) != 1 || cfg.QueueConsumers[0].DeadLetterQueue != "masomolab-processing-dev-dlq" {
		t.Errorf("Queue consumers wrong: %+v", cfg.QueueConsumers)
	}

	// Merged from env.production: custom domain and crons.
	if len(cfg.CustomDomains) == 0 || cfg.CustomDomains[0] != "masomolab.com" {
		t.Errorf("CustomDomains merged wrong: %+v", cfg.CustomDomains)
	}

	if len(cfg.Crons) != 1 || cfg.Crons[0] != "0 2 * * *" {
		t.Errorf("Crons merged wrong: %+v", cfg.Crons)
	}

	// Test generated YAML output.
	rendered := res.RenderNextDeployYAML("masomolab-web")
	assertValidNextDeployYAML(t, rendered)

	for _, frag := range []string{
		`domain: "masomolab.com"`,
		`compatibility_date: "2026-05-01"`,
		`compatibility_flags: [nodejs_compat]`,
		`- { name: COURSE_AUTHORING, class_name: CourseAuthoringDO }`,
		`- { name: INGEST_Q, queue: masomolab-processing-dev }`,
		`queue: masomolab-processing-dev`,
		`dead_letter_queue: masomolab-processing-dev-dlq`,
		`tag: v1`,
		`new_sqlite_classes: [CourseAuthoringDO]`,
		`crons:`,
		`- "0 2 * * *"`,
	} {
		if !strings.Contains(rendered, frag) {
			t.Errorf("generated YAML missing %q\n%s", frag, rendered)
		}
	}
}

// rawFromJSON parses a wrangler.json document into its raw form.
func rawFromJSON(t *testing.T, doc string) *wranglerRaw {
	t.Helper()

	raw, err := parseWranglerBytes("wrangler.json", []byte(doc))
	if err != nil {
		t.Fatal(err)
	}

	return raw
}

func containsBytes(b []byte, sub string) bool {
	return strings.Contains(string(b), sub)
}

func TestStripJSONC_EdgeCases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, input, want string
	}{
		{"line comment keeps newline", "{\"a\":1 // c\n}", "{\"a\":1 \n}"},
		{"line comment at EOF", "1 // tail", "1 "},
		{"unterminated block comment", "1 /* never closed", "1 "},
		{"block comment at EOF", "1/*", "1"},
		{"escaped quote in string", `{"a":"x\"//y"}`, `{"a":"x\"//y"}`},
		{"comment markers in string", `["/*", "//"]`, `["/*", "//"]`},
		{"lone slash", "1/2", "1/2"},
		{"slash at end", "1/", "1/"},
		{"trailing comma before brace", "{\"a\":1,\n\t}", "{\"a\":1\n\t}"},
		{"comma inside string kept", `["a,]"]`, `["a,]"]`},
		{"comma followed by value kept", "[1, 2]", "[1, 2]"},
		{"trailing comma at EOF kept", "[1,", "[1,"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := string(stripJSONC([]byte(testCase.input))); got != testCase.want {
				t.Errorf("stripJSONC(%q) = %q, want %q", testCase.input, got, testCase.want)
			}
		})
	}
}

func TestJSONStringState_Step(t *testing.T) {
	t.Parallel()

	var state jsonStringState

	input := `a"b\"c"d`
	want := []bool{false, true, true, true, true, true, true, false}

	for i := range len(input) {
		if got := state.step(input[i]); got != want[i] {
			t.Errorf("step(%q) at %d = %v, want %v", input[i], i, got, want[i])
		}
	}
}

func TestCommentHelpers(t *testing.T) {
	t.Parallel()

	src := []byte("x//c\n/*b*/")

	tests := []struct {
		pos  int
		want byte
	}{{0, 0}, {1, '/'}, {5, '*'}, {9, 0}}
	for _, testCase := range tests {
		if got := commentMarker(src, testCase.pos); got != testCase.want {
			t.Errorf("commentMarker(%d) = %q, want %q", testCase.pos, got, testCase.want)
		}
	}

	if got := skipLineComment(src, 1); got != 4 {
		t.Errorf("skipLineComment = %d, want 4 (the newline)", got)
	}

	if got := skipBlockComment(src, 5); got != 9 {
		t.Errorf("skipBlockComment = %d, want 9 (the closing slash)", got)
	}
}

func TestClosesAfterWhitespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  bool
	}{
		{" \t\r\n}", true},
		{"]", true},
		{" 1", false},
		{"   ", false},
		{"", false},
	}
	for _, testCase := range tests {
		if got := closesAfterWhitespace([]byte(testCase.input), 0); got != testCase.want {
			t.Errorf("closesAfterWhitespace(%q) = %v, want %v", testCase.input, got, testCase.want)
		}
	}

	if isJSONSpace('x') || !isJSONSpace('\r') {
		t.Error("isJSONSpace misclassifies bytes")
	}
}

func TestParseRoutes(t *testing.T) {
	t.Parallel()

	routes := []any{
		"*.ex.com/*",
		"nodot/*",
		map[string]any{"pattern": "cd.com", "custom_domain": true},
		map[string]any{"pattern": "*.p.com/x", "custom_domain": false},
		map[string]any{"pattern": "z.io/api", "custom_domain": "yes"},
		map[string]any{"pattern": ""},
		map[string]any{"pattern": 7},
		42,
	}

	got := parseRoutes(routes)
	if want := []string{"ex.com", "cd.com", "p.com", "z.io"}; !slices.Equal(got, want) {
		t.Errorf("parseRoutes = %v, want %v", got, want)
	}

	if parseRoutes("not a list") != nil || parseRoutes(nil) != nil {
		t.Error("non-list routes must yield nil")
	}
}

func TestPatternHost(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pattern, host string
		ok            bool
	}{
		{"ex.com/*", "ex.com", true},
		{"*.ex.com", "ex.com", true},
		{"localhost/*", "", false},
		{"/path", "", false},
	}
	for _, testCase := range tests {
		host, ok := patternHost(testCase.pattern)
		if host != testCase.host || ok != testCase.ok {
			t.Errorf("patternHost(%q) = %q,%v want %q,%v", testCase.pattern, host, ok, testCase.host, testCase.ok)
		}
	}
}

func TestParseAI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  any
		want string
	}{
		{"string", "AI", "AI"},
		{"table", map[string]any{"binding": "MYAI"}, "MYAI"},
		{"table without binding", map[string]any{"x": 1}, ""},
		{"table non-string binding", map[string]any{"binding": 1}, ""},
		{"absent", nil, ""},
	}
	for _, testCase := range tests {
		if got := parseAI(testCase.raw); got != testCase.want {
			t.Errorf("%s: parseAI = %q, want %q", testCase.name, got, testCase.want)
		}
	}
}

func TestProductionEnv(t *testing.T) {
	t.Parallel()

	prod := rawFromJSON(t, `{"name": "production"}`)
	short := rawFromJSON(t, `{"name": "prod"}`)

	tests := []struct {
		name string
		env  map[string]*wranglerRaw
		want *wranglerRaw
	}{
		{"production wins", map[string]*wranglerRaw{"production": prod, "prod": short}, prod},
		{"nil production falls back", map[string]*wranglerRaw{"production": nil, "prod": short}, short},
		{"prod only", map[string]*wranglerRaw{"prod": short}, short},
		{"neither", map[string]*wranglerRaw{"staging": prod}, nil},
	}
	for _, testCase := range tests {
		if got := productionEnv(testCase.env); got != testCase.want {
			t.Errorf("%s: got %+v, want %+v", testCase.name, got, testCase.want)
		}
	}
}

func TestMergeEnv_FillsOnlyEmptySections(t *testing.T) {
	t.Parallel()

	prod := rawFromJSON(t, `{
  "routes": ["prod.com"],
  "triggers": {"crons": ["prod-cron"]},
  "durable_objects": {"bindings": [{"name": "P", "class_name": "C"}]},
  "migrations": [{"tag": "prod"}]
}`)

	empty := newWrangler(nil)
	mergeEnv(empty, map[string]*wranglerRaw{"production": prod})

	if !slices.Equal(empty.CustomDomains, []string{"prod.com"}) || !slices.Equal(empty.Crons, []string{"prod-cron"}) ||
		len(empty.DurableObjects) != 1 || len(empty.Migrations) != 1 {
		t.Errorf("empty sections not filled from production: %+v", empty)
	}

	own := newWrangler(func(cfg *WranglerConfig) {
		cfg.CustomDomains = []string{"own.com"}
		cfg.Crons = []string{"own"}
		cfg.DurableObjects = []WranglerDOBinding{{Name: "O", ClassName: "C", Script: ""}}
		cfg.Migrations = []WranglerMigration{migration("own", nil, nil, nil)}
	})
	mergeEnv(own, map[string]*wranglerRaw{"production": prod})

	if own.CustomDomains[0] != "own.com" || own.Crons[0] != "own" ||
		own.DurableObjects[0].Name != "O" || own.Migrations[0].Tag != "own" {
		t.Errorf("declared sections must not be overridden: %+v", own)
	}

	untouched := newWrangler(nil)
	mergeEnv(untouched, map[string]*wranglerRaw{"staging": prod})

	if untouched.CustomDomains != nil || untouched.Crons != nil {
		t.Errorf("non-production env must be ignored: %+v", untouched)
	}
}

func TestDoBindings(t *testing.T) {
	t.Parallel()

	if doBindings(nil) != nil {
		t.Error("nil durable_objects must yield nil")
	}

	got := doBindings(rawFromJSON(t, `{"durable_objects": {"bindings": [
  {"name": "A", "class_name": "CA", "script_name": "s"},
  {"binding": "B", "class_name": "CB"},
  {"name": "NOCLASS"},
  {"class_name": "NONAME"}
]}}`).DurableObjects)

	want := []WranglerDOBinding{{Name: "A", ClassName: "CA", Script: "s"}, {Name: "B", ClassName: "CB", Script: ""}}
	if !slices.Equal(got, want) {
		t.Errorf("doBindings = %+v, want %+v", got, want)
	}
}

func TestBindingConverters(t *testing.T) {
	t.Parallel()

	raw := wBinding{
		Binding: "", Name: "N", DatabaseName: "db", DatabaseID: "dbid", MigrationsDir: "m",
		BucketName: "bucket", ID: "id", IndexName: "idx", Queue: "q",
	}

	tests := []struct {
		name string
		conv func(*wBinding) WranglerBinding
		want WranglerBinding
	}{
		{"d1", d1Binding, binding("N", "db", "dbid", "m")},
		{"id", idBinding, binding("N", "", "id", "")},
		{"r2", r2Binding, binding("N", "bucket", "", "")},
		{"vectorize", vectorizeBinding, binding("N", "idx", "", "")},
		{"queue producer", queueProducerBinding, binding("N", "q", "", "")},
	}
	for _, testCase := range tests {
		if got := testCase.conv(&raw); got != testCase.want {
			t.Errorf("%s: got %+v, want %+v", testCase.name, got, testCase.want)
		}
	}

	if convertBindings(nil, idBinding) != nil {
		t.Error("empty input must stay nil")
	}

	both := raw
	both.Binding = "B"

	if got := convertBindings([]wBinding{both}, idBinding); got[0].Name != "B" {
		t.Errorf("binding must win over name, got %+v", got)
	}
}

func TestQueueBindingsMigrationsCronsVars(t *testing.T) {
	t.Parallel()

	producers, consumers := queueBindings(nil)
	if producers != nil || consumers != nil {
		t.Error("nil queues must yield nil producers and consumers")
	}

	producers, consumers = queueBindings(rawFromJSON(t, `{"queues": {
  "producers": [{"binding": "P", "queue": "q"}],
  "consumers": [{"queue": "q", "max_retries": 2}]
}}`).Queues)
	if len(producers) != 1 || producers[0].Resource != "q" || len(consumers) != 1 || consumers[0].MaxRetries != 2 {
		t.Errorf("queueBindings = %+v, %+v", producers, consumers)
	}

	if migrations(nil) != nil || crons(nil) != nil || varNames(nil) != nil {
		t.Error("absent sections must yield nil")
	}

	raw := rawFromJSON(t, `{"migrations": [{"tag": "v1", "new_classes": ["A"]}], "triggers": {"crons": ["a"]}}`)
	if got := migrations(raw.Migrations); got[0].Tag != "v1" || got[0].NewClasses[0] != "A" {
		t.Errorf("migrations = %+v", got)
	}

	if got := crons(raw.Triggers); !slices.Equal(got, []string{"a"}) {
		t.Errorf("crons = %v", got)
	}

	got := varNames(map[string]any{"B": 1, "A": "x"})
	slices.Sort(got)

	if !slices.Equal(got, []string{"A", "B"}) {
		t.Errorf("varNames = %v", got)
	}
}

func TestWranglerFileNamesOrder(t *testing.T) {
	t.Parallel()

	want := []string{"wrangler.jsonc", "wrangler.json", "wrangler.toml"}
	if got := wranglerFileNames(); !slices.Equal(got, want) {
		t.Errorf("wranglerFileNames = %v, want %v", got, want)
	}
}

func TestFindWranglerFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// A directory named like a config is not a config.
	write(t, root, "a/b/c/wrangler.jsonc/keep", "x")
	write(t, root, "a/wrangler.toml", "name='parent'")

	path, name := findWranglerFile(filepath.Join(root, "a", "b", "c"))
	if name != "wrangler.toml" || path != filepath.Join(root, "a", "wrangler.toml") {
		t.Errorf("findWranglerFile = %q, %q", path, name)
	}

	// Three levels up is out of range.
	path, name = findWranglerFile(filepath.Join(root, "a", "b", "c", "d"))
	if path != "" || name != "" {
		t.Errorf("config beyond the grandparent must not be found, got %q", path)
	}

	if !isRegularFile(filepath.Join(root, "a", "wrangler.toml")) || isRegularFile(filepath.Join(root, "a")) ||
		isRegularFile(filepath.Join(root, "missing")) {
		t.Error("isRegularFile misclassifies paths")
	}
}

func TestReadWrangler_Errors(t *testing.T) {
	t.Parallel()

	_, err := readWrangler(t.TempDir())
	if !errors.Is(err, errNoWranglerConfig) {
		t.Errorf("missing config: err = %v, want errNoWranglerConfig", err)
	}

	tests := []struct {
		file, content string
	}{
		{"wrangler.json", "{"},
		{"wrangler.toml", "name = = 1"},
	}
	for _, testCase := range tests {
		dir := t.TempDir()
		write(t, dir, testCase.file, testCase.content)

		_, err = readWrangler(dir)
		if err == nil || errors.Is(err, errNoWranglerConfig) || !strings.Contains(err.Error(), testCase.file) {
			t.Errorf("%s: err = %v, want a parse error naming the file", testCase.file, err)
		}
	}
}

func TestReadWrangler_SourceRelativeToProject(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	write(t, root, "wrangler.json", `{"name":"root"}`)

	cfg, err := readWrangler(filepath.Join(root, "apps", "web"))
	if err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join("..", "..", "wrangler.json"); cfg.Source != want {
		t.Errorf("Source = %q, want %q", cfg.Source, want)
	}
}
