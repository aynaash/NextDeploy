package cloudflare

import (
	"slices"
	"testing"
)

func TestSplitSQLStatements(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{
		{"simple", "CREATE TABLE a(id);\nCREATE TABLE b(id);", []string{"CREATE TABLE a(id)", "CREATE TABLE b(id)"}},
		{"no trailing semicolon", "  CREATE TABLE a(id)  \n", []string{"CREATE TABLE a(id)"}},
		{"empty and comment-only", "  ;\n-- nothing\n/* nor this; */\n;", nil},
		{
			"semicolons in strings", `INSERT INTO t VALUES ('a;b', "c;d", ` + "`e;f`" + `, [g;h], 'it''s;');`,
			[]string{`INSERT INTO t VALUES ('a;b', "c;d", ` + "`e;f`" + `, [g;h], 'it''s;')`},
		},
		{
			"semicolons in comments", "SELECT 1 -- a; b\n;/* c; d */SELECT 2;",
			[]string{"SELECT 1 -- a; b", "/* c; d */SELECT 2"},
		},
		{
			"drizzle breakpoints", "CREATE TABLE a(id);\n--> statement-breakpoint\nCREATE TABLE b(id);",
			[]string{"CREATE TABLE a(id)", "--> statement-breakpoint\nCREATE TABLE b(id)"},
		},
		{
			"trigger body with CASE",
			"CREATE TEMP TRIGGER tr AFTER UPDATE ON t WHEN new.x > 0 BEGIN\n" +
				"  UPDATE t SET y = CASE WHEN new.x > 1 THEN 'end;' ELSE 0 END;\n  DELETE FROM u;\nEND;\nSELECT 3;",
			[]string{
				"CREATE TEMP TRIGGER tr AFTER UPDATE ON t WHEN new.x > 0 BEGIN\n" +
					"  UPDATE t SET y = CASE WHEN new.x > 1 THEN 'end;' ELSE 0 END;\n  DELETE FROM u;\nEND",
				"SELECT 3",
			},
		},
		{
			"a column named begin is not a trigger", "CREATE TABLE t(begin INT);\nSELECT 1;",
			[]string{"CREATE TABLE t(begin INT)", "SELECT 1"},
		},
		{"unterminated string runs to the end", "SELECT 'oops;", []string{"SELECT 'oops;"}},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := splitSQLStatements(testCase.src); !slices.Equal(got, testCase.want) {
				t.Errorf("splitSQLStatements(%q) =\n%q\nwant\n%q", testCase.src, got, testCase.want)
			}
		})
	}
}
