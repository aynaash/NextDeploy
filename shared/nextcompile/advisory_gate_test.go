package nextcompile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// installedNextTree lays out <dir>/.next/standalone with next@version
// installed in its node_modules, as `next build` leaves it.
func installedNextTree(t *testing.T, version string) string {
	t.Helper()

	standalone := filepath.Join(t.TempDir(), ".next", "standalone")
	writeFile(t, filepath.Join(standalone, "node_modules", "next", "package.json"),
		`{"name":"next","version":"`+version+`"}`)
	writeFile(t, filepath.Join(standalone, "package.json"), `{"name":"app","dependencies":{"next":"`+version+`"}}`)

	return standalone
}

// Regression: the AWS target never ran the advisory gate, so a Next release
// with a published remote code execution advisory deployed to Lambda.
func TestJudgeInstalledNext_RefusesRCERelease(t *testing.T) {
	t.Parallel()

	_, err := JudgeInstalledNext(installedNextTree(t, "16.0.10"))
	if !errors.Is(err, ErrVulnerableRSCPackage) {
		t.Fatalf("err = %v, want ErrVulnerableRSCPackage for next 16.0.10", err)
	}

	if !strings.Contains(err.Error(), "REMOTE CODE EXECUTION") {
		t.Errorf("err = %v, want it to name the remote code execution tier", err)
	}
}

func TestJudgeInstalledNext_PatchedReleasePasses(t *testing.T) {
	t.Parallel()

	warnings, err := JudgeInstalledNext(installedNextTree(t, "16.4.6"))
	if err != nil {
		t.Fatalf("next 16.4.6 refused: %v", err)
	}

	for _, warning := range warnings {
		if strings.Contains(warning, "is affected by published advisories") {
			t.Errorf("unexpected VULNERABLE hit for 16.4.6: %s", warning)
		}
	}
}

func TestJudgeInstalledNext_MissingNextWarnsNeverPasses(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "standalone")

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	warnings, err := JudgeInstalledNext(dir)
	if err != nil {
		t.Fatalf("err = %v, want a warning", err)
	}

	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "VULNERABLE: cannot find the next version") {
		t.Errorf("warnings = %q, want the undetermined banner", warnings)
	}
}

func TestJudgeInstalledNext_UnparsableVersionIsUnreadable(t *testing.T) {
	t.Parallel()

	warnings, err := JudgeInstalledNext(installedNextTree(t, "latest"))
	if err != nil {
		t.Fatalf("err = %v, want a warning", err)
	}

	if len(warnings) == 0 || !strings.HasPrefix(warnings[0], "VULNERABLE: cannot read the next version") {
		t.Errorf("warnings = %q, want the unreadable banner", warnings)
	}
}

// Real Next judges every advisory, the legacy-only ones included.
func TestEngineRealNextRunsEveryAdvisory(t *testing.T) {
	t.Parallel()

	advisories, err := loadRSCAdvisories(rscAdvisoriesNext)
	if err != nil {
		t.Fatal(err)
	}

	for _, adv := range advisories {
		if !adv.runsOn(engineRealNext) {
			t.Errorf("%s filtered out for real Next", adv.ID)
		}
	}

	legacyOnly := &rscAdvisory{
		ID: "x", Summary: "", Class: rscClassDoS, Published: "", Ranges: nil,
		Engines: []string{string(EngineLegacy)}, NextAdvisories: nil, Fingerprint: nil,
	}
	if !legacyOnly.runsOn(engineRealNext) || legacyOnly.runsOn(EngineNextServer) {
		t.Error("engine filter wrong for a legacy-only advisory")
	}
}

// The refusal must not name a Worker on targets that have none.
func TestJudgeInstalledNext_RefusalIsTargetNeutral(t *testing.T) {
	t.Parallel()

	_, err := JudgeInstalledNext(installedNextTree(t, "16.0.10"))
	if err == nil || strings.Contains(err.Error(), "deployed Worker,") {
		t.Errorf("err = %v, want a target-neutral refusal", err)
	}
}
