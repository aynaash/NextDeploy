package nextcompile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// packageJSONFile is the filename npm + pnpm + yarn all use for the
// package manifest. Centralized so the lookup-path list stays literal-
// free.
const packageJSONFile = "package.json"

// Next.js majors that select a dedicated runtime bundle in RuntimeVariant.
const (
	nextMajorRuntimeV13 = 13
	nextMajorRuntimeV14 = 14
	nextMajorRuntimeV15 = 15
)

// Runtime bundle identifiers returned by RuntimeVariant.
const (
	runtimeVariantV13 = "v13"
	runtimeVariantV14 = "v14"
	runtimeVariantV15 = "v15"
)

// Semver parsing: at least "major.minor" is required; the patch segment is
// optional and read only when present.
const (
	semverMinSegments   = 2
	semverPatchSegments = 3
)

var (
	// errVersionDetectEmpty: the dependency spec is blank after stripping
	// range operators.
	errVersionDetectEmpty = errors.New("empty version")
	// errVersionDetectFormat: the spec is not a "major.minor[.patch]"
	// version (workspace:*, git refs, dist-tags like "latest").
	errVersionDetectFormat = errors.New("unexpected version format")
)

// DetectVersions reads Next.js and React versions from the standalone
// build's dependency graph. Lookup order:
//  1. <standaloneDir>/package.json (standalone builds vendor their own)
//  2. <standaloneDir>/node_modules/next/package.json
//  3. <standaloneDir>/../package.json (repo root, last resort)
//
// Returns ErrVersionNotFound when none resolve. Callers should treat
// that as fatal — the runtime bundle selection depends on knowing which
// Next major is in play.
func DetectVersions(standaloneDir string) (NextVersion, ReactVersion, error) {
	var (
		zeroNext  NextVersion
		zeroReact ReactVersion
	)

	nextRaw, reactRaw, err := readDepVersions(standaloneDir)
	if err != nil {
		return zeroNext, zeroReact, err
	}

	nextVersion, err := parseNextVersion(nextRaw)
	if err != nil {
		return zeroNext, zeroReact, fmt.Errorf("parse next version %q: %w", nextRaw, err)
	}

	reactVersion, err := parseReactVersion(reactRaw)
	if err != nil {
		// React version is nice-to-have — not every standalone tree resolves
		// it cleanly. Fall through with an empty struct and a readable Raw.
		reactVersion = ReactVersion{Major: 0, Minor: 0, Patch: 0, Raw: reactRaw}
	}

	return nextVersion, reactVersion, nil
}

// ErrVersionNotFound is returned when no package.json yields a Next version.
var ErrVersionNotFound = errors.New("nextcompile: could not locate next.js version in standalone tree")

// readDepVersions walks the lookup order and returns the first (next,react)
// pair where at least `next` is present.
func readDepVersions(standaloneDir string) (nextRaw, reactRaw string, err error) {
	// 1. the standalone's own vendored package.json; 2. node_modules/next.
	direct := []string{
		filepath.Join(standaloneDir, packageJSONFile),
		filepath.Join(standaloneDir, "node_modules", "next", packageJSONFile),
	}
	for _, path := range direct {
		nextFound, reactFound, ok := readPackageJSON(path)
		if ok {
			return nextFound, reactFound, nil
		}
	}

	// 3. Climb ancestors to the filesystem root for the app's own package.json.
	//    The canonical layout is <project>/.next/standalone, so the repo root is
	//    two levels up — a single filepath.Dir(standaloneDir) lands on
	//    <project>/.next, which never has a package.json (the old bug).
	for dir := filepath.Dir(standaloneDir); ; {
		nextFound, reactFound, ok := readPackageJSON(filepath.Join(dir, packageJSONFile))
		if ok {
			return nextFound, reactFound, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break // reached the filesystem root.
		}

		dir = parent
	}

	return "", "", ErrVersionNotFound
}

