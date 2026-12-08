package nextcompile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ErrRSCPackageNotFound signals that react-server-dom-webpack is not
// present in the standalone tree's node_modules. Callers match on this
// via errors.Is to branch:
//   - manifest.Features.RSC == true → surface to user with vendoring steps
//   - manifest.Features.RSC == false → silently skip, rsc.mjs will 501
//     anyway if ever reached
var ErrRSCPackageNotFound = errors.New("react-server-dom-webpack not found in node_modules")

// SSR companion sentinels. Distinct from ErrRSCPackageNotFound so
// maybeVendorRSC can name the exact missing build, and so a companion gap is
// only fatal when the app actually uses RSC.
var (
	// ErrRSCServerEdgeNotFound is distinct from ErrRSCPackageNotFound: the
	// package IS installed, but publishes no server.edge build we recognize.
	// That's a corrupt or unexpected publish, not a missing dependency.
	ErrRSCServerEdgeNotFound   = errors.New("react-server-dom-webpack server.edge build not found")
	ErrRSCClientEdgeNotFound   = errors.New("react-server-dom-webpack client.edge build not found")
	ErrReactDOMPackageNotFound = errors.New("react-dom not found in node_modules")
	ErrReactDOMServerNotFound  = errors.New("react-dom server.edge build not found")
	ErrReactPackageNotFound    = errors.New("react not found in node_modules")
	ErrReactStandardNotFound   = errors.New("react standard production build not found")
)

// VendoredPackage records what VendorRSC copied into the bundle. The
// adapter logs this and includes it in CompileStats.
type VendoredPackage struct {
	Name       string
	Version    string
	SourcePath string
	TargetPath string
	Bytes      int64
	BuildKind  string // "production" | "development" | "legacy".

	// Format is the module system of the vendored file: "esm" or "cjs".
	// React 19 publishes react-dom and react-server-dom-webpack as CJS only,
	// so this is routinely "cjs" — see vendorEdgeBuild.
	Format string

	// ShimPath is the generated ESM re-export written next to a CJS payload
	// so importers can always use a stable `.mjs` specifier. Empty when the
	// payload is already ESM.
	ShimPath string

	// Extra holds the SSR companion files vendored alongside the primary
	// server.edge bundle: react-server-dom-webpack/client.edge (deserializes
	// a Flight stream on the worker) and react-dom/server.edge (renders the
	// resulting element tree to an HTML stream).
	Extra []VendoredPackage

	// SecurityWarnings are the VULNERABLE banners for published denial of
	// service or source exposure advisories against the vendored decoder
	// (see checkRSCAdvisories); remote code execution refuses the build.
	SecurityWarnings []string
}

// Values of VendoredPackage.BuildKind.
const (
	vendorBuildKindProduction  = "production"
	vendorBuildKindDevelopment = "development"
	vendorBuildKindLegacy      = "legacy"
)

// Values of VendoredPackage.Format, which double as React's directory names
// for each module flavor (esm/, cjs/).
const (
	vendorModuleFormatESM = "esm"
	vendorModuleFormatCJS = "cjs"
)

const (
	// vendoredCJSExtension names a vendored CommonJS payload; ESM payloads and
	// interop shims use compiledMJSExtension.
	vendoredCJSExtension = ".cjs"

	// vendorAncestorSearchDepth caps the upward node_modules walk so a
	// pathological filesystem cannot make the search unbounded.
	vendorAncestorSearchDepth = 5
)

// errEdgeBuildNotFound is returned by findEdgeBuild when no recognized
// build of the requested entry exists in a package.
var errEdgeBuildNotFound = errors.New("edge build not found")

