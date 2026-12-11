package cloudflare

import (
	"context"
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

// wranglerMigrationsTable is the table Wrangler uses to track D1 migrations.
// When adopting an existing D1 database, NextDeploy reads applied migrations from
// this table into _nextdeploy_migrations so existing migrations are not replayed.
const wranglerMigrationsTable = "d1_migrations"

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

// applyD1MigrationFile runs one migration file and records it in the same
// request (as wrangler d1 migrations apply does), so a migration that
// succeeds is always recorded. D1 rejects BEGIN/COMMIT, and its docs do not
// say whether a multi-statement request that fails partway is rolled back,
// so the error says the file may be partly applied.
func (p *CloudflareProvider) applyD1MigrationFile(ctx context.Context, dbID, dbName, path string) error {
	name := filepath.Base(path)

	sqlBytes, err := os.ReadFile(path) // #nosec G304 — migration path from the configured dir
	if err != nil {
		return fmt.Errorf("read migration %s: %w", name, err)
	}

	err = p.d1Exec(ctx, dbID, d1MigrationBatchSQL(name, string(sqlBytes)))
	if err != nil {
		return fmt.Errorf("apply migration %s (it is not recorded, and statements before "+
			"the failing one may already have run; check the schema before retrying): %w", name, err)
	}

	p.log.Info("D1 %s: applied migration %s", dbName, name)

	return nil
}

// d1MigrationsTableDDL creates the tracking table if it is missing.
func d1MigrationsTableDDL() string {
	return fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL);", migrationsTable)
}

// d1MigrationBatchSQL returns the migration body followed by the INSERT that
// records it. Whitespace is trimmed and a trailing semicolon added so SQL
// files without a trailing `;` don't cause syntax errors when batched with the
// _nextdeploy_migrations INSERT statement.
func d1MigrationBatchSQL(name, sqlBody string) string {
	body := strings.TrimSpace(sqlBody)
	if body != "" && !strings.HasSuffix(body, ";") {
		body += ";"
	}

	return body + fmt.Sprintf(
		"\nINSERT OR IGNORE INTO %s (name, applied_at) VALUES (%s, datetime('now'));",
		migrationsTable, sqlQuote(name))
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