// readPackageJSON returns (nextVersion, reactVersion, ok). Two shapes are
// handled: a direct package (the `version` field — used by node_modules/next)
// and a consumer package (dependencies block — used by the app's own file).
// An unreadable or malformed file is reported as not found (ok == false) so
// the caller moves on to the next lookup location.
func readPackageJSON(path string) (nextRaw, reactRaw string, found bool) {
	data, err := os.ReadFile(path) // #nosec G304 -- fixed package.json locations under the build tree.
	if err != nil {
		return "", "", false
	}

	var pkg struct {
		Name            string            `json:"name"`
		Version         string            `json:"version"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}

	err = json.Unmarshal(data, &pkg)
	if err != nil {
		return "", "", false
	}

	// Shape 1: this file IS next/package.json.
	if pkg.Name == "next" && pkg.Version != "" {
		return pkg.Version, lookupDep(pkg.Dependencies, "react"), true
	}

	// Shape 2: app/consumer package with a next dependency.
	if version := lookupDep(pkg.Dependencies, "next"); version != "" {
		return version, lookupDep(pkg.Dependencies, "react"), true
	}

	if version := lookupDep(pkg.DevDependencies, "next"); version != "" {
		return version, lookupDep(pkg.DevDependencies, "react"), true
	}

	return "", "", false
}

func lookupDep(deps map[string]string, key string) string {
	if deps == nil {
		return ""
	}

	return deps[key]
}

// parseNextVersion handles the formats observed in real package.json files:
//   - Exact: "14.2.3"
//   - Caret: "^14.2.3"
//   - Tilde: "~14.2.3"
//   - Canary: "15.0.0-canary.42"
//   - RC:     "14.0.0-rc.1"
//
// Anything else (workspace:*, git refs, latest) returns an error. Callers
// should pin Next to a concrete version in production, so this is intentional.
func parseNextVersion(raw string) (NextVersion, error) {
	return parseSemver(raw, "next")
}

func parseReactVersion(raw string) (ReactVersion, error) {
	version, err := parseSemver(raw, "react")

	return ReactVersion(version), err
}

// parseSemver extracts major.minor.patch from a dependency spec. Raw is
// always preserved verbatim, including on error.
func parseSemver(raw, label string) (NextVersion, error) {
	onlyRaw := NextVersion{Major: 0, Minor: 0, Patch: 0, Raw: raw}

	trimmed := strings.TrimLeft(strings.TrimSpace(raw), "^~>= ")
	if trimmed == "" {
		return onlyRaw, fmt.Errorf("%s: %w", label, errVersionDetectEmpty)
	}

	// Strip pre-release / build metadata for numeric parsing, but keep Raw intact.
	core := trimmed
	if idx := strings.IndexAny(core, "-+"); idx >= 0 {
		core = core[:idx]
	}

	parts := strings.Split(core, ".")
	if len(parts) < semverMinSegments {
		return onlyRaw, fmt.Errorf("%s: %w: %s", label, errVersionDetectFormat, raw)
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return onlyRaw, fmt.Errorf("major in %q: %w", raw, err)
	}

	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return onlyRaw, fmt.Errorf("minor in %q: %w", raw, err)
	}

	out := NextVersion{Major: major, Minor: minor, Patch: 0, Raw: raw}
	if len(parts) >= semverPatchSegments {
		out.Patch = parseLeadingPatch(parts[2])
	}

	return out, nil
}

// parseLeadingPatch reads the leading integer of a patch segment
// ("19" -> 19, "0rc1" -> 0). Patch is informational only, so a segment with
// no leading digits (or one too large for an int) yields 0 rather than an
// error.
func parseLeadingPatch(segment string) int {
	digits := takeLeadingDigits(segment)
	if digits == "" {
		return 0
	}

	patch, err := strconv.Atoi(digits)
	if err != nil {
		return 0
	}

	return patch
}

func takeLeadingDigits(segment string) string {
	for i := range len(segment) {
		if segment[i] < '0' || segment[i] > '9' {
			return segment[:i]
		}
	}

	return segment
}

// RuntimeVariant picks which embedded runtime bundle matches the detected
// Next version. Only majors are consulted — minors share a runtime within
// a major because our JS runtime targets the stable public surface, not
// the NextServer internals that churn per-minor.
func (v NextVersion) RuntimeVariant() string {
	switch {
	case v.Major >= nextMajorRuntimeV15:
		return runtimeVariantV15
	case v.Major == nextMajorRuntimeV14:
		return runtimeVariantV14
	case v.Major == nextMajorRuntimeV13:
		return runtimeVariantV13
	default:
		return runtimeVariantV14 // conservative default — most common in the wild today.
	}
}
