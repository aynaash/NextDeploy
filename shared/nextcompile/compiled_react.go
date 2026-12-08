package nextcompile

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// compiledReactFiles are the files of an installed next package that name
// the React build it compiled in (next/dist/compiled/react and the
// react-server-dom copies that decode Server Action bodies). The production
// react build states it as exports.version; the react-server-dom copies
// carry it only in their development client, which registers it with React
// DevTools. The app-page runtimes (compiledFlightServerFiles) name it too,
// and are all a standalone-traced next keeps.
func compiledReactFiles() []string {
	return append([]string{
		"dist/compiled/react/cjs/react.production.js",
		"dist/compiled/react-server-dom-webpack/cjs/react-server-dom-webpack-client.browser.development.js",
		"dist/compiled/react-server-dom-turbopack/cjs/react-server-dom-turbopack-client.browser.development.js",
	}, appPageRuntimeFiles()...)
}

// appPageRuntimeFiles are Next's app-page server runtimes: the server, and
// the app's compiled server chunks, run one of them under either engine. Each
// bundles a react-server-dom Flight server (the encoder `use cache` and
// Server Action replies go through, and the reply decoder).
func appPageRuntimeFiles() []string {
	return []string{
		"dist/compiled/next-server/app-page.runtime.prod.js",
		"dist/compiled/next-server/app-page-turbo.runtime.prod.js",
		"dist/compiled/next-server/app-page-experimental.runtime.prod.js",
		"dist/compiled/next-server/app-page-turbo-experimental.runtime.prod.js",
	}
}

// The react-server-dom server builds: the edge one (what this engine vendors)
// and the Node.js one.
const (
	flightServerEdge = "server.edge"
	flightServerNode = "server.node"
)

// compiledFlightServerFiles are every compiled React Flight server a next
// package ships for server-side use: the app-page runtimes, and the
// react-server-dom server builds (the legacy engine vendors the webpack
// server.edge one as its decoder when no npm copy is installed). Browser
// builds never run on the server and are left out.
func compiledFlightServerFiles() []string {
	files := appPageRuntimeFiles()

	servers := []struct {
		pkg    string
		builds []string
	}{
		{rscAdvisoriesReact, []string{flightServerEdge, flightServerNode, flightServerNode + ".unbundled"}},
		{"react-server-dom-turbopack", []string{flightServerEdge, flightServerNode}},
	}
	for _, server := range servers {
		for _, channel := range []string{"", "-experimental"} {
			for _, build := range server.builds {
				files = append(files, "dist/compiled/"+server.pkg+channel+"/cjs/"+server.pkg+"-"+build+".production.js")
			}
		}
	}

	return files
}

// datedReactVersion matches a dated React canary or experimental version.
var datedReactVersion = regexp.MustCompile(`\b\d+\.\d+\.\d+-(?:canary|experimental)-[0-9a-f]+-\d{8}\b`)

// exportsVersion matches react.production.js's `exports.version = "..."`.
var exportsVersion = regexp.MustCompile(`exports\.version\s*=\s*"([^"]+)"`)

// readCompiledFiles reads the files of rels that exist under nextDir, keyed
// by rel.
func readCompiledFiles(nextDir string, rels []string) map[string][]byte {
	out := map[string][]byte{}
	if nextDir == "" {
		return out
	}

	for _, rel := range rels {
		full := filepath.Join(nextDir, filepath.FromSlash(rel))

		data, err := os.ReadFile(full) // #nosec G304 -- fixed files under the installed next package.
		if err == nil {
			out[rel] = data
		}
	}

	return out
}

// compiledReactVersions returns the React versions compiled into the next
// package at nextDir, sorted and once each; none when it cannot be read.
func compiledReactVersions(nextDir string) []string {
	return reactVersionsIn(readCompiledFiles(nextDir, compiledReactFiles()))
}

