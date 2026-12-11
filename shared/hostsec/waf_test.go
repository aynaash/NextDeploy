package hostsec

import (
	"encoding/json"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
)

// legacyFragment is the coraza_waf block every release before the CRS
// Includes rendered: the engine is On, but no rule is loaded.
const legacyFragment = `old.example.com {
	coraza_waf {
		load_owasp_crs
		directives "
			SecRuleEngine On
			SecRequestBodyAccess On
		"
	}
	reverse_proxy 127.0.0.1:3000
}
`

// generatedFragment is the shared/caddy golden for name, so the check is
// tested against what the generator really renders for each mode.
func generatedFragment(t *testing.T, name string) string {
	t.Helper()

	data, err := fs.ReadFile(os.DirFS("../caddy/testdata"), name+".golden")
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func writeFragment(t *testing.T, sys System, app, body string) {
	t.Helper()

	writeRooted(t, sys, "/etc/caddy/nextdeploy.d/"+app+".caddy", body)
}

func TestWAFModeOfGeneratedFragments(t *testing.T) {
	t.Parallel()

	tests := map[string]AppWAF{
		"standalone":           {App: "", Mode: wafModeDetect, NoRules: false},
		"standalone_waf_block": {App: "", Mode: wafModeBlock, NoRules: false},
		"standalone_waf_off":   {App: "", Mode: wafModeOff, NoRules: false},
		"export_default_dir":   {App: "", Mode: wafModeDetect, NoRules: false},
	}
	for golden, want := range tests {
		if got := wafModeOf(generatedFragment(t, golden)); got != want {
			t.Errorf("%s: wafModeOf = %+v, want %+v", golden, got, want)
		}
	}

	if got := wafModeOf(legacyFragment); got.Mode != wafModeOff || !got.NoRules {
		t.Errorf("legacy fragment: wafModeOf = %+v, want off with no rules", got)
	}
}

func TestCheckWAFFindings(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	writeFragment(t, sys, "shop", generatedFragment(t, "standalone_waf_block"))
	writeFragment(t, sys, "blog", generatedFragment(t, "standalone"))
	writeFragment(t, sys, "api", generatedFragment(t, "standalone_waf_off"))
	writeFragment(t, sys, "old", legacyFragment)
	writeRooted(t, sys, "/etc/caddy/nextdeploy.d/notes.txt", "not a fragment")

	apps := appWAFModes(sys)

	want := []AppWAF{
		{App: "api", Mode: wafModeOff, NoRules: false},
		{App: "blog", Mode: wafModeDetect, NoRules: false},
		{App: "old", Mode: wafModeOff, NoRules: true},
		{App: "shop", Mode: wafModeBlock, NoRules: false},
	}
	if !slices.Equal(apps, want) {
		t.Fatalf("appWAFModes = %+v, want %+v", apps, want)
	}

	got := checkWAF(apps)
	if len(got) != 2 {
		t.Fatalf("findings = %+v, want a high and a medium", got)
	}

	high, medium := got[0], got[1]
	if high.Severity != High || high.Check != chkWAF || len(high.Detail) != 2 ||
		!strings.HasPrefix(high.Detail[0], "api (app.waf.mode: off)") ||
		!strings.Contains(high.Detail[1], "old (coraza_waf loads no rules") ||
		!strings.Contains(high.Fix, "app.waf.mode: block") {
		t.Errorf("off finding = %+v", high)
	}

	if medium.Severity != Medium || medium.Check != chkWAF || !slices.Equal(medium.Detail, []string{"blog"}) ||
		!strings.Contains(medium.Title, "detection-only") || !strings.Contains(medium.Title, "/var/log/caddy/audit.log") ||
		!strings.Contains(medium.Fix, "app.waf.mode: block") {
		t.Errorf("detect finding = %+v", medium)
	}
}

func TestCheckWAFPassesAndStaysQuiet(t *testing.T) {
	t.Parallel()

	if got := checkWAF(nil); got != nil {
		t.Errorf("no apps: findings = %+v, want none", got)
	}

	got := checkWAF([]AppWAF{{App: "shop", Mode: wafModeBlock, NoRules: false}})
	if len(got) != 1 || got[0].Severity != OK || got[0].Check != chkWAF {
		t.Errorf("every app blocks: findings = %+v, want one OK", got)
	}

	sys := scriptedSystem(t, nil)
	writeFragment(t, sys, "gone", "")

	err := os.Chmod(sys.path("/etc/caddy/nextdeploy.d/gone.caddy"), 0)
	if err != nil {
		t.Fatal(err)
	}

	if os.Geteuid() != 0 {
		if apps := appWAFModes(sys); apps != nil {
			t.Errorf("an unreadable fragment must be skipped: %+v", apps)
		}
	}
}

// The report carries every app's mode in --json, next to the finding.
func TestRunReportsWAFModes(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	writeFragment(t, sys, "blog", generatedFragment(t, "standalone"))

	rep := Run(sys, emptyOptions())

	if !slices.Equal(rep.WAF, []AppWAF{{App: "blog", Mode: wafModeDetect, NoRules: false}}) {
		t.Errorf("report WAF = %+v", rep.WAF)
	}

	if !slices.ContainsFunc(rep.Findings, func(f Finding) bool { return f.Check == chkWAF && f.Severity == Medium }) {
		t.Errorf("Run did not report detection-only: %+v", rep.Findings)
	}

	out, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(out), `"waf":[{"app":"blog","mode":"detect"}]`) {
		t.Errorf("JSON lacks the WAF modes: %s", out)
	}
}
