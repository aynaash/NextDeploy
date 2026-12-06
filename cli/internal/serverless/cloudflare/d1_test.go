package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"

	"github.com/aynaash/nextdeploy/shared/config"
)

// d1TestResource is a CFD1Resource with every field spelled out.
func d1TestResource(name, migrationsDir string) config.CFD1Resource {
	return config.CFD1Resource{
		Name:            name,
		Binding:         "",
		MigrationsDir:   migrationsDir,
		LocationHint:    "",
		ReadReplication: "",
		Shared:          false,
		Protect:         false,
	}
}

// newTestD1Mock returns a d1Mock with every field spelled out.
func newTestD1Mock(existingDBs []map[string]string, appliedNames []string) *d1Mock {
	return &d1Mock{
		mu:            sync.Mutex{},
		existingDBs:   existingDBs,
		appliedNames:  appliedNames,
		createdNames:  nil,
		querySQLs:     nil,
		hasWrangler:   false,
		wranglerNames: nil,
	}
}

// writeD1MigrationFiles writes each named file with sqlBody into dir.
func writeD1MigrationFiles(t *testing.T, dir, sqlBody string, names ...string) {
	t.Helper()

	for _, name := range names {
		err := os.WriteFile(filepath.Join(dir, name), []byte(sqlBody), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
}

// --- pure helpers ------------------------------------------------------------.

func TestSortedMigrationFiles_OrdersByBasenameAndFiltersNonSQL(t *testing.T) {
	dir := t.TempDir()
	// Intentionally created out of order; .txt must be ignored.
	writeD1MigrationFiles(t, dir, "SELECT 1;", "0002_posts.sql", "0000_init.sql", "notes.txt", "0001_users.SQL")

	err := os.Mkdir(filepath.Join(dir, "0003_dir.sql"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	got, err := sortedMigrationFiles(dir)
	if err != nil {
		t.Fatalf("sortedMigrationFiles: %v", err)
	}

	bases := make([]string, 0, len(got))
	for _, path := range got {
		bases = append(bases, filepath.Base(path))
	}

	want := []string{"0000_init.sql", "0001_users.SQL", "0002_posts.sql"}
	if strings.Join(bases, ",") != strings.Join(want, ",") {
		t.Errorf("got %v, want %v", bases, want)
	}
}

func TestSortedMigrationFiles_MissingDirErrors(t *testing.T) {
	_, err := sortedMigrationFiles(filepath.Join(t.TempDir(), "does-not-exist"))
	if err == nil {
		t.Fatal("expected error for missing dir")
	}

	if !strings.Contains(err.Error(), "read migrations dir") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestSortedMigrationFiles_EmptyDirReturnsNil(t *testing.T) {
	got, err := sortedMigrationFiles(t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(got) != 0 {
		t.Errorf("expected no files, got %v", got)
	}
}

func TestPendingMigrations(t *testing.T) {
	files := []string{"/m/0000_init.sql", "/m/0001_users.sql", "/m/0002_posts.sql"}
	applied := map[string]bool{"0000_init.sql": true, "0002_posts.sql": true}

	got := pendingMigrations(files, applied)
	if len(got) != 1 || filepath.Base(got[0]) != "0001_users.sql" {
		t.Errorf("got %v, want [.../0001_users.sql]", got)
	}
}

func TestPendingMigrations_AllAppliedReturnsEmpty(t *testing.T) {
	files := []string{"/m/0000_init.sql"}

	got := pendingMigrations(files, map[string]bool{"0000_init.sql": true})
	if len(got) != 0 {
		t.Errorf("expected none pending, got %v", got)
	}
}

func TestParseAppliedMigrations(t *testing.T) {
	rows := []any{
		map[string]any{"name": "0000_init.sql"},
		map[string]any{"name": "0001_users.sql"},
		map[string]any{"name": ""},   // skipped: empty
		map[string]any{"other": "x"}, // skipped: no name
		"not-a-row",                  // skipped: wrong type
	}

	got := parseAppliedMigrations(rows)
	if len(got) != 2 || !got["0000_init.sql"] || !got["0001_users.sql"] {
		t.Errorf("got %v, want {0000_init.sql, 0001_users.sql}", got)
	}
}

func TestD1MigrationBatchSQL(t *testing.T) {
	record := "\nINSERT OR IGNORE INTO _nextdeploy_migrations (name, applied_at) VALUES ('0001_x.sql', datetime('now'));"
	cases := []struct {
		name    string
		file    string
		sqlBody string
		want    string
	}{
		{"adds missing semicolon", "0001_x.sql", "CREATE TABLE t(id)", "CREATE TABLE t(id);" + record},
		{"keeps existing semicolon", "0001_x.sql", "CREATE TABLE t(id);", "CREATE TABLE t(id);" + record},
		{"trims surrounding whitespace", "0001_x.sql", "\n  CREATE TABLE t(id);  \n\n", "CREATE TABLE t(id);" + record},
		{"empty file records only", "0001_x.sql", "   ", record},
		{
			"quotes in the name are escaped", "0001_it's.sql", "SELECT 1;",
			"SELECT 1;\nINSERT OR IGNORE INTO _nextdeploy_migrations (name, applied_at) " +
				"VALUES ('0001_it''s.sql', datetime('now'));",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := d1MigrationBatchSQL(testCase.file, testCase.sqlBody)
			if got != testCase.want {
				t.Fatalf("d1MigrationBatchSQL = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestD1MigrationsTableDDL(t *testing.T) {
	want := "CREATE TABLE IF NOT EXISTS _nextdeploy_migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL);"
	if got := d1MigrationsTableDDL(); got != want {
		t.Fatalf("d1MigrationsTableDDL = %q, want %q", got, want)
	}
}

// --- binding emission (no network) -------------------------------------------.

// d1BindingConfig is a Cloudflare config whose only binding is binding.
func d1BindingConfig(binding config.CFD1Binding) *config.CloudflareConfig {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.D1 = []config.CFD1Binding{binding}

	return cfBlock
}

func TestBuildScriptMetadata_D1BindingExplicitID(t *testing.T) {
	cfBlock := d1BindingConfig(config.CFD1Binding{Name: "DB", ID: "d1-uuid-123", Ref: ""})

	meta, err := buildScriptMetadata(cfBlock, "bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}

	got := string(raw)
	for _, frag := range []string{`"name":"DB"`, `"id":"d1-uuid-123"`, `"type":"d1"`} {
		if !strings.Contains(got, frag) {
			t.Errorf("D1 binding JSON missing %q\n%s", frag, got)
		}
	}
}

func TestBuildScriptMetadata_D1RefResolvedToID(t *testing.T) {
	cfBlock := d1BindingConfig(config.CFD1Binding{Name: "DB", ID: "", Ref: "app-db"})
	resolver := func(kind, name string) (string, bool) {
		if kind == "d1" && name == "app-db" {
			return "uuid-from-iac", true
		}

		return "", false
	}

	meta, err := buildScriptMetadata(cfBlock, "bucket", "worker.mjs", resolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}

	if !strings.Contains(string(raw), `"id":"uuid-from-iac"`) {
		t.Errorf("D1 ref→id resolution missing:\n%s", raw)
	}
}

func TestBuildScriptMetadata_D1RefUnresolvedErrors(t *testing.T) {
	cfBlock := d1BindingConfig(config.CFD1Binding{Name: "DB", ID: "", Ref: "app-db"})

	_, err := buildScriptMetadata(cfBlock, "bucket", "worker.mjs", noResolver, nil)
	if err == nil || !strings.Contains(err.Error(), `ref "app-db" not found`) {
		t.Fatalf("expected unresolved-ref error, got %v", err)
	}
}

func TestBuildScriptMetadata_D1MissingIDAndRefErrors(t *testing.T) {
	cfBlock := d1BindingConfig(config.CFD1Binding{Name: "DB", ID: "", Ref: ""})

	_, err := buildScriptMetadata(cfBlock, "bucket", "worker.mjs", noResolver, nil)
	if err == nil || !strings.Contains(err.Error(), "id or ref required") {
		t.Fatalf("expected id-or-ref error, got %v", err)
	}
}

// --- SDK-backed (httptest) ---------------------------------------------------.

// d1Mock records every query SQL the provider sends and serves the minimal CF
// envelopes the D1 endpoints need. appliedNames seeds the SELECT response so we
// can assert migration idempotency.
type d1Mock struct {
	mu            sync.Mutex
	existingDBs   []map[string]string // {uuid,name} returned by list page 1.
	appliedNames  []string            // rows returned for SELECT name FROM tracking table.
	createdNames  []string            // names POSTed to the create endpoint.
	querySQLs     []string            // every SQL executed against /query.
	hasWrangler   bool                // if true, sqlite_master query reports d1_migrations exists.
	wranglerNames []string            // names seeded in d1_migrations.
}

func (m *d1Mock) handler() http.HandlerFunc {
	return func(writer http.ResponseWriter, req *http.Request) {
		writer.Header().Set("Content-Type", "application/json")

		path := req.URL.Path
		switch {
		// list: GET /accounts/{acc}/d1/database
		case req.Method == http.MethodGet && strings.HasSuffix(path, "/d1/database"):
			page := req.URL.Query().Get("page")

			result := []map[string]string{}
			if page == "" || page == "1" {
				result = m.existingDBs
			}

			writeEnvelopeArray(writer, result)
		// create: POST /accounts/{acc}/d1/database
		case req.Method == http.MethodPost && strings.HasSuffix(path, "/d1/database"):
			m.serveCreate(writer, req)
		// query: POST /accounts/{acc}/d1/database/{id}/query
		case req.Method == http.MethodPost && strings.HasSuffix(path, "/query"):
			m.serveQuery(writer, req)
		default:
			http.Error(writer, "unexpected request: "+req.Method+" "+path, http.StatusNotFound)
		}
	}
}

func (m *d1Mock) serveCreate(writer http.ResponseWriter, req *http.Request) {
	var body struct {
		Name string `json:"name"`
	}

	err := json.NewDecoder(req.Body).Decode(&body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	m.mu.Lock()
	m.createdNames = append(m.createdNames, body.Name)
	m.mu.Unlock()
	writeEnvelopeObject(writer, map[string]string{"uuid": "new-db-uuid", "name": body.Name})
}

func (m *d1Mock) serveQuery(writer http.ResponseWriter, req *http.Request) {
	sql, err := decodeD1QuerySQL(req.Body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.querySQLs = append(m.querySQLs, sql)

	var rows []map[string]any

	switch {
	case strings.Contains(sql, "sqlite_master") && strings.Contains(sql, "d1_migrations"):
		if m.hasWrangler {
			rows = append(rows, map[string]any{"1": 1})
		}
	case strings.Contains(sql, "INSERT OR IGNORE INTO "+migrationsTable) && strings.Contains(sql, "d1_migrations"):
		m.appliedNames = append(m.appliedNames, m.wranglerNames...)
	case strings.Contains(sql, "SELECT name FROM"):
		for _, name := range m.appliedNames {
			rows = append(rows, map[string]any{"name": name})
		}
	default:
		// Any other statement succeeds with no rows.
	}

	writeQueryEnvelope(writer, rows)
}

// decodeD1QuerySQL reads the "sql" field of a D1 /query request body.
func decodeD1QuerySQL(body io.Reader) (string, error) {
	var query struct {
		SQL string `json:"sql"`
	}

	raw, err := io.ReadAll(body)
	if err != nil {
		return "", fmt.Errorf("read d1 query body: %w", err)
	}

	err = json.Unmarshal(raw, &query)
	if err != nil {
		return "", fmt.Errorf("decode d1 query body: %w", err)
	}

	return query.SQL, nil
}

// writeCFEnvelope encodes body, answering 500 if encoding fails.
func writeCFEnvelope(writer http.ResponseWriter, body map[string]any) {
	writer.Header().Set("Content-Type", "application/json")

	err := json.NewEncoder(writer).Encode(body)
	if err == nil {
		return
	}

	http.Error(writer, err.Error(), http.StatusInternalServerError)
}

func writeEnvelopeArray(w http.ResponseWriter, result any) {
	writeCFEnvelope(w, map[string]any{
		"success": true, "errors": []any{}, "messages": []any{},
		"result":      result,
		"result_info": map[string]int{"page": 1, "per_page": 100, "count": 1, "total_count": 1},
	})
}

func writeEnvelopeObject(w http.ResponseWriter, result any) {
	writeCFEnvelope(w, map[string]any{
		"success": true, "errors": []any{}, "messages": []any{}, "result": result,
	})
}

func writeQueryEnvelope(w http.ResponseWriter, rows []map[string]any) {
	if rows == nil {
		rows = []map[string]any{}
	}

	writeCFEnvelope(w, map[string]any{
		"success": true, "errors": []any{}, "messages": []any{},
		"result": []map[string]any{
			{"success": true, "meta": map[string]any{}, "results": rows},
		},
	})
}

func newD1TestProvider(t *testing.T, m *d1Mock) *CloudflareProvider {
	t.Helper()

	return newApplySliceServerProvider(t, m.handler())
}

func TestFindD1ID_ExactNameMatch(t *testing.T) {
	mock := newTestD1Mock([]map[string]string{
		{"uuid": "uuid-other", "name": "other-db"},
		{"uuid": "uuid-mine", "name": "app-db"},
	}, nil)
	provider := newD1TestProvider(t, mock)

	dbID, err := provider.findD1ID(context.Background(), "app-db")
	if err != nil {
		t.Fatalf("findD1ID: %v", err)
	}

	if dbID != "uuid-mine" {
		t.Errorf("got %q, want uuid-mine", dbID)
	}
}

func TestFindD1ID_AbsentReturnsEmpty(t *testing.T) {
	provider := newD1TestProvider(t, newTestD1Mock(nil, nil))

	dbID, err := provider.findD1ID(context.Background(), "nope")
	if err != nil {
		t.Fatalf("findD1ID: %v", err)
	}

	if dbID != "" {
		t.Errorf("got %q, want empty", dbID)
	}
}

func TestEnsureD1Database_CreatesWhenMissing(t *testing.T) {
	mock := newTestD1Mock(nil, nil)
	provider := newD1TestProvider(t, mock)

	dbID, err := provider.ensureD1Database(context.Background(), d1TestResource("app-db", ""))
	if err != nil {
		t.Fatalf("ensureD1Database: %v", err)
	}

	if dbID != "new-db-uuid" {
		t.Errorf("got id %q, want new-db-uuid", dbID)
	}

	if len(mock.createdNames) != 1 || mock.createdNames[0] != "app-db" {
		t.Errorf("expected create call for app-db, got %v", mock.createdNames)
	}
}

func TestEnsureD1Database_ReusesExisting(t *testing.T) {
	mock := newTestD1Mock([]map[string]string{{"uuid": "existing-uuid", "name": "app-db"}}, nil)
	provider := newD1TestProvider(t, mock)

	dbID, err := provider.ensureD1Database(context.Background(), d1TestResource("app-db", ""))
	if err != nil {
		t.Fatalf("ensureD1Database: %v", err)
	}

	if dbID != "existing-uuid" {
		t.Errorf("got %q, want existing-uuid", dbID)
	}

	if len(mock.createdNames) != 0 {
		t.Errorf("should not create when DB exists, got %v", mock.createdNames)
	}
}

func TestApplyD1Migrations_AppliesOnlyPending(t *testing.T) {
	dir := t.TempDir()
	writeD1MigrationFiles(t, dir, "CREATE TABLE t(id);", "0000_init.sql", "0001_users.sql")
	// 0000 already applied → only 0001 should run + get recorded.
	mock := newTestD1Mock(nil, []string{"0000_init.sql"})
	provider := newD1TestProvider(t, mock)

	decl := d1TestResource("app-db", dir)

	err := provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
	if err != nil {
		t.Fatalf("applyD1Migrations: %v", err)
	}

	joined := strings.Join(mock.querySQLs, "\n")
	if !strings.Contains(joined, "CREATE TABLE IF NOT EXISTS "+migrationsTable) {
		t.Errorf("tracking table not ensured:\n%s", joined)
	}
	// Recording is now folded into the migration's own batch (apply + record in
	// one query) so a crash can't leave it applied-but-unrecorded. Exactly one
	// tracking INSERT — for the single pending migration, not the already-applied one.
	inserts := strings.Count(joined, "INSERT OR IGNORE INTO "+migrationsTable)
	if inserts != 1 {
		t.Errorf("expected exactly 1 migration recorded, got %d\n%s", inserts, joined)
	}
	// Apply + record must ride in the SAME query (atomicity is the whole point).
	var recordingQuery string

	for _, query := range mock.querySQLs {
		if strings.Contains(query, "INSERT OR IGNORE INTO "+migrationsTable) {
			recordingQuery = query
		}
	}

	if !strings.Contains(recordingQuery, "CREATE TABLE t(id);") {
		t.Errorf("record INSERT is not batched with the migration DDL:\n%s", recordingQuery)
	}
}

func TestApplyD1Migrations_UpToDateRunsNoMigration(t *testing.T) {
	dir := t.TempDir()
	writeD1MigrationFiles(t, dir, "CREATE TABLE t(id);", "0000_init.sql")

	mock := newTestD1Mock(nil, []string{"0000_init.sql"})
	provider := newD1TestProvider(t, mock)

	decl := d1TestResource("app-db", dir)

	err := provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
	if err != nil {
		t.Fatalf("applyD1Migrations: %v", err)
	}

	if strings.Contains(strings.Join(mock.querySQLs, "\n"), "VALUES (") {
		t.Fatalf("an applied migration must not be replayed: %v", mock.querySQLs)
	}
}

func TestApplyD1Migrations_AdoptsWranglerMigrations(t *testing.T) {
	dir := t.TempDir()
	writeD1MigrationFiles(t, dir, "CREATE TABLE t(id);", "0000_init.sql", "0001_add_table.sql")
	// Wrangler previously applied 0000_init.sql.
	mock := newTestD1Mock(nil, nil)
	mock.hasWrangler = true
	mock.wranglerNames = []string{"0000_init.sql"}
	provider := newD1TestProvider(t, mock)

	decl := d1TestResource("app-db", dir)

	err := provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
	if err != nil {
		t.Fatalf("applyD1Migrations: %v", err)
	}

	joined := strings.Join(mock.querySQLs, "\n")
	if !strings.Contains(joined, "SELECT 1 FROM sqlite_master WHERE type='table' AND name='d1_migrations'") {
		t.Errorf("expected check for wrangler migrations table:\n%s", joined)
	}

	if !strings.Contains(joined, "INSERT OR IGNORE INTO _nextdeploy_migrations (name, applied_at) SELECT name, COALESCE(applied_at, datetime('now')) FROM d1_migrations WHERE name IS NOT NULL;") {
		t.Errorf("expected adoption query from d1_migrations:\n%s", joined)
	}
	// 0000_init.sql was adopted, so only 0001_add_table.sql should have been applied.
	if strings.Contains(joined, "INSERT OR IGNORE INTO _nextdeploy_migrations (name, applied_at) VALUES ('0000_init.sql'") {
		t.Errorf("0000_init.sql should not have been replayed:\n%s", joined)
	}

	if !strings.Contains(joined, "INSERT OR IGNORE INTO _nextdeploy_migrations (name, applied_at) VALUES ('0001_add_table.sql'") {
		t.Errorf("0001_add_table.sql was not applied:\n%s", joined)
	}
}

func TestApplyD1Migrations_NoFilesIsNoop(t *testing.T) {
	mock := newTestD1Mock(nil, nil)
	provider := newD1TestProvider(t, mock)

	decl := d1TestResource("app-db", t.TempDir())

	err := provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
	if err != nil {
		t.Fatalf("applyD1Migrations: %v", err)
	}

	if len(mock.querySQLs) != 0 {
		t.Errorf("no SQL should run for empty migrations dir, got %v", mock.querySQLs)
	}
}

func TestApplyD1Migrations_UnreadableFileErrors(t *testing.T) {
	dir := t.TempDir()

	err := os.Symlink(filepath.Join(dir, "missing-target"), filepath.Join(dir, "0000_broken.sql"))
	if err != nil {
		t.Fatal(err)
	}

	provider := newD1TestProvider(t, newTestD1Mock(nil, nil))
	decl := d1TestResource("app-db", dir)

	err = provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
	if err == nil || !strings.Contains(err.Error(), "read migration 0000_broken.sql") {
		t.Fatalf("expected a read-migration error, got %v", err)
	}
}

func TestApplyD1Migrations_MissingDirErrors(t *testing.T) {
	provider := newD1TestProvider(t, newTestD1Mock(nil, nil))
	decl := d1TestResource("app-db", filepath.Join(t.TempDir(), "absent"))

	err := provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
	if err == nil || !strings.Contains(err.Error(), "read migrations dir") {
		t.Fatalf("expected a read-dir error, got %v", err)
	}
}

func TestPlanD1_CreateWhenMissing(t *testing.T) {
	dir := t.TempDir()
	writeD1MigrationFiles(t, dir, "SELECT 1;", "0000_init.sql")
	provider := newD1TestProvider(t, newTestD1Mock(nil, nil))

	item, err := provider.planD1(context.Background(), d1TestResource("app-db", dir))
	if err != nil {
		t.Fatalf("planD1: %v", err)
	}

	if item.Action != PlanCreate || item.Kind != "d1" {
		t.Errorf("got %+v, want create/d1", item)
	}

	if !strings.Contains(item.Detail, "1 migration file") {
		t.Errorf("detail missing migration count: %q", item.Detail)
	}
}

func TestPlanD1_NoOpWhenExists(t *testing.T) {
	provider := newD1TestProvider(t, newTestD1Mock([]map[string]string{{"uuid": "u", "name": "app-db"}}, nil))

	item, err := provider.planD1(context.Background(), d1TestResource("app-db", ""))
	if err != nil {
		t.Fatalf("planD1: %v", err)
	}

	if item.Action != PlanNoOp {
		t.Errorf("got %v, want no-op", item.Action)
	}
}

func TestPlanD1_NameRequired(t *testing.T) {
	provider := newD1TestProvider(t, newTestD1Mock(nil, nil))

	_, err := provider.planD1(context.Background(), d1TestResource("", ""))
	if err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("expected name-required error, got %v", err)
	}
}

// --- scripted D1 server for error paths and read-only planning ---------------.

// d1ScriptedServer is a D1 fake whose every endpoint can be told to fail, and
// whose tables are declared up front, for exercising error paths.
type d1ScriptedServer struct {
	mu           sync.Mutex
	listStatus   int                 // 0 → 200 with no databases.
	createStatus int                 // 0 → 200.
	editStatus   int                 // 0 → 200.
	failQuery    string              // a /query whose SQL contains this fails with 500.
	tables       map[string][]string // table → migration names it holds.
	requests     []string            // "METHOD path" (plus the SQL for queries).
}

func newD1ScriptedServer(tables map[string][]string) *d1ScriptedServer {
	return &d1ScriptedServer{
		mu:           sync.Mutex{},
		listStatus:   0,
		createStatus: 0,
		editStatus:   0,
		failQuery:    "",
		tables:       tables,
		requests:     nil,
	}
}

func (s *d1ScriptedServer) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	switch {
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/d1/database"):
		s.record("GET list")
		replyD1ScriptedStatus(writer, s.listStatus, func() { writeEnvelopeArray(writer, []map[string]string{}) })
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/d1/database"):
		s.record("POST create")
		replyD1ScriptedStatus(writer, s.createStatus, func() {
			writeEnvelopeObject(writer, map[string]string{"uuid": "scripted-uuid", "name": "x"})
		})
	case req.Method == http.MethodPatch:
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)

			return
		}

		s.record("PATCH " + req.URL.Path + " " + string(body))
		replyD1ScriptedStatus(writer, s.editStatus, func() { writeEnvelopeObject(writer, map[string]string{"uuid": "x"}) })
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/query"):
		s.serveQuery(writer, req)
	default:
		http.Error(writer, "unexpected request: "+req.Method+" "+req.URL.Path, http.StatusNotFound)
	}
}

func replyD1ScriptedStatus(writer http.ResponseWriter, status int, onOK func()) {
	if status != 0 && status != http.StatusOK {
		writeApplySliceJSON(writer, status, applySliceErrorEnvelope(7500, "scripted failure"))

		return
	}

	onOK()
}

func (s *d1ScriptedServer) record(entry string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requests = append(s.requests, entry)
}

func (s *d1ScriptedServer) joinedRequests() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return strings.Join(s.requests, "\n")
}

func (s *d1ScriptedServer) serveQuery(writer http.ResponseWriter, req *http.Request) {
	sql, err := decodeD1QuerySQL(req.Body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	s.record("QUERY " + sql)

	if s.failQuery != "" && strings.Contains(sql, s.failQuery) {
		writeApplySliceJSON(writer, http.StatusInternalServerError, applySliceErrorEnvelope(7500, "query failed"))

		return
	}

	var rows []map[string]any

	for table, names := range s.tables {
		switch sql {
		case "SELECT 1 FROM sqlite_master WHERE type='table' AND name='" + table + "' LIMIT 1;":
			rows = append(rows, map[string]any{"1": 1})
		case "SELECT name FROM " + table + ";":
			for _, name := range names {
				rows = append(rows, map[string]any{"name": name})
			}
		default:
			// Other statements succeed with no rows.
		}
	}

	writeQueryEnvelope(writer, rows)
}

func TestEnsureD1Database_CreateWithLocationHintAndReadReplication(t *testing.T) {
	srv := newD1ScriptedServer(nil)
	provider := newApplySliceServerProvider(t, srv)
	provider.provisioned = newResourceMap()

	decl := d1TestResource("app-db", "")
	decl.LocationHint = "weur"
	decl.ReadReplication = "auto"

	dbID, err := provider.ensureD1Database(context.Background(), decl)
	if err != nil {
		t.Fatalf("ensureD1Database: %v", err)
	}

	if dbID != "scripted-uuid" {
		t.Fatalf("got %q, want scripted-uuid", dbID)
	}

	joined := srv.joinedRequests()
	if !strings.Contains(joined, "POST create") {
		t.Fatalf("expected a create call, got:\n%s", joined)
	}

	if !strings.Contains(joined, "PATCH ") || !strings.Contains(joined, `"mode":"auto"`) {
		t.Fatalf("expected read replication to be set to auto, got:\n%s", joined)
	}

	if !provider.provisioned.created["d1:app-db"] {
		t.Fatal("a database created this run must be marked as created")
	}
}

func TestEnsureD1Database_ErrorPaths(t *testing.T) {
	cases := []struct {
		name      string
		configure func(srv *d1ScriptedServer, decl *config.CFD1Resource, tmp string)
		wantErr   string
	}{
		{
			name:      "list fails",
			configure: func(srv *d1ScriptedServer, _ *config.CFD1Resource, _ string) { srv.listStatus = http.StatusForbidden },
			wantErr:   "list d1 databases:",
		},
		{
			name: "create fails",
			configure: func(srv *d1ScriptedServer, _ *config.CFD1Resource, _ string) {
				srv.createStatus = http.StatusBadRequest
			},
			wantErr: `create d1 database "app-db"`,
		},
		{
			name: "read replication fails",
			configure: func(srv *d1ScriptedServer, decl *config.CFD1Resource, _ string) {
				srv.editStatus = http.StatusBadRequest
				decl.ReadReplication = "auto"
			},
			wantErr: `d1 "app-db" read_replication=auto`,
		},
		{
			name: "migrations fail",
			configure: func(_ *d1ScriptedServer, decl *config.CFD1Resource, tmp string) {
				decl.MigrationsDir = filepath.Join(tmp, "absent")
			},
			wantErr: `d1 "app-db" migrations: read migrations dir`,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			srv := newD1ScriptedServer(nil)
			decl := d1TestResource("app-db", "")
			testCase.configure(srv, &decl, t.TempDir())

			provider := newApplySliceServerProvider(t, srv)

			_, err := provider.ensureD1Database(context.Background(), decl)
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("expected error containing %q, got %v", testCase.wantErr, err)
			}
		})
	}
}

func TestFindD1ID_NotFoundIsAbsentButOtherErrorsPropagate(t *testing.T) {
	notFound := newD1ScriptedServer(nil)
	notFound.listStatus = http.StatusNotFound

	dbID, err := newApplySliceServerProvider(t, notFound).findD1ID(context.Background(), "app-db")
	if err != nil || dbID != "" {
		t.Fatalf("a 404 list means no database: got %q, %v", dbID, err)
	}

	forbidden := newD1ScriptedServer(nil)
	forbidden.listStatus = http.StatusForbidden

	_, err = newApplySliceServerProvider(t, forbidden).findD1ID(context.Background(), "app-db")
	if err == nil || !strings.Contains(err.Error(), `page d1 databases named "app-db"`) {
		t.Fatalf("expected a wrapped list error, got %v", err)
	}
}

func TestApplyD1Migrations_QueryFailures(t *testing.T) {
	cases := []struct {
		name      string
		failQuery string
		wantErr   string
	}{
		{"tracking table", "CREATE TABLE IF NOT EXISTS", "ensure migrations table"},
		{"wrangler check", "name='d1_migrations'", "adopt wrangler migrations: check for wrangler migrations table"},
		{"wrangler copy", "COALESCE", "adopt wrangler migrations: copy wrangler migrations"},
		{"applied list", "SELECT name FROM _nextdeploy_migrations", "read applied migrations"},
		{"migration body", "CREATE TABLE t(id)", "apply migration 0000_init.sql"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			writeD1MigrationFiles(t, dir, "CREATE TABLE t(id);", "0000_init.sql")

			srv := newD1ScriptedServer(map[string][]string{wranglerMigrationsTable: nil})
			srv.failQuery = testCase.failQuery
			provider := newApplySliceServerProvider(t, srv)
			decl := d1TestResource("app-db", dir)

			err := provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("expected error containing %q, got %v", testCase.wantErr, err)
			}
		})
	}
}

func TestQueryAppliedMigrationsReadOnly(t *testing.T) {
	cases := []struct {
		name      string
		tables    map[string][]string
		failQuery string
		want      []string
		wantErr   bool
	}{
		{name: "no tracking tables", tables: nil, failQuery: "", want: nil, wantErr: false},
		{
			name:      "nextdeploy table only",
			tables:    map[string][]string{migrationsTable: {"0000_init.sql"}},
			failQuery: "",
			want:      []string{"0000_init.sql"},
			wantErr:   false,
		},
		{
			name: "both tables are merged",
			tables: map[string][]string{
				migrationsTable:         {"0001_users.sql"},
				wranglerMigrationsTable: {"0000_init.sql"},
			},
			failQuery: "",
			want:      []string{"0000_init.sql", "0001_users.sql"},
			wantErr:   false,
		},
		{
			name:      "wrangler query failure is ignored",
			tables:    map[string][]string{wranglerMigrationsTable: {"0000_init.sql"}},
			failQuery: "SELECT name FROM d1_migrations",
			want:      nil,
			wantErr:   false,
		},
		{
			name:      "catalog failure is an error",
			tables:    nil,
			failQuery: "sqlite_master",
			want:      nil,
			wantErr:   true,
		},
		{
			name:      "recorded list failure is an error",
			tables:    map[string][]string{migrationsTable: {"0000_init.sql"}},
			failQuery: "SELECT name FROM _nextdeploy_migrations",
			want:      nil,
			wantErr:   true,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			srv := newD1ScriptedServer(testCase.tables)
			srv.failQuery = testCase.failQuery
			provider := newApplySliceServerProvider(t, srv)

			got, err := provider.queryAppliedMigrationsReadOnly(context.Background(), "db-uuid")
			if testCase.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %v", got)
				}

				return
			}

			if err != nil {
				t.Fatalf("queryAppliedMigrationsReadOnly: %v", err)
			}

			if len(got) != len(testCase.want) {
				t.Fatalf("got %v, want %v", got, testCase.want)
			}

			for _, name := range testCase.want {
				if !got[name] {
					t.Fatalf("missing %q in %v", name, got)
				}
			}

			if strings.Contains(srv.joinedRequests(), "CREATE TABLE") {
				t.Fatal("read-only planning must never create tables")
			}
		})
	}
}

func TestD1Exec_WrapsAPIErrors(t *testing.T) {
	srv := newD1ScriptedServer(nil)
	srv.failQuery = "SELECT"
	provider := newApplySliceServerProvider(t, srv)

	err := provider.d1Exec(context.Background(), "db-uuid", "SELECT 1;")
	if err == nil || !strings.Contains(err.Error(), "d1 query on db-uuid") {
		t.Fatalf("expected a wrapped query error, got %v", err)
	}

	if !isCFStatus(err, http.StatusInternalServerError) {
		t.Fatalf("the API error must stay inspectable through the wrap: %v", err)
	}
}

// isCFStatus reports whether err wraps a Cloudflare API error with status.
func isCFStatus(err error, status int) bool {
	var apiErr *cloudflare.Error
	if !errors.As(err, &apiErr) {
		return false
	}

	return apiErr.StatusCode == status
}
