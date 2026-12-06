package packaging

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditStandaloneSize(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePkgFile(t, filepath.Join(root, "server.js"), strings.Repeat("s", 100))
	writePkgFile(t, filepath.Join(root, "node_modules", "next", "dist", "a.js"), strings.Repeat("n", 300))
	writePkgFile(t, filepath.Join(root, "node_modules", "@aws-sdk", "client-s3", "b.js"), strings.Repeat("a", 200))

	report, err := AuditStandaloneSize(root)
	if err != nil {
		t.Fatalf("AuditStandaloneSize: %v", err)
	}

	const mb = float64(bytesPerMB)
	if report.TotalMB != 600/mb || report.NodeModulesMB != 500/mb || report.ServerCodeMB != 100/mb {
		t.Fatalf("unexpected totals: %+v", report)
	}

	if len(report.TopOffenders) != 2 ||
		report.TopOffenders[0].Package != "next" ||
		report.TopOffenders[1].Package != "@aws-sdk/client-s3" {
		t.Fatalf("TopOffenders = %+v", report.TopOffenders)
	}
}

func TestAuditStandaloneSize_MissingDir(t *testing.T) {
	t.Parallel()

	_, err := AuditStandaloneSize(filepath.Join(t.TempDir(), "missing"))
	if err == nil || !strings.HasPrefix(err.Error(), "audit ") {
		t.Fatalf("err = %v", err)
	}
}

func TestNodeModulePackage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		rel     string
		want    string
		wantOK  bool
		comment string
	}{
		{rel: "node_modules/react/index.js", want: "react", wantOK: true, comment: "plain"},
		{rel: "node_modules/@scope/pkg/x.js", want: "@scope/pkg", wantOK: true, comment: "scoped"},
		{rel: "node_modules/@scope", want: "@scope", wantOK: true, comment: "bare scope"},
		{rel: "apps/web/node_modules/lodash/a.js", want: "lodash", wantOK: true, comment: "nested"},
		{rel: "server.js", want: "", wantOK: false, comment: "not a module"},
	}
	for _, testCase := range tests {
		t.Run(testCase.comment, func(t *testing.T) {
			t.Parallel()

			got, ok := nodeModulePackage(testCase.rel)
			if got != testCase.want || ok != testCase.wantOK {
				t.Fatalf("nodeModulePackage(%q) = %q, %v", testCase.rel, got, ok)
			}
		})
	}
}

func TestTopOffenders_SortsAndCaps(t *testing.T) {
	t.Parallel()

	sizes := map[string]int64{}
	for i := range maxTopOffenders + 3 {
		sizes[fmt.Sprintf("pkg%02d", i)] = int64(i+1) * bytesPerMB
	}

	got := topOffenders(sizes)
	if len(got) != maxTopOffenders {
		t.Fatalf("len = %d, want %d", len(got), maxTopOffenders)
	}

	if got[0].Package != "pkg12" || got[0].SizeMB != 13 {
		t.Fatalf("largest = %+v", got[0])
	}

	for i := 1; i < len(got); i++ {
		if got[i].SizeMB > got[i-1].SizeMB {
			t.Fatalf("not sorted descending: %+v", got)
		}
	}

	if topOffenders(nil) != nil {
		t.Fatal("empty input should give nil")
	}
}
