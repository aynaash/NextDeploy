package infrasniff

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// mustSniff runs Sniff and fails the test on error.
func mustSniff(t *testing.T, dir string) *Result {
	t.Helper()

	res, err := Sniff(dir)
	if err != nil {
		t.Fatalf("Sniff(%s): %v", dir, err)
	}

	return res
}

// newResult builds a Result with every field explicit, then applies mutate.
func newResult(mutate func(*Result)) *Result {
	res := &Result{
		Signals:       nil,
		Secrets:       nil,
		Auth:          false,
		FilesParsed:   0,
		Wrangler:      nil,
		MigrationsDir: "",
		Warnings:      nil,
	}
	if mutate != nil {
		mutate(res)
	}

	return res
}

// newWrangler builds an empty WranglerConfig, then applies mutate.
func newWrangler(mutate func(*WranglerConfig)) *WranglerConfig {
	cfg := wranglerOrZero(nil)
	if mutate != nil {
		mutate(cfg)
	}

	return cfg
}

func binding(name, resource, id, migrationsDir string) WranglerBinding {
	return WranglerBinding{Name: name, Resource: resource, ID: id, MigrationsDir: migrationsDir}
}

func consumer(queue string, batchSize, batchTimeout, retries int, dlq string) WranglerQueueConsumer {
	return WranglerQueueConsumer{
		Queue:           queue,
		MaxBatchSize:    batchSize,
		MaxBatchTimeout: batchTimeout,
		MaxRetries:      retries,
		DeadLetterQueue: dlq,
	}
}

func migration(tag string, sqlite, added, deleted []string) WranglerMigration {
	return WranglerMigration{Tag: tag, NewSQLiteClasses: sqlite, NewClasses: added, DeletedClasses: deleted}
}

func allSignals() []Signal {
	return []Signal{
		{ResD1, "x"},
		{ResR2, "x"},
		{ResKV, "x"},
		{ResAI, "x"},
		{ResHyperdrive, "x"},
		{ResVectorize, "x"},
		{ResQueue, "x"},
		{ResDO, "x"},
	}
}

func fullWrangler() *WranglerConfig {
	return newWrangler(func(cfg *WranglerConfig) {
		cfg.Source = "wrangler.jsonc"
		cfg.Name = "n"
		cfg.CompatibilityDate = "2026-01-01"
		cfg.CompatibilityFlags = []string{"a", "b"}
		cfg.D1 = []WranglerBinding{binding("DB", "main", "id1", ""), binding("D2", "", "", ""), binding("D3", "r3", "", "m3")}
		cfg.KV = []WranglerBinding{binding("K1", "", "k", ""), binding("CACHE", "", "", ""), binding(" ", "", "", ""), binding("SESS_X", "", "", "")}
		cfg.R2 = []WranglerBinding{binding("R", "b", "", ""), binding("R2", "", "", "")}
		cfg.Hyperdrive = []WranglerBinding{binding("H", "", "h", ""), binding("H2", "", "", ""), binding("H3", "hr", "", "")}
		cfg.Vectorize = []WranglerBinding{binding("V", "", "", ""), binding("V2", "vi", "", "")}
		cfg.Queues = []WranglerBinding{binding("Q", "q", "", ""), binding("Q2", "", "", "")}
		cfg.QueueConsumers = []WranglerQueueConsumer{consumer("q", 1, 2, 3, "d"), consumer("q2", 0, 0, 0, "")}
		cfg.AI = "MYAI"
		cfg.DurableObjects = []WranglerDOBinding{{Name: "D", ClassName: "C", Script: "s"}, {Name: "E", ClassName: "F", Script: ""}}
		cfg.Migrations = []WranglerMigration{
			migration("v1", []string{"A"}, []string{"B", "C"}, []string{"D"}),
			migration("v2", nil, nil, nil),
		}
		cfg.Crons = []string{"* * * * *", "0 1 * * *"}
		cfg.CustomDomains = []string{"ex.com", "b.com"}
		cfg.Vars = []string{"X"}
	})
}

