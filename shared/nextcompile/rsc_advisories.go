package nextcompile

import (
	_ "embed" // for rsc_advisories.json.
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Both Cloudflare engines run a React Flight reply decoder on every Server
// Action body: the legacy engine the vendored react-server-dom-webpack (or
// Next's compiled copy), the nextserver engine Next's own compiled copy. A
// vulnerable decoder is an unauthenticated attack surface on the Worker, and
// so is the rest of Next's code that runs there: its server, router and
// middleware runner under nextserver, and under both engines the Next code
// compiled into the app's server chunks (`use cache`, next/og, App Router
// rendering). The gate is tiered: a remote code execution advisory refuses
// the build; every other class (denial of service, exposure, bypass, SSRF,
// XSS, cache poisoning, request smuggling) prints a VULNERABLE banner on
// every deploy (CompiledBundle.SecurityWarnings).
//
// rsc_advisories.json holds the GitHub advisory database's ranges (see its
// _source field for the exact queries and date). Each range is
// [introduced, fixed). When a new advisory is published, add it there; the
// newest one sets the floor.
//
//go:embed rsc_advisories.json
var rscAdvisoriesJSON []byte

// Advisory lists in rsc_advisories.json.
const (
	rscAdvisoriesReact = "react-server-dom-webpack"
	rscAdvisoriesNext  = "next"
	// rscAdvisoriesNextExcluded lists the Next advisories left out of
	// rscAdvisoriesNext, each with the reason its code never runs on a
	// Cloudflare target (Next's image optimizer, Windows hosts, next dev).
	rscAdvisoriesNextExcluded = "next-excluded"
)

// rscAdvisoryRange is one affected version range: introduced <= v < fixed.
type rscAdvisoryRange struct {
	Introduced string `json:"introduced"`
	Fixed      string `json:"fixed"`
}

// Advisory classes (rsc_advisories.json "class"), from each advisory's
// GitHub summary. Only remote code execution refuses a build.
const (
	rscClassRCE       = "rce"
	rscClassDoS       = "dos"
	rscClassExposure  = "exposure"
	rscClassBypass    = "bypass"
	rscClassSSRF      = "ssrf"
	rscClassXSS       = "xss"
	rscClassPoisoning = "poisoning"
	rscClassSmuggling = "smuggling"
)

// rscAdvisory is one published advisory and the ranges it affects.
type rscAdvisory struct {
	ID        string             `json:"id"`
	Summary   string             `json:"summary"`
	Class     string             `json:"class"`
	Published string             `json:"published"`
	Ranges    []rscAdvisoryRange `json:"ranges"`
	// Engines are the engines the vulnerable code runs under (Next
	// advisories); empty means every engine.
	Engines []string `json:"engines,omitempty"`
	// NextAdvisories are a React advisory's Next counterparts: the Next
	// advisories that patched Next's compiled React for it.
	NextAdvisories []string `json:"nextAdvisories,omitempty"`
	// Fingerprint, for a React advisory, names what only a fixed build
	// contains, so Next's compiled copy is judged by its content (see
	// checkCompiledReact). Nil when none is defined.
	Fingerprint *rscFingerprint `json:"fingerprint,omitempty"`
}

// rscFingerprint is the content signature of a React advisory's fix.
type rscFingerprint struct {
	// Markers are strings every fixed compiled Flight server contains and no
	// affected one does (taken from the fix's own diff); a copy has the fix
	// when all of them are present.
	Markers []string `json:"markers"`
	// Source describes the diff the markers come from.
	Source string `json:"source"`
	// NextFixed are the first Next release of each line that carries the
	// fix in its compiled React (read from the tarballs).
	NextFixed []string `json:"nextFixed"`
	// NextEvidence records how NextFixed and the counterparts were verified.
	NextEvidence string `json:"nextEvidence"`
}

// rscExclusion is a Next advisory the gate leaves out, and why.
type rscExclusion struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Reason  string `json:"reason"`
}

// runsOn reports whether adv's vulnerable code runs under engine.
func (adv *rscAdvisory) runsOn(engine Engine) bool {
	return engine == engineRealNext || len(adv.Engines) == 0 || slices.Contains(adv.Engines, string(engine))
}