// VendorRSC resolves react-server-dom-webpack from the standalone tree's
// node_modules and copies its server.edge ESM bundle into
// <bundleDir>/_nextdeploy/runtime/vendor/react-server-dom-webpack/server.edge.mjs.
//
// Lookup order (first hit wins):
//  1. <standaloneDir>/node_modules/react-server-dom-webpack
//  2. <standaloneDir>/../node_modules/react-server-dom-webpack    (app root)
//
// Returns ErrRSCPackageNotFound when neither location resolves. The CF
// Workers runtime has no npm at request time, so vendoring is the only
// way Server Components render without OpenNext.
func VendorRSC(standaloneDir, bundleDir string) (*VendoredPackage, error) {
	primary, err := vendorRSCServerAndClient(standaloneDir, bundleDir)
	if err != nil {
		return nil, err
	}

	// SSR companion 2 — react-dom/server.edge streams that element tree to
	// HTML. Different package, resolved from the same node_modules root.
	domPkg, err := vendorReactDOMServer(standaloneDir, bundleDir)
	if err != nil {
		return nil, err
	}

	primary.Extra = append(primary.Extra, *domPkg)

	// SSR companion 3 — standard (non-react-server) react build for Fizz SSR.
	// Optional: an app without a resolvable react package simply skips it.
	reactPkg, reactErr := vendorStandardReact(standaloneDir, bundleDir)

	if reactErr != nil && !errors.Is(reactErr, ErrReactPackageNotFound) {
		return nil, reactErr
	}

	if reactErr == nil {
		primary.Extra = append(primary.Extra, *reactPkg)
	}

	return primary, nil
}

// vendorRSCServerAndClient vendors react-server-dom-webpack's server.edge
// (the primary payload) and its client.edge companion, returning the primary
// with the companion recorded in Extra.
func vendorRSCServerAndClient(standaloneDir, bundleDir string) (*VendoredPackage, error) {
	pkgDir, err := locateRSCPackage(standaloneDir)
	if err != nil {
		return nil, err
	}

	meta, err := readRSCPackageMeta(pkgDir)
	if err != nil {
		return nil, fmt.Errorf("read react-server-dom-webpack metadata: %w", err)
	}

	warnings, err := checkVendoredRSCVersion(pkgDir, meta)
	if err != nil {
		return nil, err
	}

	rscTargetDir := filepath.Join(bundleDir, "_nextdeploy", "runtime", "vendor", "react-server-dom-webpack")

	// Primary: server.edge — encodes the React tree into a Flight stream.
	primary, err := vendorEdgeBuild(pkgDir, rscTargetDir, "react-server-dom-webpack", "server.edge",
		"react-server-dom-webpack/server.edge", ErrRSCServerEdgeNotFound)
	if err != nil {
		return nil, err
	}

	primary.Name = meta.Name
	primary.Version = meta.Version

	// SSR companion 1 — client.edge deserializes that Flight stream back into
	// a React element on the worker. Same package, same target dir.
	clientPkg, err := vendorEdgeBuild(pkgDir, rscTargetDir, "react-server-dom-webpack", "client.edge",
		"react-server-dom-webpack/client.edge", ErrRSCClientEdgeNotFound)
	if err != nil {
		return nil, err
	}

	clientPkg.Version = meta.Version
	primary.Extra = append(primary.Extra, *clientPkg)
	primary.SecurityWarnings = warnings

	return primary, nil
}

