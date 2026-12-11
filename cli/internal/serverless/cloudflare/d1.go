package cloudflare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/d1"
	"github.com/cloudflare/cloudflare-go/v6/packages/pagination"
)

// migrationsTable is the bookkeeping table NextDeploy maintains inside each D1
// database to make migrations idempotent. Forward-only: a file is applied once,
// its basename recorded here, and skipped on every subsequent deploy.
const migrationsTable = "_nextdeploy_migrations"

// migrationProgressTable records each statement of a migration file as it
// runs. D1 rejects BEGIN/COMMIT, so a file cannot run in one transaction: a
// file that fails partway resumes at the failed statement on the next deploy,
// and its rows are deleted once the whole file is recorded in migrationsTable.
const migrationProgressTable = "_nextdeploy_migration_progress"

// wranglerMigrationsTable is the table Wrangler uses to track D1 migrations.
// When adopting an existing D1 database, NextDeploy reads applied migrations from
// this table into _nextdeploy_migrations so existing migrations are not replayed.
const wranglerMigrationsTable = "d1_migrations"

// errD1MigrationChanged refuses a migration file edited after part of it ran.
var errD1MigrationChanged = errors.New("migration was partly applied")

// ensureD1Database creates a D1 database with decl.Name if one doesn't already
// exist (name is unique per account), then applies any pending migrations from
// decl.MigrationsDir. Returns the database UUID for binding resolution.
func (p *CloudflareProvider) ensureD1Database(ctx context.Context, decl *config.CFD1Resource) (string, error) {
	dbID, err := p.findD1ID(ctx, decl.Name)
	if err != nil {
		return "", fmt.Errorf("list d1 databases: %w", err)
	}

	if dbID == "" {
		dbID, err = p.createD1Database(ctx, decl)
		if err != nil {
			return "", err
		}
	} else {
		p.log.Info("D1 database already exists: %s (uuid=%s)", decl.Name, dbID)
	}

	if decl.ReadReplication != "" {
		err = p.applyD1ReadReplication(ctx, dbID, decl)
		if err != nil {
			return "", err
		}
	}

	if decl.MigrationsDir != "" {
		err = p.applyD1Migrations(ctx, dbID, decl)
		if err != nil {
			return "", fmt.Errorf("d1 %q migrations: %w", decl.Name, err)
		}
	}

	return dbID, nil
}

// createD1Database creates the database described by decl and records it as
// created this run. Returns the new database UUID.
func (p *CloudflareProvider) createD1Database(ctx context.Context, decl *config.CFD1Resource) (string, error) {
	params := d1.DatabaseNewParams{
		AccountID: cloudflare.F(p.accountID),
		Name:      cloudflare.F(decl.Name),
	}
	if decl.LocationHint != "" {
		params.PrimaryLocationHint = cloudflare.F(d1.DatabaseNewParamsPrimaryLocationHint(decl.LocationHint))
	}

	created, err := p.cf.D1.Database.New(ctx, params)
	if err != nil {
		return "", fmt.Errorf("create d1 database %q: %w", decl.Name, err)
	}

	p.markCreated("d1", decl.Name)
	p.log.Info("D1 database created: %s (uuid=%s)", decl.Name, created.UUID)

	return created.UUID, nil
}

// applyD1ReadReplication sets the database's read replication mode to
// decl.ReadReplication ("auto" | "disabled").
func (p *CloudflareProvider) applyD1ReadReplication(ctx context.Context, dbID string, decl *config.CFD1Resource) error {
	_, err := p.cf.D1.Database.Edit(ctx, dbID, d1.DatabaseEditParams{
		AccountID: cloudflare.F(p.accountID),
		ReadReplication: cloudflare.F(d1.DatabaseEditParamsReadReplication{
			Mode: cloudflare.F(d1.DatabaseEditParamsReadReplicationMode(decl.ReadReplication)),
		}),
	})
	if err != nil {
		return fmt.Errorf("d1 %q read_replication=%s: %w", decl.Name, decl.ReadReplication, err)
	}

	p.log.Info("D1 %s: read_replication=%s", decl.Name, decl.ReadReplication)

	return nil
}

