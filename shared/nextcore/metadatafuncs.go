package nextcore

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"

	"github.com/aynaash/nextdeploy/v2/shared/nextbuild"
)

const (
	// nextdeployWorkDirName is the per-project working directory, relative to
	// the process working directory, that metadata collection ensures exists.
	nextdeployWorkDirName = ".nextdeploy"
	// nextdeployWorkDirPerm is the permission for nextdeployWorkDirName.
	nextdeployWorkDirPerm os.FileMode = 0o750

	nextBuildIDFileName    = "BUILD_ID"
	nextDiagnosticsDirName = "diagnostics"
	nextStandaloneDirName  = "standalone"
	nextAppRouterDirName   = "app"
	nextConfigJSFileName   = "next.config.js"
	nextConfigMJSFileName  = "next.config.mjs"
	nextConfigTSFileName   = "next.config.ts"
	nextConfigMTSFileName  = "next.config.mts"
)

// nextConfigFileNames are the config files Next loads, in its lookup order
// (CONFIG_FILES in next.js packages/next/src/shared/lib/constants.ts).
// next.config.mts is loaded when Node strips types natively
// (process.features.typescript), which every Node release nextdeploy
// supports does.
func nextConfigFileNames() []string {
	return []string{nextConfigJSFileName, nextConfigMJSFileName, nextConfigTSFileName, nextConfigMTSFileName}
}

// CollectBuildMetadata runs the Next.js build and reads the manifests it
// produces from distDir (next.config distDir; "" means .next). It
// intentionally does NOT compute OutputMode — the canonical source is
// NextConfig.Output, and the caller threads that into the payload.
func CollectBuildMetadata(buildCmd, distDir string) (*NextBuildMetadata, error) {
	projectDir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("get working directory: %w", err)
	}

	NextCoreLogger.Debug("Building Next.js app to generate build metadata")

	err = ensureNextdeployWorkDir()
	if err != nil {
		return nil, err
	}

	err = runNextBuildCommand(context.Background(), projectDir, buildCmd)
	if err != nil {
		return nil, err
	}

	return ReadBuildMetadata(projectDir, distDir)
}

// ensureNextdeployWorkDir creates .nextdeploy in the working directory.
func ensureNextdeployWorkDir() error {
	err := os.MkdirAll(nextdeployWorkDirName, nextdeployWorkDirPerm)
	if err != nil {
		return fmt.Errorf("failed to create .nextdeploy directory: %w", err)
	}

	return nil
}

// runNextBuildCommand runs buildCmd through `sh -c` in projectDir, teeing its
// output to stdout. On failure it returns a *nextbuild.BuildError carrying
// diagnostics parsed from the tail of the output.
func runNextBuildCommand(ctx context.Context, projectDir, buildCmd string) error {
	// #nosec G204 -- buildCmd comes from the project's own package-manager
	// build script (buildCommand), not from remote input.
	cmd := exec.CommandContext(ctx, "sh", "-c", buildCmd)
	cmd.Dir = projectDir
	captured := nextbuild.NewTailBuffer(nextbuild.CaptureLimit)
	cmd.Stdout = io.MultiWriter(os.Stdout, captured)
	cmd.Stderr = io.MultiWriter(os.Stdout, captured)

	err := cmd.Run()
	if err != nil {
		//nolint:wrapcheck // BuildError is the user-facing error; its text is surfaced verbatim in `ship --json`.
		return nextbuild.NewBuildError(err, captured.String(), projectDir)
	}

	return nil
}

// ReadBuildMetadata reads Next.js build manifests from an existing distDir
// without re-running `next build`. Used on incremental skips and right after
// buildflow's ensureNextBuild has already produced a fresh build.
func ReadBuildMetadata(projectDir, distDir string) (*NextBuildMetadata, error) {
	if distDir == "" {
		distDir = nextBuildDistDirDefault
	}

	err := ensureNextdeployWorkDir()
	if err != nil {
		return nil, err
	}

	nextDir := filepath.Join(projectDir, distDir)

	// #nosec G304 -- nextDir is the project's own build output directory.
	buildID, err := os.ReadFile(filepath.Join(nextDir, nextBuildIDFileName))
	if err != nil {
		return nil, fmt.Errorf("failed to read BUILD_ID: %w", err)
	}

	appPathRoutesManifest := readOptionalManifest(nextDir, "app-path-routes-manifest.json")

	return &NextBuildMetadata{
		BuildID:               string(buildID),
		BuildManifest:         readOptionalManifest(nextDir, "build-manifest.json"),
		AppBuildManifest:      readAppBuildManifest(nextDir),
		PrerenderManifest:     readOptionalManifest(nextDir, "prerender-manifest.json"),
		RoutesManifest:        readOptionalManifest(nextDir, "routes-manifest.json"),
		ImagesManifest:        readOptionalManifest(nextDir, "images-manifest.json"),
		AppPathRoutesManifest: appPathRoutesManifest,
		ReactLoadableManifest: readOptionalManifest(nextDir, "react-loadable-manifest.json"),
		Diagnostics:           listNextDiagnostics(nextDir),
		HasAppRouter:          appPathRoutesManifest != nil || hasAppRouterDir(projectDir),
	}, nil
}

