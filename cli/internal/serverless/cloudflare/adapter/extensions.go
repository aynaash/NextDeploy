package adapter

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aynaash/nextdeploy/shared/config"
)

// resolveExtensionPaths resolves serverless.cloudflare.extensions paths to
// absolute paths on disk. Because DeployCompute may extract the standalone
// tarball into a temp directory, relative extension paths are resolved against
// the project root (if standaloneDir is `<project>/<distDir>/standalone`) or
// the current working directory.
func resolveExtensionPaths(standaloneDir string, cfCfg *config.CloudflareConfig) ([]string, error) {
	if cfCfg == nil || len(cfCfg.Extensions) == 0 {
		return nil, nil
	}

	var roots []string

	if filepath.Base(standaloneDir) == "standalone" {
		projectRoot := filepath.Dir(filepath.Dir(standaloneDir))
		if info, err := os.Stat(filepath.Join(projectRoot, "package.json")); err == nil && !info.IsDir() {
			roots = append(roots, projectRoot)
		}
	}

	if cwd, err := os.Getwd(); err == nil && cwd != "" {
		roots = append(roots, cwd)
	}

	roots = append(roots, standaloneDir)

	resolved := make([]string, 0, len(cfCfg.Extensions))
	for _, raw := range cfCfg.Extensions {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}

		if filepath.IsAbs(raw) {
			if _, err := os.Stat(raw); err != nil {
				return nil, fmt.Errorf("extension %q not found: %w", raw, err)
			}

			resolved = append(resolved, filepath.Clean(raw))

			continue
		}

		found := ""

		for _, root := range roots {
			cand := filepath.Join(root, raw)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				if abs, err := filepath.Abs(cand); err == nil {
					found = abs
				} else {
					found = cand
				}

				break
			}
		}

		if found == "" {
			return nil, fmt.Errorf("extension %q not found (searched %s)", raw, strings.Join(roots, ", "))
		}

		resolved = append(resolved, found)
	}

	return resolved, nil
}

// verifyWorkerClassExports inspects esbuild's metafile outputs to verify that
// every self-hosted Durable Object class and Workflow class declared in
// nextdeploy.yml is actually exported by worker.mjs — failing fast locally
// instead of failing at Cloudflare upload time.
func verifyWorkerClassExports(metaPath string, cfCfg *config.CloudflareConfig) error {
	if cfCfg == nil || cfCfg.Bindings == nil {
		return nil
	}

	var required []struct {
		kind      string
		className string
	}

	for _, d := range cfCfg.Bindings.DurableObjects {
		if strings.TrimSpace(d.Script) == "" && strings.TrimSpace(d.ClassName) != "" {
			required = append(required, struct {
				kind      string
				className string
			}{"Durable Object", d.ClassName})
		}
	}

	for _, wf := range cfCfg.Bindings.Workflows {
		if strings.TrimSpace(wf.ScriptName) == "" && strings.TrimSpace(wf.ClassName) != "" {
			required = append(required, struct {
				kind      string
				className string
			}{"Workflow", wf.ClassName})
		}
	}

	if len(required) == 0 {
		return nil
	}

	raw, err := os.ReadFile(metaPath) // #nosec G304 — reading our own esbuild metafile
	if err != nil {
		return fmt.Errorf("verify worker class exports: read esbuild metafile: %w", err)
	}

	var meta struct {
		Outputs map[string]struct {
			Exports []string `json:"exports"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return fmt.Errorf("verify worker class exports: parse esbuild metafile: %w", err)
	}

	var exports []string

	for outPath, info := range meta.Outputs {
		if strings.HasSuffix(filepath.ToSlash(outPath), "worker.mjs") {
			exports = info.Exports

			break
		}
	}

	for _, req := range required {
		if !slices.Contains(exports, req.className) {
			return fmt.Errorf(
				"%s class %q is not exported by worker.mjs — add its source file to serverless.cloudflare.extensions",
				req.kind, req.className,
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

	return strings.TrimSpace(cfCfg.CompatibilityDate) >= "2025-08-15"
}
