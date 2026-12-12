package cloudflare

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// d1ProgressFake is a D1 /query endpoint that keeps the two NextDeploy
// bookkeeping tables, logs each user statement it runs, and fails a query
// that contains failOn while failures is above zero. A failed query changes
// nothing, as if D1 rolled the request back.
type d1ProgressFake struct {
	mu       sync.Mutex
	applied  map[string]bool
	progress map[string][]d1ProgressRow
	ran      []string
	failOn   string
	failures int
}

// d1ProgressRow is one row of the per-statement progress table.
type d1ProgressRow struct {
	stmt int
	hash string
}

func newD1ProgressFake() *d1ProgressFake {
	return &d1ProgressFake{
		mu: sync.Mutex{}, applied: map[string]bool{}, progress: map[string][]d1ProgressRow{},
		ran: nil, failOn: "", failures: 0,
	}
}

var (
	d1FakeProgressInsert = regexp.MustCompile(
		`INSERT OR IGNORE INTO _nextdeploy_migration_progress \(name, stmt, file_sha256, applied_at\) ` +
			`VALUES \('([^']*)', (\d+), '([0-9a-f]+)'`)
	d1FakeAppliedInsert = regexp.MustCompile(
		`INSERT OR IGNORE INTO _nextdeploy_migrations \(name, applied_at\) VALUES \('([^']*)'`)
	d1FakeProgressSelect = regexp.MustCompile(
		`SELECT stmt, file_sha256 FROM _nextdeploy_migration_progress WHERE name = '([^']*)'`)
)

func (f *d1ProgressFake) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	sql, err := decodeD1QuerySQL(req.Body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.failOn != "" && f.failures > 0 && strings.Contains(sql, f.failOn) {
		f.failures--

		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusBadRequest)

		_, err = io.WriteString(writer,
			`{"success":false,"errors":[{"code":7500,"message":"statement failed"}],"messages":[],"result":null}`)
		if err != nil {
			f.ran = append(f.ran, "WRITE-ERROR "+err.Error())
		}

		return
	}

	writeQueryEnvelope(writer, f.run(sql))
}

// run applies one successful query to the fake's state and returns its rows.
func (f *d1ProgressFake) run(sql string) []map[string]any {
	var rows []map[string]any

	switch {
	case strings.HasPrefix(sql, "SELECT 1 FROM sqlite_master"):
		// Neither table "exists" for the wrangler check.
	case strings.HasPrefix(sql, "SELECT name FROM _nextdeploy_migrations"):
		for name := range f.applied {
			rows = append(rows, map[string]any{"name": name})
		}
	case d1FakeProgressSelect.MatchString(sql):
		name := d1FakeProgressSelect.FindStringSubmatch(sql)[1]
		for _, row := range f.progress[name] {
			rows = append(rows, map[string]any{"stmt": row.stmt, "file_sha256": row.hash})
		}
	case strings.HasPrefix(sql, "CREATE TABLE IF NOT EXISTS _nextdeploy_"):
	default:
		f.runUserQuery(sql)
	}

	return rows
}

// runUserQuery logs the user statement of a query and records the
// bookkeeping inserts and deletes it carries.
func (f *d1ProgressFake) runUserQuery(sql string) {
	if before, _, ok := strings.Cut(sql, ";\nINSERT OR IGNORE INTO _nextdeploy_migration_progress"); ok {
		f.ran = append(f.ran, before)
	}

	if match := d1FakeProgressInsert.FindStringSubmatch(sql); match != nil {
		stmt, err := strconv.Atoi(match[2])
		if err == nil {
			f.progress[match[1]] = append(f.progress[match[1]], d1ProgressRow{stmt: stmt, hash: match[3]})
		}
	}

	if match := d1FakeAppliedInsert.FindStringSubmatch(sql); match != nil {
		f.applied[match[1]] = true
		delete(f.progress, match[1])
	}
}

