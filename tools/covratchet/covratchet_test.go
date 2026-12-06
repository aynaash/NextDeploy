package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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

// mustFuncs parses src and fails the test if it does not parse.
func mustFuncs(t *testing.T, name, src string) []*fn {
	t.Helper()

	funcs, _, err := declaredFuncs(name, []byte(src))
	must(t, err)

	return funcs
}

const testProfile = `mode: atomic
example.com/m/a.go:3.16,5.2 2 1
example.com/m/a.go:7.16,9.2 1 0
example.com/m/a.go:7.16,9.2 1 4
example.com/m/sub/b.go:3.14,5.2 3 0
`

func TestParseProfileMergesDuplicates(t *testing.T) {
	p, err := parseProfile(strings.NewReader(testProfile), "example.com/m")
	if err != nil {
		t.Fatal(err)
	}

	a := p.files["a.go"]
	if len(a) != 2 {
		t.Fatalf("a.go blocks = %d, want 2 (duplicate merged)", len(a))
	}

	if a[1].count != 4 {
		t.Errorf("merged count = %d, want the higher 4", a[1].count)
	}

	if _, ok := p.files["sub/b.go"]; !ok {
		t.Errorf("module prefix not stripped: %v", p.files)
	}
}

func TestParseProfileRejectsBadLines(t *testing.T) {
	for _, in := range []string{"no-colon-here\n", "a.go:1.1,2.2 x y\n"} {
		if _, err := parseProfile(strings.NewReader(in), "m"); err == nil {
			t.Errorf("parseProfile(%q) = nil error, want error", in)
		}
	}
}

func TestSummary(t *testing.T) {
	p, err := parseProfile(strings.NewReader(testProfile), "example.com/m")
	must(t, err)

	s := p.summary()
	// 6 statements, 3 covered (2 in Old, 1 in the merged block).
	if s.Total != 50 {
		t.Errorf("total = %v, want 50", s.Total)
	}

	if s.Packages["."] != 100 || s.Packages["sub"] != 0 {
		t.Errorf("packages = %v", s.Packages)
	}

	empty := (&profile{files: map[string][]block{"x/y.go": nil}}).summary()
	if empty.Total != 0 || len(empty.Packages) != 0 {
		t.Errorf("empty summary = %+v", empty)
	}
}

func TestReadModulePath(t *testing.T) {
	if got := readModulePath([]byte("// c\nmodule \"example.com/m\"\n\ngo 1.26\n")); got != "example.com/m" {
		t.Errorf("got %q", got)
	}

	if got := readModulePath([]byte("go 1.26\n")); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestCompare(t *testing.T) {
	base := baseline{Total: 50, Packages: map[string]float64{"a": 50, "b": 80, "gone": 10}}
	cur := baseline{Total: 49.95, Packages: map[string]float64{
		"a":   49.7, // within slack.
		"b":   70,   // regression.
		"new": 30,   // not recorded.
	}}

	r := compare(base, cur)
	if len(r.regressions) != 1 || !strings.HasPrefix(r.regressions[0], "b:") {
		t.Errorf("regressions = %v", r.regressions)
	}

	if len(r.stale) != 2 {
		t.Errorf("stale = %v, want new package + gone package", r.stale)
	}

	if r.ok() {
		t.Error("ok() = true")
	}

	r = compare(base, baseline{Total: 40, Packages: map[string]float64{"a": 60, "b": 80, "gone": 10}})
	if len(r.regressions) != 1 || !strings.HasPrefix(r.regressions[0], "total") {
		t.Errorf("total regression not caught: %v", r.regressions)
	}

	if len(r.stale) != 1 || !strings.HasPrefix(r.stale[0], "a:") {
		t.Errorf("package ahead of baseline not flagged stale: %v", r.stale)
	}

	r = compare(base, baseline{Total: 52, Packages: base.Packages})
	if len(r.stale) != 1 || !strings.HasPrefix(r.stale[0], "total") {
		t.Errorf("total ahead of baseline not flagged stale: %v", r.stale)
	}

	if !compare(base, base).ok() {
		t.Error("identical coverage should pass")
	}
}

func TestBumpNeverLowers(t *testing.T) {
	base := baseline{Total: 50, Packages: map[string]float64{"a": 50, "b": 80, "gone": 1}}
	cur := baseline{Total: 45, Packages: map[string]float64{"a": 60, "b": 70, "new": 5}}

	got := bump(base, cur)
	if got.Total != 50 {
		t.Errorf("total = %v, want 50 (kept)", got.Total)
	}

	want := map[string]float64{"a": 60, "b": 80, "new": 5}
	if len(got.Packages) != len(want) {
		t.Fatalf("packages = %v, want %v", got.Packages, want)
	}

	for k, v := range want {
		if got.Packages[k] != v {
			t.Errorf("%s = %v, want %v", k, got.Packages[k], v)
		}
	}
}

func TestBaselineRoundTrip(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "b.json")

	b, err := loadBaseline(file)
	if err != nil || b.Total != 0 || b.Packages == nil {
		t.Fatalf("missing file: %+v, %v", b, err)
	}

	must(t, saveBaseline(file, baseline{Total: 12.5, Packages: map[string]float64{"x": 1}}))

	b, err = loadBaseline(file)
	if err != nil || b.Total != 12.5 || b.Packages["x"] != 1 {
		t.Fatalf("round trip: %+v, %v", b, err)
	}

	must(t, os.WriteFile(file, []byte(`{"total": 3}`), 0o600))

	if b, err = loadBaseline(file); err != nil || b.Packages == nil {
		t.Errorf("null packages: %+v, %v", b, err)
	}

	must(t, os.WriteFile(file, []byte("{"), 0o600))

	if _, err = loadBaseline(file); err == nil {
		t.Error("bad JSON accepted")
	}

	if _, err = loadBaseline(dir); err == nil {
		t.Error("reading a directory should fail")
	}

	err = saveBaseline(filepath.Join(dir, "no", "such", "b.json"), b)
	if err == nil {
		t.Error("save into missing dir should fail")
	}
}