// readManifestJSON decodes nextDir/filename into a generic JSON value.
func readManifestJSON(nextDir, filename string) (any, error) {
	path := filepath.Join(nextDir, filename)

	// #nosec G304 -- filename is a fixed Next.js manifest name under nextDir.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}

	var result any

	err = json.Unmarshal(data, &result)
	if err != nil {
		return nil, fmt.Errorf("decode manifest %s: %w", path, err)
	}

	return result, nil
}

// readOptionalManifest is readManifestJSON for manifests a build may not
// emit: a missing or malformed file yields nil.
func readOptionalManifest(nextDir, filename string) any {
	manifest, err := readManifestJSON(nextDir, filename)
	if err != nil {
		return nil
	}

	return manifest
}

// readAppBuildManifest reads app-build-manifest.json, falling back to the
// server/ copy newer Next.js versions emit.
func readAppBuildManifest(nextDir string) any {
	manifest, err := readManifestJSON(nextDir, "app-build-manifest.json")
	if err != nil {
		return readOptionalManifest(nextDir, filepath.Join("server", "app-build-manifest.json"))
	}

	return manifest
}

// listNextDiagnostics returns the file names in nextDir/diagnostics, or nil
// when that directory cannot be read.
func listNextDiagnostics(nextDir string) []string {
	files, err := os.ReadDir(filepath.Join(nextDir, nextDiagnosticsDirName))
	if err != nil {
		return nil
	}

	var diagnostics []string
	for _, file := range files {
		diagnostics = append(diagnostics, file.Name())
	}

	return diagnostics
}

// hasAppRouterDir reports whether the project has an app/ or src/app/ dir.
func hasAppRouterDir(projectDir string) bool {
	for _, rel := range []string{nextAppRouterDirName, filepath.Join("src", nextAppRouterDirName)} {
		if pathExists(filepath.Join(projectDir, rel)) {
			return true
		}
	}

	return false
}

// pathExists reports whether os.Stat succeeds for path.
func pathExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// detectOutputMode resolves the Next.js output mode using the parsed config
// first (the authoritative source) and falling back to filesystem / raw
// config-file scanning when the config couldn't be evaluated.
func detectOutputMode(projectDir string, nextConfig *NextConfig, distDir string) OutputMode {
	if nextConfig != nil {
		switch nextConfig.Output {
		case string(OutputModeExport):
			return OutputModeExport
		case string(OutputModeStandalone):
			return OutputModeStandalone
		default:
			// Unset or unknown: fall through to filesystem detection.
		}
	}

	if distDir == "" {
		distDir = nextBuildDistDirDefault
	}

	if pathExists(filepath.Join(projectDir, distDir, nextStandaloneDirName)) {
		return OutputModeStandalone
	}

	if rawNextConfigDeclaresExport(projectDir) {
		return OutputModeExport
	}

	return OutputModeDefault
}

// rawOutputExport matches an `output: 'export'` property in next.config
// source whatever the spacing around the colon, the quote style (', ", `)
// and whether the key itself is quoted.
var rawOutputExport = regexp.MustCompile(`(?:^|[^\w$])["'\x60]?output["'\x60]?\s*:\s*["'\x60]export["'\x60]`)

// rawNextConfigDeclaresExport scans the text of the next.config file Next
// would load (the first of nextConfigFileNames that exists) for an
// `output: 'export'` declaration (see rawOutputExport).
func rawNextConfigDeclaresExport(projectDir string) bool {
	for _, name := range nextConfigFileNames() {
		// #nosec G304 -- name is one of the fixed next.config file names.
		raw, err := os.ReadFile(filepath.Join(projectDir, name))
		if err != nil {
			continue
		}

		return rawOutputExport.Match(raw)
	}

	return false
}
