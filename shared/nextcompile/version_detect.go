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
// build's dependency graph. The installed package wins over a declared
// range: a package.json dependency is "^16.4.6", not the version that ran
// the build, and the runtime picks Next's defaults and wire formats by
// version. Lookup order:
//  1. <dir>/node_modules/<pkg>/package.json for the standalone dir and its
//     ancestors (the exact installed version; monorepos hoist it up)
//  2. <standaloneDir>/package.json, then each ancestor's package.json (a
//     declared spec; ranges are read as their lowest concrete version)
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

// installedLookupDepth is how many directories above the standalone dir
// are searched for node_modules/<pkg>: <project>/.next/standalone reaches the
// project in two, and a monorepo root that hoists Next in two or three more.
const installedLookupDepth = 6

// readDepVersions returns the Next and React versions: the installed ones
// when node_modules has them, else the specs the app's package.json declares.
func readDepVersions(standaloneDir string) (nextRaw, reactRaw string, err error) {
	installedNext, nextPkgPath := installedVersion(standaloneDir, "next")
	installedReact, _ := installedVersion(standaloneDir, "react")

	declaredNext, declaredReact, declaredErr := declaredDepVersions(standaloneDir)

	nextRaw = installedNext
	if nextRaw == "" {
		if declaredErr != nil {
			return "", "", declaredErr
		}

		nextRaw = declaredNext
	}

	reactRaw = installedReact
	if reactRaw == "" {
		reactRaw = declaredReact
	}

	if reactRaw == "" && nextPkgPath != "" {
		// The last resort: the react range next's own package.json names.
		_, reactRaw, _ = readPackageJSON(nextPkgPath)
	}

	return nextRaw, reactRaw, nil
}

// installedVersion is the "version" of node_modules/<pkg>/package.json in
// the standalone dir or the nearest of its ancestors that has one, with the
// file's path; ("", "") when none does.
func installedVersion(standaloneDir, pkg string) (version, path string) {
	dir := standaloneDir
	for range installedLookupDepth + 1 {
		path = filepath.Join(dir, "node_modules", pkg, packageJSONFile)
		if version = packageOwnVersion(path, pkg); version != "" {
			return version, path
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}

		dir = parent
	}

	return "", ""
}

// packageOwnVersion reads the version of the package whose package.json is
// at path, or "" when the file is missing, malformed or names another package.
func packageOwnVersion(path, pkg string) string {
	data, err := os.ReadFile(path) // #nosec G304 -- fixed node_modules locations under the build tree.
	if err != nil {
		return ""
	}

	var manifest struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}

	err = json.Unmarshal(data, &manifest)
	if err != nil || manifest.Name != pkg {
		return ""
	}

	return manifest.Version
}

// declaredDepVersions walks the package.json files and returns the first
// (next, react) pair where at least `next` is present.
func declaredDepVersions(standaloneDir string) (nextRaw, reactRaw string, err error) {
	// The standalone dir's package.json, then each ancestor's up to the
	// filesystem root. The canonical layout is <project>/.next/standalone,
	// so the app's own package.json is two levels up — <project>/.next never
	// has one (the old bug read only one level up).
	for dir := standaloneDir; ; {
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

	trimmed := lowestConcrete(raw)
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

// lowestConcrete is the lowest concrete version a dependency spec names:
// "^16.4.6" -> "16.4.6", ">=15.2.0 <17" -> "15.2.0", "16.4.6 || 16.3.8" ->
// "16.3.8" (the lowest across the || alternatives, whatever their order).
// The lowest bound is what an install of the range at least got. When no
// alternative is a semver release, the first one's bound is returned as is.
func lowestConcrete(raw string) string {
	alternatives := strings.Split(strings.TrimSpace(raw), "||")
	lowest := ""

	for _, alt := range alternatives {
		bound := lowerBound(alt)
		if !semverPattern.MatchString(bound) {
			continue
		}

		if lowest == "" || compareSemver(bound, lowest) < 0 {
			lowest = bound
		}
	}

	if lowest == "" {
		return lowerBound(alternatives[0])
	}

	return lowest
}

// lowerBound is the first version one range alternative names: "^16.4.6"
// -> "16.4.6", ">=15.2.0 <17" -> "15.2.0".
func lowerBound(alt string) string {
	spec := strings.TrimLeft(strings.TrimSpace(alt), "^~>=v ")
	if first, _, found := strings.Cut(spec, " "); found {
		spec = first
	}

	return spec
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