const srcWithFuncs = `package m

// Plain is a function.
func Plain() int {
	return 1
}

func (s *Store[K, V]) Get() {}

func (s Single[T]) One() {}

func (t T) Value() {}

//coverage:ignore needs a network
func Ignored() {}

//coverage:ignore
func NoReason() {}

func main() {}

func init() {}

func bodiless()
`

func TestDeclaredFuncs(t *testing.T) {
	funcs, skip, err := declaredFuncs("m.go", []byte(srcWithFuncs))
	if err != nil || skip {
		t.Fatalf("skip=%v err=%v", skip, err)
	}

	got := map[string]*fn{}
	for _, f := range funcs {
		got[f.key] = f
	}

	for _, k := range []string{"Plain", "Store.Get", "Single.One", "T.Value", "Ignored", "NoReason", "main", "init"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing %s in %v", k, got)
		}
	}

	if _, ok := got["bodiless"]; ok {
		t.Error("function without a body should be skipped")
	}

	if g := got["Ignored"]; !g.hasIgnore || g.ignore != "needs a network" {
		t.Errorf("Ignored = %+v", g)
	}

	if g := got["NoReason"]; !g.hasIgnore || g.ignore != "" {
		t.Errorf("NoReason = %+v", g)
	}

	if !got["main"].exemptName || !got["init"].exemptName || got["Plain"].exemptName {
		t.Error("only main and init are exempt by name")
	}

	if got["Plain"].line != 4 {
		t.Errorf("Plain line = %d", got["Plain"].line)
	}
}

func TestDeclaredFuncsSkipsAndErrors(t *testing.T) {
	for name, src := range map[string]string{
		"generated":  "// Code generated by x. DO NOT EDIT.\n\npackage m\n\nfunc F() {}\n",
		"build-tag":  "//go:build linux\n\npackage m\n\nfunc F() {}\n",
		"build-late": "// doc\n\n//go:build mage\n\npackage m\n\nfunc F() {}\n",
	} {
		if _, skip, err := declaredFuncs("x.go", []byte(src)); err != nil || !skip {
			t.Errorf("%s: skip=%v err=%v, want skip", name, skip, err)
		}
	}

	if _, skip, err := declaredFuncs("x.go", []byte("// just a comment\npackage m\n// after\nfunc F() {}\n")); err != nil || skip {
		t.Error("ordinary comments should not skip the file")
	}

	if _, _, err := declaredFuncs("x.go", []byte("not go")); err == nil {
		t.Error("parse error not returned")
	}
}

func TestExistedBeforeRenamedType(t *testing.T) {
	old := mustFuncs(t, "o.go", "package m\n\nfunc (c *CaddyManager) Get() {}\n\nfunc (k Keep) Get() {}\n\nfunc Plain() {}\n")
	cur := mustFuncs(t, "n.go", "package m\n\nfunc (c *Manager) Get() {}\n\nfunc (c *Manager) Put() {}\n\nfunc (k Keep) Get() {}\n\nfunc (k Keep) Put() {}\n\nfunc Plain() {}\n\nfunc Get() {}\n")

	want := map[string]bool{
		"Manager.Get": true,  // CaddyManager renamed to Manager.
		"Manager.Put": false, // genuinely new.
		"Keep.Get":    true,
		"Keep.Put":    false, // Keep still exists, so Get on it does not cover Put.
		"Plain":       true,
		"Get":         false, // a plain function is never matched to a method.
	}
	for _, f := range cur {
		if got := existedBefore(f, old, cur); got != want[f.key] {
			t.Errorf("%s: existedBefore = %v, want %v", f.key, got, want[f.key])
		}
	}
}