// findD1ID returns the UUID of the D1 database named name, or "" if none.
// The List endpoint accepts a name filter but still returns prefix matches,
// so we compare exactly.
func (p *CloudflareProvider) findD1ID(ctx context.Context, name string) (string, error) {
	iter := p.cf.D1.Database.ListAutoPaging(ctx, d1.DatabaseListParams{
		AccountID: cloudflare.F(p.accountID),
		Name:      cloudflare.F(name),
	})
	for iter.Next() {
		db := iter.Current()
		if db.Name == name {
			return db.UUID, nil
		}
	}

	err := iter.Err()
	if err != nil {
		var apiErr *cloudflare.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			return "", nil
		}

		return "", fmt.Errorf("page d1 databases named %q: %w", name, err)
	}

	return "", nil
}

// applyD1Migrations applies the *.sql files in decl.MigrationsDir that haven't
// been recorded yet, in lexical order, then records each. Each file is sent as
// a single semicolon-batched query (D1's /query runs multi-statement SQL).
func (p *CloudflareProvider) applyD1Migrations(ctx context.Context, dbID string, decl *config.CFD1Resource) error {
	files, err := sortedMigrationFiles(decl.MigrationsDir)
	if err != nil {
		return err
	}

	if len(files) == 0 {
		p.log.Info("D1 %s: no .sql migrations in %s", decl.Name, decl.MigrationsDir)

		return nil
	}

	err = p.d1Exec(ctx, dbID, d1MigrationsTableDDL())
	if err != nil {
		return fmt.Errorf("ensure migrations table: %w", err)
	}

	err = p.d1Exec(ctx, dbID, d1MigrationProgressDDL())
	if err != nil {
		return fmt.Errorf("ensure migrations table: %w", err)
	}

	err = p.adoptWranglerMigrations(ctx, dbID, decl.Name)
	if err != nil {
		return fmt.Errorf("adopt wrangler migrations: %w", err)
	}

	applied, err := p.queryAppliedMigrations(ctx, dbID)
	if err != nil {
		return fmt.Errorf("read applied migrations: %w", err)
	}

	pending := pendingMigrations(files, applied)
	if len(pending) == 0 {
		p.log.Info("D1 %s: migrations up to date (%d applied)", decl.Name, len(applied))

		return nil
	}

	for _, path := range pending {
		err = p.applyD1MigrationFile(ctx, dbID, decl.Name, path)
		if err != nil {
			return err
		}
	}

	return nil
}

// applyD1MigrationFile runs one migration file a statement at a time. Each
// statement goes in the same request as the progress row that records it,
// and the file is recorded as applied once its last statement has run, so a
// file that fails partway resumes at the failed statement on the next deploy
// instead of running its earlier statements again. A file edited after part
// of it ran is refused: running the rest would apply a mix of two files.
func (p *CloudflareProvider) applyD1MigrationFile(ctx context.Context, dbID, dbName, path string) error {
	name := filepath.Base(path)

	sqlBytes, err := os.ReadFile(path) // #nosec G304 — migration path from the configured dir
	if err != nil {
		return fmt.Errorf("read migration %s: %w", name, err)
	}

	statements := splitSQLStatements(string(sqlBytes))
	fileSum := sha256.Sum256(sqlBytes)
	fileHash := hex.EncodeToString(fileSum[:])

	done, err := p.queryMigrationProgress(ctx, dbID, name, fileHash)
	if err != nil {
		return err
	}

	for idx, statement := range statements {
		if done[idx] {
			continue
		}

		err = p.d1Exec(ctx, dbID, statement+";\n"+d1MigrationProgressInsert(name, idx, fileHash))
		if err != nil {
			return fmt.Errorf("apply migration %s statement %d of %d (the next deploy resumes here; "+
				"statements before it are recorded and will not run again): %w", name, idx+1, len(statements), err)
		}
	}

	err = p.d1Exec(ctx, dbID, d1MigrationRecordSQL(name))
	if err != nil {
		return fmt.Errorf("record migration %s: %w", name, err)
	}

	p.log.Info("D1 %s: applied migration %s (%d statement(s))", dbName, name, len(statements))

	return nil
}

