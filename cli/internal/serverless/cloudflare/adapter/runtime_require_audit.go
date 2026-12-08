package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// errUnresolvableRuntimeRequire marks a Next.js server runtime the Worker
// bundle includes but that would throw on its first load: one of its
// require() calls was left external (or stubbed) instead of bundled.
var errUnresolvableRuntimeRequire = errors.New("next.js server runtime has requires the Worker cannot resolve")

// nextServerRuntimeInput matches esbuild metafile input paths of Next's
// precompiled server runtimes (pages, pages-api, app-page, app-route; both the
// Turbopack "-turbo" and webpack builds).
var nextServerRuntimeInput = regexp.MustCompile(`(^|/)next/dist/compiled/next-server/[^/]+\.runtime\.prod\.js$`)

// setupNodeEnvExternal is a Next 16.4+ Node-only environment setup module
// (for the adapter build path) that every runtime requires first. The
// nextserver-trim plugin stubs it (next/dist/build/.*); the Worker driver
// installs its own environment, so the stub is the one known-safe one.
const setupNodeEnvExternal = "next/dist/build/adapter/setup-node-env.external.js"

// metafileImport is one import edge of an esbuild metafile input.
type metafileImport struct {
	Path     string `json:"path"`
	External bool   `json:"external"`
}

// metafileInputs is the subset of esbuild's metafile the runtime audit reads.
type metafileInputs struct {
	Inputs map[string]struct {
		Imports []metafileImport `json:"imports"`
	} `json:"inputs"`
}

// auditNextRuntimeRequires fails the build when a Next.js server runtime in
// the bundle (next/dist/compiled/next-server/*.runtime.prod.js) has a
// require() esbuild did not bundle. Such a require compiles to esbuild's
// "Dynamic require of X is not supported" stub, which throws the first time
// Next loads that runtime: every route it serves would answer 500.
//
// Allowed unresolved imports: Node and Cloudflare built-ins, the app's own
// serverless.cloudflare.bundle.external entries, optionalExternalPackages
// (peers a runtime requires only behind an opt-in the Worker does not
// support) and the setupNodeEnvExternal stub. Everything else is reported,
// one line per require.
func auditNextRuntimeRequires(metafile string, userExternals []string) error {
	var meta metafileInputs

	err := json.Unmarshal([]byte(metafile), &meta)
	if err != nil {
		return fmt.Errorf("decode esbuild metafile for the runtime require audit: %w", err)
	}

	var problems []string

	for input, info := range meta.Inputs {
		if !nextServerRuntimeInput.MatchString(filepath.ToSlash(input)) {
			continue
		}

		for _, imp := range info.Imports {
			if reason := unresolvedRuntimeImport(imp, userExternals); reason != "" {
				problems = append(problems, fmt.Sprintf("  %s: require(%q) %s", runtimeName(input), importSpec(imp), reason))
			}
		}
	}

	if len(problems) == 0 {
		return nil
	}

	slices.Sort(problems)
	problems = slices.Compact(problems)

	return fmt.Errorf("%w (each would throw \"Dynamic require ... is not supported\" and fail "+
		"every route that runtime renders):\n%s", errUnresolvableRuntimeRequire, strings.Join(problems, "\n"))
}

// unresolvedRuntimeImport returns why imp breaks the runtime, or "" when it
// is bundled or a known-safe exception.
func unresolvedRuntimeImport(imp metafileImport, userExternals []string) string {
	if spec, ok := strings.CutPrefix(imp.Path, trimStubNamespace+":"); ok {
		if spec == setupNodeEnvExternal {
			return ""
		}

		return "is replaced by an empty stub"
	}

	switch {
	case !imp.External,
		strings.HasPrefix(imp.Path, "node:"), strings.HasPrefix(imp.Path, "cloudflare:"),
		slices.Contains(userExternals, imp.Path), slices.Contains(optionalExternalPackages(), imp.Path):
		return ""
	default:
		return "is left external, so it is not in the bundle"
	}
}

// importSpec is the specifier an import edge was required by.
func importSpec(imp metafileImport) string {
	if spec, ok := strings.CutPrefix(imp.Path, trimStubNamespace+":"); ok {
		return spec
	}

	return imp.Path
}

// runtimeName shortens a metafile input path to next/dist/compiled/...
func runtimeName(input string) string {
	slash := filepath.ToSlash(input)
	if idx := strings.Index(slash, "next/dist/compiled/"); idx >= 0 {
		return slash[idx:]
	}

	return slash
}
