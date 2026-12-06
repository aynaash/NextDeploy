package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// must fails the test on a setup error.
func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func TestCompare(t *testing.T) {
	t.Parallel()

	base := counts{"cli/cmd": {"errcheck": 3, "wsl_v5": 10}}

	tests := []struct {
		name            string
		cur             counts
		wantRegressions []string
		wantStale       []string
	}{
		{
			name:            "unchanged",
			cur:             counts{"cli/cmd": {"errcheck": 3, "wsl_v5": 10}},
			wantRegressions: nil,
			wantStale:       nil,
		},
		{
			name:            "regression",
			cur:             counts{"cli/cmd": {"errcheck": 4, "wsl_v5": 10}},
			wantRegressions: []string{"cli/cmd errcheck: 3 -> 4"},
			wantStale:       nil,
		},
		{
			name:            "stale",
			cur:             counts{"cli/cmd": {"errcheck": 3, "wsl_v5": 7}},
			wantRegressions: nil,
			wantStale:       []string{"cli/cmd wsl_v5: 10 -> 7"},
		},
		{
			name: "new package counts as zero in baseline",
			cur: counts{
				"cli/cmd":    {"errcheck": 3, "wsl_v5": 10},
				"shared/new": {"godot": 1},
			},
			wantRegressions: []string{"shared/new godot: 0 -> 1"},
			wantStale:       nil,
		},
		{
			name:            "new linter counts as zero in baseline",
			cur:             counts{"cli/cmd": {"errcheck": 3, "wsl_v5": 10, "gosec": 2}},
			wantRegressions: []string{"cli/cmd gosec: 0 -> 2"},
			wantStale:       nil,
		},
		{
			name:            "linter reached zero is stale",
			cur:             counts{"cli/cmd": {"wsl_v5": 10}},
			wantRegressions: nil,
			wantStale:       []string{"cli/cmd errcheck: 3 -> 0"},
		},
		{
			name:            "package gone is stale",
			cur:             counts{},
			wantRegressions: nil,
			wantStale:       []string{"cli/cmd errcheck: 3 -> 0", "cli/cmd wsl_v5: 10 -> 0"},
		},
		{
			name:            "regression and stale together",
			cur:             counts{"cli/cmd": {"errcheck": 5, "wsl_v5": 1}},
			wantRegressions: []string{"cli/cmd errcheck: 3 -> 5"},
			wantStale:       []string{"cli/cmd wsl_v5: 10 -> 1"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := compare(base, test.cur)
			if !reflect.DeepEqual(got.regressions, test.wantRegressions) {
				t.Errorf("regressions = %q, want %q", got.regressions, test.wantRegressions)
			}

			if !reflect.DeepEqual(got.stale, test.wantStale) {
				t.Errorf("stale = %q, want %q", got.stale, test.wantStale)
			}

			if wantOK := test.wantRegressions == nil && test.wantStale == nil; got.ok() != wantOK {
				t.Errorf("ok() = %v, want %v", got.ok(), wantOK)
			}
		})
	}
}