// queryMigrationProgress returns the statement indexes of name that already
// ran, or errD1MigrationChanged when they ran from a different file.
func (p *CloudflareProvider) queryMigrationProgress(
	ctx context.Context, dbID, name, fileHash string,
) (map[int]bool, error) {
	page, err := p.d1Query(ctx, dbID, fmt.Sprintf(
		"SELECT stmt, file_sha256 FROM %s WHERE name = %s;", migrationProgressTable, sqlQuote(name)))
	if err != nil {
		return nil, fmt.Errorf("read progress of migration %s: %w", name, err)
	}

	done := map[int]bool{}

	for i := range page.Result {
		for _, row := range page.Result[i].Results {
			columns, isObject := row.(map[string]any)
			if !isObject {
				continue
			}

			hash, isString := columns["file_sha256"].(string)
			if !isString || hash != fileHash {
				return nil, fmt.Errorf("%w: %s ran %d of its statements, then the file changed since. "+
					"Restore the file as it was, or finish the migration by hand and delete its rows from %s",
					errD1MigrationChanged, name, countProgressRows(page), migrationProgressTable)
			}

			if stmt, isNumber := columns["stmt"].(float64); isNumber {
				done[int(stmt)] = true
			}
		}
	}

	return done, nil
}

// countProgressRows counts the rows of every result set in page.
func countProgressRows(page *pagination.SinglePage[d1.QueryResult]) int {
	count := 0
	for i := range page.Result {
		count += len(page.Result[i].Results)
	}

	return count
}

// d1MigrationsTableDDL creates the tracking table if it is missing.
func d1MigrationsTableDDL() string {
	return fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL);", migrationsTable)
}

// d1MigrationProgressDDL creates the per-statement progress table.
func d1MigrationProgressDDL() string {
	return fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (name TEXT NOT NULL, stmt INTEGER NOT NULL, "+
		"file_sha256 TEXT NOT NULL, applied_at TEXT NOT NULL, PRIMARY KEY (name, stmt));", migrationProgressTable)
}

// d1MigrationProgressInsert records that statement stmt of name has run.
func d1MigrationProgressInsert(name string, stmt int, fileHash string) string {
	return fmt.Sprintf(
		"INSERT OR IGNORE INTO %s (name, stmt, file_sha256, applied_at) VALUES (%s, %d, %s, datetime('now'));",
		migrationProgressTable, sqlQuote(name), stmt, sqlQuote(fileHash))
}

// d1MigrationRecordSQL records name as applied and drops its progress rows.
func d1MigrationRecordSQL(name string) string {
	return fmt.Sprintf(
		"INSERT OR IGNORE INTO %s (name, applied_at) VALUES (%s, datetime('now'));\nDELETE FROM %s WHERE name = %s;",
		migrationsTable, sqlQuote(name), migrationProgressTable, sqlQuote(name))
}

// sqlQuote renders s as a single-quoted SQL string literal, doubling embedded
// quotes. Migration names are operator-controlled filenames, but we escape
// rather than trust them.
func sqlQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// d1Query runs sql against the database and returns the raw result page.
func (p *CloudflareProvider) d1Query(
	ctx context.Context, dbID, sql string,
) (*pagination.SinglePage[d1.QueryResult], error) {
	page, err := p.cf.D1.Database.Query(ctx, dbID, d1.DatabaseQueryParams{
		AccountID: cloudflare.F(p.accountID),
		Body:      d1.DatabaseQueryParamsBodyD1SingleQuery{Sql: cloudflare.F(sql)},
	})
	if err != nil {
		return nil, fmt.Errorf("d1 query on %s: %w", dbID, err)
	}

	return page, nil
}

// d1Exec runs a (possibly multi-statement) SQL string against the database.
func (p *CloudflareProvider) d1Exec(ctx context.Context, dbID, sql string) error {
	_, err := p.d1Query(ctx, dbID, sql)

	return err
}

// adoptWranglerMigrations backfills applied migrations from Wrangler's tracking
// table (d1_migrations) into _nextdeploy_migrations when adopting an existing
// database. This prevents NextDeploy from replaying migrations that Wrangler
// already executed (e.g. 0000_init.sql) and failing with "table already exists".
func (p *CloudflareProvider) adoptWranglerMigrations(ctx context.Context, dbID, dbName string) error {
	exists, err := p.d1TableExists(ctx, dbID, wranglerMigrationsTable)
	if err != nil {
		return fmt.Errorf("check for wrangler migrations table: %w", err)
	}

	if !exists {
		return nil
	}

	sql := fmt.Sprintf(
		"INSERT OR IGNORE INTO %s (name, applied_at) "+
			"SELECT name, COALESCE(applied_at, datetime('now')) FROM %s WHERE name IS NOT NULL;",
		migrationsTable, wranglerMigrationsTable,
	)

	err = p.d1Exec(ctx, dbID, sql)
	if err != nil {
		return fmt.Errorf("copy wrangler migrations: %w", err)
	}

	p.log.Info("D1 %s: adopted existing migrations from Wrangler (%s)", dbName, wranglerMigrationsTable)

	return nil
}