// checkVendoredRSCVersion applies the tiered advisory gate (see
// checkRSCAdvisories) to a react-server-dom-webpack build: an error for a
// remote code execution advisory, VULNERABLE warnings otherwise. The npm
// package is judged by its own version. Next's compiled copy
// (next/dist/compiled/react-server-dom-webpack, named
// "react-server-dom-webpack-builtin") carries no package version: the React
// build Next compiled in is judged (checkCompiledReact); the Next release
// itself is judged for the engine (engineAdvisories). When the Next release
// cannot be read, the build proceeds with a loud warning.
func checkVendoredRSCVersion(pkgDir string, meta rscPackageMeta) ([]string, error) {
	if meta.Version != "" {
		return checkRSCAdvisories("react-server-dom-webpack", meta.Version, rscAdvisoriesReact)
	}

	nextVersion, known := builtinNextVersion(pkgDir)
	if !known {
		return []string{fmt.Sprintf(
			"VULNERABLE: cannot tell which Next.js release %s comes from, so its Server Action "+
				"decoder was not checked against published advisories.\n"+
				"Fix: install react-server-dom-webpack (matching your React version) in the app, "+
				"or keep next's package.json next to its compiled copy", pkgDir)}, nil
	}

	// The Next release itself is judged for the engine (engineAdvisories);
	// here, the React build it compiled in.
	return checkCompiledReact(nextVersion, filepath.Join(pkgDir, "..", "..", ".."))
}

// builtinNextVersion is the version of the next package whose compiled
// copy pkgDir is (next/dist/compiled/<pkg>), and whether it could be read.
func builtinNextVersion(pkgDir string) (string, bool) {
	nextMeta, err := readRSCPackageMeta(filepath.Join(pkgDir, "..", "..", ".."))
	if err != nil || nextMeta.Name != rscAdvisoriesNext || nextMeta.Version == "" {
		return "", false
	}

	return nextMeta.Version, true
}

// vendorReactDOMServer vendors react-dom/server.edge into
// _nextdeploy/runtime/vendor/react-dom.
func vendorReactDOMServer(standaloneDir, bundleDir string) (*VendoredPackage, error) {
	domDir, err := locateReactDOMPackage(standaloneDir)
	if err != nil {
		return nil, err
	}

	domMeta, err := readRSCPackageMeta(domDir)
	if err != nil {
		return nil, fmt.Errorf("read react-dom metadata: %w", err)
	}

	domTargetDir := filepath.Join(bundleDir, "_nextdeploy", "runtime", "vendor", "react-dom")

	domPkg, err := vendorEdgeBuild(domDir, domTargetDir, "react-dom", "server.edge",
		"react-dom/server.edge", ErrReactDOMServerNotFound)
	if err != nil {
		return nil, err
	}

	domPkg.Version = domMeta.Version

	return domPkg, nil
}

// locateRSCPackage walks upward from standaloneDir looking for a
// node_modules/react-server-dom-webpack. Next's standalone build lands at
// <project>/.next/standalone, so the package may be two levels up in a
// workspace or monorepo. Cap the walk at 5 levels to avoid unbounded
// upward search in pathological filesystems.
//
// Standalone file tracing frequently strips edge builds from node_modules,
// leaving behind only Node-targeted builds in .next/standalone. When multiple
// copies exist (e.g. stripped copy in standaloneDir, full copy in the project
// root), we prioritize a copy that actually contains the required edge build.
//
// Symlink-transparent by design — pnpm's flat .pnpm store resolves
// because os.Stat follows symlinks.
func locateRSCPackage(standaloneDir string) (string, error) {
	return locateEdgePackage(standaloneDir, "react-server-dom-webpack", ErrRSCPackageNotFound)
}

// locateReactDOMPackage mirrors locateRSCPackage for the react-dom package.
func locateReactDOMPackage(standaloneDir string) (string, error) {
	return locateEdgePackage(standaloneDir, "react-dom", ErrReactDOMPackageNotFound)
}

// locateEdgePackage finds pkgName in node_modules above standaloneDir,
// preferring a copy that ships a server.edge build and falling back to the
// first installed copy. It returns notFound when no copy is installed.
func locateEdgePackage(standaloneDir, pkgName string, notFound error) (string, error) {
	hasServerEdge := func(candidate string) bool {
		_, _, err := findEdgeBuild(candidate, pkgName, "server.edge")

		return err == nil
	}

	return pickVendorPackage(findPackageInAncestors(standaloneDir, pkgName, hasServerEdge), notFound)
}