func TestBump(t *testing.T) {
	t.Parallel()

	base := counts{"cli/cmd": {"errcheck": 3, "wsl_v5": 10}, "shared": {"godot": 2}}

	tests := []struct {
		name string
		cur  counts
		want baseline
	}{
		{
			name: "lowers to current",
			cur:  counts{"cli/cmd": {"errcheck": 1, "wsl_v5": 10}, "shared": {"godot": 2}},
			want: baseline{Total: 13, Packages: counts{"cli/cmd": {"errcheck": 1, "wsl_v5": 10}, "shared": {"godot": 2}}},
		},
		{
			name: "never raises",
			cur:  counts{"cli/cmd": {"errcheck": 9, "wsl_v5": 10}, "shared": {"godot": 2}},
			want: baseline{Total: 15, Packages: counts{"cli/cmd": {"errcheck": 3, "wsl_v5": 10}, "shared": {"godot": 2}}},
		},
		{
			name: "new package and linter are not added",
			cur: counts{
				"cli/cmd":    {"errcheck": 3, "wsl_v5": 10, "gosec": 4},
				"shared":     {"godot": 2},
				"shared/new": {"godot": 1},
			},
			want: baseline{Total: 15, Packages: counts{"cli/cmd": {"errcheck": 3, "wsl_v5": 10}, "shared": {"godot": 2}}},
		},
		{
			name: "reached zero is dropped, and so is an emptied package",
			cur:  counts{"cli/cmd": {"wsl_v5": 4}},
			want: baseline{Total: 4, Packages: counts{"cli/cmd": {"wsl_v5": 4}}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := bump(base, test.cur); !reflect.DeepEqual(got, test.want) {
				t.Errorf("bump = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestRecord(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cur  counts
		want baseline
	}{
		{
			name: "takes current counts, raises included",
			cur:  counts{"cli/cmd": {"errcheck": 9}, ".": {"godot": 1}},
			want: baseline{Total: 10, Packages: counts{"cli/cmd": {"errcheck": 9}, ".": {"godot": 1}}},
		},
		{
			name: "drops zero counts and empty packages",
			cur:  counts{"cli/cmd": {"errcheck": 0, "gosec": 2}, "shared": {"godot": 0}},
			want: baseline{Total: 2, Packages: counts{"cli/cmd": {"gosec": 2}}},
		},
		{
			name: "empty run",
			cur:  counts{},
			want: baseline{Total: 0, Packages: counts{}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := record(test.cur); !reflect.DeepEqual(got, test.want) {
				t.Errorf("record = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestParseReport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		json    string
		want    counts
		wantErr error
	}{
		{
			name: "counts per package dir and linter",
			json: `{"Issues":[
				{"FromLinter":"errcheck","Pos":{"Filename":"cli/cmd/a.go"}},
				{"FromLinter":"errcheck","Pos":{"Filename":"cli/cmd/b.go"}},
				{"FromLinter":"godot","Pos":{"Filename":"cli/cmd/a.go"}},
				{"FromLinter":"godot","Pos":{"Filename":"magefile.go"}},
				{"FromLinter":"godot","Pos":{"Filename":"/repo/shared/x.go"}}
			],"Report":{"Linters":[]}}`,
			want: counts{
				"cli/cmd": {"errcheck": 2, "godot": 1},
				".":       {"godot": 1},
				"shared":  {"godot": 1},
			},
			wantErr: nil,
		},
		{
			name:    "no issues",
			json:    `{"Issues":null,"Report":{}}`,
			want:    counts{},
			wantErr: nil,
		},
		{
			name:    "typecheck finding means the run collapsed",
			json:    `{"Issues":[{"FromLinter":"typecheck","Pos":{"Filename":"shared/a.go"}}]}`,
			want:    nil,
			wantErr: errBadRun,
		},
		{
			name:    "report error",
			json:    `{"Issues":[],"Report":{"Error":"can't load config"}}`,
			want:    nil,
			wantErr: errBadRun,
		},
		{
			name:    "report warning",
			json:    `{"Issues":[],"Report":{"Warnings":[{"Tag":"runner","Text":"skipped"}]}}`,
			want:    nil,
			wantErr: errBadRun,
		},
		{
			name:    "not JSON",
			json:    `{`,
			want:    nil,
			wantErr: errBadReport,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseReport([]byte(test.json), "/repo")
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("err = %v, want %v", err, test.wantErr)
			}

			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("counts = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPackageDirOutsideRoot(t *testing.T) {
	t.Parallel()

	// An absolute path that cannot be made relative is kept as is.
	if got := packageDir("/other/x.go", ""); got != "/other" {
		t.Errorf("packageDir = %q", got)
	}

	if got := packageDir("./a.go", "/repo"); got != "." {
		t.Errorf("packageDir(./a.go) = %q, want .", got)
	}
}

func TestPlausible(t *testing.T) {
	t.Parallel()

	cur := counts{"a": {"x": 40}}

	tests := []struct {
		name      string
		baseTotal int
		wantErr   error
	}{
		{name: "no baseline yet", baseTotal: 0, wantErr: nil},
		{name: "half the baseline is fine", baseTotal: 80, wantErr: nil},
		{name: "under half is a cut-short run", baseTotal: 81, wantErr: errBadRun},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := plausible(cur, test.baseTotal)
			if !errors.Is(err, test.wantErr) {
				t.Errorf("plausible = %v, want %v", err, test.wantErr)
			}
		})
	}
}

func TestBaselineFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "b.json")

	got, err := loadBaseline(file)
	if err != nil || got.Total != 0 || got.Packages == nil {
		t.Fatalf("missing file: %+v, %v", got, err)
	}

	want := baseline{Total: 3, Packages: counts{"a": {"x": 1, "y": 2}}}
	must(t, saveBaseline(file, want))

	got, err = loadBaseline(file)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip: %+v, %v", got, err)
	}

	data, err := os.ReadFile(file) //nolint:gosec // G304: test temp file.
	must(t, err)

	if !strings.Contains(string(data), `"x": 1,`+"\n") {
		t.Errorf("baseline not indented with sorted keys:\n%s", data)
	}

	for name, body := range map[string]string{
		"bad json":       "{",
		"total mismatch": `{"total": 9, "packages": {"a": {"x": 1}}}`,
	} {
		must(t, os.WriteFile(file, []byte(body), 0o600))

		_, err = loadBaseline(file)
		if !errors.Is(err, errBadBaseline) {
			t.Errorf("%s: err = %v, want errBadBaseline", name, err)
		}
	}

	must(t, os.WriteFile(file, []byte(`{"total": 0}`), 0o600))

	got, err = loadBaseline(file)
	if err != nil || got.Packages == nil {
		t.Errorf("null packages: %+v, %v", got, err)
	}

	_, err = loadBaseline(dir)
	if err == nil {
		t.Error("reading a directory should fail")
	}

	err = saveBaseline(filepath.Join(dir, "no", "such", "b.json"), want)
	if err == nil {
		t.Error("save into a missing directory should fail")
	}
}

func TestUnionKeys(t *testing.T) {
	t.Parallel()

	got := unionKeys(map[string]int{"b": 1, "a": 1}, map[string]int{"c": 1, "a": 2})
	if want := []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unionKeys = %v, want %v", got, want)
	}
}

// lintJSON builds golangci-lint JSON with n findings of one linter in one file.
func lintJSON(file, linter string, n int) string {
	issues := make([]string, 0, n)
	for range n {
		issues = append(issues, `{"FromLinter":"`+linter+`","Pos":{"Filename":"`+file+`"}}`)
	}

	return `{"Issues":[` + strings.Join(issues, ",") + `],"Report":{}}`
}

// TestRunEndToEnd drives the command through record, check, a regression,
// a fix that was not bumped, bump, and the guards.
func TestRunEndToEnd(t *testing.T) {
	t.Chdir(t.TempDir())

	write := func(n int) {
		t.Helper()
		must(t, os.WriteFile("lint.json", []byte(lintJSON("cli/cmd/a.go", "errcheck", n)), 0o600))
	}

	exec := func(args ...string) (code int, out string) {
		t.Helper()

		var stdout, stderr bytes.Buffer

		code = run(args, &stdout, &stderr)

		return code, stdout.String() + stderr.String()
	}

	write(10)

	if code, out := exec("record"); code != exitOK || !strings.Contains(out, "0 -> 10") {
		t.Fatalf("record = %d\n%s", code, out)
	}

	if code, out := exec("check"); code != exitOK || !strings.Contains(out, "OK") {
		t.Errorf("clean check = %d\n%s", code, out)
	}

	write(11)

	if code, out := exec("check"); code != exitFail || !strings.Contains(out, "cli/cmd errcheck: 10 -> 11") {
		t.Errorf("regression check = %d\n%s", code, out)
	}

	if code, out := exec("bump"); code != exitOK || !strings.Contains(out, "gained findings") {
		t.Errorf("bump with a regression = %d\n%s", code, out)
	}

	write(8)

	if code, out := exec("check"); code != exitFail || !strings.Contains(out, "mage lintBump") {
		t.Errorf("unbumped fix check = %d\n%s", code, out)
	}

	if code, out := exec("bump"); code != exitOK || !strings.Contains(out, "10 -> 8") {
		t.Errorf("bump = %d\n%s", code, out)
	}

	if code, out := exec("check"); code != exitOK {
		t.Errorf("check after bump = %d\n%s", code, out)
	}

	// A run cut short to under half the baseline is refused by check and bump.
	write(3)

	for _, cmd := range []string{"check", "bump"} {
		if code, out := exec(cmd); code != exitFail || !strings.Contains(out, "not trustworthy") {
			t.Errorf("%s on a cut-short run = %d\n%s", cmd, code, out)
		}
	}

	// A typecheck collapse is refused even by record.
	must(t, os.WriteFile("lint.json", []byte(lintJSON("shared/a.go", "typecheck", 1)), 0o600))

	if code, out := exec("record"); code != exitFail || !strings.Contains(out, "does not compile") {
		t.Errorf("record on a typecheck failure = %d\n%s", code, out)
	}
}

func TestRunErrors(t *testing.T) {
	t.Chdir(t.TempDir())

	var out bytes.Buffer

	for _, args := range [][]string{nil, {"bogus"}, {"check", "-nope"}} {
		if code := run(args, &out, &out); code != exitUsage {
			t.Errorf("run(%v) = %d, want %d", args, code, exitUsage)
		}
	}

	if !strings.Contains(out.String(), "golangci-lint version bump") {
		t.Errorf("usage does not explain when to use record:\n%s", out.String())
	}

	for _, cmd := range []string{"check", "bump", "record"} {
		if code := run([]string{cmd, "-lint", "missing.json"}, &out, &out); code != exitFail {
			t.Errorf("%s with no lint.json = %d", cmd, code)
		}
	}

	must(t, os.WriteFile("lint.json", []byte(lintJSON("a/b.go", "godot", 1)), 0o600))
	must(t, os.WriteFile(".lint-baseline.json", []byte("{"), 0o600))

	for _, cmd := range []string{"check", "bump", "record"} {
		if code := run([]string{cmd}, &out, &out); code != exitFail {
			t.Errorf("%s with a bad baseline = %d", cmd, code)
		}
	}

	// The baseline path is a directory: reading and writing it fail.
	must(t, os.Remove(".lint-baseline.json"))
	must(t, os.Mkdir(".lint-baseline.json", 0o750))

	for _, cmd := range []string{"bump", "record"} {
		if code := run([]string{cmd}, &out, &out); code != exitFail {
			t.Errorf("%s with an unreadable baseline = %d", cmd, code)
		}
	}

	if code := run([]string{"record", "-baseline", "no/such/dir/b.json"}, &out, &out); code != exitFail {
		t.Errorf("record into a missing directory = %d", code)
	}

	if code := run([]string{"bump", "-baseline", "no/such/dir/b.json"}, &out, &out); code != exitFail {
		t.Errorf("bump into a missing directory = %d", code)
	}

	if code := emit(failingWriter{}, "x", exitOK); code != exitFail {
		t.Errorf("emit to a failing writer = %d", code)
	}
}

type failingWriter struct{}

var errWrite = errors.New("write failed")

func (failingWriter) Write([]byte) (int, error) { return 0, errWrite }