// renderFixtures covers every branch of the renderers. The expected output in
// testdata/render.golden was produced by the pre-refactor renderer, so any
// byte change in generated nextdeploy.yml shows up as a diff.
func renderFixtures() map[string]*Result {
	full := fullWrangler()

	return map[string]*Result{
		"empty":       newResult(nil),
		"warnOnly":    newResult(func(target *Result) { target.Warnings = []string{"w1", "w2"} }),
		"secretsOnly": newResult(func(target *Result) { target.Secrets = []string{"B", "A"} }),
		"full": newResult(func(target *Result) {
			target.Wrangler = full
			target.Signals = allSignals()
			target.Secrets = []string{"S"}
			target.Auth = true
			target.MigrationsDir = "drizzle"
			target.Warnings = []string{"warn"}
		}),
		"fullNoSignals":   newResult(func(target *Result) { target.Wrangler = full }),
		"heuristicAll":    newResult(func(target *Result) { target.Signals = allSignals(); target.Auth = true }),
		"heuristicAllMig": newResult(func(target *Result) { target.Signals = allSignals(); target.MigrationsDir = "migrations" }),
		"consumersOnly": newResult(func(target *Result) {
			target.Wrangler = newWrangler(func(cfg *WranglerConfig) {
				cfg.QueueConsumers = []WranglerQueueConsumer{consumer("only", 0, 0, 0, "")}
			})
		}),
		"authOnly": newResult(func(target *Result) { target.Auth = true }),
		"emptyWrangler": newResult(func(target *Result) {
			target.Wrangler = newWrangler(func(cfg *WranglerConfig) { cfg.Source = "wrangler.toml" })
		}),
		"cronsOnly": newResult(func(target *Result) {
			target.Wrangler = newWrangler(func(cfg *WranglerConfig) { cfg.Crons = []string{"x"} })
		}),
		"migOnly": newResult(func(target *Result) {
			target.Wrangler = newWrangler(func(cfg *WranglerConfig) {
				cfg.Migrations = []WranglerMigration{migration("t", nil, nil, nil)}
			})
		}),
		"vecFirst": newResult(func(target *Result) {
			target.Wrangler = newWrangler(func(cfg *WranglerConfig) {
				cfg.Vectorize = []WranglerBinding{binding("V", "first", "", "")}
			})
			target.Signals = []Signal{{ResVectorize, "x"}}
		}),
		"aiSignalWranglerNoAI": newResult(func(target *Result) {
			target.Wrangler = newWrangler(func(cfg *WranglerConfig) { cfg.Source = "a" })
			target.Signals = []Signal{{ResAI, "x"}}
		}),
		"d1AllIDs": newResult(func(target *Result) {
			target.Wrangler = newWrangler(func(cfg *WranglerConfig) {
				cfg.D1 = []WranglerBinding{binding("A", "", "1", "")}
				cfg.Hyperdrive = []WranglerBinding{binding("H", "", "2", "")}
				cfg.KV = []WranglerBinding{binding("K", "", "3", "")}
			})
			target.MigrationsDir = "drizzle"
		}),
	}
}

func TestRender_MatchesGolden(t *testing.T) {
	t.Parallel()

	want, err := os.ReadFile(filepath.Join("testdata", "render.golden"))
	if err != nil {
		t.Fatal(err)
	}

	var got strings.Builder

	fixtures := renderFixtures()

	names := make([]string, 0, len(fixtures))
	for name := range fixtures {
		names = append(names, name)
	}

	slices.Sort(names)

	for _, name := range names {
		res := fixtures[name]
		fmt.Fprintf(&got, "=== %s\n--- summary\n%s\n--- block\n%s\n--- yaml\n%s\n--- secrets %v\n",
			name, res.Summary(), res.SuggestedCloudflareBlock(), res.RenderNextDeployYAML("app"), res.SecretsChecklist())
	}

	gotLines := strings.Split(got.String(), "\n")
	wantLines := strings.Split(string(want), "\n")

	for i := range min(len(gotLines), len(wantLines)) {
		if gotLines[i] != wantLines[i] {
			t.Fatalf("golden mismatch at line %d:\n got: %q\nwant: %q", i+1, gotLines[i], wantLines[i])
		}
	}

	if len(gotLines) != len(wantLines) {
		t.Fatalf("golden length mismatch: got %d lines, want %d", len(gotLines), len(wantLines))
	}
}

func TestRender_FixturesAreValidYAML(t *testing.T) {
	t.Parallel()

	for name, res := range renderFixtures() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assertValidNextDeployYAML(t, res.RenderNextDeployYAML("app"))
		})
	}
}