// vendorPackageSearch is the outcome of findPackageInAncestors: matched is the
// first copy that passed the build probe, fallback the first installed copy.
type vendorPackageSearch struct {
	matched  string
	fallback string
}

// pickVendorPackage returns the matched copy, else the fallback, else
// notFound.
func pickVendorPackage(search vendorPackageSearch, notFound error) (string, error) {
	if search.matched != "" {
		return search.matched, nil
	}

	if search.fallback != "" {
		return search.fallback, nil
	}

	return "", notFound
}

// findPackageInAncestors walks up to vendorAncestorSearchDepth directories
// from startDir, checking <dir>/node_modules/<pkgName> and Next's compiled
// copy at <dir>/node_modules/next/dist/compiled/<pkgName>. The walk stops at
// the first installed copy (one with a package.json) for which hasBuild
// reports true.
func findPackageInAncestors(startDir, pkgName string, hasBuild func(pkgDir string) bool) vendorPackageSearch {
	search := vendorPackageSearch{matched: "", fallback: ""}

	current := startDir
	for range vendorAncestorSearchDepth {
		for _, candidate := range vendorPackageCandidates(current, pkgName) {
			_, statErr := os.Stat(filepath.Join(candidate, "package.json"))
			if statErr != nil {
				continue
			}

			if hasBuild(candidate) {
				search.matched = candidate

				return search
			}

			if search.fallback == "" {
				search.fallback = candidate
			}
		}

		parent := filepath.Dir(current)
		if parent == current {
			break // hit root.
		}

		current = parent
	}

	return search
}

// vendorPackageCandidates lists where pkgName may be installed under dir.
func vendorPackageCandidates(dir, pkgName string) []string {
	return []string{
		filepath.Join(dir, "node_modules", pkgName),
		filepath.Join(dir, "node_modules", "next", "dist", "compiled", pkgName),
	}
}

type rscPackageMeta struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func readRSCPackageMeta(pkgDir string) (rscPackageMeta, error) {
	manifestPath := filepath.Join(pkgDir, "package.json")

	data, err := os.ReadFile(filepath.Clean(manifestPath))
	if err != nil {
		return rscPackageMeta{}, fmt.Errorf("read %s: %w", manifestPath, err)
	}

	var meta rscPackageMeta

	err = json.Unmarshal(data, &meta)
	if err != nil {
		return rscPackageMeta{}, fmt.Errorf("decode %s: %w", manifestPath, err)
	}

	return meta, nil
}

// vendorBuildCandidate is one file a package may publish, paired with the
// BuildKind it represents.
type vendorBuildCandidate struct {
	rel       string
	buildKind string
}

// firstExistingVendorBuild returns the first candidate that exists under
// pkgDir.
func firstExistingVendorBuild(pkgDir string, candidates []vendorBuildCandidate) (path, buildKind string, found bool) {
	for _, candidate := range candidates {
		abs := filepath.Join(pkgDir, candidate.rel)

		_, statErr := os.Stat(abs)
		if statErr == nil {
			return abs, candidate.buildKind, true
		}
	}

	return "", "", false
}