// d1ProgressMigration is a migration with three statements; the second is a
// trigger whose body holds semicolons.
const d1ProgressMigration = "CREATE TABLE a(id INTEGER);\n" +
	"CREATE TRIGGER a_log AFTER INSERT ON a BEGIN\n  INSERT INTO b VALUES (1);\n  UPDATE b SET x = 2;\nEND;\n" +
	"CREATE TABLE c(note TEXT DEFAULT 'x;y');\n"

func applyD1ProgressMigration(t *testing.T, fake *d1ProgressFake, dir string) error {
	t.Helper()

	provider := newApplySliceServerProvider(t, fake)
	decl := d1TestResource("app-db", dir)

	return provider.applyD1Migrations(context.Background(), "db-uuid", &decl)
}

// A migration that fails halfway resumes at the failed statement on the next
// deploy: statements that ran are not run again, and it is recorded as
// applied only once every statement has run.
func TestApplyD1Migrations_ResumesAfterMidFileFailure(t *testing.T) {
	dir := t.TempDir()
	writeD1MigrationFiles(t, dir, d1ProgressMigration, "0000_init.sql")

	fake := newD1ProgressFake()
	fake.failOn, fake.failures = "CREATE TABLE c", 1

	err := applyD1ProgressMigration(t, fake, dir)
	if err == nil || !strings.Contains(err.Error(), "statement 3 of 3") {
		t.Fatalf("first deploy: err = %v, want a failure at statement 3 of 3", err)
	}

	if fake.applied["0000_init.sql"] {
		t.Fatal("a half-applied migration must not be recorded as applied")
	}

	err = applyD1ProgressMigration(t, fake, dir)
	if err != nil {
		t.Fatalf("second deploy: %v", err)
	}

	want := []string{
		"CREATE TABLE a(id INTEGER)",
		"CREATE TRIGGER a_log AFTER INSERT ON a BEGIN\n  INSERT INTO b VALUES (1);\n  UPDATE b SET x = 2;\nEND",
		"CREATE TABLE c(note TEXT DEFAULT 'x;y')",
	}
	if strings.Join(fake.ran, "\n--\n") != strings.Join(want, "\n--\n") {
		t.Fatalf("statements run:\n%q\nwant each once, in order:\n%q", fake.ran, want)
	}

	if !fake.applied["0000_init.sql"] || len(fake.progress["0000_init.sql"]) != 0 {
		t.Fatalf("applied = %v, progress = %v; want recorded and progress cleared", fake.applied, fake.progress)
	}

	// A third deploy runs nothing.
	fake.ran = nil

	err = applyD1ProgressMigration(t, fake, dir)
	if err != nil || len(fake.ran) != 0 {
		t.Fatalf("third deploy: err = %v, ran = %q; want nothing run", err, fake.ran)
	}
}

// Editing a migration after part of it ran would apply a mix of two files, so
// it is refused with a message that says what to do.
func TestApplyD1Migrations_RefusesChangedPartlyAppliedFile(t *testing.T) {
	dir := t.TempDir()
	writeD1MigrationFiles(t, dir, d1ProgressMigration, "0000_init.sql")

	fake := newD1ProgressFake()
	fake.failOn, fake.failures = "CREATE TABLE c", 1

	err := applyD1ProgressMigration(t, fake, dir)
	if err == nil {
		t.Fatal("first deploy should fail at statement 3")
	}

	edited := strings.Replace(d1ProgressMigration, "'x;y'", "'z'", 1)

	err = os.WriteFile(filepath.Join(dir, "0000_init.sql"), []byte(edited), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	ranBefore := len(fake.ran)

	err = applyD1ProgressMigration(t, fake, dir)
	if err == nil || !strings.Contains(err.Error(), "changed since") || !strings.Contains(err.Error(), "2 of its statements") {
		t.Fatalf("err = %v, want a refusal naming the partial apply", err)
	}

	if len(fake.ran) != ranBefore {
		t.Fatalf("a changed file must run nothing, ran %q", fake.ran[ranBefore:])
	}
}