// reactVersionsIn returns the React versions the files name, sorted and once
// each.
func reactVersionsIn(files map[string][]byte) []string {
	var versions []string

	for _, data := range files {
		found := datedReactVersion.FindAllString(string(data), -1)
		if m := exportsVersion.FindSubmatch(data); m != nil {
			found = append(found, string(m[1]))
		}

		for _, version := range found {
			if !slices.Contains(versions, version) {
				versions = append(versions, version)
			}
		}
	}

	slices.Sort(versions)

	return versions
}

// compiledCopy is what was read of the React compiled into one next package.
type compiledCopy struct {
	// versions are the dated React builds its files name.
	versions []string
	// servers are its compiled Flight servers (compiledFlightServerFiles).
	servers map[string][]byte
}

// unfixedServers lists the compiled Flight servers that lack one of fp's
// markers, sorted; empty when every server has the fix.
func (c *compiledCopy) unfixedServers(fp *rscFingerprint) []string {
	var missing []string

	for rel, data := range c.servers {
		for _, marker := range fp.Markers {
			if !bytes.Contains(data, []byte(marker)) {
				missing = append(missing, path.Base(rel))

				break
			}
		}
	}

	slices.Sort(missing)

	return missing
}

// checkCompiledReact judges the React build compiled into next (installed
// at nextDir) by the tiered policy. Next patches its compiled React without
// changing that copy's version string: Next 16.0.10 compiles
// 19.3.0-canary-52684925-20251110 yet has the 2025-12-03 RCE fix, and Next
// 16.4.1 to 16.4.6 compile 19.3.0-canary-278794d7-20261002 yet have the
// 2026-11-10 one. So a React advisory is judged, in order:
//   - by content, when it has a fingerprint: a copy built before the
//     advisory was published is affected unless every compiled Flight server
//     (compiledFlightServerFiles) carries the fix's markers. A copy whose
//     build date cannot be read is clean with the markers and undecided
//     without them;
//   - by the Next release, when it has a Next counterpart (see
//     checkNextAdvisories): skipped here;
//   - by build date otherwise: a copy built before publication is affected.
//
// What the copy cannot decide (it is not installed, or has neither a build
// date nor the markers), the Next release does for a fingerprinted advisory:
// below the first release of its line that carries the fix is affected (see
// judgeByNextRelease). Only the rest is an undecided warning.
func checkCompiledReact(nextVersion, nextDir string) ([]string, error) {
	advisories, err := loadRSCAdvisories(rscAdvisoriesReact)
	if err != nil {
		return nil, err
	}

	advisories = slices.DeleteFunc(advisories, func(adv *rscAdvisory) bool {
		return adv.Fingerprint == nil && len(adv.NextAdvisories) > 0
	})
	if len(advisories) == 0 {
		return nil, nil
	}

	compiled := compiledCopy{
		versions: compiledReactVersions(nextDir),
		servers:  readCompiledFiles(nextDir, compiledFlightServerFiles()),
	}

	pkg := "next " + nextVersion + "'s compiled React"
	if len(compiled.versions) == 0 && len(compiled.servers) == 0 {
		return judgeUnreadCompiledCopy(pkg, nextVersion, advisories)
	}

	verdict, label := judgeCompiledCopy(&compiled, nextVersion, advisories)

	return applyTiers(pkg, label, verdict, compiledReactAdvice)
}