// loadRSCAdvisories returns one list from rsc_advisories.json:
// rscAdvisoriesReact for the react-server-dom-webpack npm package, or
// rscAdvisoriesNext for the next package's built-in (compiled) React Server
// Components runtime. That copy carries no version of its own: Next ships the
// patches, so the Next version decides, and only Next's advisories about
// decoding Flight replies and Server Action requests are listed.
func loadRSCAdvisories(list string) ([]*rscAdvisory, error) {
	var all map[string]json.RawMessage

	err := json.Unmarshal(rscAdvisoriesJSON, &all)
	if err != nil {
		return nil, fmt.Errorf("parse rsc_advisories.json: %w", err)
	}

	var out []*rscAdvisory

	err = json.Unmarshal(all[list], &out)
	if err != nil {
		return nil, fmt.Errorf("parse rsc_advisories.json %s: %w", list, err)
	}

	return out, nil
}

// ErrVulnerableRSCPackage reports a React Server Components build with a
// published remote code execution advisory against it.
var ErrVulnerableRSCPackage = errors.New(
	"react server components build has a known remote code execution vulnerability")

// rscHit is one advisory that affects the judged version, and the release
// that fixes it on the version's line ("" when the line cannot be told: a
// dated prerelease, judged by date, lists every fixed release instead).
type rscHit struct {
	adv   *rscAdvisory
	fixed string
}

// rscVerdict is what the advisories say about one version: definite hits,
// and advisories it cannot be told apart from (a prerelease of the very
// release that fixes them, or a version that cannot be read).
type rscVerdict struct {
	hits    []rscHit
	unknown []*rscAdvisory
	// unreadable: the version itself is missing or not semver.
	unreadable bool
}

// checkRSCAdvisories judges version against list (see loadRSCAdvisories) and
// applies the tiered policy: a remote code execution advisory refuses the
// build (an error wrapping ErrVulnerableRSCPackage, naming every advisory and
// the release to upgrade to); denial of service and source exposure
// advisories, and a version that cannot be judged, return loud VULNERABLE
// warnings for every deploy and let the build proceed. pkg names the package.
//
// React prereleases: a canary or experimental build carries its build date
// ("19.3.0-canary-<sha>-20251110", "0.0.0-experimental-<sha>-20251110") and
// is affected by an advisory published after that date (its line had the
// flaw and could not have the fix). Another prerelease ("19.3.0-rc.1") is
// judged as its release, except a prerelease of a release that fixes an
// advisory, which cannot be told apart: warned about, never refused.
// Next prereleases ("16.4.0-canary.31") order by semver against the ranges,
// with the same exception.
func checkRSCAdvisories(pkg, version, list string) ([]string, error) {
	advisories, err := loadRSCAdvisories(list)
	if err != nil {
		return nil, err
	}

	return judgeAdvisories(pkg, version, list, advisories)
}

// checkNextAdvisories judges the next release against the Next advisories
// whose code runs under engine (see checkRSCAdvisories).
func checkNextAdvisories(engine Engine, version string) ([]string, error) {
	advisories, err := loadRSCAdvisories(rscAdvisoriesNext)
	if err != nil {
		return nil, err
	}

	advisories = slices.DeleteFunc(advisories, func(adv *rscAdvisory) bool { return !adv.runsOn(engine) })

	return judgeAdvisories("next", version, rscAdvisoriesNext, advisories)
}

// judgeAdvisories applies the tiered policy to version. A declared range
// ("^16.0.0", read when no installed copy was found) is judged by the lowest
// release it allows, which an install of it may be: a remote code execution
// advisory against that release refuses the build like an installed one.
func judgeAdvisories(pkg, version, list string, advisories []*rscAdvisory) ([]string, error) {
	version = strings.TrimSpace(version)

	label := version
	if lowest := lowestConcrete(version); lowest != version && semverPattern.MatchString(lowest) {
		label = lowest + " (the lowest release the declared range " + version + " allows; no installed copy was found)"
		version = lowest
	}

	verdict := judgeRSCVersion(version, list, advisories)
	if verdict.unreadable {
		return []string{unreadableVersionWarning(pkg, version, advisories)}, nil
	}

	return applyTiers(pkg, label, verdict, func(hits []rscHit) string { return upgradeAdvice(pkg, hits) })
}

// applyTiers turns a verdict into the gate's answer: an error for a remote
// code execution hit, VULNERABLE banners for the rest. advice names the fix.
func applyTiers(pkg, version string, verdict rscVerdict, advice func([]rscHit) string) ([]string, error) {
	if hitsClass(verdict.hits, rscClassRCE) {
		return nil, refuseError(pkg, version, verdict.hits, advice(verdict.hits))
	}

	var warnings []string

	if len(verdict.hits) > 0 {
		warnings = append(warnings, vulnerableWarning(pkg, version, verdict.hits, advice(verdict.hits)))
	}

	if len(verdict.unknown) > 0 {
		warnings = append(warnings, undecidedWarning(pkg, version, verdict.unknown))
	}

	return warnings, nil
}

