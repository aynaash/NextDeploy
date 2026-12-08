package nextcompile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// installCompiledReactFixture writes testdata/compiled-react/next-<version>
// (fragments of a real next install or tarball, trimmed to the React version
// strings and fix markers; each file names its source on its first line)
// into the next package directory nextDir. keep, when not nil, picks the
// files to write by their path under the package.
func installCompiledReactFixture(t *testing.T, version, nextDir string, keep func(rel string) bool) {
	t.Helper()

	src := os.DirFS(filepath.Join("testdata", "compiled-react", "next-"+version))
	installed := 0

	// The fixture holds a subset of the files the gate reads; list those, not
	// the directory, so every destination path is one of the gate's own.
	for _, rel := range append(compiledReactFiles(), compiledFlightServerFiles()...) {
		data, err := fs.ReadFile(src, rel)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			t.Fatalf("read fixture next-%s %s: %v", version, rel, err)
		}

		installed++

		if keep == nil || keep(rel) {
			writeFile(t, filepath.Join(nextDir, filepath.FromSlash(rel)), string(data))
		}
	}

	if installed == 0 {
		t.Fatalf("fixture next-%s has none of the compiled React files", version)
	}
}

// copyCompiledReactFixture installs the next-<version> fixture into a
// temporary next package directory and returns it.
func copyCompiledReactFixture(t *testing.T, version string) string {
	t.Helper()

	nextDir := filepath.Join(t.TempDir(), "node_modules", "next")
	installCompiledReactFixture(t, version, nextDir, nil)

	return nextDir
}

// copyStandaloneCompiledReactFixture is copyCompiledReactFixture as output
// file tracing leaves it in .next/standalone/node_modules/next: only the
// app-page runtimes, no compiled react or react-server-dom directories.
func copyStandaloneCompiledReactFixture(t *testing.T, version string) string {
	t.Helper()

	nextDir := filepath.Join(t.TempDir(), ".next", "standalone", "node_modules", "next")
	installCompiledReactFixture(t, version, nextDir, func(rel string) bool {
		return strings.HasPrefix(rel, "dist/compiled/next-server/")
	})

	return nextDir
}

// gateOutcome names what a gate call decided: refuse, warn or pass.
func gateOutcome(t *testing.T, warnings []string, err error) string {
	t.Helper()

	switch {
	case errors.Is(err, ErrVulnerableRSCPackage):
		return "refuse"
	case err != nil:
		t.Fatalf("unexpected error %v", err)

		return ""
	case len(warnings) > 0:
		return "warn"
	default:
		return "pass"
	}
}

func TestCompiledReactVersions_RealInstalls(t *testing.T) {
	t.Parallel()

	// Read from next 16.0.10 / 16.4.6 installs (node_modules/next) and the
	// next@16.5.0 tarball; testdata keeps only the fragments that name them.
	// Next 16.0.10 rebuilt its react-server-dom copies (dated 20251211)
	// without its react; the app-page runtimes carry the canary and the
	// experimental build.
	cases := map[string][]string{
		"16.0.10": {
			"19.3.0-canary-419bf4ac-20251211", "19.3.0-canary-52684925-20251110",
			"19.3.0-experimental-52684925-20251110",
		},
		"16.4.6": {"19.3.0-canary-278794d7-20261002", "19.3.0-experimental-278794d7-20261002"},
		"16.5.0": {"19.3.0-canary-89d7b2b4-20261123", "19.3.0-experimental-89d7b2b4-20261123"},
	}
	for next, want := range cases {
		if got := compiledReactVersions(copyCompiledReactFixture(t, next)); !slices.Equal(got, want) {
			t.Errorf("next %s: compiled React %q, want %q", next, got, want)
		}
	}

	// A standalone tree keeps only the app-page runtimes: they name the
	// React build too.
	standalone := compiledReactVersions(copyStandaloneCompiledReactFixture(t, "16.4.6"))
	if want := []string{"19.3.0-canary-278794d7-20261002", "19.3.0-experimental-278794d7-20261002"}; !slices.Equal(standalone, want) {
		t.Errorf("standalone next 16.4.6: compiled React %q, want %q", standalone, want)
	}

	if got := compiledReactVersions(t.TempDir()); got != nil {
		t.Errorf("no compiled React: %q", got)
	}
}

