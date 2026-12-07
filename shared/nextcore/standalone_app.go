package nextcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Where an app sits inside `output: "standalone"`.
//
// NextDeploy's project root is the directory that holds nextdeploy.yml: the
// CLI runs there, reads next.config there and finds the build in
// <root>/<distDir>. Next.js has its own root, the workspace root it traces
// files from: the nearest directory above the app with a lockfile, or
// outputFileTracingRoot. When the two differ (a monorepo, or a lockfile in a
// parent folder) Next mirrors the app's path inside the standalone tree:
//
//	<root>/.next/standalone/server.js            the two roots agree
//	<root>/.next/standalone/frontend/server.js   workspace root is one level up
//
// Next records that offset as relativeAppDir in
// <distDir>/required-server-files.json, so NextDeploy reads it rather than
// guessing from the tree.

const (
	requiredServerFilesName = "required-server-files.json"
	standaloneServerJSName  = "server.js"
)

var (
	// ErrStandaloneAppElsewhere means Next built the app from a different
	// directory than the one holding nextdeploy.yml.
	ErrStandaloneAppElsewhere = errors.New("the Next.js build belongs to a different directory than nextdeploy.yml")
	// ErrStandaloneAppDirInvalid means relativeAppDir points outside the
	// standalone tree.
	ErrStandaloneAppDirInvalid = errors.New("required-server-files.json has an invalid relativeAppDir")
	// ErrStandaloneServerMissing means the app directory in the standalone
	// tree has no server.js.
	ErrStandaloneServerMissing = errors.New("standalone output has no server.js where Next.js placed the app")
)

// StandaloneApp locates the app inside a standalone tree.
type StandaloneApp struct {
	// Root is the standalone tree: <distDir>/standalone, or an extracted copy.
	Root string
	// Subdir is the app's path below Root, in OS form; "" when they agree.
	Subdir string
	// Dir is Root joined with Subdir: it holds server.js, package.json,
	// <distDir>/ and node_modules/next.
	Dir string
	// WorkspaceRoot is the directory Next traced from, when it was recorded.
	WorkspaceRoot string
}

// Nested reports whether Next placed the app below the standalone root.
func (a StandaloneApp) Nested() bool {
	return a.Subdir != ""
}

// Describe explains a nested layout in one sentence for logs.
func (a StandaloneApp) Describe() string {
	if !a.Nested() {
		return "Next.js placed the app at the standalone root"
	}

	root := a.WorkspaceRoot
	if root == "" {
		root = "a parent directory"
	}

	return fmt.Sprintf("Next.js traced from %s (the nearest lockfile above nextdeploy.yml, "+
		"or outputFileTracingRoot), so the app is at standalone/%s; set outputFileTracingRoot "+
		"in next.config to this folder to keep it flat", root, filepath.ToSlash(a.Subdir))
}

// requiredServerFiles is the part of required-server-files.json read here.
type requiredServerFiles struct {
	AppDir         string                    `json:"appDir"`
	RelativeAppDir string                    `json:"relativeAppDir"`
	Config         requiredServerFilesConfig `json:"config"`
}

// requiredServerFilesConfig is the part of its resolved next.config read here.
type requiredServerFilesConfig struct {
	OutputFileTracingRoot string `json:"outputFileTracingRoot"`
}

// ResolveStandaloneApp locates the app in projectDir's own standalone tree,
// <projectDir>/<distDir>/standalone. projectDir is the directory that holds
// nextdeploy.yml.
func ResolveStandaloneApp(projectDir, distDir string) (StandaloneApp, error) {
	root := filepath.Join(projectDir, distOrDefault(distDir), nextStandaloneDirName)

	return ResolveStandaloneAppIn(root, projectDir, distDir)
}

// ResolveStandaloneAppIn locates the app in standaloneRoot, which may be an
// extracted copy of projectDir's standalone tree. The offset comes from
// projectDir's build, never from the copy.
func ResolveStandaloneAppIn(standaloneRoot, projectDir, distDir string) (StandaloneApp, error) {
	files, err := readRequiredServerFiles(projectDir, distDir)
	if err != nil {
		return StandaloneApp{}, err
	}

	err = checkBuiltHere(files, projectDir)
	if err != nil {
		return StandaloneApp{}, err
	}

	subdir, err := cleanRelativeAppDir(files.RelativeAppDir)
	if err != nil {
		return StandaloneApp{}, err
	}

	app := StandaloneApp{
		Root:          standaloneRoot,
		Subdir:        subdir,
		Dir:           filepath.Join(standaloneRoot, subdir),
		WorkspaceRoot: files.Config.OutputFileTracingRoot,
	}

	err = checkServerJS(app)
	if err != nil {
		return StandaloneApp{}, err
	}

	return app, nil
}

// readRequiredServerFiles reads <projectDir>/<distDir>/required-server-files.json.
// A build without it (Next before 13.4, or no build yet) reads as empty: the
// app then sits at the standalone root.
func readRequiredServerFiles(projectDir, distDir string) (requiredServerFiles, error) {
	var files requiredServerFiles

	path := filepath.Join(projectDir, distOrDefault(distDir), requiredServerFilesName)

	data, err := os.ReadFile(path) // #nosec G304 -- fixed build output path under the project.
	if errors.Is(err, fs.ErrNotExist) {
		return files, nil
	}

	if err != nil {
		return files, fmt.Errorf("read %s: %w", path, err)
	}

	err = json.Unmarshal(data, &files)
	if err != nil {
		return files, fmt.Errorf("parse %s: %w", path, err)
	}

	return files, nil
}

// checkBuiltHere enforces that the build came from projectDir. A recorded
// appDir that no longer exists (a build artifact moved from another machine)
// cannot be compared and passes.
func checkBuiltHere(files requiredServerFiles, projectDir string) error {
	if files.AppDir == "" {
		return nil
	}

	recorded, err := filepath.EvalSymlinks(files.AppDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("resolve recorded app dir %s: %w", files.AppDir, err)
	}

	absProject, err := filepath.Abs(projectDir)
	if err != nil {
		return fmt.Errorf("resolve project dir %s: %w", projectDir, err)
	}

	here, err := filepath.EvalSymlinks(absProject)
	if err != nil {
		return fmt.Errorf("resolve project dir %s: %w", projectDir, err)
	}

	if recorded != here {
		return fmt.Errorf("%w: Next.js built %s, nextdeploy.yml is in %s; "+
			"run nextdeploy from the folder that holds both nextdeploy.yml and next.config",
			ErrStandaloneAppElsewhere, recorded, here)
	}

	return nil
}

// cleanRelativeAppDir turns relativeAppDir into an OS path below the
// standalone root, rejecting absolute paths and any that climb out of it.
func cleanRelativeAppDir(rel string) (string, error) {
	if rel == "" {
		return "", nil
	}

	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." {
		return "", nil
	}

	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrStandaloneAppDirInvalid, rel)
	}

	return clean, nil
}

// checkServerJS confirms server.js is where the layout says. A flat tree that
// lacks it is left to the caller, whose own error names the missing build.
func checkServerJS(app StandaloneApp) error {
	if !app.Nested() {
		return nil
	}

	_, err := os.Stat(filepath.Join(app.Dir, standaloneServerJSName))
	if err != nil {
		return fmt.Errorf("%w: expected %s (%s); rebuild with `next build`",
			ErrStandaloneServerMissing, filepath.Join(app.Dir, standaloneServerJSName), app.Describe())
	}

	return nil
}

// distOrDefault returns distDir, or ".next" when it is empty.
func distOrDefault(distDir string) string {
	if distDir == "" {
		return ".next"
	}

	return distDir
}