// d1TableExists checks if a table exists in the SQLite catalog (sqlite_master).
func (p *CloudflareProvider) d1TableExists(ctx context.Context, dbID, table string) (bool, error) {
	page, err := p.d1Query(ctx, dbID,
		fmt.Sprintf("SELECT 1 FROM sqlite_master WHERE type='table' AND name=%s LIMIT 1;", sqlQuote(table)))
	if err != nil {
		return false, err
	}

	for i := range page.Result {
		if len(page.Result[i].Results) > 0 {
			return true, nil
		}
	}

	return false, nil
}

// queryAppliedMigrationsReadOnly returns applied migrations from
// _nextdeploy_migrations (and Wrangler's d1_migrations if present) without
// creating tables — safe for read-only `nextdeploy plan`.
func (p *CloudflareProvider) queryAppliedMigrationsReadOnly(ctx context.Context, dbID string) (map[string]bool, error) {
	applied := map[string]bool{}

	hasND, err := p.d1TableExists(ctx, dbID, migrationsTable)
	if err != nil {
		return nil, err
	}

	if hasND {
		recorded, qErr := p.queryAppliedMigrations(ctx, dbID)
		if qErr != nil {
			return nil, qErr
		}

		for name := range recorded {
			applied[name] = true
		}
	}

	for name := range p.wranglerAppliedMigrationsBestEffort(ctx, dbID) {
		applied[name] = true
	}

	return applied, nil
}

// wranglerAppliedMigrationsBestEffort returns the names in Wrangler's
// d1_migrations table. Any failure (missing table, query error) yields an
// empty set: Wrangler history only narrows the plan, it is never required.
func (p *CloudflareProvider) wranglerAppliedMigrationsBestEffort(ctx context.Context, dbID string) map[string]bool {
	hasWrangler, err := p.d1TableExists(ctx, dbID, wranglerMigrationsTable)
	if err != nil || !hasWrangler {
		return map[string]bool{}
	}

	page, err := p.d1Query(ctx, dbID, "SELECT name FROM "+wranglerMigrationsTable+";")
	if err != nil {
		return map[string]bool{}
	}

	return appliedMigrationsFromPage(page)
}

// queryAppliedMigrations returns the set of migration names already recorded.
func (p *CloudflareProvider) queryAppliedMigrations(ctx context.Context, dbID string) (map[string]bool, error) {
	page, err := p.d1Query(ctx, dbID, "SELECT name FROM "+migrationsTable+";")
	if err != nil {
		return nil, err
	}

	return appliedMigrationsFromPage(page), nil
}

// --- pure helpers (no network) -------------------------------------------------.

// appliedMigrationsFromPage merges the "name" column of every result set in
// page into one set.
func appliedMigrationsFromPage(page *pagination.SinglePage[d1.QueryResult]) map[string]bool {
	applied := map[string]bool{}

	for i := range page.Result {
		for name := range parseAppliedMigrations(page.Result[i].Results) {
			applied[name] = true
		}
	}

	return applied
}

// sortedMigrationFiles returns absolute paths of *.sql files in dir, sorted by
// basename so numbered files (drizzle-kit: 0000_x.sql, 0001_y.sql) apply in order.
func sortedMigrationFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations dir %q: %w", dir, err)
	}

	var files []string

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		if strings.EqualFold(filepath.Ext(entry.Name()), ".sql") {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}

	slices.SortFunc(files, func(a, b string) int {
		return strings.Compare(filepath.Base(a), filepath.Base(b))
	})

	return files, nil
}

// pendingMigrations returns the files (in input order) whose basename is not in
// the applied set.
func pendingMigrations(files []string, applied map[string]bool) []string {
	var pending []string

	for _, f := range files {
		if !applied[filepath.Base(f)] {
			pending = append(pending, f)
		}
	}

	return pending
}

// parseAppliedMigrations extracts the "name" column from D1 query result rows.
// Rows arrive as []interface{} of map[string]interface{} (JSON object per row).
func parseAppliedMigrations(rows []any) map[string]bool {
	out := map[string]bool{}

	for _, row := range rows {
		columns, isObject := row.(map[string]any)
		if !isObject {
			continue
		}

		if name, isString := columns["name"].(string); isString && name != "" {
			out[name] = true
		}
	}

	return out
}