func TestCheckCompiledReact_OnlyAdvisoriesNextDidNotPatch(t *testing.T) {
	t.Parallel()

	// Next 16.0.10's compiled React is dated 2025-11-10: before the React
	// RCE GHSA-fv66 (2025-12-03) that Next patched as GHSA-9qr9 in 16.0.7
	// without a new version string. That one must not be judged by date.
	_, err := checkCompiledReact("16.0.10", copyCompiledReactFixture(t, "16.0.10"))
	if err == nil {
		t.Fatal("next 16.0.10's compiled React predates GHSA-xqc2: want a refusal")
	}

	msg := err.Error()
	for _, want := range []string{"next 16.0.10's compiled React", "GHSA-xqc2-xf4c-x3h3", "GHSA-wx67-qw84-cm4g", "15.5.28, 16.2.11, 16.4.1", "without the fix in app-page-turbo"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal should contain %q: %s", want, msg)
		}
	}

	for _, patched := range []string{"GHSA-fv66", "GHSA-2m3v", "GHSA-925w", "GHSA-rv78"} {
		if strings.Contains(msg, patched) {
			t.Errorf("%s has a Next counterpart and is judged by the Next release, not the compiled build: %s", patched, msg)
		}
	}
}

// Next patches its compiled React without changing its version string, so
// the date rule alone refused every Next before 16.5.0 (16.4.6's React is
// dated 2026-10-02, before the 2026-11-10 RCE GHSA-xqc2) and passed canaries
// cut before the fix. The fix's markers in Next's compiled Flight servers
// decide instead, for full installs and standalone-traced trees alike.
func TestCheckCompiledReact_FingerprintDecides(t *testing.T) {
	t.Parallel()

	cases := []struct {
		next, want string
	}{
		{"16.0.10", "refuse"},          // No marker: refused (GHSA-xqc2), GHSA-wx67 listed too.
		{"16.4.6", "pass"},             // Patched in 16.4.1 (GHSA-673q), version string unchanged.
		{"16.5.0", "pass"},             // Built after the advisory.
		{"16.5.0-canary.2", "refuse"},  // React 20261002, cut before the fix: no marker.
		{"16.5.0-canary.11", "refuse"}, // React 20261013, no marker.
		{"15.5.29", "pass"},            // 15.5.28 and later carry the fix.
		{"15.5.27", "refuse"},          // The last 15.5 release before it.
	}
	for _, install := range cases {
		for name, dir := range map[string]string{
			"full":       copyCompiledReactFixture(t, install.next),
			"standalone": copyStandaloneCompiledReactFixture(t, install.next),
		} {
			warnings, err := checkCompiledReact(install.next, dir)
			if got := gateOutcome(t, warnings, err); got != install.want {
				t.Errorf("%s next %s: %s (%q, %v), want %s", name, install.next, got, warnings, err, install.want)
			}
		}
	}

	_, err := checkCompiledReact("16.5.0-canary.11", copyCompiledReactFixture(t, "16.5.0-canary.11"))
	for _, want := range []string{"GHSA-xqc2-xf4c-x3h3", "19.3.0-canary-07dde64d-20261013", "app-page-turbo.runtime.prod.js", "15.5.28", "16.4.1"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("canary.11 refusal should contain %q: %v", want, err)
		}
	}

	// GHSA-wx67 is fixed in canary.11 (marker present): only GHSA-xqc2 is named.
	if err != nil && strings.Contains(err.Error(), "GHSA-wx67") {
		t.Errorf("canary.11 has the GHSA-wx67 fix: %v", err)
	}
}

// A copy with the fix markers but no readable version cannot tell its line:
// fixed copies pass, unfixed ones are judged by the Next release.
func TestCheckCompiledReact_FingerprintWithoutVersion(t *testing.T) {
	t.Parallel()

	stripVersions := func(t *testing.T, version string) string {
		t.Helper()

		dir := copyStandaloneCompiledReactFixture(t, version)
		for rel, data := range readCompiledFiles(dir, appPageRuntimeFiles()) {
			writeFile(t, filepath.Join(dir, filepath.FromSlash(rel)), string(datedReactVersion.ReplaceAll(data, []byte("x"))))
		}

		return dir
	}

	fixed, fixedErr := checkCompiledReact("16.4.6", stripVersions(t, "16.4.6"))
	if got := gateOutcome(t, fixed, fixedErr); got != "pass" {
		t.Errorf("unversioned 16.4.6 runtime: %s (%q)", got, fixed)
	}

	// 16.0 is below 16.4.1, the lowest 16.x line NextFixed lists for
	// GHSA-xqc2: every line that got the fix is listed, so 16.0 never did
	// (round 8, I; it used to be an undecided warning).
	_, unfixedErr := checkCompiledReact("16.0.10", stripVersions(t, "16.0.10"))
	if !errors.Is(unfixedErr, ErrVulnerableRSCPackage) || !strings.Contains(unfixedErr.Error(), "GHSA-xqc2") ||
		!strings.Contains(unfixedErr.Error(), "fixed in 16.4.1") {
		t.Errorf("unversioned 16.0.10 runtime: %v, want GHSA-xqc2 refused, fixed in 16.4.1", unfixedErr)
	}

	// Without the markers and a date, a Next release below its line's first
	// fixed one (NextFixed) decides: 15.5.27 is refused, not merely warned.
	_, lineErr := checkCompiledReact("15.5.27", stripVersions(t, "15.5.27"))
	if !errors.Is(lineErr, ErrVulnerableRSCPackage) || !strings.Contains(lineErr.Error(), "fixed in 15.5.28") {
		t.Errorf("unversioned 15.5.27 runtime: %v, want GHSA-xqc2 refused, fixed in 15.5.28", lineErr)
	}
}