// semverPattern is the version shape compareSemver understands.
var semverPattern = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

// reactBuildDate is the build date a React canary or experimental version
// ends in: "-<channel>-<sha>-<YYYYMMDD>".
var reactBuildDate = regexp.MustCompile(`-[a-z]+-[0-9a-f]+-(\d{4})(\d{2})(\d{2})$`)

// judgeRSCVersion sorts advisories into hits and undecided ones for version.
func judgeRSCVersion(version, list string, advisories []*rscAdvisory) rscVerdict {
	var verdict rscVerdict

	if !semverPattern.MatchString(version) {
		verdict.unreadable = true

		return verdict
	}

	if list == rscAdvisoriesReact {
		if built, dated := reactBuildDay(version); dated {
			return judgeByDate(version, built, advisories)
		}
	}

	candidate := version
	if list == rscAdvisoriesReact {
		// An undated React prerelease predates its release: judged as it.
		candidate = releaseOf(version)
	}

	for _, adv := range advisories {
		if isPrereleaseOfFix(version, adv.Ranges) || isPrereleaseOfUnlistedLine(version, adv.Ranges) {
			verdict.unknown = append(verdict.unknown, adv)

			continue
		}

		if affected, fixed := matchRange(candidate, adv.Ranges); affected {
			verdict.hits = append(verdict.hits, rscHit{adv: adv, fixed: fixed})
		}
	}

	return verdict
}

// isPrereleaseOfUnlistedLine reports whether version is a prerelease of the
// line being developed when ranges' newest fix shipped ("16.5.0-canary.11"
// for fixes on 16.4 or earlier: the next minor, or the next major's .0) that
// no range names. Such canaries are cut from main before and after the fix
// lands there, and the advisory lists only the stable lines, so nothing in
// the version says which side of the fix it is on.
func isPrereleaseOfUnlistedLine(version string, ranges []rscAdvisoryRange) bool {
	core, pre := splitSemver(version)
	if pre == "" || core[2] != 0 || len(ranges) == 0 || rangesNameLine(ranges, core[0], core[1]) {
		return false
	}

	fixed, _ := splitSemver(newestFixed(ranges))

	return (core[0] == fixed[0] && core[1] == fixed[1]+1) || (core[0] == fixed[0]+1 && core[1] == 0)
}

// rangesNameLine reports whether any bound of ranges is on major.minor.
func rangesNameLine(ranges []rscAdvisoryRange, major, minor int) bool {
	for idx := range ranges {
		for _, bound := range []string{ranges[idx].Introduced, ranges[idx].Fixed} {
			core, _ := splitSemver(bound)
			if core[0] == major && core[1] == minor {
				return true
			}
		}
	}

	return false
}

// newestFixed is the newest fixed release of ranges.
func newestFixed(ranges []rscAdvisoryRange) string {
	newest := ""

	for idx := range ranges {
		if newest == "" || compareSemver(ranges[idx].Fixed, newest) > 0 {
			newest = ranges[idx].Fixed
		}
	}

	return newest
}

// matchRange reports whether version falls in one of ranges, and that
// range's fixed release.
func matchRange(version string, ranges []rscAdvisoryRange) (affected bool, fixed string) {
	for i := range ranges {
		if compareSemver(version, ranges[i].Introduced) >= 0 && compareSemver(version, ranges[i].Fixed) < 0 {
			return true, ranges[i].Fixed
		}
	}

	return false, ""
}

// isPrereleaseOfFix reports whether version is a prerelease of a stable
// release that fixes one of ranges ("16.4.1-canary.2" for a fix in 16.4.1):
// built before that release shipped, it may or may not have the fix, and
// nothing in the version says which.
func isPrereleaseOfFix(version string, ranges []rscAdvisoryRange) bool {
	_, pre := splitSemver(version)
	if pre == "" {
		return false
	}

	release := releaseOf(strings.TrimPrefix(version, "v"))

	for i := range ranges {
		_, fixedPre := splitSemver(ranges[i].Fixed)
		if fixedPre == "" && compareSemver(release, ranges[i].Fixed) == 0 {
			return true
		}
	}

	return false
}

// reactBuildDay is the YYYY-MM-DD build date of a React canary or
// experimental version, and whether it has one.
func reactBuildDay(version string) (string, bool) {
	m := reactBuildDate.FindStringSubmatch(version)
	if m == nil {
		return "", false
	}

	return m[1] + "-" + m[2] + "-" + m[3], true
}