func TestSuggestedCloudflareBlock_WranglerAuthoritative(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "wrangler.jsonc", `{
  "name": "w",
  "d1_databases": [{ "binding": "DB", "database_name": "app-db", "database_id": "uuid-1" }],
  "r2_buckets": [{ "binding": "ASSETS", "bucket_name": "app-assets" }],
  "ai": { "binding": "AI" }
}`)
	res := mustSniff(t, dir)
	block := res.SuggestedCloudflareBlock()

	for _, frag := range []string{
		"cloudflare:",
		"compatibility_date:",
		"bindings:",
		"- { name: DB, id: uuid-1 }",
		"- { name: ASSETS, bucket: app-assets }",
		"ai:",
		"- { name: AI }",
	} {
		if !strings.Contains(block, frag) {
			t.Errorf("block missing %q\n%s", frag, block)
		}
	}
	// Explicit database_id should not emit a redundant resources.d1 block or a
	// non-existent migrations_dir that breaks `nextdeploy plan`.
	if strings.Contains(block, "migrations_dir: drizzle") {
		t.Errorf("should not emit migrations_dir: drizzle when directory does not exist:\n%s", block)
	}

	if strings.Contains(block, "resources:") {
		t.Errorf("should not emit resources block when all wrangler bindings have explicit IDs:\n%s", block)
	}
}

func TestSuggestedCloudflareBlock_D1MigrationsOnlyWhenPresent(t *testing.T) {
	t.Parallel()

	// Without migrations/ or drizzle/ on disk: omit migrations_dir.
	noDir := t.TempDir()
	write(t, noDir, "db.ts", `const x: D1Database = null as any;`)
	yamlNoDir := mustSniff(t, noDir).RenderNextDeployYAML("myapp")
	assertValidNextDeployYAML(t, yamlNoDir)

	if strings.Contains(yamlNoDir, "migrations_dir:") {
		t.Errorf("should omit migrations_dir when dir is absent:\n%s", yamlNoDir)
	}

	// With drizzle/ on disk: emit migrations_dir: drizzle.
	withDir := t.TempDir()
	write(t, withDir, "db.ts", `const x: D1Database = null as any;`)
	write(t, withDir, "drizzle/0001.sql", `SELECT 1;`)
	yamlWithDir := mustSniff(t, withDir).RenderNextDeployYAML("myapp")
	assertValidNextDeployYAML(t, yamlWithDir)

	if !strings.Contains(yamlWithDir, "migrations_dir: drizzle") {
		t.Errorf("expected migrations_dir: drizzle when dir exists:\n%s", yamlWithDir)
	}

	// Wrangler explicit migrations_dir on ID-less D1: preserve it.
	wranglerDir := t.TempDir()
	write(t, wranglerDir, "wrangler.jsonc", `{
  "d1_databases": [
    { "binding": "DB", "database_name": "main-db", "migrations_dir": "sql/migrations" },
    { "binding": "AUDIT", "database_name": "audit-db" }
  ]
}`)
	yamlWrangler := mustSniff(t, wranglerDir).RenderNextDeployYAML("myapp")
	assertValidNextDeployYAML(t, yamlWrangler)

	for _, frag := range []string{
		"- { name: DB, ref: main-db }",
		"- { name: AUDIT, ref: audit-db }",
		"- { name: main-db, migrations_dir: sql/migrations }",
		"- { name: audit-db }",
	} {
		if !strings.Contains(yamlWrangler, frag) {
			t.Errorf("multi-D1 yaml missing %q:\n%s", frag, yamlWrangler)
		}
	}
}

func TestSuggestedCloudflareBlock_PartialKVIDsAndMultiKV(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "wrangler.jsonc", `{
  "kv_namespaces": [
    { "binding": "EXISTING", "id": "kv-real" },
    { "binding": "SESSIONS" },
    { "binding": "RATE_LIMIT" }
  ]
}`)
	rendered := mustSniff(t, dir).RenderNextDeployYAML("myapp")
	assertValidNextDeployYAML(t, rendered)

	for _, frag := range []string{
		"- { name: EXISTING, namespace_id: kv-real }",
		"- { name: SESSIONS, ref: app-sessions }",
		"- { name: RATE_LIMIT, ref: app-rate-limit }",
		"- { name: app-sessions }",
		"- { name: app-rate-limit }",
	} {
		if !strings.Contains(rendered, frag) {
			t.Errorf("partial KV yaml missing %q:\n%s", frag, rendered)
		}
	}
}