// findEdgeBuild locates a React edge build inside an installed package and
// returns its path plus build flavor.
//
// pkgName is the npm package name used in React's file-naming convention
// ("react-server-dom-webpack", "react-dom"); entry is the export stem
// ("server.edge", "client.edge").
//
// Ordering rationale: prefer a CONCRETE production implementation (smallest,
// no dev warnings), ESM before CJS since ESM needs no interop shim. The flat
// `<entry>.js` is deliberately LAST: in React 19 that file is a conditional
// shim whose body is `require("./cjs/<pkg>-<entry>.production.js")`. Vendoring
// the shim alone copies a module whose relative require points at a file that
// was never copied — it resolves to nothing at bundle time. Ranking the cjs/
// implementation above it is what makes React 19 work at all.
func findEdgeBuild(pkgDir, pkgName, entry string) (path, buildKind string, err error) {
	candidates := []vendorBuildCandidate{
		{fmt.Sprintf("esm/%s-%s.production.js", pkgName, entry), vendorBuildKindProduction},
		{entry + ".production.js", vendorBuildKindProduction},
		{fmt.Sprintf("cjs/%s-%s.production.js", pkgName, entry), vendorBuildKindProduction},
		{fmt.Sprintf("esm/%s-%s.development.js", pkgName, entry), vendorBuildKindDevelopment},
		{entry + ".development.js", vendorBuildKindDevelopment},
		{fmt.Sprintf("cjs/%s-%s.development.js", pkgName, entry), vendorBuildKindDevelopment},
		{entry + compiledJSExtension, vendorBuildKindLegacy},
	}

	path, buildKind, found := firstExistingVendorBuild(pkgDir, candidates)
	if !found {
		return "", "", fmt.Errorf("%w: no %s build in %s (tried esm/, cjs/, and flat layouts)",
			errEdgeBuildNotFound, entry, pkgDir)
	}

	return path, buildKind, nil
}

// vendorEdgeBuild copies one React edge build into targetDir, naming it by the
// module system it actually uses: <entry>.mjs for ESM, <entry>.cjs for CJS.
// When the payload is CJS it also writes an <entry>.mjs re-export shim, so
// every importer can use the same stable `.mjs` specifier regardless of how
// the installed React happens to be published.
func vendorEdgeBuild(pkgDir, targetDir, pkgName, entry, displayName string, notFound error) (*VendoredPackage, error) {
	src, buildKind, err := findEdgeBuild(pkgDir, pkgName, entry)
	if err != nil {
		return nil, notFound
	}

	return vendorBuildFile(src, buildKind, targetDir, entry, displayName)
}

// vendorBuildFile copies src into targetDir as <stem>.mjs (ESM) or
// <stem>.cjs plus a <stem>.mjs interop shim (CJS). displayName becomes the
// VendoredPackage's Name; callers fill in Version.
func vendorBuildFile(src, buildKind, targetDir, stem, displayName string) (*VendoredPackage, error) {
	format, err := detectModuleFormat(src)
	if err != nil {
		return nil, fmt.Errorf("classify %s: %w", src, err)
	}

	err = os.MkdirAll(targetDir, compiledArtifactDirPerm)
	if err != nil {
		return nil, fmt.Errorf("mkdir vendor %s: %w", displayName, err)
	}

	ext := compiledMJSExtension
	if format == vendorModuleFormatCJS {
		ext = vendoredCJSExtension
	}

	dst := filepath.Join(targetDir, stem+ext)

	written, err := copyVendorFile(src, dst)
	if err != nil {
		return nil, fmt.Errorf("copy %s → %s: %w", src, dst, err)
	}

	out := &VendoredPackage{
		Name:       displayName,
		Version:    "",
		SourcePath: src,
		TargetPath: dst,
		Bytes:      written,
		BuildKind:  buildKind,
		Format:     format,
		ShimPath:   "",
		Extra:      nil,

		SecurityWarnings: nil,
	}

	if format == vendorModuleFormatCJS {
		shim := filepath.Join(targetDir, stem+compiledMJSExtension)

		err = writeInteropShim(shim, stem+ext)
		if err != nil {
			return nil, err
		}

		out.ShimPath = shim
	}

	return out, nil
}

// writeInteropShim emits the ESM facade over a vendored CJS payload. Keeping
// the `.mjs` specifier stable means runtime modules never have to branch on
// how React was published. esbuild statically analyzes React's
// `exports.foo = …` assignments, and Node's cjs-module-lexer does the same for
// the `node --test` path, so the star re-export resolves named bindings in
// both contexts.
func writeInteropShim(shimPath, payloadFile string) error {
	body := fmt.Sprintf(`// Generated by nextcompile — do not edit.
// CJS→ESM interop facade: the installed React ships this build as CommonJS,
// so the implementation lives in %s and this file re-exports it.
export * from %q;
export { default } from %q;
`, payloadFile, "./"+payloadFile, "./"+payloadFile)

	err := os.WriteFile(shimPath, []byte(body), compiledArtifactFilePerm)
	if err != nil {
		return fmt.Errorf("write interop shim %s: %w", shimPath, err)
	}

	return nil
}

