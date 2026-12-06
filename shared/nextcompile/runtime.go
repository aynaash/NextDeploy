package nextcompile

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// embeddedRuntime is the hand-written JS runtime that ships inside every
// compiled bundle. The source tree is the authoritative copy; esbuild is
// invoked later by the adapter to bundle entry + runtime + compiled Next
// modules into one worker.mjs.
//
// Why embed instead of copy at install time: `go install
// github.com/aynaash/nextdeploy/v2/cli` produces a self-contained binary
// with no on-disk sibling files. Embedding is the only way to keep that
// property. Embedded size is a few KB — trivial vs. the rest of the binary.
//
//go:embed all:runtime_src
var embeddedRuntime embed.FS

// embeddedRuntimeRoot is the embed.FS directory holding the runtime sources.
const embeddedRuntimeRoot = "runtime_src"

// ExtractRuntime copies the embedded JS runtime into
// <outDir>/_nextdeploy/runtime/. The target directory is created if it
// doesn't exist; existing files are overwritten (every build regenerates).
//
// Returns the list of extracted paths in deterministic order so callers
// can include them in a build summary and hash for reproducibility.
func ExtractRuntime(outDir string) ([]string, error) {
	runtimeDir := filepath.Join(outDir, "_nextdeploy", "runtime")

	err := os.MkdirAll(runtimeDir, compiledArtifactDirPerm)
	if err != nil {
		return nil, fmt.Errorf("mkdir runtime: %w", err)
	}

	var written []string

	err = fs.WalkDir(embeddedRuntime, embeddedRuntimeRoot, func(embedPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() || isDevOnlyRuntimeFile(embedPath) {
			// Co-located *.test.mjs / *.dev.mjs are dev-only; never ship them
			// in a Worker.
			return nil
		}

		target, extractErr := extractRuntimeFile(runtimeDir, embedPath)
		if extractErr != nil {
			return extractErr
		}

		written = append(written, target)

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("extract embedded runtime: %w", err)
	}

	return written, nil
}

// extractRuntimeFile writes the embedded file at embedPath to the matching
// location under runtimeDir and returns the target path. The embed prefix is
// stripped so "runtime_src/dispatcher.mjs" lands as
// "<runtimeDir>/dispatcher.mjs".
func extractRuntimeFile(runtimeDir, embedPath string) (string, error) {
	rel, err := filepath.Rel(embeddedRuntimeRoot, embedPath)
	if err != nil {
		return "", fmt.Errorf("relativize %s: %w", embedPath, err)
	}

	target := filepath.Join(runtimeDir, rel)

	err = os.MkdirAll(filepath.Dir(target), compiledArtifactDirPerm)
	if err != nil {
		return "", fmt.Errorf("mkdir %s: %w", filepath.Dir(target), err)
	}

	data, err := embeddedRuntime.ReadFile(embedPath)
	if err != nil {
		return "", fmt.Errorf("read embedded %s: %w", embedPath, err)
	}

	err = os.WriteFile(target, data, compiledArtifactFilePerm)
	if err != nil {
		return "", fmt.Errorf("write %s: %w", target, err)
	}

	return target, nil
}

// RuntimeSourceFiles returns the list of .mjs files bundled in the
// embedded runtime, sorted. Used for test assertions and the content-hash
// calculation without requiring extraction.
func RuntimeSourceFiles() ([]string, error) {
	var out []string

	collect := func(embedPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if !entry.IsDir() && filepath.Ext(embedPath) == compiledMJSExtension && !isDevOnlyRuntimeFile(embedPath) {
			out = append(out, embedPath)
		}

		return nil
	}

	err := fs.WalkDir(embeddedRuntime, embeddedRuntimeRoot, collect)
	if err != nil {
		return out, fmt.Errorf("list embedded runtime: %w", err)
	}

	return out, nil
}

// isDevOnlyRuntimeFile reports whether p is a co-located dev-only file: a unit
// test (*.test.mjs, e.g. guard.test.mjs) or an unwired example/alternative
// module (*.dev.mjs, e.g. route_trie.dev.mjs). These are embedded by
// `//go:embed all:` but must never be extracted into a deployed Worker or
// counted in the runtime content hash.
func isDevOnlyRuntimeFile(embedPath string) bool {
	return strings.HasSuffix(embedPath, ".test.mjs") || strings.HasSuffix(embedPath, ".dev.mjs")
}