func TestSuggestedCloudflareBlock_HyperdriveExplicitAndMissingID(t *testing.T) {
	t.Parallel()

	// Explicit ID -> no resources.hyperdrive needed.
	explicitDir := t.TempDir()
	write(t, explicitDir, "wrangler.jsonc", `{ "hyperdrive": [{ "binding": "PG", "id": "hd-123" }] }`)
	yamlExplicit := mustSniff(t, explicitDir).RenderNextDeployYAML("myapp")
	assertValidNextDeployYAML(t, yamlExplicit)

	if !strings.Contains(yamlExplicit, "- { name: PG, id: hd-123 }") {
		t.Errorf("missing explicit hyperdrive id:\n%s", yamlExplicit)
	}

	if strings.Contains(yamlExplicit, "origin_env: DATABASE_URL") {
		t.Errorf("should not emit resources.hyperdrive when wrangler provides explicit id:\n%s", yamlExplicit)
	}

	// Missing ID -> ref + resources.hyperdrive (never REPLACE_WITH_HYPERDRIVE_ID).
	missingDir := t.TempDir()
	write(t, missingDir, "wrangler.jsonc", `{ "hyperdrive": [{ "binding": "PG" }] }`)
	yamlMissing := mustSniff(t, missingDir).RenderNextDeployYAML("myapp")
	assertValidNextDeployYAML(t, yamlMissing)

	if strings.Contains(yamlMissing, "REPLACE_WITH_HYPERDRIVE_ID") {
		t.Errorf("should use ref instead of placeholder:\n%s", yamlMissing)
	}

	if !strings.Contains(yamlMissing, "- { name: PG, ref: primary }") ||
		!strings.Contains(yamlMissing, "- { name: primary, origin_env: DATABASE_URL }") {
		t.Errorf("missing hyperdrive ref/resource:\n%s", yamlMissing)
	}
}

func TestSuggestedCloudflareBlock_VectorizeAndQueues(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "wrangler.jsonc", `{
  "vectorize": [{ "binding": "MEM", "index_name": "memory-idx" }],
  "queues": { "producers": [{ "binding": "JOBS", "queue": "jobs-prod" }] }
}`)
	rendered := mustSniff(t, dir).RenderNextDeployYAML("myapp")
	assertValidNextDeployYAML(t, rendered)

	for _, frag := range []string{
		"vectorize:",
		"- { name: MEM, index: memory-idx }",
		"queues:",
		"- { name: JOBS, queue: jobs-prod }",
		"- { name: jobs-prod }",
		"#   - { name: memory-idx, dimensions: 1536, metric: cosine }",
	} {
		if !strings.Contains(rendered, frag) {
			t.Errorf("vectorize/queues yaml missing %q:\n%s", frag, rendered)
		}
	}
}