// detectModuleFormat classifies a vendored file as "esm" or "cjs". Directory
// convention decides when React published both flavors; otherwise the file's
// own contents do, which correctly catches the flat `<entry>.js` shims.
func detectModuleFormat(path string) (string, error) {
	slash := filepath.ToSlash(path)

	switch {
	case strings.Contains(slash, "/"+vendorModuleFormatESM+"/"):
		return vendorModuleFormatESM, nil
	case strings.Contains(slash, "/"+vendorModuleFormatCJS+"/"):
		return vendorModuleFormatCJS, nil
	}

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}

	if bytes.Contains(data, []byte("module.exports")) || bytes.Contains(data, []byte("exports.")) {
		return vendorModuleFormatCJS, nil
	}

	return vendorModuleFormatESM, nil
}

func findStandardReactBuild(pkgDir string) (srcPath, buildKind string, err error) {
	candidates := []vendorBuildCandidate{
		{"cjs/react.production.js", vendorBuildKindProduction},
		{"cjs/react.production.min.js", vendorBuildKindProduction},
		{"esm/react.production.js", vendorBuildKindProduction},
		{"cjs/react.development.js", vendorBuildKindDevelopment},
		{"index.js", vendorBuildKindLegacy},
	}

	srcPath, buildKind, found := firstExistingVendorBuild(pkgDir, candidates)
	if !found {
		return "", "", ErrReactStandardNotFound
	}

	return srcPath, buildKind, nil
}

func locateReactPackage(standaloneDir string) (string, error) {
	hasStandardBuild := func(candidate string) bool {
		_, _, err := findStandardReactBuild(candidate)

		return err == nil
	}

	return pickVendorPackage(findPackageInAncestors(standaloneDir, "react", hasStandardBuild), ErrReactPackageNotFound)
}

func vendorStandardReact(standaloneDir, bundleDir string) (*VendoredPackage, error) {
	reactDir, err := locateReactPackage(standaloneDir)
	if err != nil {
		return nil, err
	}

	meta, err := readRSCPackageMeta(reactDir)
	if err != nil {
		return nil, fmt.Errorf("read react metadata: %w", err)
	}

	src, buildKind, err := findStandardReactBuild(reactDir)
	if err != nil {
		return nil, err
	}

	targetDir := filepath.Join(bundleDir, "_nextdeploy", "runtime", "vendor", "react")

	out, err := vendorBuildFile(src, buildKind, targetDir, "index", "react")
	if err != nil {
		return nil, err
	}

	out.Version = meta.Version

	return out, nil
}

// copyVendorFile byte-copies src to dst and returns the number of bytes
// written. dst gets compiledArtifactFilePerm. A failed Close of dst is reported, since
// it can mean the copy never reached disk.
func copyVendorFile(src, dst string) (written int64, err error) {
	source, err := os.Open(filepath.Clean(src))
	if err != nil {
		return 0, fmt.Errorf("open source: %w", err)
	}

	defer func() {
		closeErr := source.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close source: %w", closeErr))
		}
	}()

	target, err := os.OpenFile(filepath.Clean(dst), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, compiledArtifactFilePerm)
	if err != nil {
		return 0, fmt.Errorf("create target: %w", err)
	}

	defer func() {
		closeErr := target.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close target: %w", closeErr))
		}
	}()

	written, err = io.Copy(target, source)
	if err != nil {
		return written, fmt.Errorf("copy bytes: %w", err)
	}

	return written, nil
}
