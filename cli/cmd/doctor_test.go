package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const doctorTestYAML = "serverless:\n  provider: cloudflare\n  cloudflare:\n    compatibility_date: \"2025-04-01\" # pinned\n"

func doctorTestFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "nextdeploy.yml")

	err := os.WriteFile(path, []byte(body), mode)
	if err != nil {
		t.Fatal(err)
	}

	return path
}

func doctorTestRead(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func TestDoctorCheck_Reports(t *testing.T) {
	t.Parallel()

	path := doctorTestFile(t, doctorTestYAML, 0o600)

	report, err := doctorCheck(doctorOptions{fix: false, asJSON: false, path: path})
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Outdated) != 1 || report.Fixed {
		t.Fatalf("report = %+v", report)
	}

	if doctorTestRead(t, path) != doctorTestYAML {
		t.Error("doctor without --fix must not touch the file")
	}
}

func TestDoctorCheck_Fixes(t *testing.T) {
	t.Parallel()

	path := doctorTestFile(t, doctorTestYAML, 0o640)

	report, err := doctorCheck(doctorOptions{fix: true, asJSON: false, path: path})
	if err != nil || !report.Fixed {
		t.Fatalf("report = %+v, err = %v", report, err)
	}

	data := doctorTestRead(t, path)
	if !strings.Contains(data, `compatibility_date: "`+config.LatestCFCompatDate+`" # pinned`) {
		t.Errorf("file after fix:\n%s", data)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want the file's own 0640", info.Mode().Perm())
	}
}

func TestDoctorCheck_Errors(t *testing.T) {
	t.Parallel()

	_, err := doctorCheck(doctorOptions{fix: false, asJSON: false, path: filepath.Join(t.TempDir(), "missing.yml")})
	if err == nil {
		t.Error("a missing file must fail")
	}

	bad := doctorTestFile(t, "serverless: [", 0o600)

	_, err = doctorCheck(doctorOptions{fix: false, asJSON: false, path: bad})
	if err == nil {
		t.Error("bad YAML must fail")
	}

	readOnly := doctorTestFile(t, doctorTestYAML, 0o400)

	_, err = doctorCheck(doctorOptions{fix: true, asJSON: false, path: readOnly})
	if err == nil && os.Getuid() != 0 {
		t.Error("an unwritable file must fail")
	}
}

func TestDoctorLog(t *testing.T) {
	t.Parallel()

	pin := config.OutdatedPin{Key: "serverless.runtime", Current: "nodejs22.x", Latest: "nodejs26.x", Advice: "", Line: 3}

	tests := []struct {
		name   string
		report doctorReport
		want   string
	}{
		{"clean", doctorReport{Outdated: nil, Fixed: false}, "pins no outdated versions"},
		{"found", doctorReport{Outdated: []config.OutdatedPin{pin}, Fixed: false}, "nextdeploy doctor --fix"},
		{"fixed", doctorReport{Outdated: []config.OutdatedPin{pin}, Fixed: true}, "nodejs22.x → nodejs26.x"},
	}

	for _, tcase := range tests {
		var out bytes.Buffer

		doctorLog(shared.New(&out, "", 0, shared.LevelDebug), tcase.report, "nextdeploy.yml")

		if !strings.Contains(out.String(), tcase.want) {
			t.Errorf("%s: output lacks %q:\n%s", tcase.name, tcase.want, out.String())
		}
	}
}

func TestRunDoctor(t *testing.T) {
	path := doctorTestFile(t, doctorTestYAML, 0o600)

	stdout, _ := rootTestCaptureOutput(t, func() {
		err := runDoctor(doctorOptions{fix: false, asJSON: true, path: path})
		if err != nil {
			t.Errorf("runDoctor --json: %v", err)
		}
	})

	var report doctorReport

	err := json.Unmarshal([]byte(stdout), &report)
	if err != nil || len(report.Outdated) != 1 {
		t.Errorf("json = %q, err = %v", stdout, err)
	}

	_, _ = rootTestCaptureOutput(t, func() {
		err = runDoctor(doctorOptions{fix: false, asJSON: false, path: path})
	})
	if err != nil {
		t.Errorf("runDoctor: %v", err)
	}

	_, _ = rootTestCaptureOutput(t, func() {
		err = runDoctor(doctorOptions{fix: false, asJSON: false, path: filepath.Join(t.TempDir(), "none.yml")})
	})
	if rootTestExitCode(err) != 1 {
		t.Errorf("missing file: err = %v, want exit 1", err)
	}

	if newDoctorCmd().Flags().Lookup("fix") == nil {
		t.Error("doctor has no --fix flag")
	}
}
