package nextcompile

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestCompareSemver(t *testing.T) {
	t.Parallel()

	cases := []struct {
		a, b string
		want int
	}{
		{"19.2.9", "19.2.9", 0},
		{"19.2.8", "19.2.9", -1},
		{"19.10.0", "19.9.9", 1},
		{"16.0.0-beta.0", "16.0.0", -1},
		{"16.0.0-canary.0", "16.0.0-beta.0", 1},
		{"16.1.0-canary.17", "16.1.0-canary.9", 1},
		{"15.6.0-canary.59", "15.6.0-canary.60", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-alpha.1", "1.0.0-alpha.beta", -1},
		{"v19.0.0+build.5", "19.0.0", 0},
	}
	for _, c := range cases {
		if got := compareSemver(c.a, c.b); got != c.want {
			t.Errorf("compareSemver(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// Every advisory carries a class the tiered gate acts on, and a date.
func TestRSCAdvisories_ClassifiedAndDated(t *testing.T) {
	t.Parallel()

	for _, list := range []string{rscAdvisoriesReact, rscAdvisoriesNext} {
		advisories, err := loadRSCAdvisories(list)
		if err != nil {
			t.Fatal(err)
		}

		for _, adv := range advisories {
			switch adv.Class {
			case rscClassRCE, rscClassDoS, rscClassExposure, rscClassBypass, rscClassSSRF, rscClassXSS,
				rscClassPoisoning, rscClassSmuggling:
			default:
				t.Errorf("%s %s: class %q", list, adv.ID, adv.Class)
			}

			if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`).MatchString(adv.Published) {
				t.Errorf("%s %s: published %q", list, adv.ID, adv.Published)
			}
		}
	}
}

// judgeOutcome runs the gate and names what it decided.
func judgeOutcome(t *testing.T, pkg, version, list string) (outcome string, warnings []string, refusal error) {
	t.Helper()

	warnings, err := checkRSCAdvisories(pkg, version, list)

	switch {
	case errors.Is(err, ErrVulnerableRSCPackage):
		return "refuse", warnings, err
	case err != nil:
		t.Fatalf("%s %s: unexpected error %v", pkg, version, err)

		return "", nil, err
	case len(warnings) > 0:
		return "warn", warnings, nil
	default:
		return "pass", nil, nil
	}
}

func TestCheckRSCAdvisories_Tiers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		list, version, want string
	}{
		// react-server-dom-webpack: every affected stable release is in an RCE range.
		{rscAdvisoriesReact, "19.0.0", "refuse"},
		{rscAdvisoriesReact, "19.1.1", "refuse"},
		{rscAdvisoriesReact, "19.2.3", "refuse"},
		{rscAdvisoriesReact, "19.2.8", "refuse"},
		{rscAdvisoriesReact, "19.3.0", "refuse"},
		{rscAdvisoriesReact, "19.0.9", "pass"},
		{rscAdvisoriesReact, "19.1.10", "pass"},
		{rscAdvisoriesReact, "19.2.9", "pass"},
		{rscAdvisoriesReact, "19.3.1", "pass"},
		{rscAdvisoriesReact, "18.3.1", "pass"},
		// Dated prereleases: judged by build date against publication.
		{rscAdvisoriesReact, "19.3.0-canary-52684925-20251110", "refuse"},
		{rscAdvisoriesReact, "19.3.0-canary-52684925-20261201", "pass"},
		{rscAdvisoriesReact, "0.0.0-experimental-52684925-20260801", "refuse"},
		{rscAdvisoriesReact, "0.0.0-experimental-52684925-20261201", "pass"},
		// Undated: an rc of an affected release is refused; an rc of the fix cannot be told.
		{rscAdvisoriesReact, "19.3.0-rc.1", "refuse"},
		{rscAdvisoriesReact, "19.2.9-rc.1", "warn"},
		// Unreadable versions warn, never refuse.
		{rscAdvisoriesReact, "", "warn"},
		{rscAdvisoriesReact, "workspace:*", "warn"},
		// next: RCE refuses, DoS / exposure warn and proceed.
		{rscAdvisoriesNext, "16.0.6", "refuse"},
		{rscAdvisoriesNext, "16.3.0", "refuse"},
		{rscAdvisoriesNext, "16.4.0", "refuse"},
		{rscAdvisoriesNext, "16.4.0-canary.31", "refuse"},
		{rscAdvisoriesNext, "15.5.6", "refuse"},
		{rscAdvisoriesNext, "15.5.27", "warn"},
		{rscAdvisoriesNext, "14.2.35", "warn"},
		{rscAdvisoriesNext, "16.4.1-canary.2", "warn"},
		// A declared range (no installed copy) is judged by its lowest release.
		{rscAdvisoriesNext, "^16.4.0", "refuse"},
		{rscAdvisoriesNext, "^16.0.0", "refuse"},
		{rscAdvisoriesNext, "^16.4.6", "pass"},
		{rscAdvisoriesNext, "~15.5.27", "warn"},
		{rscAdvisoriesNext, "15.5.28", "warn"},
		{rscAdvisoriesNext, "15.5.29", "pass"},
		{rscAdvisoriesNext, "16.4.1", "warn"},
		{rscAdvisoriesNext, "16.4.5", "pass"},
		{rscAdvisoriesNext, "16.4.6", "pass"},
		// A canary of a line no advisory lists (16.5, while every fix landed on
		// 16.4 or earlier) may predate the fix on main: undecided, never clean.
		{rscAdvisoriesNext, "16.5.0-canary.3", "warn"},
		{rscAdvisoriesNext, "16.5.0-canary.11", "warn"},
		{rscAdvisoriesNext, "16.5.0-rc.0", "warn"},
		{rscAdvisoriesNext, "16.5.0", "pass"},
		{rscAdvisoriesNext, "16.6.0-canary.0", "pass"},
		{rscAdvisoriesReact, "19.4.0-canary.1", "warn"},
		{rscAdvisoriesReact, "19.5.0-rc.0", "pass"},
	}
	for _, tierCase := range cases {
		got, _, refusal := judgeOutcome(t, tierCase.list, tierCase.version, tierCase.list)
		if got != tierCase.want {
			t.Errorf("%s %q: %s, want %s", tierCase.list, tierCase.version, got, tierCase.want)
		}

		if (got == "refuse") != (refusal != nil) {
			t.Errorf("%s %q: outcome %s with refusal %v", tierCase.list, tierCase.version, got, refusal)
		}
	}
}

func TestCheckRSCAdvisories_Messages(t *testing.T) {
	t.Parallel()

	_, _, refused := judgeOutcome(t, "react-server-dom-webpack", "19.2.0", rscAdvisoriesReact)
	for _, want := range []string{"REMOTE CODE EXECUTION", "[RCE] GHSA-fv66-9v8q-g76r / CVE-2025-55182", "[RCE] GHSA-xqc2-xf4c-x3h3", "fixed in 19.2.1", "19.2.9 or newer"} {
		if refused == nil || !strings.Contains(refused.Error(), want) {
			t.Errorf("refusal should contain %q: %v", want, refused)
		}
	}

	_, warnings, warnErr := judgeOutcome(t, "next", "15.5.27", rscAdvisoriesNext)
	if warnErr != nil {
		t.Fatalf("next 15.5.27 must not be refused: %v", warnErr)
	}

	for _, want := range []string{"VULNERABLE:", "[DoS] GHSA-p3m5-59mp-jv5r / CVE-2026-94482", "fixed in 15.5.28", "15.5.29 or newer"} {
		if len(warnings) != 1 || !strings.Contains(warnings[0], want) {
			t.Errorf("warning should contain %q: %q", want, warnings)
		}
	}

	_, _, dated := judgeOutcome(t, "react-server-dom-webpack", "19.3.0-canary-52684925-20251110", rscAdvisoriesReact)
	if dated == nil || !strings.Contains(dated.Error(), "every fix: 19.0.9, 19.1.10, 19.2.9, 19.3.1 or newer") || !strings.Contains(dated.Error(), "stable") {
		t.Errorf("a dated prerelease should list every fixed release and ask for a stable one: %v", dated)
	}

	_, undecided, undecidedErr := judgeOutcome(t, "next", "16.4.1-canary.2", rscAdvisoriesNext)
	if undecidedErr != nil {
		t.Fatalf("an undecidable prerelease must not be refused: %v", undecidedErr)
	}

	undecidedFound := false

	for _, warning := range undecided {
		if strings.Contains(warning, "cannot tell") && strings.Contains(warning, "GHSA-673q-mjm6-r5xr") {
			undecidedFound = true
		}
	}

	if !undecidedFound {
		t.Errorf("undecided prerelease warning: %q", undecided)
	}

	_, _, ranged := judgeOutcome(t, "next", "^16.0.0", rscAdvisoriesNext)
	if ranged == nil || !strings.Contains(ranged.Error(), "16.0.0 (the lowest release the declared range ^16.0.0 allows") {
		t.Errorf("a declared range should be named in the refusal: %v", ranged)
	}
}

func TestVendorRSC_RefusesVulnerableReactServerDOM(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeRSCFixture(t, dir, "19.2.0")

	_, err := VendorRSC(dir, t.TempDir())
	if !errors.Is(err, ErrVulnerableRSCPackage) {
		t.Fatalf("VendorRSC with react-server-dom-webpack 19.2.0: got %v, want ErrVulnerableRSCPackage", err)
	}
}

func TestCheckVendoredRSCVersion_NextBuiltin(t *testing.T) {
	t.Parallel()

	builtin := rscPackageMeta{Name: "react-server-dom-webpack-builtin", Version: ""}

	// No next/package.json: the release cannot be told, so it is warned about.
	orphan := filepath.Join(t.TempDir(), "node_modules", "next", "dist", "compiled", "react-server-dom-webpack")

	unknown, unknownErr := checkVendoredRSCVersion(orphan, builtin)
	if unknownErr != nil || len(unknown) != 1 || !strings.HasPrefix(unknown[0], "VULNERABLE:") {
		t.Fatalf("unknown release: got %q, %v; want one VULNERABLE warning", unknown, unknownErr)
	}

	// The compiled React builds of real installs and tarballs
	// (testdata/compiled-react), judged by the fix markers in their compiled
	// Flight servers: Next patches them without changing the version string.
	cases := []struct {
		next, want string
	}{
		{"16.0.10", "refuse"},          // 19.3.0-canary-52684925-20251110, no GHSA-xqc2 fix.
		{"16.4.6", "pass"},             // 19.3.0-canary-278794d7-20261002, patched in 16.4.1.
		{"16.5.0", "pass"},             // 19.3.0-canary-89d7b2b4-20261123: after it.
		{"16.5.0-canary.11", "refuse"}, // 19.3.0-canary-07dde64d-20261013, no fix.
		{"15.5.29", "pass"},            // Patched in 15.5.28.
	}
	for _, install := range cases {
		nextDir := copyCompiledReactFixture(t, install.next)
		writeFile(t, filepath.Join(nextDir, "package.json"), `{"name":"next","version":"`+install.next+`"}`)

		warnings, err := checkVendoredRSCVersion(filepath.Join(nextDir, "dist", "compiled", "react-server-dom-webpack"), builtin)

		var got string

		switch {
		case errors.Is(err, ErrVulnerableRSCPackage):
			got = "refuse"
		case err != nil:
			t.Fatalf("next %s: %v", install.next, err)
		case len(warnings) > 0:
			got = "warn"
		default:
			got = "pass"
		}

		if got != install.want {
			t.Errorf("legacy decoder from next %s: %s (%q, %v), want %s", install.next, got, warnings, err, install.want)
		}
	}
}

// The nextserver engine runs Next's own decoder: the installed Next release
// is judged, tiered like the vendored one.
func TestEngineAdvisories_NextServer(t *testing.T) {
	t.Parallel()

	patchedDir := copyCompiledReactFixture(t, "16.5.0")

	_, rce := engineAdvisories(EngineNextServer, NextVersion{Major: 16, Minor: 3, Patch: 0, Raw: "16.3.0"}, patchedDir)
	if !errors.Is(rce, ErrVulnerableRSCPackage) {
		t.Errorf("nextserver on next 16.3.0: got %v, want ErrVulnerableRSCPackage", rce)
	}

	dos, dosErr := engineAdvisories(EngineNextServer, NextVersion{Major: 15, Minor: 5, Patch: 27, Raw: "15.5.27"}, patchedDir)
	if dosErr != nil || len(dos) != 1 {
		t.Errorf("nextserver on next 15.5.27: got %q, %v; want one warning", dos, dosErr)
	}

	ok, okErr := engineAdvisories(EngineNextServer, NextVersion{Major: 16, Minor: 5, Patch: 0, Raw: "16.5.0"}, patchedDir)
	if okErr != nil || len(ok) != 0 {
		t.Errorf("nextserver on next 16.5.0: got %q, %v", ok, okErr)
	}

	// Next 16.4.6 compiles a React dated before the React RCE GHSA-xqc2, but
	// patched it in 16.4.1 (GHSA-673q) without a new version string: its
	// compiled Flight servers carry the fix.
	patched, patchedErr := engineAdvisories(EngineNextServer, NextVersion{Major: 16, Minor: 4, Patch: 6, Raw: "16.4.6"},
		copyCompiledReactFixture(t, "16.4.6"))
	if patchedErr != nil || len(patched) != 0 {
		t.Errorf("nextserver on next 16.4.6: got %q, %v; want a clean pass", patched, patchedErr)
	}

	// A canary cut before the fix carries a newer version than 16.4.1 but not
	// the fix: refused by the compiled servers' content.
	_, canary := engineAdvisories(EngineNextServer, NextVersion{Major: 16, Minor: 5, Patch: 0, Raw: "16.5.0-canary.11"},
		copyCompiledReactFixture(t, "16.5.0-canary.11"))
	if !errors.Is(canary, ErrVulnerableRSCPackage) || !strings.Contains(canary.Error(), "GHSA-xqc2-xf4c-x3h3") {
		t.Errorf("nextserver on next 16.5.0-canary.11: got %v, want the compiled React refused", canary)
	}

	// No installed next: the compiled React cannot be read, so the Next
	// release decides by the fingerprints' first fixed releases (NextFixed);
	// what they cannot decide is warned about.
	// 16.3 is below 16.4.1, the lowest 16.x line that got the GHSA-xqc2 fix.
	_, olderLine := checkCompiledReact("16.3.8", "")
	if !errors.Is(olderLine, ErrVulnerableRSCPackage) || !strings.Contains(olderLine.Error(), "fixed in 16.4.1") {
		t.Errorf("no installed next 16.3.8: got %v, want GHSA-xqc2 refused (fixed in 16.4.1)", olderLine)
	}

	missing, missingErr := checkCompiledReact("14.2.35", "")
	if missingErr != nil || len(missing) != 1 || !strings.Contains(missing[0], "cannot read the React build") {
		t.Errorf("no installed next 14.2.35 (no line data for 14): got %q, %v", missing, missingErr)
	}

	newer, newerErr := engineAdvisories(EngineNextServer, NextVersion{Major: 16, Minor: 5, Patch: 0, Raw: "16.5.0"}, "")
	if newerErr != nil || len(newer) != 0 {
		t.Errorf("no installed next 16.5.0 (a line after every fix): got %q, %v", newer, newerErr)
	}

	_, unpatched := engineAdvisories(EngineNextServer, NextVersion{Major: 15, Minor: 5, Patch: 27, Raw: "15.5.27"}, "")
	if !errors.Is(unpatched, ErrVulnerableRSCPackage) || !strings.Contains(unpatched.Error(), "GHSA-xqc2-xf4c-x3h3") {
		t.Errorf("no installed next 15.5.27: got %v, want GHSA-xqc2 refused (fixed in 15.5.28)", unpatched)
	}
}

func TestEngineAdvisories_LegacyJudgesNextCodeInTheAppChunks(t *testing.T) {
	t.Parallel()

	// The app's server chunks run Next's compiled app-page runtime (its
	// Flight server encodes `use cache` results) under the legacy engine too,
	// whatever react-server-dom-webpack the Worker vendors for decoding.
	for next, want := range map[string]string{
		"16.0.10": "refuse", "16.4.6": "pass", "16.5.0-canary.2": "refuse", "16.5.0-canary.11": "refuse", "16.5.0": "pass",
	} {
		core, _ := splitSemver(next)
		warnings, err := engineAdvisories(EngineLegacy, NextVersion{Major: core[0], Minor: core[1], Patch: core[2], Raw: next},
			copyStandaloneCompiledReactFixture(t, next))

		if got := gateOutcome(t, warnings, err); got != want {
			t.Errorf("legacy on next %s: %s (%q, %v), want %s", next, got, warnings, err, want)
		}
	}

	// `use cache` RCE (GHSA-673q): Next code compiled into the app's server
	// chunks, so it runs under the legacy engine too.
	_, rce := engineAdvisories(EngineLegacy, NextVersion{Major: 16, Minor: 3, Patch: 0, Raw: "16.4.0"}, "")
	if !errors.Is(rce, ErrVulnerableRSCPackage) || !strings.Contains(rce.Error(), "GHSA-673q-mjm6-r5xr") {
		t.Errorf("legacy on next 16.4.0: got %v, want the use cache RCE", rce)
	}

	// Middleware bypass GHSA-f82v is in Next's middleware runner, which only
	// the nextserver engine runs: legacy matches middleware with its own code.
	legacy, legacyErr := engineAdvisories(EngineLegacy, NextVersion{Major: 15, Minor: 2, Patch: 2, Raw: "15.2.2"}, "")
	if legacyErr == nil && strings.Contains(strings.Join(legacy, "\n"), "GHSA-f82v-jwr5-mffw") {
		t.Errorf("legacy must not report the middleware-runner bypass: %q", legacy)
	}

	server, serverErr := engineAdvisories(EngineNextServer, NextVersion{Major: 15, Minor: 2, Patch: 2, Raw: "15.2.2"}, "")
	joined := strings.Join(server, "\n")

	if serverErr != nil {
		joined = serverErr.Error()
	}

	if !strings.Contains(joined, "GHSA-f82v-jwr5-mffw") {
		t.Errorf("nextserver must report the middleware bypass: %q, %v", server, serverErr)
	}
}

func TestSecurityWarnings_JoinsEngineAndVendored(t *testing.T) {
	t.Parallel()

	vendored := &VendoredPackage{
		Name: "", Version: "", SourcePath: "", TargetPath: "", Bytes: 0, BuildKind: "", Format: "", ShimPath: "",
		Extra: nil, SecurityWarnings: []string{"b"},
	}
	if got := securityWarnings([]string{"a"}, vendored); strings.Join(got, ",") != "a,b" {
		t.Errorf("got %q", got)
	}

	if got := securityWarnings(nil, nil); len(got) != 0 {
		t.Errorf("got %q", got)
	}
}

func loadNextExclusions(t *testing.T) []rscExclusion {
	t.Helper()

	var all map[string]json.RawMessage

	err := json.Unmarshal(rscAdvisoriesJSON, &all)
	if err != nil {
		t.Fatal(err)
	}

	var excluded []rscExclusion

	err = json.Unmarshal(all[rscAdvisoriesNextExcluded], &excluded)
	if err != nil {
		t.Fatal(err)
	}

	return excluded
}

// ghsaOf is the GHSA id an advisory id starts with ("GHSA-x / CVE-y").
func ghsaOf(id string) string {
	ghsa, _, _ := strings.Cut(id, " ")

	return ghsa
}

// Every Next advisory is either judged, for the engines its code runs
// under, or excluded with a reason; never both, never neither twice.
func TestRSCAdvisories_NextScope(t *testing.T) {
	t.Parallel()

	included, err := loadRSCAdvisories(rscAdvisoriesNext)
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]string{}

	for _, adv := range included {
		if len(adv.Engines) == 0 {
			t.Errorf("%s: no engines", adv.ID)
		}

		for _, engine := range adv.Engines {
			if engine != string(EngineNextServer) && engine != string(EngineLegacy) {
				t.Errorf("%s: engine %q", adv.ID, engine)
			}
		}

		if !adv.runsOn(EngineNextServer) {
			t.Errorf("%s: all Next code runs under nextserver", adv.ID)
		}

		seen[ghsaOf(adv.ID)] = "included"
	}

	for _, exclusion := range loadNextExclusions(t) {
		if strings.TrimSpace(exclusion.Reason) == "" {
			t.Errorf("%s: excluded without a reason", exclusion.ID)
		}

		if seen[ghsaOf(exclusion.ID)] != "" {
			t.Errorf("%s: both judged and excluded", exclusion.ID)
		}

		seen[ghsaOf(exclusion.ID)] = exclusion.Reason
	}

	// The scope the gate promises, by advisory.
	want := map[string]string{
		"GHSA-673q-mjm6-r5xr": "included", // `use cache` RCE.
		"GHSA-vcvr-r3jv-pc5j": "included", // next/og ImageResponse RCE.
		"GHSA-f82v-jwr5-mffw": "included", // Middleware authorization bypass.
		"GHSA-m99w-x7hq-7vfj": "included", // Server Actions DoS.
		"GHSA-267c-6grr-h53f": "included", // App Router segment-prefetch bypass.
	}
	for advisoryID, state := range want {
		if seen[advisoryID] != state {
			t.Errorf("%s: %q, want %q", advisoryID, seen[advisoryID], state)
		}
	}

	excludedFor := map[string]string{
		"GHSA-p293-qw3h-jr36": "Windows",                // RCE on Windows-hosted servers.
		"GHSA-2xp9-vwfh-vxw4": "image.mjs",              // Image optimizer AVIF RCE.
		"GHSA-2464-fhr4-w9xw": "image.mjs",              // Image optimizer SVG RCE.
		"GHSA-39w2-rjm5-chcv": "next dev",               // Dev server MCP endpoint.
		"GHSA-3f5c-4qxj-vmpf": "older than Next 13.0.0", // 2017 directory traversal.
	}
	for advisoryID, reason := range excludedFor {
		if !strings.Contains(seen[advisoryID], reason) {
			t.Errorf("%s: excluded for %q, want a reason naming %q", advisoryID, seen[advisoryID], reason)
		}
	}
}

// A React advisory's Next counterparts are Next advisories the gate judges.
func TestRSCAdvisories_ReactCounterpartsExist(t *testing.T) {
	t.Parallel()

	react, err := loadRSCAdvisories(rscAdvisoriesReact)
	if err != nil {
		t.Fatal(err)
	}

	next, err := loadRSCAdvisories(rscAdvisoriesNext)
	if err != nil {
		t.Fatal(err)
	}

	judged := map[string]bool{}
	for _, adv := range next {
		judged[ghsaOf(adv.ID)] = true
	}

	uncovered := 0

	for _, adv := range react {
		if len(adv.NextAdvisories) == 0 {
			uncovered++
		}

		for _, id := range adv.NextAdvisories {
			if !judged[id] {
				t.Errorf("%s: counterpart %s is not in the next list", adv.ID, id)
			}
		}
	}

	if uncovered != 0 {
		t.Errorf("%d React advisories without a Next counterpart, want 0", uncovered)
	}
}

// A fingerprint names the strings only a fixed build contains and the Next
// releases that first carried them; the JSON is read as is by the gate.
func TestRSCAdvisories_Fingerprints(t *testing.T) {
	t.Parallel()

	react, err := loadRSCAdvisories(rscAdvisoriesReact)
	if err != nil {
		t.Fatal(err)
	}

	fingerprinted := map[string]bool{}

	for _, adv := range react {
		if adv.Fingerprint == nil {
			continue
		}

		fingerprinted[ghsaOf(adv.ID)] = true

		if len(adv.Fingerprint.Markers) == 0 || slices.Contains(adv.Fingerprint.Markers, "") {
			t.Errorf("%s: markers %q", adv.ID, adv.Fingerprint.Markers)
		}

		if len(adv.Fingerprint.NextFixed) == 0 {
			t.Errorf("%s: no nextFixed releases", adv.ID)
		}
	}

	for _, id := range []string{"GHSA-xqc2-xf4c-x3h3", "GHSA-wx67-qw84-cm4g"} {
		if !fingerprinted[id] {
			t.Errorf("%s: no fingerprint", id)
		}
	}
}
