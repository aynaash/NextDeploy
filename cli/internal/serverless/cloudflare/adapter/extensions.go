package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

var (
	// errExtensionNotFound reports a serverless.cloudflare.extensions entry
	// that does not exist under any search root.
	errExtensionNotFound = errors.New("not found")

	// errClassNotExported reports a self-hosted Durable Object / Workflow
	// class that worker.mjs does not export.
	errClassNotExported = errors.New("is not exported by worker.mjs")
)

// nativeNodeHTTPCompatDate is the first compatibility_date with workerd's
// native node:http/https.
const nativeNodeHTTPCompatDate = "2025-08-15"

// resolveExtensionPaths resolves serverless.cloudflare.extensions paths to
// absolute paths on disk. Because DeployCompute may extract the standalone
// tarball into a temp directory, relative extension paths are resolved against
// the project root (if standaloneDir is `<project>/<distDir>/standalone`) or
// the current working directory.
func resolveExtensionPaths(standaloneDir string, cfCfg *config.CloudflareConfig) ([]string, error) {
	if cfCfg == nil || len(cfCfg.Extensions) == 0 {
		return nil, nil
	}

	roots := extensionSearchRoots(standaloneDir)

	resolved := make([]string, 0, len(cfCfg.Extensions))
	for _, raw := range cfCfg.Extensions {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}

		path, err := resolveExtensionPath(raw, roots)
		if err != nil {
			return nil, err
		}

		resolved = append(resolved, path)
	}

	return resolved, nil
}

// extensionSearchRoots lists, in order, the directories relative extension
// paths are resolved against: the project root (for a
// `<project>/<distDir>/standalone` layout), the working directory, and the
// standalone dir itself.
func extensionSearchRoots(standaloneDir string) []string {
	var roots []string

	if filepath.Base(standaloneDir) == standaloneDirName {
		projectRoot := filepath.Dir(filepath.Dir(standaloneDir))
		if isFile(filepath.Join(projectRoot, "package.json")) {
			roots = append(roots, projectRoot)
		}
	}

	cwd, err := os.Getwd()
	if err == nil && cwd != "" {
		roots = append(roots, cwd)
	}

	return append(roots, standaloneDir)
}

// resolveExtensionPath resolves one trimmed, non-empty extension entry.
func resolveExtensionPath(raw string, roots []string) (string, error) {
	if filepath.IsAbs(raw) {
		_, err := os.Stat(raw)
		if err != nil {
			return "", fmt.Errorf("extension %q not found: %w", raw, err)
		}

		return filepath.Clean(raw), nil
	}

	for _, root := range roots {
		cand := filepath.Join(root, raw)
		if !isFile(cand) {
			continue
		}

		return absOrSelf(cand), nil
	}

	return "", fmt.Errorf("extension %q %w (searched %s)", raw, errExtensionNotFound, strings.Join(roots, ", "))
}

// absOrSelf returns the absolute form of path, or path itself when the
// working directory cannot be determined.
func absOrSelf(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}

	return abs
}

// workerClass is a Durable Object or Workflow class worker.mjs must export.
type workerClass struct {
	kind      string
	className string
}

// requiredWorkerClasses lists self-hosted Durable Object and Workflow classes
// (those without a script / script_name pointing at another Worker).
func requiredWorkerClasses(bindings *config.CFBindings) []workerClass {
	var required []workerClass

	for i := range bindings.DurableObjects {
		binding := &bindings.DurableObjects[i]
		if strings.TrimSpace(binding.Script) == "" && strings.TrimSpace(binding.ClassName) != "" {
			required = append(required, workerClass{kind: "Durable Object", className: binding.ClassName})
		}
	}

	for i := range bindings.Workflows {
		binding := &bindings.Workflows[i]
		if strings.TrimSpace(binding.ScriptName) == "" && strings.TrimSpace(binding.ClassName) != "" {
			required = append(required, workerClass{kind: "Workflow", className: binding.ClassName})
		}
	}

	return required
}

// workerExports reads the export names of worker.mjs from esbuild's metafile.
func workerExports(metaPath string) ([]string, error) {
	raw, err := os.ReadFile(metaPath) // #nosec G304 — reading our own esbuild metafile
	if err != nil {
		return nil, fmt.Errorf("verify worker class exports: read esbuild metafile: %w", err)
	}

	var meta struct {
		Outputs map[string]struct {
			Exports []string `json:"exports"`
		} `json:"outputs"`
	}

	err = json.Unmarshal(raw, &meta)
	if err != nil {
		return nil, fmt.Errorf("verify worker class exports: parse esbuild metafile: %w", err)
	}

	for outPath, info := range meta.Outputs {
		if strings.HasSuffix(filepath.ToSlash(outPath), workerBundleName) {
			return info.Exports, nil
		}
	}

	return nil, nil
}

// verifyWorkerClassExports inspects esbuild's metafile outputs to verify that
// every self-hosted Durable Object class and Workflow class declared in
// nextdeploy.yml is actually exported by worker.mjs — failing fast locally
// instead of failing at Cloudflare upload time.
func verifyWorkerClassExports(metaPath string, cfCfg *config.CloudflareConfig) error {
	if cfCfg == nil || cfCfg.Bindings == nil {
		return nil
	}

	required := requiredWorkerClasses(cfCfg.Bindings)
	if len(required) == 0 {
		return nil
	}

	exports, err := workerExports(metaPath)
	if err != nil {
		return err
	}

	for _, req := range required {
		if !slices.Contains(exports, req.className) {
			return fmt.Errorf(
				"%s class %q %w — add its source file to serverless.cloudflare.extensions",
				req.kind, req.className, errClassNotExported,
			)
		}
	}

	return nil
}

// supportsNativeNodeHTTP returns true when the configured (or default)
// compatibility_date is >= 2025-08-15, when workerd ships native node:http/https.
func supportsNativeNodeHTTP(cfCfg *config.CloudflareConfig) bool {
	if cfCfg == nil || strings.TrimSpace(cfCfg.CompatibilityDate) == "" {
		// Default compatibility_date is 2026-05-01 (>= 2025-08-15).
		return true
	}

	return strings.TrimSpace(cfCfg.CompatibilityDate) >= nativeNodeHTTPCompatDate
}
