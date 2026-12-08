package nextcompile

import (
	"errors"
	"fmt"
)

// engineRealNext is not a Cloudflare engine: it stands for targets that run
// Next's own, unmodified server (AWS Lambda, the VPS daemon), where every
// Next advisory's code runs, so none is filtered out by engine.
const engineRealNext Engine = "real-next"

// JudgeInstalledNext applies the tiered advisory gate to the Next release a
// standalone build runs on, for targets that run Next's own server (AWS
// Lambda, the VPS daemon): every Next advisory in rsc_advisories.json "next"
// (no engine filter: real Next runs there) and the React build Next compiled
// in (checkCompiledReact on the installed package). standaloneDir need not
// exist: the installed next is looked up from it upwards, so a VPS build in
// Next's default output mode is judged by the project's node_modules/next.
//
// The answer follows the Cloudflare gate: a remote code execution advisory
// is an error wrapping ErrVulnerableRSCPackage; every other hit, and a
// version that cannot be judged, is a VULNERABLE banner the caller prints.
// A tree whose Next version cannot be found at all is a banner too, never a
// silent pass.
func JudgeInstalledNext(standaloneDir string) ([]string, error) {
	next, found := installedNextVersion(standaloneDir)
	if !found {
		return []string{undeterminedNextWarning(standaloneDir)}, nil
	}

	warnings, err := engineAdvisories(engineRealNext, next, installedNextDir(standaloneDir))
	if err != nil {
		return nil, fmt.Errorf("next %s: %w", next.Raw, err)
	}

	return warnings, nil
}

// installedNextVersion is the Next version a standalone tree runs on. A
// version that is there but cannot be parsed is returned as text: the gate
// reports it as unreadable rather than letting it through. found is false
// when no version can be found at all.
func installedNextVersion(standaloneDir string) (next NextVersion, found bool) {
	next, _, err := DetectVersions(standaloneDir)
	if err == nil {
		return next, true
	}

	raw, _, readErr := readDepVersions(standaloneDir)
	if errors.Is(err, ErrVersionNotFound) || readErr != nil || raw == "" {
		return next, false
	}

	return NextVersion{Major: 0, Minor: 0, Patch: 0, Raw: raw}, true
}

// undeterminedNextWarning is the banner for a build whose Next version
// cannot be found.
func undeterminedNextWarning(standaloneDir string) string {
	return fmt.Sprintf(
		"VULNERABLE: cannot find the next version for %s, so it was not checked against the published "+
			"Next.js advisories.\nFix: install next (an exact, stable release) so it can be checked", standaloneDir)
}