// judgeByDate judges a dated React prerelease: affected by every advisory
// published after it was built whose ranges reach its release line (or by
// all of them, for a 0.0.0 experimental build, which names no line).
func judgeByDate(version, built string, advisories []*rscAdvisory) rscVerdict {
	var verdict rscVerdict

	release := releaseOf(strings.TrimPrefix(version, "v"))
	experimental := compareSemver(release, "0.0.0") == 0

	for _, adv := range advisories {
		if built >= adv.Published {
			continue
		}

		if experimental || compareSemver(release, earliestIntroduced(adv.Ranges)) >= 0 {
			verdict.hits = append(verdict.hits, rscHit{adv: adv, fixed: ""})
		}
	}

	return verdict
}

// earliestIntroduced is the release the oldest of ranges starts at.
func earliestIntroduced(ranges []rscAdvisoryRange) string {
	earliest := ""

	for i := range ranges {
		start := releaseOf(ranges[i].Introduced)
		if earliest == "" || compareSemver(start, earliest) < 0 {
			earliest = start
		}
	}

	return earliest
}

// hitsClass reports whether any hit is of class.
func hitsClass(hits []rscHit, class string) bool {
	for i := range hits {
		if hits[i].adv.Class == class {
			return true
		}
	}

	return false
}

// refuseError is the build-stopping error for a remote code execution hit.
func refuseError(pkg, version string, hits []rscHit, advice string) error {
	return fmt.Errorf(
		"%w: %s %s has a published REMOTE CODE EXECUTION advisory, so the build is refused:\n  - %s\n"+
			"The vulnerable code runs in the deployed app (Worker, Lambda function or server), reachable by "+
			"unauthenticated requests.\n"+
			"Fix: %s",
		ErrVulnerableRSCPackage, pkg, version, hitLines(hits), advice)
}

// vulnerableWarning is the deploy-time banner for non-RCE hits.
func vulnerableWarning(pkg, version string, hits []rscHit, advice string) string {
	return fmt.Sprintf(
		"VULNERABLE: %s %s is affected by published advisories "+
			"(the build continues: none is remote code execution):\n  - %s\n"+
			"Fix: %s",
		pkg, version, hitLines(hits), advice)
}

// undecidedWarning is the banner for advisories a prerelease cannot be told
// apart from.
func undecidedWarning(pkg, version string, advisories []*rscAdvisory) string {
	lines := make([]string, 0, len(advisories))
	for _, adv := range advisories {
		lines = append(lines, advisoryLine(adv)+": fixed in "+strings.Join(fixedReleases(adv), ", "))
	}

	return fmt.Sprintf(
		"VULNERABLE: cannot tell whether %s %s, a prerelease, has the fixes for:\n  - %s\n"+
			"Fix: deploy a stable %s release that has them",
		pkg, version, strings.Join(lines, "\n  - "), pkg)
}

// unreadableVersionWarning is the banner for a version that is not semver.
func unreadableVersionWarning(pkg, version string, advisories []*rscAdvisory) string {
	rce := 0

	for _, adv := range advisories {
		if adv.Class == rscClassRCE {
			rce++
		}
	}

	return fmt.Sprintf(
		"VULNERABLE: cannot read the %s version (%q), so it was not checked against %d published advisories "+
			"(%d of them remote code execution).\n"+
			"Fix: install an exact, stable %s release so it can be checked",
		pkg, version, len(advisories), rce, pkg)
}

// hitLines formats each hit as "[<class>] <id> (<summary>): fixed in <v>".
func hitLines(hits []rscHit) string {
	lines := make([]string, 0, len(hits))

	for hitIdx := range hits {
		hit := &hits[hitIdx]

		fixed := hit.fixed
		if fixed == "" {
			fixed = strings.Join(fixedReleases(hit.adv), ", ")
		}

		lines = append(lines, advisoryLine(hit.adv)+": fixed in "+fixed)
	}

	return strings.Join(lines, "\n  - ")
}

// advisoryLine is "[<class tag>] <id> (<summary>)".
func advisoryLine(adv *rscAdvisory) string {
	return "[" + classTag(adv.Class) + "] " + adv.ID + " (" + adv.Summary + ")"
}

// classTag is the short label of an advisory class.
func classTag(class string) string {
	switch class {
	case rscClassRCE:
		return "RCE"
	case rscClassDoS:
		return "DoS"
	case rscClassExposure:
		return "exposure"
	case rscClassBypass:
		return "bypass"
	case rscClassSSRF:
		return "SSRF"
	case rscClassXSS:
		return "XSS"
	case rscClassPoisoning:
		return "cache poisoning"
	case rscClassSmuggling:
		return "request smuggling"
	default:
		return class
	}
}

