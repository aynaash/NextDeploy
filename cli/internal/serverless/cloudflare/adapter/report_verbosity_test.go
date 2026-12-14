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
		Specifier: "os", Category: "stubbed_builtin", FrameworkInternal: false, Importers: files, Routes: nil,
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

	if !strings.Contains(quiet, "os stubbed (12 files") || !strings.Contains(quiet, "-v lists them") {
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

// pointedReportPath is the path the "Files that import each stubbed module"
// line names.
func pointedReportPath(t *testing.T, logged string) string {
	t.Helper()

	const marker = "Files that import each stubbed module: "

	_, rest, found := strings.Cut(logged, marker)
	if !found {
		t.Fatalf("no pointer line:\n%s", logged)
	}

	pointed, _, found := strings.Cut(rest, " (-v lists them)")
	if !found {
		t.Fatalf("pointer line not terminated:\n%s", logged)
	}

	return pointed
}

// A deploy builds from a temp extract of the standalone tarball and deletes
// it afterwards. The pointer must name a report that is still there: the
// project's .nextdeploy/compat-report.json, with every importer.
func TestReportCompatibility_PointerSurvivesStandaloneCleanup(t *testing.T) {
	project := t.TempDir()
	writeTestFile(t, filepath.Join(project, "nextdeploy.yml"), "app:\n  name: demo\n")
	t.Chdir(project)

	report, _ := stubVerbosityReport(3)

	var buf bytes.Buffer

	build := new(workerBuild)
	build.standaloneDir = filepath.Join(t.TempDir(), "nextdeploy-cf-standalone-1")
	build.log = shared.New(&buf, "", 0, shared.LevelInfo)
	staging := filepath.Join(build.standaloneDir, buildOutputDirName+"-staging-1")

	build.reportCompatibility(report, staging, nil)

	// What extractStandaloneTarball's cleanup does once the deploy is over.
	err := os.RemoveAll(build.standaloneDir)
	if err != nil {
		t.Fatal(err)
	}

	pointed := pointedReportPath(t, buf.String())

	data, err := os.ReadFile(filepath.Clean(pointed))
	if err != nil {
		t.Fatalf("the printed report is gone after cleanup: %v", err)
	}

	var kept CompatibilityReport

	err = json.Unmarshal(data, &kept)
	if err != nil {
		t.Fatal(err)
	}

	if len(kept.StubbedAppModules) != 1 || len(kept.StubbedAppModules[0].Importers) != 3 {
		t.Errorf("kept report lost the importers: %+v", kept.StubbedAppModules)
	}

	want, err := filepath.EvalSymlinks(filepath.Join(project, ".nextdeploy", compatReportName))
	if err != nil {
		t.Fatal(err)
	}

	got, err := filepath.EvalSymlinks(pointed)
	if err != nil || got != want {
		t.Errorf("pointer = %s, want %s", got, want)
	}
}

// Outside a project (no nextdeploy.yml) nothing is written to the working
// directory, and the pointer names the build's own copy.
func TestReportCompatibility_NoProjectNoCopy(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	report, _ := stubVerbosityReport(1)
	logged, _ := reportAtLevel(t, shared.LevelInfo, report, nil)

	_, err := os.Stat(filepath.Join(dir, ".nextdeploy"))
	if !os.IsNotExist(err) {
		t.Errorf(".nextdeploy written outside a project: %v", err)
	}

	if strings.Contains(pointedReportPath(t, logged), dir) {
		t.Errorf("pointer names the working directory: %s", logged)
	}
}

// When the project's copy can't be written (here .nextdeploy is a file), the
// pointer falls back to the build's own copy instead of naming a missing file.
func TestReportCompatibility_UnwritableProjectCopyFallsBack(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	must := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "nextdeploy.yml"), []byte("app:\n  name: demo\n"), 0o600))
	must(os.WriteFile(filepath.Join(dir, ".nextdeploy"), []byte("not a directory"), 0o600))

	report, _ := stubVerbosityReport(1)
	logged, _ := reportAtLevel(t, shared.LevelInfo, report, nil)

	if got := keepCompatibilityReport(report, shared.PackageLogger("test", "")); got != "" {
		t.Errorf("keepCompatibilityReport() = %q, want \"\" when the copy can't be written", got)
	}

	if strings.Contains(pointedReportPath(t, logged), filepath.Join(dir, ".nextdeploy")) {
		t.Errorf("pointer names the unwritable project copy: %s", logged)
	}
}