func TestRecvNameUnknown(t *testing.T) {
	if got := recvName(nil); got != "?" {
		t.Errorf("got %q", got)
	}
}

func TestFuncCoverage(t *testing.T) {
	funcs := mustFuncs(t, "m.go", srcWithFuncs)
	plain := funcs[0] // lines 4-6.

	blocks := []block{
		{startLine: 4, startCol: 18, endLine: 6, endCol: 2, stmts: 1, count: 3}, // inside.
		{startLine: 8, startCol: 1, endLine: 8, endCol: 30, stmts: 5, count: 0}, // outside.
	}
	if s, c := funcCoverage(blocks, plain); s != 1 || c != 1 {
		t.Errorf("stmts=%d covered=%d", s, c)
	}

	blocks[0].count = 0
	if s, c := funcCoverage(blocks, plain); s != 1 || c != 0 {
		t.Errorf("uncovered: stmts=%d covered=%d", s, c)
	}
}

func TestParseNameStatus(t *testing.T) {
	out := "A\tnew.go\nM\tmod.go\nD\tdel.go\nR087\told.go\tmoved.go\nC100\tsrc.go\tcopy.go\nR100\tbroken\n\n"
	got := parseNameStatus(out)

	want := []change{{"new.go", ""}, {"mod.go", "mod.go"}, {"moved.go", "old.go"}, {"copy.go", "src.go"}}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func TestCheckNewFuncs(t *testing.T) {
	files := map[string]string{
		"base:a.go":     "package m\n\nfunc Old() {\n\tprintln()\n}\n",
		"a.go":          "package m\n\nfunc Old() {\n\tprintln()\n}\n\nfunc New() {\n\tprintln()\n}\n\nfunc Ran() {\n\tprintln()\n}\n",
		"gen.go":        "// Code generated by x. DO NOT EDIT.\n\npackage m\n\nfunc G() {}\n",
		"ign.go":        "package m\n\n//coverage:ignore\nfunc NoReason() {\n\tprintln()\n}\n\n//coverage:ignore needs ssh\nfunc Fine() {\n\tprintln()\n}\n",
		"unbuilt.go":    "package m\n\nfunc U() {\n\tprintln()\n}\n",
		"other/x.go":    "package other\n\nfunc X() {}\n",
		"a_test.go":     "package m\n",
		"base:moved.go": "package m\n\nfunc Moved() {\n\tprintln()\n}\n",
		"renamed.go":    "package m\n\nfunc Moved() {\n\tprintln()\n}\n",
	}
	read := func(rev, file string) ([]byte, error) {
		if rev != "" {
			file = "base:" + file
		}

		s, ok := files[file]
		if !ok {
			return nil, os.ErrNotExist
		}

		return []byte(s), nil
	}
	prof := &profile{files: map[string][]block{
		"a.go": {
			{3, 12, 5, 2, 1, 1},   // Old.
			{7, 12, 9, 2, 1, 0},   // New: never ran.
			{11, 12, 13, 2, 1, 2}, // Ran.
		},
		"ign.go":     {{4, 17, 6, 2, 1, 0}, {9, 13, 11, 2, 1, 0}},
		"renamed.go": {{3, 14, 5, 2, 1, 0}},
	}}
	changes := []change{
		{"a.go", "a.go"},
		{"gen.go", ""},
		{"ign.go", ""},
		{"unbuilt.go", ""},
		{"other/x.go", ""},
		{"a_test.go", ""},
		{"README.md", ""},
		{"renamed.go", "moved.go"},
	}

	bad, skipped, err := checkNewFuncs(changes, "base", prof, read)
	if err != nil {
		t.Fatal(err)
	}

	if len(bad) != 2 || bad[0].key != "New" || bad[1].key != "NoReason" {
		t.Errorf("bad = %v", bad)
	}

	if !strings.Contains(bad[0].String(), "a.go:7: New") {
		t.Errorf("String() = %q", bad[0].String())
	}

	if len(skipped) != 2 {
		t.Errorf("skipped = %v, want gen.go and unbuilt.go", skipped)
	}

	for name, c := range map[string]change{
		"missing file":     {"nope.go", ""},
		"missing base":     {"a.go", "nope.go"},
		"unparseable":      {"bad.go", ""},
		"unparseable base": {"a.go", "badbase.go"},
	} {
		files["bad.go"] = "nope"
		files["base:badbase.go"] = "nope"

		if _, _, err = checkNewFuncs([]change{c}, "base", prof, read); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// TestRunEndToEnd drives the command in a throwaway git repo.
func TestRunEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	dir := t.TempDir()
	t.Chdir(dir)

	sh := func(args ...string) {
		t.Helper()

		gitArgs := append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)

		cmd := exec.CommandContext(t.Context(), "git", gitArgs...) //nolint:gosec // G204: test drives git with fixed args.
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, body string) {
		t.Helper()

		err := os.WriteFile(name, []byte(body), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/m\n\ngo 1.26\n")
	write("a.go", "package m\n\nfunc Old() int {\n\treturn 1\n}\n")
	sh("init", "-q")
	sh("add", ".")
	sh("commit", "-qm", "base")

	write("a.go", "package m\n\nfunc Old() int {\n\treturn 1\n}\n\nfunc New() int {\n\treturn 2\n}\n")
	write("b.go", "package m\n\nfunc B() int {\n\treturn 3\n}\n")
	write("coverage.out", "mode: atomic\n"+
		"example.com/m/a.go:3.16,5.2 1 1\n"+
		"example.com/m/a.go:7.16,9.2 1 0\n"+
		"example.com/m/b.go:3.14,5.2 1 1\n")

	var out, errOut bytes.Buffer
	if code := run([]string{"newfuncs", "-base", "HEAD"}, &out, &errOut); code != 1 {
		t.Fatalf("newfuncs = %d, want 1\n%s%s", code, out.String(), errOut.String())
	}

	if !strings.Contains(out.String(), "a.go:7: New") || strings.Contains(out.String(), "B —") {
		t.Errorf("newfuncs output:\n%s", out.String())
	}

	// Cover New and the rule passes.
	write("coverage.out", "mode: atomic\n"+
		"example.com/m/a.go:3.16,5.2 1 1\n"+
		"example.com/m/a.go:7.16,9.2 1 1\n"+
		"example.com/m/b.go:3.14,5.2 1 1\n")
	out.Reset()

	if code := run([]string{"newfuncs", "-base", "HEAD"}, &out, &errOut); code != 0 {
		t.Fatalf("newfuncs = %d, want 0\n%s", code, out.String())
	}

	// No baseline yet: check fails as stale, bump records it, check passes.
	out.Reset()

	if code := run([]string{"check"}, &out, &errOut); code != 1 || !strings.Contains(out.String(), "mage coverBump") {
		t.Errorf("check before bump = %d\n%s", code, out.String())
	}

	out.Reset()

	if code := run([]string{"bump"}, &out, &errOut); code != 0 {
		t.Fatalf("bump = %d\n%s%s", code, out.String(), errOut.String())
	}

	out.Reset()

	if code := run([]string{"check"}, &out, &errOut); code != 0 {
		t.Errorf("check after bump = %d\n%s", code, out.String())
	}

	// Coverage drops: check fails as a regression.
	write("coverage.out", "mode: atomic\nexample.com/m/a.go:3.16,5.2 1 1\nexample.com/m/a.go:7.16,9.2 1 0\nexample.com/m/b.go:3.14,5.2 1 0\n")
	out.Reset()

	if code := run([]string{"check"}, &out, &errOut); code != 1 || !strings.Contains(out.String(), "coverage dropped") {
		t.Errorf("check after drop = %d\n%s", code, out.String())
	}

	// Argument and input errors.
	errOut.Reset()

	for _, args := range [][]string{nil, {"bogus"}, {"check", "-nope"}} {
		if code := run(args, &out, &errOut); code != 2 {
			t.Errorf("run(%v) = %d, want 2", args, code)
		}
	}

	if code := run([]string{"newfuncs", "-base", "no-such-ref"}, &out, &errOut); code != 1 {
		t.Errorf("bad base ref = %d, want 1", code)
	}

	write(".coverage-baseline.json", "{")

	if code := run([]string{"check"}, &out, &errOut); code != 1 {
		t.Errorf("bad baseline check = %d", code)
	}

	if code := run([]string{"bump"}, &out, &errOut); code != 1 {
		t.Errorf("bad baseline bump = %d", code)
	}

	must(t, os.Remove(".coverage-baseline.json"))
	must(t, os.Mkdir(".coverage-baseline.json", 0o750))
	must(t, os.WriteFile(".coverage-baseline.json/x", nil, 0o600))

	if code := run([]string{"bump"}, &out, &errOut); code != 1 {
		t.Errorf("unwritable baseline bump = %d", code)
	}

	if code := run([]string{"check", "-profile", "missing.out"}, &out, &errOut); code != 1 {
		t.Errorf("missing profile = %d", code)
	}

	must(t, os.Remove("go.mod"))

	if code := run([]string{"check"}, &out, &errOut); code != 1 {
		t.Errorf("no go.mod = %d", code)
	}
}

func TestReadSource(t *testing.T) {
	if _, err := readSource("", "does-not-exist.go"); err == nil {
		t.Error("missing working-tree file read without error")
	}

	if _, err := git("definitely-not-a-git-command"); err == nil {
		t.Error("bad git command returned no error")
	}
}