// fixedReleases lists every release that fixes adv, one per affected line.
func fixedReleases(adv *rscAdvisory) []string {
	out := make([]string, 0, len(adv.Ranges))
	for i := range adv.Ranges {
		out = append(out, adv.Ranges[i].Fixed)
	}

	return out
}

// upgradeAdvice names the release that fixes every hit on the version's
// line, or, for a dated prerelease (no line), the stable release of each
// line that fixes them all.
func upgradeAdvice(pkg string, hits []rscHit) string {
	newest := ""

	for i := range hits {
		fixed := hits[i].fixed
		if fixed == "" {
			return "deploy a stable " + pkg + " release with every fix: " +
				strings.Join(newestFixPerLine(hits), ", ") + " or newer on the same minor"
		}

		if newest == "" || compareSemver(fixed, newest) > 0 {
			newest = fixed
		}
	}

	return "upgrade " + pkg + " to " + newest + " or newer (the latest patch of your minor is best)"
}

// newestFixPerLine is, for each major.minor line any hit's ranges fix, the
// newest fixed release on it, oldest line first.
func newestFixPerLine(hits []rscHit) []string {
	byLine := map[[2]int]string{}

	for i := range hits {
		for _, fixed := range fixedReleases(hits[i].adv) {
			core, _ := splitSemver(fixed)
			line := [2]int{core[0], core[1]}

			if known, ok := byLine[line]; !ok || compareSemver(fixed, known) > 0 {
				byLine[line] = fixed
			}
		}
	}

	out := make([]string, 0, len(byLine))
	for _, fixed := range byLine {
		out = append(out, fixed)
	}

	slices.SortFunc(out, compareSemver)

	return out
}

// releaseOf strips a prerelease and build suffix: "19.3.0-canary-x" → "19.3.0".
func releaseOf(version string) string {
	if i := strings.IndexAny(version, "-+"); i >= 0 {
		return version[:i]
	}

	return version
}

// compareSemver orders two semver strings (major.minor.patch, an optional
// -prerelease and +build), per semver 2.0: a prerelease sorts before its
// release; prerelease identifiers compare numerically when both are numeric,
// else as strings, numeric before alphanumeric, shorter first on a tie.
// Missing or malformed numbers count as 0.
func compareSemver(left, right string) int {
	leftCore, leftPre := splitSemver(left)
	rightCore, rightPre := splitSemver(right)

	for i := range leftCore {
		if c := cmpInt(leftCore[i], rightCore[i]); c != 0 {
			return c
		}
	}

	switch {
	case leftPre == "" && rightPre == "":
		return 0
	case leftPre == "":
		return 1
	case rightPre == "":
		return -1
	default:
		return comparePrerelease(leftPre, rightPre)
	}
}

// splitSemver returns the numeric core and the prerelease of v ("" if none).
func splitSemver(version string) (core [3]int, pre string) {
	rest := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if i := strings.IndexByte(rest, '+'); i >= 0 {
		rest = rest[:i]
	}

	if i := strings.IndexByte(rest, '-'); i >= 0 {
		pre = rest[i+1:]
		rest = rest[:i]
	}

	for i, part := range strings.SplitN(rest, ".", len(core)) {
		n, err := strconv.Atoi(part)
		if err == nil {
			core[i] = n
		}
	}

	return core, pre
}

// comparePrerelease orders two prerelease strings per semver 2.0.
func comparePrerelease(left, right string) int {
	leftIDs := strings.Split(left, ".")
	rightIDs := strings.Split(right, ".")

	for i := range min(len(leftIDs), len(rightIDs)) {
		if c := comparePrereleaseID(leftIDs[i], rightIDs[i]); c != 0 {
			return c
		}
	}

	return cmpInt(len(leftIDs), len(rightIDs))
}

// comparePrereleaseID orders one prerelease identifier pair.
func comparePrereleaseID(left, right string) int {
	leftNum, leftErr := strconv.Atoi(left)
	rightNum, rightErr := strconv.Atoi(right)

	switch {
	case leftErr == nil && rightErr == nil:
		return cmpInt(leftNum, rightNum)
	case leftErr == nil:
		return -1
	case rightErr == nil:
		return 1
	default:
		return strings.Compare(left, right)
	}
}

// cmpInt is -1, 0 or 1 as a is less than, equal to or greater than b.
func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