// judgeUnreadCompiledCopy judges the React compiled into a next package that
// cannot be read (no installed next) by the Next release alone: each
// fingerprinted advisory's NextFixed (see judgeByNextRelease). Only what that
// cannot decide is a warning; next 15.5.27 lacks the fix of the remote code
// execution GHSA-xqc2 whether or not its files can be read.
func judgeUnreadCompiledCopy(pkg, nextVersion string, advisories []*rscAdvisory) ([]string, error) {
	version := strings.TrimSpace(nextVersion)
	label := version + " (not installed, so judged by the Next release)"

	if lowest := lowestConcrete(version); lowest != version && semverPattern.MatchString(lowest) {
		label = lowest + " (the lowest release the declared range " + version + " allows; no installed copy was found)"
		version = lowest
	}

	var verdict rscVerdict

	for _, adv := range advisories {
		state, fixed := judgeByNextRelease(version, adv.Fingerprint)

		switch state {
		case compiledAffected:
			verdict.hits = append(verdict.hits, rscHit{adv: adv, fixed: fixed})
		case compiledUndecided:
			verdict.unknown = append(verdict.unknown, adv)
		default:
		}
	}

	decided := rscVerdict{hits: verdict.hits, unknown: nil, unreadable: false}

	warnings, err := applyTiers(pkg, label, decided, compiledReactAdvice)
	if err != nil || len(verdict.unknown) == 0 {
		return warnings, err
	}

	lines := make([]string, 0, len(verdict.unknown))
	for _, adv := range verdict.unknown {
		lines = append(lines, advisoryLine(adv))
	}

	return append(warnings, fmt.Sprintf(
		"VULNERABLE: cannot read the React build compiled into next %s, and its release does not say whether it has "+
			"the fixes for:\n  - %s\n"+
			"Fix: install next in the app (node_modules/next) so its compiled React can be checked",
		nextVersion, strings.Join(lines, "\n  - "))), nil
}

// judgeByNextRelease judges a fingerprinted advisory by the Next release
// alone, from the first release of each line that carries the fix
// (fingerprint.NextFixed, read from the tarballs). On a listed line, a release below
// that one is affected (fixed names it) and a stable one at or above it is
// clean. A release on a line newer than every listed one is clean too, except
// a prerelease of the line developed when the newest fix shipped (see
// isPrereleaseOfUnlistedLine). A stable release on an unlisted line below
// the lowest listed line of its major is affected: NextFixed lists every line
// that got the fix, so an older line of that major never did (15.0 to 15.4
// all predate it). Anything else is undecided: a line of another major the
// list does not name may never have compiled an affected React, and a
// prerelease of a listed line at or past its fix may have been cut before it.
func judgeByNextRelease(version string, fingerprint *rscFingerprint) (state int, fixed string) {
	if fingerprint == nil || len(fingerprint.NextFixed) == 0 || !semverPattern.MatchString(version) {
		return compiledUndecided, ""
	}

	if first, listed := fixedOnLine(version, fingerprint.NextFixed); listed {
		return judgeOnFixedLine(version, first)
	}

	if first, below := belowLowestLineOfMajor(version, fingerprint.NextFixed); below {
		return compiledAffected, first
	}

	newest := slices.MaxFunc(fingerprint.NextFixed, compareSemver)
	if compareSemver(releaseOf(version), newest) < 0 ||
		isPrereleaseOfUnlistedLine(version, []rscAdvisoryRange{{Introduced: newest, Fixed: newest}}) {
		return compiledUndecided, ""
	}

	return compiledClean, ""
}

// belowLowestLineOfMajor reports whether version, a stable release on a line
// firsts does not name, is below the lowest of firsts on its own major, and
// that release (the first fixed one of that major) if so.
func belowLowestLineOfMajor(version string, firsts []string) (string, bool) {
	core, pre := splitSemver(version)
	if pre != "" {
		return "", false
	}

	lowest := ""

	for _, first := range firsts {
		line, _ := splitSemver(first)
		if line[0] == core[0] && (lowest == "" || compareSemver(first, lowest) < 0) {
			lowest = first
		}
	}

	if lowest == "" || compareSemver(version, lowest) >= 0 {
		return "", false
	}

	return lowest, true
}

// fixedOnLine is the release of firsts on version's major.minor line, and
// whether there is one.
func fixedOnLine(version string, firsts []string) (string, bool) {
	core, _ := splitSemver(version)

	for _, first := range firsts {
		line, _ := splitSemver(first)
		if line[0] == core[0] && line[1] == core[1] {
			return first, true
		}
	}

	return "", false
}

// judgeOnFixedLine judges version by first, the first release of its line
// that carries a fix (see judgeByNextRelease).
func judgeOnFixedLine(version, first string) (state int, fixed string) {
	_, pre := splitSemver(version)

	switch {
	case compareSemver(releaseOf(version), first) < 0:
		return compiledAffected, first
	case pre == "":
		return compiledClean, ""
	default:
		return compiledUndecided, ""
	}
}