// With no installed next to read, the fingerprints' NextFixed lists decide
// by the Next release: next 15.5.27 lacks the GHSA-xqc2 fix (its tarball has
// no marker, 15.5.28's does) although the Next advisory GHSA-673q lists only
// 16.x, so it is refused; it used to be a warning. Only what no line data
// decides stays a warning.
func TestCheckCompiledReact_UnreadCopyJudgedByNextRelease(t *testing.T) {
	t.Parallel()

	cases := []struct {
		next, want string
	}{
		{"15.5.20", "refuse"},          // Below both fixes on 15.5.
		{"15.5.27", "refuse"},          // GHSA-xqc2 is fixed in 15.5.28.
		{"^15.5.0", "refuse"},          // A declared range: its lowest release.
		{"15.5.28", "pass"},            // Both fixes.
		{"16.4.0", "refuse"},           // GHSA-xqc2 is fixed in 16.4.1.
		{"16.4.0-canary.31", "refuse"}, // Cut before 16.4.0, which lacks it.
		{"16.4.1", "pass"},             // Both fixes (GHSA-wx67 since 16.2.11).
		{"16.5.0", "pass"},             // A stable release of a newer line.
		{"16.4.1-canary.2", "warn"},    // May predate 16.4.1's fix.
		{"16.5.0-canary.3", "warn"},    // Canaries cut before and after it.
		// Round 8 (I): NextFixed lists every line that got a fix, so a stable
		// release of an older line of the same major never got it.
		{"16.3.2", "refuse"},           // Below 16.4.1, 16's lowest GHSA-xqc2 line.
		{"15.4.8", "refuse"},           // Every 15.0 to 15.4 release predates both fixes.
		{"15.0.0", "refuse"},           // The same.
		{"16.0.10", "refuse"},          // Below 16.2.11 and 16.4.1.
		{"16.4.6 || 16.3.8", "refuse"}, // A range: its lowest alternative, 16.3.8.
		{"15.4.0-canary.1", "warn"},    // A prerelease stays undecided.
		{"14.2.35", "warn"},            // No 14.x line data at all.
		{"latest", "warn"},             // Not a version.
	}
	for _, c := range cases {
		warnings, err := checkCompiledReact(c.next, "")
		if got := gateOutcome(t, warnings, err); got != c.want {
			t.Errorf("next %s, not installed: %s (%q, %v), want %s", c.next, got, warnings, err, c.want)
		}
	}

	_, refused := checkCompiledReact("15.5.27", "")
	for _, want := range []string{"GHSA-xqc2-xf4c-x3h3", "fixed in 15.5.28", "not installed, so judged by the Next release"} {
		if refused == nil || !strings.Contains(refused.Error(), want) {
			t.Errorf("15.5.27 refusal should contain %q: %v", want, refused)
		}
	}

	_, older := checkCompiledReact("16.3.2", "")
	for _, want := range []string{"GHSA-xqc2-xf4c-x3h3", "fixed in 16.4.1"} {
		if older == nil || !strings.Contains(older.Error(), want) {
			t.Errorf("16.3.2 refusal should contain %q: %v", want, older)
		}
	}

	if older != nil && strings.Contains(older.Error(), "GHSA-wx67") {
		t.Errorf("16.3.2 is past GHSA-wx67's 16.2.11: %v", older)
	}
}

// Round 8 (I): the lowest release a range allows is the minimum across its
// || alternatives, not the first one.
func TestLowestConcreteTakesTheMinimumAlternative(t *testing.T) {
	t.Parallel()

	for spec, want := range map[string]string{
		"16.4.6 || 16.3.8":      "16.3.8",
		"16.3.8 || 16.4.6":      "16.3.8",
		"^16.4.0 || ~15.5.27":   "15.5.27",
		">=15.2.0 <17":          "15.2.0",
		"^16.4.6":               "16.4.6",
		"workspace:* || 16.1.0": "16.1.0",
		"latest":                "latest",
	} {
		if got := lowestConcrete(spec); got != want {
			t.Errorf("lowestConcrete(%q) = %q, want %q", spec, got, want)
		}
	}
}
