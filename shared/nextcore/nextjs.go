package nextcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

const (
	// projectPackageJSONFileName is the npm manifest every Node project has.
	projectPackageJSONFileName = "package.json"
	// nextPackageName is the npm package name of Next.js.
	nextPackageName = "next"
)

// Sentinel errors for Next.js project detection. Messages are kept identical
// to the previous inline errors; detail is appended with %w wrapping.
var (
	errNextPackageJSONNotFound = errors.New("package.json not found")
	errNextDependencyNotFound  = errors.New("next.js dependency not found in package.json")
	errNotNextJSProject        = errors.New("is not a Next.js project")
	errNotLikelyNextJSProject  = errors.New("directory doesn't appear to be a Next.js project")
	errProjectDirNotExist      = errors.New("does not exist")
	errProjectPathNotDir       = errors.New("is not a directory")
	// errNoPackageJSON is internal: readPackageJSON returns it when the
	// project has no package.json, which IsNextJSProject reports as a reason.
	errNoPackageJSON = errors.New("no package.json found")
)

type PackageJSON struct {
	Name            string            `json:"name"`
	Version         string            `json:"version"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
	Scripts         map[string]string `json:"scripts"`
	Private         bool              `json:"private"`
}

// GetNextJsVersion returns the `next` version range from dependencies, or
// devDependencies when it is not a runtime dependency.
func GetNextJsVersion(packageJSONPath string) (string, error) {
	// #nosec G304 -- the caller passes the project's own package.json path.
	data, err := os.ReadFile(packageJSONPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w at %s", errNextPackageJSONNotFound, packageJSONPath)
		}

		return "", fmt.Errorf("error reading package.json: %w", err)
	}

	var pkg PackageJSON

	err = json.Unmarshal(data, &pkg)
	if err != nil {
		return "", fmt.Errorf("error parsing package.json: %w", err)
	}

	if version, exists := pkg.Dependencies[nextPackageName]; exists {
		return version, nil
	}

	if version, exists := pkg.DevDependencies[nextPackageName]; exists {
		return version, nil
	}

	return "", errNextDependencyNotFound
}

// ValidateNextJSProject is a cobra PreRunE that checks args[0] (default ".")
// is a Next.js project directory.
func ValidateNextJSProject(_ *cobra.Command, args []string) error {
	targetDir := "."
	if len(args) > 0 {
		targetDir = args[0]
	}

	absPath, err := filepath.Abs(targetDir)
	if err != nil {
		return fmt.Errorf("failed to get absolute path for directory '%s': %w", targetDir, err)
	}

	err = validateDirectory(absPath)
	if err != nil {
		return fmt.Errorf("failed to validate directory '%s': %w", absPath, err)
	}

	isNextJS, reason, err := IsNextJSProject(absPath)
	if err != nil {
		return fmt.Errorf("failed to validate Next.js project: %w", err)
	}

	if !isNextJS {
		if reason != "" {
			return fmt.Errorf("directory '%s' %w: %s", absPath, errNotNextJSProject, reason)
		}

		return errNotLikelyNextJSProject
	}

	return nil
}

func validateDirectory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("directory '%s' %w", path, errProjectDirNotExist)
		}

		return fmt.Errorf("failed to access directory: %w", err)
	}

	if !info.IsDir() {
		return fmt.Errorf("'%s' %w", path, errProjectPathNotDir)
	}

	return nil
}

// IsNextJSProject reports whether dir looks like a Next.js project and, when
// it does not, a human-readable reason.
func IsNextJSProject(dir string) (isNextJS bool, reason string, err error) {
	pkg, err := readPackageJSON(dir)
	if errors.Is(err, errNoPackageJSON) {
		return false, errNoPackageJSON.Error(), nil
	}

	if err != nil {
		return false, "", err
	}

	if hasNextDependency(pkg.Dependencies) || hasNextDependency(pkg.DevDependencies) {
		return true, "", nil
	}

	if hasNextScript(pkg.Scripts) {
		return true, "", nil
	}

	if hasNextJSStructure(dir) {
		return true, "", nil
	}

	return false, "no Next.js dependencies, scripts, or project structure found", nil
}

// readPackageJSON decodes dir/package.json. It returns errNoPackageJSON when
// the file does not exist.
func readPackageJSON(dir string) (*PackageJSON, error) {
	path := filepath.Join(dir, projectPackageJSONFileName)

	// #nosec G304 -- path is dir/package.json for the project being inspected.
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errNoPackageJSON
		}

		return nil, fmt.Errorf("error reading package.json: %w", err)
	}

	var pkg PackageJSON

	err = json.Unmarshal(data, &pkg)
	if err != nil {
		return nil, fmt.Errorf("error parsing package.json: %w", err)
	}

	return &pkg, nil
}

func hasNextDependency(deps map[string]string) bool {
	_, exists := deps[nextPackageName]

	return exists
}

func hasNextScript(scripts map[string]string) bool {
	for _, script := range scripts {
		if strings.Contains(strings.ToLower(script), nextPackageName) {
			return true
		}
	}

	return false
}

// hasNextJSStructure reports whether dir contains a Next.js marker file, or a
// top-level entry that is a directory named (case-insensitively) like a
// Next.js source dir.
func hasNextJSStructure(dir string) bool {
	markerFiles := []string{
		nextConfigJSFileName,
		nextConfigMJSFileName,
		nextConfigTSFileName,
		"next-env.d.ts",
	}

	for _, file := range markerFiles {
		if pathExists(filepath.Join(dir, file)) {
			return true
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}

	// Only top-level entry names are compared, so the nested "src/pages" and
	// "src/app" candidates have never matched; they are kept so this refactor
	// does not change which projects are detected.
	markerDirs := []string{"pages", "src/pages", nextAppRouterDirName, "src/app", PublicDir}

	return slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
		return entry.IsDir() && slices.ContainsFunc(markerDirs, func(name string) bool {
			return strings.EqualFold(entry.Name(), name)
		})
	})
}
