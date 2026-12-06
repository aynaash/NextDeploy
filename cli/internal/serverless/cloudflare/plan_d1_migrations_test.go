package cloudflare

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const planD1TestQuerySuffix = "/d1/database/db-1/query"

// planD1TestQueryHandler fakes the D1 query endpoint: the tracking table
// exists, Wrangler's does not, and applied lists the recorded migrations.
func planD1TestQueryHandler(t *testing.T, applied ...string) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, req *http.Request) {
		var body struct {
			SQL string `json:"sql"`
		}

		err := json.NewDecoder(req.Body).Decode(&body)
		if err != nil {
			t.Errorf("decode query: %v", err)
		}

		rows := []map[string]any{}

		switch {
		case strings.Contains(body.SQL, "sqlite_master") && strings.Contains(body.SQL, "'_nextdeploy_migrations'"):
			rows = append(rows, map[string]any{"1": 1})
		case strings.HasPrefix(body.SQL, "SELECT name FROM _nextdeploy_migrations"):
			for _, name := range applied {
				rows = append(rows, map[string]any{"name": name})
			}
		default:
			// Any other statement (CREATE TABLE, INSERT, the migration SQL)
			// succeeds with no rows.
		}

		writer.Header().Set("Content-Type", "application/json")

		err = json.NewEncoder(writer).Encode(map[string]any{
			"success": true, "errors": []any{}, "messages": []any{},
			"result": []map[string]any{{"success": true, "meta": map[string]any{}, "results": rows}},
		})
		if err != nil {
			t.Errorf("encode query response: %v", err)
		}
	}
}

func planD1TestMigrationsDir(t *testing.T, names ...string) string {
	t.Helper()

	dir := t.TempDir()
	for _, name := range names {
		err := os.WriteFile(filepath.Join(dir, name), []byte("SELECT 1;"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func TestPlanD1_ExistingDatabaseMigrations(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		applied    []string
		wantAction PlanAction
		wantDetail string
	}{
		{
			name: "pending migrations", applied: []string{"0000_init.sql"},
			wantAction: PlanUpdate, wantDetail: "2 pending migration(s): 0001_users.sql, 0002_orders.sql",
		},
		{
			name:       "all applied",
			applied:    []string{"0000_init.sql", "0001_users.sql", "0002_orders.sql"},
			wantAction: PlanNoOp, wantDetail: "all 3 migration(s) applied",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			api := newPlanFakeCFAPI(t).
				customPost(planD1TestQuerySuffix, planD1TestQueryHandler(t, testCase.applied...)).
				list(planFlowD1Suffix, []map[string]any{{"uuid": "db-1", "name": "shop-db"}})

			decl := planTestD1("shop-db")
			decl.MigrationsDir = planD1TestMigrationsDir(t, "0002_orders.sql", "0000_init.sql", "0001_users.sql", "notes.txt")

			item, err := newPlanFakeProvider(t, api).planD1(t.Context(), &decl)
			if err != nil {
				t.Fatalf("planD1: %v", err)
			}

			if item.Action != testCase.wantAction || item.Detail != testCase.wantDetail {
				t.Errorf("got %s %q, want %s %q", item.Action, item.Detail, testCase.wantAction, testCase.wantDetail)
			}
		})
	}
}

func TestPlanD1_UnreadableMigrationStateFallsBackToNoOp(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		fail(http.MethodPost, planD1TestQuerySuffix, http.StatusInternalServerError).
		list(planFlowD1Suffix, []map[string]any{{"uuid": "db-1", "name": "shop-db"}})

	decl := planTestD1("shop-db")
	decl.MigrationsDir = planD1TestMigrationsDir(t, "0000_init.sql")

	item, err := newPlanFakeProvider(t, api).planD1(t.Context(), &decl)
	if err != nil {
		t.Fatalf("planD1: %v", err)
	}

	want := "1 migration file(s) in " + decl.MigrationsDir
	if item.Action != PlanNoOp || item.Detail != want {
		t.Errorf("got %s %q, want no-op %q", item.Action, item.Detail, want)
	}
}

func TestPlanD1_MissingMigrationsDir(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).list(planFlowD1Suffix, []any{})

	decl := planTestD1("shop-db")
	decl.MigrationsDir = filepath.Join(t.TempDir(), "absent")

	_, err := newPlanFakeProvider(t, api).planD1(t.Context(), &decl)
	if err == nil || !strings.Contains(err.Error(), "read migrations dir") {
		t.Fatalf("want read migrations dir error, got %v", err)
	}
}