// judgeCompiledCopy sorts advisories into hits and undecided ones for a
// compiled copy of next nextVersion (see checkCompiledReact), and names the copy for messages:
// its React builds, and the compiled servers that lack a hit's fix.
func judgeCompiledCopy(
	compiled *compiledCopy, nextVersion string, advisories []*rscAdvisory,
) (verdict rscVerdict, label string) {
	var unfixed []string

	for _, adv := range advisories {
		state, missing := judgeCompiledAdvisory(compiled, adv)

		switch state {
		case compiledAffected:
			verdict.hits = append(verdict.hits, rscHit{adv: adv, fixed: ""})
			unfixed = appendUnique(unfixed, missing...)
		case compiledUndecided:
			// The copy cannot tell (no readable build date, fix markers
			// missing): a Next release below its line's fix decides.
			byRelease, fixed := judgeByNextRelease(strings.TrimSpace(nextVersion), adv.Fingerprint)
			if byRelease == compiledAffected {
				verdict.hits = append(verdict.hits, rscHit{adv: adv, fixed: fixed})

				continue
			}

			verdict.unknown = append(verdict.unknown, adv)
		default:
		}
	}

	label = strings.Join(compiled.versions, ", ")
	if label == "" {
		label = "(no readable version)"
	}

	if len(unfixed) > 0 {
		label += " (without the fix in " + strings.Join(unfixed, ", ") + ")"
	}

	return verdict, label
}

// What one advisory says about a compiled copy.
const (
	compiledClean = iota
	compiledAffected
	compiledUndecided
)

// judgeCompiledAdvisory judges one advisory against a compiled copy (see
// checkCompiledReact), returning the compiled servers that lack its fix when
// that decided it.
func judgeCompiledAdvisory(compiled *compiledCopy, adv *rscAdvisory) (state int, missing []string) {
	builtBefore := slices.ContainsFunc(compiled.versions, func(version string) bool {
		return len(judgeRSCVersion(version, rscAdvisoriesReact, []*rscAdvisory{adv}).hits) > 0
	})
	dated := len(compiled.versions) > 0

	if adv.Fingerprint == nil || len(compiled.servers) == 0 {
		switch {
		case !dated:
			return compiledUndecided, nil
		case builtBefore:
			return compiledAffected, nil
		default:
			return compiledClean, nil
		}
	}

	missing = compiled.unfixedServers(adv.Fingerprint)

	switch {
	case len(missing) == 0:
		return compiledClean, nil
	case !dated:
		return compiledUndecided, nil
	case builtBefore:
		return compiledAffected, missing
	default:
		return compiledClean, nil
	}
}

// appendUnique appends each of values not already in list.
func appendUnique(list []string, values ...string) []string {
	for _, v := range values {
		if !slices.Contains(list, v) {
			list = append(list, v)
		}
	}

	return list
}

// compiledReactAdvice names the fix for hits on Next's compiled React: the
// Next releases that first carried each fingerprinted fix, else a Next
// release whose compiled React was built after the newest advisory.
func compiledReactAdvice(hits []rscHit) string {
	newest := ""

	var releases []string

	for i := range hits {
		newest = max(newest, hits[i].adv.Published)
		if fp := hits[i].adv.Fingerprint; fp != nil {
			releases = appendUnique(releases, fp.NextFixed...)
		}
	}

	if len(releases) > 0 {
		slices.SortFunc(releases, compareSemver)

		return "upgrade next to a stable release that carries the fix in its compiled React: " +
			strings.Join(releases, ", ") + " or newer on the same minor, or any later minor " +
			"(a prerelease cut before the fix has a newer version but not the fix)"
	}

	return "upgrade next to a release whose compiled React (the version in " +
		"next/dist/compiled/react/cjs/react.production.js) was built after " + newest +
		"; a React build ends in its build date, -YYYYMMDD, and one from before that date cannot have the fix"
}
