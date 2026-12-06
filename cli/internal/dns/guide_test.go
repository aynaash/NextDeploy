package dns

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// example.com and 203.0.113.7 are reserved for documentation (RFC 2606,
// RFC 5737), so the test data can never be someone's real site.
const (
	testDomain   = "example.com"
	testServerIP = "203.0.113.7"
	testCFDomain = "d111111abcdef8.cloudfront.net"
)

func testTime() time.Time {
	return time.Date(2026, time.December, 3, 12, 0, 0, 0, time.UTC)
}

func testRecords() []ValidationRecord {
	return []ValidationRecord{
		{Name: "_a1b2.example.com.", Value: "_c3d4.acm-validations.aws.", Domain: ""},
		{Name: "_e5f6.www.example.com.", Value: "_g7h8.acm-validations.aws.", Domain: ""},
	}
}

func render(t *testing.T, name string, data *guideData) string {
	t.Helper()

	var out strings.Builder

	err := renderGuide(&out, name, data)
	if err != nil {
		t.Fatalf("renderGuide(%s): %v", name, err)
	}

	return out.String()
}

// compareGolden checks got against testdata/<file>. Run with
// UPDATE_GOLDEN=1 to rewrite the file after an intended change.
func compareGolden(t *testing.T, file, got string) {
	t.Helper()

	path := filepath.Join("testdata", file)

	if os.Getenv("UPDATE_GOLDEN") == "1" {
		err := os.WriteFile(path, []byte(got), guideFileMode)
		if err != nil {
			t.Fatalf("update golden %s: %v", path, err)
		}
	}

	want, err := fs.ReadFile(os.DirFS("testdata"), file)
	if err != nil {
		t.Fatalf("read golden %s: %v (run with UPDATE_GOLDEN=1 to create it)", path, err)
	}

	if got != string(want) {
		t.Errorf("%s differs from golden file; run with UPDATE_GOLDEN=1 and review the diff.\n--- got ---\n%s", path, got)
	}
}

func TestRenderVPSGolden(t *testing.T) {
	t.Parallel()

	got := render(t, vpsTemplate, vpsData(testDomain, testServerIP, testTime()))
	compareGolden(t, "vps.golden.md", got)
}

func TestRenderServerlessGolden(t *testing.T) {
	t.Parallel()

	got := render(t, serverlessTemplate, serverlessData(testDomain, testCFDomain, testRecords(), testTime()))
	compareGolden(t, "serverless.golden.md", got)
}

func TestRenderServerlessPending(t *testing.T) {
	t.Parallel()

	got := render(t, serverlessTemplate, serverlessData(testDomain, "", testRecords(), testTime()))
	compareGolden(t, "serverless-pending.golden.md", got)
}

func TestRenderServerlessIssued(t *testing.T) {
	t.Parallel()

	got := render(t, serverlessTemplate, serverlessData(testDomain, testCFDomain, nil, testTime()))
	compareGolden(t, "serverless-issued.golden.md", got)
}

// Regression: a CNAME can't sit at the zone apex, so the guide must never ask for one.
func TestServerlessApexIsNotCNAME(t *testing.T) {
	t.Parallel()

	got := render(t, serverlessTemplate, serverlessData(testDomain, testCFDomain, nil, testTime()))

	if strings.Contains(got, "| **Type** | `CNAME` |\n| **Host/Name** | `@` |") {
		t.Errorf("guide asks for a CNAME on @:\n%s", got)
	}

	if !strings.Contains(got, "| **Type** | `ALIAS / ANAME` |\n| **Host/Name** | `@` |") {
		t.Errorf("guide has no ALIAS/ANAME record on @:\n%s", got)
	}
}

// Regression: verify commands must use the user's domain, not ours.
func TestGuidesUseUsersDomain(t *testing.T) {
	t.Parallel()

	guides := map[string]string{
		"vps":        render(t, vpsTemplate, vpsData(testDomain, testServerIP, testTime())),
		"serverless": render(t, serverlessTemplate, serverlessData(testDomain, testCFDomain, testRecords(), testTime())),
	}

	for name, got := range guides {
		if strings.Contains(got, "nextdeploy.org CNAME") || strings.Contains(got, "_5f2eb7") {
			t.Errorf("%s guide has hard-coded example records", name)
		}

		if !strings.Contains(got, "dig @8.8.8.8 "+testDomain+" A +short") {
			t.Errorf("%s guide does not dig the user's root domain for an A record", name)
		}
	}
}

// Regression: the checklist counts the records the user was actually given.
func TestServerlessRecordCount(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cfDomain string
		records  []ValidationRecord
		want     string
	}{
		{name: "routing and validation", cfDomain: testCFDomain, records: testRecords(), want: "All 4 records added"},
		{name: "one validation record", cfDomain: testCFDomain, records: testRecords()[:1], want: "All 3 records added"},
		{name: "validation only", cfDomain: "", records: testRecords()[:1], want: "All 1 records added"},
		{name: "routing only", cfDomain: testCFDomain, records: nil, want: "All 2 records added"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := render(t, serverlessTemplate, serverlessData(testDomain, testCase.cfDomain, testCase.records, testTime()))
			if !strings.Contains(got, testCase.want) {
				t.Errorf("want %q in checklist:\n%s", testCase.want, got)
			}
		})
	}
}

func TestSplitRecordName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		recordName string
		wantHost   string
		wantLookup string
	}{
		{name: "acm root", recordName: "_a1b2.example.com.", wantHost: "_a1b2", wantLookup: "_a1b2.example.com"},
		{name: "acm www", recordName: "_e5f6.www.example.com.", wantHost: "_e5f6.www", wantLookup: "_e5f6.www.example.com"},
		{name: "already relative", recordName: "_e5f6.www", wantHost: "_e5f6.www", wantLookup: "_e5f6.www.example.com"},
		{name: "lookalike domain", recordName: "_x.notexample.com.", wantHost: "_x.notexample.com", wantLookup: "_x.notexample.com.example.com"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			host, lookup := splitRecordName(testCase.recordName, testDomain)
			if host != testCase.wantHost || lookup != testCase.wantLookup {
				t.Errorf("splitRecordName(%q) = (%q, %q), want (%q, %q)",
					testCase.recordName, host, lookup, testCase.wantHost, testCase.wantLookup)
			}
		})
	}
}

// Regression: the file on disk is the full rendered guide, and errors come back.
func TestGenerateVPSGuideWritesFile(t *testing.T) {
	t.Chdir(t.TempDir())

	err := GenerateVPSGuide(testDomain, testServerIP)
	if err != nil {
		t.Fatalf("GenerateVPSGuide: %v", err)
	}

	got, err := os.ReadFile(GuidePath)
	if err != nil {
		t.Fatalf("read guide: %v", err)
	}

	if !strings.HasSuffix(string(got), "`nextdeploy support`*\n") {
		t.Errorf("guide is not complete; it ends with:\n%s", got[max(0, len(got)-200):])
	}
}

func TestGenerateReportsWriteError(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// A plain file where the .nextdeploy directory should be makes MkdirAll fail.
	err := os.WriteFile(filepath.Join(dir, ".nextdeploy"), nil, guideFileMode)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	err = GenerateVPSGuide(testDomain, testServerIP)
	if err == nil {
		t.Fatal("GenerateVPSGuide succeeded, want an error when the guide can't be written")
	}
}
