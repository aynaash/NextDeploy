package nextcore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeStandaloneTestFile writes content to path, creating parent directories.
func writeStandaloneTestFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// writeRequiredServerFiles records the layout Next would for projectDir.
func writeRequiredServerFiles(t *testing.T, projectDir, appDir, relativeAppDir, tracingRoot string) {
	t.Helper()

	files := map[string]any{
		"version":        1,
		"appDir":         appDir,
		"relativeAppDir": relativeAppDir,
		"config":         map[string]any{"outputFileTracingRoot": tracingRoot},
	}

	data, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}

	writeStandaloneTestFile(t, filepath.Join(projectDir, ".next", requiredServerFilesName), string(data))
}

// realDir returns dir with symlinks resolved (macOS temp dirs are symlinked).
func realDir(t *testing.T, dir string) string {
	t.Helper()

	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	return resolved
}

func TestResolveStandaloneAppFlat(t *testing.T) {
	t.Parallel()

	project := realDir(t, t.TempDir())
	writeRequiredServerFiles(t, project, project, "", project)
	writeStandaloneTestFile(t, filepath.Join(project, ".next", "standalone", "server.js"), "")

	app, err := ResolveStandaloneApp(project, ".next")
	if err != nil {
		t.Fatal(err)
	}

	if app.Nested() || app.Dir != filepath.Join(project, ".next", "standalone") {
		t.Fatalf("app = %+v, want flat at the standalone root", app)
	}
}

func TestResolveStandaloneAppWithoutRequiredServerFilesIsFlat(t *testing.T) {
	t.Parallel()

	// Next before 13.4 does not write the file; the app is at the root.
	project := t.TempDir()

	app, err := ResolveStandaloneApp(project, "")
	if err != nil {
		t.Fatal(err)
	}

	if app.Nested() {
		t.Fatalf("app = %+v, want flat", app)
	}
}

func TestResolveStandaloneAppNested(t *testing.T) {
	t.Parallel()

	// <repo>/package-lock.json makes Next trace from <repo>, one level above
	// the folder holding nextdeploy.yml.
	repo := realDir(t, t.TempDir())
	project := filepath.Join(repo, "frontend")
	writeRequiredServerFiles(t, project, project, "frontend", repo)
	writeStandaloneTestFile(t, filepath.Join(project, ".next", "standalone", "frontend", "server.js"), "")

	app, err := ResolveStandaloneApp(project, ".next")
	if err != nil {
		t.Fatal(err)
	}

	wantDir := filepath.Join(project, ".next", "standalone", "frontend")
	if !app.Nested() || app.Subdir != "frontend" || app.Dir != wantDir {
		t.Fatalf("app = %+v, want nested at %s", app, wantDir)
	}

	if !strings.Contains(app.Describe(), repo) || !strings.Contains(app.Describe(), "outputFileTracingRoot") {
		t.Fatalf("Describe() = %q, want the workspace root and the fix", app.Describe())
	}
}

func TestResolveStandaloneAppInExtractedCopy(t *testing.T) {
	t.Parallel()

	// The tarball path: the tree is extracted elsewhere, the offset still
	// comes from the project's own build.
	repo := realDir(t, t.TempDir())
	project := filepath.Join(repo, "apps", "web")
	writeRequiredServerFiles(t, project, project, "apps/web", repo)

	extracted := t.TempDir()
	writeStandaloneTestFile(t, filepath.Join(extracted, "apps", "web", "server.js"), "")

	app, err := ResolveStandaloneAppIn(extracted, project, ".next")
	if err != nil {
		t.Fatal(err)
	}

	if app.Dir != filepath.Join(extracted, "apps", "web") {
		t.Fatalf("Dir = %s, want the nested dir in the extracted copy", app.Dir)
	}
}

func TestResolveStandaloneAppBuiltElsewhereIsAnError(t *testing.T) {
	t.Parallel()

	// nextdeploy.yml is in one folder, the build came from another.
	other := realDir(t, t.TempDir())
	project := realDir(t, t.TempDir())
	writeRequiredServerFiles(t, project, other, "", other)

	_, err := ResolveStandaloneApp(project, ".next")
	if !errors.Is(err, ErrStandaloneAppElsewhere) {
		t.Fatalf("err = %v, want ErrStandaloneAppElsewhere", err)
	}
}

func TestResolveStandaloneAppRelocatedBuildPasses(t *testing.T) {
	t.Parallel()

	// A build artifact made on another machine records a path that does not
	// exist here; it cannot be compared, so it is accepted.
	project := realDir(t, t.TempDir())
	writeRequiredServerFiles(t, project, "/ci/runner/work/app/frontend", "frontend", "/ci/runner/work/app")
	writeStandaloneTestFile(t, filepath.Join(project, ".next", "standalone", "frontend", "server.js"), "")

	app, err := ResolveStandaloneApp(project, ".next")
	if err != nil {
		t.Fatal(err)
	}

	if app.Subdir != "frontend" {
		t.Fatalf("Subdir = %q, want frontend", app.Subdir)
	}
}

func TestResolveStandaloneAppRelativeProjectDir(t *testing.T) {
	// buildflow passes "." as the project root.
	project := realDir(t, t.TempDir())
	writeRequiredServerFiles(t, project, project, "", project)
	t.Chdir(project)

	_, err := ResolveStandaloneApp(".", ".next")
	if err != nil {
		t.Fatalf("relative project dir: %v", err)
	}
}

func TestResolveStandaloneAppRejectsEscapingRelativeAppDir(t *testing.T) {
	t.Parallel()

	for _, rel := range []string{"..", "../outside", "/etc"} {
		project := realDir(t, t.TempDir())
		writeRequiredServerFiles(t, project, project, rel, project)

		_, err := ResolveStandaloneApp(project, ".next")
		if !errors.Is(err, ErrStandaloneAppDirInvalid) {
			t.Fatalf("relativeAppDir %q: err = %v, want ErrStandaloneAppDirInvalid", rel, err)
		}
	}
}

func TestResolveStandaloneAppNestedWithoutServerJSIsAnError(t *testing.T) {
	t.Parallel()

	repo := realDir(t, t.TempDir())
	project := filepath.Join(repo, "frontend")
	writeRequiredServerFiles(t, project, project, "frontend", repo)

	_, err := ResolveStandaloneApp(project, ".next")
	if !errors.Is(err, ErrStandaloneServerMissing) {
		t.Fatalf("err = %v, want ErrStandaloneServerMissing", err)
	}
}

func TestResolveStandaloneAppMalformedFileIsAnError(t *testing.T) {
	t.Parallel()

	project := t.TempDir()
	writeStandaloneTestFile(t, filepath.Join(project, ".next", requiredServerFilesName), "{not json")

	_, err := ResolveStandaloneApp(project, ".next")
	if err == nil {
		t.Fatal("want a parse error")
	}
}