func TestSuggestedCloudflareBlock_HeuristicPlaceholders(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"@libsql/client":"^0.6.0"}}`)
	write(t, dir, "db.ts", `const x: D1Database = null as any;`)

	block := mustSniff(t, dir).SuggestedCloudflareBlock()
	if !strings.Contains(block, "d1:") || !strings.Contains(block, "ref: app-db") {
		t.Errorf("heuristic D1 block wrong:\n%s", block)
	}
}

func TestSuggestedCloudflareBlock_KVRefAndProvision(t *testing.T) {
	t.Parallel()

	// Heuristic KV (no wrangler id) → ref binding + a provisioned resource.
	dir := t.TempDir()
	write(t, dir, "env.d.ts", `interface Env { CACHE: KVNamespace }`)

	block := mustSniff(t, dir).SuggestedCloudflareBlock()
	if !strings.Contains(block, "ref: app-cache") {
		t.Errorf("KV binding should use a ref:\n%s", block)
	}

	if !strings.Contains(block, "kv:\n          - { name: app-cache }") {
		t.Errorf("KV resource not declared for provisioning:\n%s", block)
	}

	if strings.Contains(block, "REPLACE_WITH_KV_ID") {
		t.Errorf("KV should auto-provision, not use a placeholder:\n%s", block)
	}
}

func TestSuggestedCloudflareBlock_KVExplicitIDFromWrangler(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "wrangler.jsonc", `{ "kv_namespaces": [{ "binding": "CACHE", "id": "kv-real" }] }`)

	block := mustSniff(t, dir).SuggestedCloudflareBlock()
	if !strings.Contains(block, "namespace_id: kv-real") {
		t.Errorf("explicit KV id should be used:\n%s", block)
	}
	// With an explicit id, no provisioning resource is needed.
	if strings.Contains(block, "name: app-cache }") {
		t.Errorf("should not provision KV when id is known:\n%s", block)
	}
}

func TestSuggestedCloudflareBlock_ProtectionWhenAuth(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "package.json", `{"dependencies":{"better-auth":"^1.0.0"}}`)
	res := mustSniff(t, dir)

	block := res.SuggestedCloudflareBlock()
	for _, frag := range []string{
		"protection:",
		"enabled: false",
		`public_paths: ["/", "/login", "/api/health"]`,
		`protected_paths: ["/app/*"]`,
		"rate_limit:",
		"kv_binding: RATE_LIMIT",
	} {
		if !strings.Contains(block, frag) {
			t.Errorf("protection block missing %q\n%s", frag, block)
		}
	}

	assertValidNextDeployYAML(t, res.RenderNextDeployYAML("myapp"))
}

func TestSuggestedCloudflareBlock_EmptyWhenNothingDetected(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "app/page.tsx", `export default function P(){return null}`)

	if got := mustSniff(t, dir).SuggestedCloudflareBlock(); got != "" {
		t.Errorf("expected empty block, got:\n%s", got)
	}
}

func TestSummary_MentionsWranglerSourceAndResources(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "wrangler.toml", `name="w"
[[d1_databases]]
binding="DB"
database_name="app-db"`)

	summary := mustSniff(t, dir).Summary()
	if !strings.Contains(summary, "wrangler.toml") || !strings.Contains(summary, "d1") {
		t.Errorf("summary missing source/resource: %q", summary)
	}
}

func TestSummary_AuthSecretsAndWarnings(t *testing.T) {
	t.Parallel()

	res := newResult(func(target *Result) {
		target.Auth = true
		target.Secrets = []string{"A", "B"}
		target.Warnings = []string{"careful"}
	})

	want := "Warning: careful\n" +
		"Server secrets to set: A, B\n" +
		"Auth library detected — added a disabled protection block " +
		"(bind RATE_LIMIT KV and set enabled: true to activate)."
	if got := res.Summary(); got != want {
		t.Errorf("Summary() =\n%q\nwant\n%q", got, want)
	}
}

func TestRenderNextDeployYAML_DetectedAndEmpty(t *testing.T) {
	t.Parallel()

	// Detected: includes the cloudflare block with bindings.
	dir := t.TempDir()
	write(t, dir, "wrangler.jsonc", `{ "d1_databases": [{ "binding": "DB", "database_id": "u1" }] }`)

	rendered := mustSniff(t, dir).RenderNextDeployYAML("myapp")
	for _, frag := range []string{"name: myapp", "provider: cloudflare", "cloudflare:", "d1:"} {
		if !strings.Contains(rendered, frag) {
			t.Errorf("rendered yaml missing %q\n%s", frag, rendered)
		}
	}
	// Domain is an active (editable) field, not a commented block.
	if !strings.Contains(rendered, `  domain: ""`) {
		t.Errorf("rendered yaml missing active domain field\n%s", rendered)
	}
	// Critical: the generated config must be valid YAML and parse into the real
	// schema — `cloudflare:` must sit under `serverless:`, not `provider:`.
	assertValidNextDeployYAML(t, rendered)

	// Empty: still a valid minimal cloudflare config.
	empty := t.TempDir()
	write(t, empty, "app/page.tsx", `export default function P(){return null}`)

	emptyYAML := mustSniff(t, empty).RenderNextDeployYAML("bare")
	if !strings.Contains(emptyYAML, "compatibility_date") {
		t.Errorf("minimal yaml missing cloudflare stub:\n%s", emptyYAML)
	}

	assertValidNextDeployYAML(t, emptyYAML)
}

func TestRenderNextDeployYAML_MinimalStubBytes(t *testing.T) {
	t.Parallel()

	got := newResult(nil).RenderNextDeployYAML("bare")

	want := "# Generated by `nextdeploy init` from your existing app.\n" +
		"app:\n  name: bare\n" +
		"  domain: \"\" # optional custom domain, e.g. example.com — attached automatically on ship\n" +
		"\nserverless:\n  provider: cloudflare\n" +
		"  cloudflare:\n    compatibility_date: \"" + config.LatestCFCompatDate + "\"\n"
	if got != want {
		t.Errorf("RenderNextDeployYAML =\n%q\nwant\n%q", got, want)
	}
}

// assertValidNextDeployYAML fails if rendered is not parseable as a
// NextDeployConfig — the regression guard for the init-generated config (it
// must never emit mis-indented YAML that the loader rejects).
func assertValidNextDeployYAML(t *testing.T, rendered string) {
	t.Helper()

	var cfg config.NextDeployConfig

	err := yaml.Unmarshal([]byte(rendered), &cfg)
	if err != nil {
		t.Fatalf("generated config is not valid YAML: %v\n%s", err, rendered)
	}

	if cfg.Serverless == nil || cfg.Serverless.Provider != "cloudflare" {
		t.Errorf("expected serverless.provider=cloudflare, got %+v\n%s", cfg.Serverless, rendered)
	}
}

func TestSummary_EmptyProject(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, "app/page.tsx", `export default function P(){return null}`)

	summary := mustSniff(t, dir).Summary()
	if !strings.Contains(summary, "No Cloudflare resources detected") {
		t.Errorf("unexpected summary: %q", summary)
	}
}

func TestWranglerOrZero(t *testing.T) {
	t.Parallel()

	cfg := newWrangler(func(c *WranglerConfig) { c.Name = "x" })
	if got := wranglerOrZero(cfg); got != cfg {
		t.Error("non-nil config must be returned as-is")
	}

	zero := wranglerOrZero(nil)
	if zero == nil || zero.Name != "" || len(zero.D1) != 0 || zero.AI != "" {
		t.Errorf("nil config must become an empty config, got %+v", zero)
	}
}

func TestWriteCompatibility(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  *WranglerConfig
		want string
	}{
		{
			name: "defaults",
			cfg:  newWrangler(nil),
			want: "      compatibility_date: \"" + config.LatestCFCompatDate + "\"\n",
		},
		{
			// A date from before Node.js compat became the default still
			// needs the flag.
			name: "old wrangler date, no flags",
			cfg:  newWrangler(func(c *WranglerConfig) { c.CompatibilityDate = "2025-04-01" }),
			want: "      compatibility_date: \"2025-04-01\"\n      compatibility_flags: [nodejs_compat_v2]\n",
		},
		{
			name: "from wrangler",
			cfg: newWrangler(func(c *WranglerConfig) {
				c.CompatibilityDate = "2026-02-02"
				c.CompatibilityFlags = []string{"a", "b"}
			}),
			want: "      compatibility_date: \"2026-02-02\"\n      compatibility_flags: [a, b]\n",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var buf strings.Builder
			writeCompatibility(&buf, testCase.cfg)

			if buf.String() != testCase.want {
				t.Errorf("got %q, want %q", buf.String(), testCase.want)
			}
		})
	}
}

func TestWriteSectionAndNameList(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	writeSection(&buf, "head:\n", "")
	writeNameList(&buf, "kv:\n", nil)

	if buf.String() != "" {
		t.Errorf("empty body/list must write nothing, got %q", buf.String())
	}

	writeSection(&buf, "head:\n", "body\n")
	writeNameList(&buf, "kv:\n", []string{"a", "b"})

	want := "head:\nbody\nkv:\n          - { name: a }\n          - { name: b }\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestWriteMigrationsAndCrons(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	writeMigrations(&buf, nil)
	writeCrons(&buf, nil)
	writeClassList(&buf, "new_classes", nil)

	if buf.String() != "" {
		t.Fatalf("empty inputs must write nothing, got %q", buf.String())
	}

	writeMigrations(&buf, []WranglerMigration{migration("v1", []string{"A"}, nil, []string{"Z", "Y"})})
	writeCrons(&buf, []string{"0 * * * *"})

	want := "      migrations:\n" +
		"        - tag: v1\n" +
		"          new_sqlite_classes: [A]\n" +
		"          deleted_classes: [Z, Y]\n" +
		"      triggers:\n        crons:\n" +
		"          - \"0 * * * *\"\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestWriteBindingsPlaceholdersAndEmpty(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		write func(*strings.Builder, bool)
		want  string
	}{
		{"d1", func(b *strings.Builder, d bool) { writeD1Bindings(b, nil, d) }, "        d1:\n          - { name: DB, ref: app-db }\n"},
		{"r2", func(b *strings.Builder, d bool) { writeR2Bindings(b, nil, d) }, "        r2:\n          - { name: ASSETS }\n"},
		{"kv", func(b *strings.Builder, d bool) { writeKVBindings(b, nil, d) }, "        kv:\n          - { name: CACHE, ref: app-cache }\n"},
		{"hyperdrive", func(b *strings.Builder, d bool) { writeHyperdriveBindings(b, nil, d) }, "        hyperdrive:\n          - { name: DB, ref: primary }\n"},
		{"vectorize", func(b *strings.Builder, d bool) { writeVectorizeBindings(b, nil, d) }, "        vectorize:\n          - { name: VECTORIZE, index: app-index }\n"},
		{"queues", func(b *strings.Builder, d bool) { writeQueueBindings(b, nil, nil, d) }, "        queues:\n          producers:\n            - { name: QUEUE, queue: app-queue }\n"},
		{"durable objects", func(b *strings.Builder, d bool) { writeDOBindings(b, nil, d) }, "        durable_objects:\n          - { name: DO, class_name: MyDurableObject }\n"},
		{"ai", func(b *strings.Builder, d bool) { writeAIBinding(b, "", d) }, "        ai:\n          - { name: AI }\n"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var undetected, detected strings.Builder

			testCase.write(&undetected, false)
			testCase.write(&detected, true)

			if undetected.String() != "" {
				t.Errorf("undetected must write nothing, got %q", undetected.String())
			}

			if detected.String() != testCase.want {
				t.Errorf("detected: got %q, want %q", detected.String(), testCase.want)
			}
		})
	}
}

func TestWriteAIBinding_WranglerNameWins(t *testing.T) {
	t.Parallel()

	var buf strings.Builder
	writeAIBinding(&buf, "MYAI", true)

	if want := "        ai:\n          - { name: MYAI }\n"; buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestWriteQueueSections_ConsumersOnly(t *testing.T) {
	t.Parallel()

	var buf strings.Builder
	writeQueueSections(&buf, nil, []WranglerQueueConsumer{consumer("jobs", 10, 0, 0, "dlq")})

	want := "        queues:\n          consumers:\n" +
		"            - queue: jobs\n" +
		"              max_batch_size: 10\n" +
		"              dead_letter_queue: dlq\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestWriteQueueConsumer_AllSettings(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	cons := consumer("q", 1, 2, 3, "d")
	writeQueueConsumer(&buf, &cons)

	want := "            - queue: q\n" +
		"              max_batch_size: 1\n" +
		"              max_batch_timeout: 2\n" +
		"              max_retries: 3\n" +
		"              dead_letter_queue: d\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestD1ToProvision(t *testing.T) {
	t.Parallel()

	declared := []WranglerBinding{binding("A", "a", "id", ""), binding("B", "b", "", "m")}

	got := d1ToProvision(declared, true, "drizzle")
	if len(got) != 1 || got[0].Name != "B" {
		t.Errorf("only ID-less databases should be provisioned, got %+v", got)
	}

	got = d1ToProvision(nil, true, "drizzle")
	if want := binding("", "app-db", "", "drizzle"); len(got) != 1 || got[0] != want {
		t.Errorf("heuristic D1 should provision the default db, got %+v", got)
	}

	if got = d1ToProvision(nil, false, "drizzle"); got != nil {
		t.Errorf("nothing detected should provision nothing, got %+v", got)
	}
}

func TestWriteD1Resources(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	writeD1Resources(&buf, nil, "x")

	if buf.String() != "" {
		t.Fatalf("no databases must write nothing, got %q", buf.String())
	}

	writeD1Resources(&buf, []WranglerBinding{binding("A", "", "", ""), binding("B", "b", "", "own")}, "")

	want := "        d1:\n          - { name: app-db }\n          - { name: b, migrations_dir: own }\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestWriteHyperdriveResources(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		bindings []WranglerBinding
		detected bool
		want     string
	}{
		{"all explicit ids", []WranglerBinding{binding("H", "", "id", "")}, true, ""},
		{"missing id", []WranglerBinding{binding("H", "pg", "", "")}, false, "        hyperdrive:\n          - { name: pg, origin_env: DATABASE_URL }\n"},
		{"heuristic", nil, true, "        hyperdrive:\n          - { name: primary, origin_env: DATABASE_URL }\n"},
		{"nothing", nil, false, ""},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var buf strings.Builder
			writeHyperdriveResources(&buf, testCase.bindings, testCase.detected)

			if buf.String() != testCase.want {
				t.Errorf("got %q, want %q", buf.String(), testCase.want)
			}
		})
	}
}

func TestKVToProvision(t *testing.T) {
	t.Parallel()

	got := kvToProvision([]WranglerBinding{binding("A", "", "id", ""), binding("SESSIONS", "", "", "")}, true)
	if !slices.Equal(got, []string{"app-sessions"}) {
		t.Errorf("got %v", got)
	}

	if got = kvToProvision(nil, true); !slices.Equal(got, []string{"app-cache"}) {
		t.Errorf("heuristic: got %v", got)
	}

	if got = kvToProvision(nil, false); got != nil {
		t.Errorf("nothing detected: got %v", got)
	}
}

func TestWriteQueueResources(t *testing.T) {
	t.Parallel()

	var buf strings.Builder

	writeQueueResources(&buf, nil, false)

	if buf.String() != "" {
		t.Fatalf("nothing detected must write nothing, got %q", buf.String())
	}

	writeQueueResources(&buf, []WranglerBinding{binding("Q", "", "", "")}, false)

	if want := "        queues:\n          - { name: app-queue }\n"; buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestVectorizeIndexNameAndStub(t *testing.T) {
	t.Parallel()

	if got := vectorizeIndexName(nil); got != "app-index" {
		t.Errorf("default: got %q", got)
	}

	if got := vectorizeIndexName([]WranglerBinding{binding("V", "", "", "")}); got != "app-index" {
		t.Errorf("unnamed index: got %q", got)
	}

	if got := vectorizeIndexName([]WranglerBinding{binding("V", "idx", "", "")}); got != "idx" {
		t.Errorf("named index: got %q", got)
	}

	var buf strings.Builder
	writeVectorizeStub(&buf, "idx")

	want := "        # vectorize (fill in immutable dimensions & metric, then uncomment):\n" +
		"        # vectorize:\n" +
		"        #   - { name: idx, dimensions: 1536, metric: cosine }\n"
	if buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestKVRefNameAndRefName(t *testing.T) {
	t.Parallel()

	tests := []struct{ binding, want string }{
		{"", "app-cache"},
		{"  CACHE ", "app-cache"},
		{"RATE_LIMIT", "app-rate-limit"},
		{"Sess", "app-sess"},
	}
	for _, testCase := range tests {
		if got := kvRefName(testCase.binding); got != testCase.want {
			t.Errorf("kvRefName(%q) = %q, want %q", testCase.binding, got, testCase.want)
		}
	}

	if refName("", "def") != "def" || refName("v", "def") != "v" {
		t.Error("refName must prefer the value over the default")
	}
}

func TestSecretsChecklist_SortedCopy(t *testing.T) {
	t.Parallel()

	res := newResult(func(target *Result) { target.Secrets = []string{"B", "A"} })

	got := res.SecretsChecklist()
	if !slices.Equal(got, []string{"A", "B"}) {
		t.Errorf("got %v, want sorted", got)
	}

	if !slices.Equal(res.Secrets, []string{"B", "A"}) {
		t.Errorf("SecretsChecklist must not reorder Result.Secrets, got %v", res.Secrets)
	}
}

func TestDedentBlock(t *testing.T) {
	t.Parallel()

	if got := dedentBlock("    a:\n      b\nc"); got != "  a:\n    b\nc" {
		t.Errorf("got %q", got)
	}
}
