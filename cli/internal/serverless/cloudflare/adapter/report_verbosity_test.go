package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared"
)

// stubVerbosityReport is a compatibility report with one stubbed module
// imported by importers files, the grouped stub warning, and a VULNERABLE
// banner nextcompile has already printed.
func stubVerbosityReport(importers int) (report *CompatibilityReport, banner string) {
	files := make([]string, 0, importers)
	for file := range importers {
		files = append(files, fmt.Sprintf("node_modules/dep/lib/f%d.js", file))
	}

	stubbed := []ModuleClassification{{
		Specifier: "os", Category: "stubbed_builtin", FrameworkInternal: false, Importers: files,
	}}
	banner = "VULNERABLE: next 15.0.0 has a published denial of service"

	report = new(CompatibilityReport)
	report.StubbedAppModules = stubbed
	report.Warnings = []string{banner, stubbedModulesWarning(stubbed)}

	return report, banner
}

// reportAtLevel runs reportCompatibility with a logger at level and returns
// the log and the staging dir it wrote compat-report.json into.
func reportAtLevel(
	t *testing.T, level shared.LogLevel, report *CompatibilityReport, printed []string,
) (logged, staging string) {
	t.Helper()

	var buf bytes.Buffer

	build := new(workerBuild)
	build.standaloneDir = t.TempDir()
	build.log = shared.New(&buf, "", 0, level)
	staging = t.TempDir()

	build.reportCompatibility(report, staging, printed)

	return buf.String(), staging
}

// #172: by default the stub findings print once, grouped, with no per-file
// lines; -v lists every importing file; compat-report.json keeps them all.
func TestReportCompatibility_StubFindingsOnceAndVerboseDetail(t *testing.T) {
	t.Parallel()

	const importers = 12

	report, banner := stubVerbosityReport(importers)

	quiet, staging := reportAtLevel(t, shared.LevelInfo, report, []string{banner})

	if got := strings.Count(quiet, "Node built-ins workerd doesn't provide"); got != 1 {
		t.Errorf("stub warning printed %d times, want once:\n%s", got, quiet)
	}

	if !strings.Contains(quiet, "os (12 files)") || !strings.Contains(quiet, "-v lists them") {
		t.Errorf("grouped line or -v hint missing:\n%s", quiet)
	}

	if strings.Contains(quiet, "node_modules/dep/lib/") {
		t.Errorf("default output lists importing files:\n%s", quiet)
	}

	if strings.Contains(quiet, banner) {
		t.Errorf("a banner nextcompile already printed was printed again:\n%s", quiet)
	}

	verbose, _ := reportAtLevel(t, shared.LevelDebug, report, []string{banner})
	if !strings.Contains(verbose, "os stubbed in 12 files") {
		t.Errorf("-v output has no per-module header:\n%s", verbose)
	}

	for _, file := range report.StubbedAppModules[0].Importers {
		if !strings.Contains(verbose, file) {
			t.Errorf("-v output misses importer %s", file)
		}
	}

	data, err := os.ReadFile(filepath.Clean(filepath.Join(staging, internalDirName, compatReportName)))
	if err != nil {
		t.Fatal(err)
	}

	var written CompatibilityReport

	err = json.Unmarshal(data, &written)
	if err != nil {
		t.Fatal(err)
	}

	if len(written.StubbedAppModules) != 1 || len(written.StubbedAppModules[0].Importers) != importers ||
		len(written.Warnings) != len(report.Warnings) {
		t.Errorf("compat-report.json lost findings: %+v", written)
	}
}

// A warning nextcompile did not print is still printed by the report.
func TestReportCompatibility_PrintsWhatWasNotPrinted(t *testing.T) {
	t.Parallel()

	report, banner := stubVerbosityReport(1)

	out, _ := reportAtLevel(t, shared.LevelInfo, report, nil)
	if got := strings.Count(out, banner); got != 1 {
		t.Errorf("banner printed %d times, want once:\n%s", got, out)
	}
}
