package initialcommand

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDetectAppName(t *testing.T) {
	tests := []struct {
		name        string
		packageJSON string
		cwd         string
		want        string
	}{
		{name: "package name wins", packageJSON: `{"name":"@acme/Shop_Web"}`, cwd: "/srv/ignored", want: "acme-shop-web"},
		{name: "invalid json falls back to cwd", packageJSON: `{not json`, cwd: "/srv/My Site", want: "my-site"},
		{name: "unnamed package falls back to cwd", packageJSON: `{}`, cwd: "/srv/blog", want: "blog"},
		{name: "no package uses cwd", packageJSON: "", cwd: "/srv/blog", want: "blog"},
		{name: "root dir uses default", packageJSON: "", cwd: "/", want: defaultAppName},
		{name: "empty cwd uses default", packageJSON: "", cwd: "", want: defaultAppName},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			if tcase.packageJSON != "" {
				writeTestFile(t, filepath.Join(dir, packageJSONFile), tcase.packageJSON)
			}

			if got := detectAppName(tcase.cwd); got != tcase.want {
				t.Errorf("detectAppName(%q) = %q, want %q", tcase.cwd, got, tcase.want)
			}
		})
	}
}

func TestPackageJSONName(t *testing.T) {
	dir := t.TempDir()

	if got := packageJSONName(filepath.Join(dir, "missing.json")); got != "" {
		t.Errorf("missing file: got %q", got)
	}

	path := filepath.Join(dir, packageJSONFile)
	writeTestFile(t, path, `{"name":"web"}`)

	if got := packageJSONName(path); got != "web" {
		t.Errorf("got %q, want web", got)
	}
}

func TestHasWranglerConfig(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  bool
	}{
		{name: "nothing", setup: func(*testing.T, string) {}, want: false},
		{name: "root jsonc", setup: func(t *testing.T, dir string) {
			t.Helper()
			writeTestFile(t, filepath.Join(dir, "wrangler.jsonc"), "{}")
		}, want: true},
		{name: "apps/web toml", setup: func(t *testing.T, dir string) {
			t.Helper()
			mkdirTest(t, filepath.Join(dir, "apps", "web"))
			writeTestFile(t, filepath.Join(dir, "apps", "web", "wrangler.toml"), "")
		}, want: true},
		{name: "frontend json", setup: func(t *testing.T, dir string) {
			t.Helper()
			mkdirTest(t, filepath.Join(dir, "frontend"))
			writeTestFile(t, filepath.Join(dir, "frontend", "wrangler.json"), "{}")
		}, want: true},
		{name: "directory named like config", setup: func(t *testing.T, dir string) {
			t.Helper()
			mkdirTest(t, filepath.Join(dir, "wrangler.toml"))
		}, want: false},
	}

	for _, tcase := range tests {
		t.Run(tcase.name, func(t *testing.T) {
			dir := t.TempDir()
			tcase.setup(t, dir)

			if got := hasWranglerConfig(dir); got != tcase.want {
				t.Errorf("hasWranglerConfig = %v, want %v", got, tcase.want)
			}
		})
	}
}

func TestReadNextVersion(t *testing.T) {
	dir := t.TempDir()

	if got := readNextVersion(filepath.Join(dir, packageJSONFile)); got != "" {
		t.Errorf("missing package.json: got %q", got)
	}

	path := filepath.Join(dir, packageJSONFile)
	writeTestFile(t, path, nextPackageJSON)

	if got := readNextVersion(path); got != "15.1.0" {
		t.Errorf("got %q, want 15.1.0", got)
	}
}

func TestDetectNextVersion(t *testing.T) {
	t.Run("root package", func(t *testing.T) {
		chdirWithNextApp(t)

		runner, _ := newTestRunner(newFakePrompter(nil, nil))
		if got := runner.detectNextVersion(); got != "15.1.0" {
			t.Errorf("got %q, want 15.1.0", got)
		}
	})

	t.Run("monorepo app", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		mkdirTest(t, filepath.Join(dir, "packages", "web"))
		writeTestFile(t, filepath.Join(dir, "packages", "web", packageJSONFile),
			`{"dependencies":{"next":"16.0.0"}}`)

		runner, logs := newTestRunner(newFakePrompter(nil, nil))
		if got := runner.detectNextVersion(); got != "16.0.0" {
			t.Errorf("got %q, want 16.0.0", got)
		}

		if !strings.Contains(logs.String(), "detected in packages/web") {
			t.Errorf("expected monorepo detection log:\n%s", logs)
		}
	})

	t.Run("none", func(t *testing.T) {
		t.Chdir(t.TempDir())

		runner, _ := newTestRunner(newFakePrompter(nil, nil))
		if got := runner.detectNextVersion(); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}

func TestLogPackageManager(t *testing.T) {
	dir := chdirWithNextApp(t)
	writeTestFile(t, filepath.Join(dir, "package-lock.json"), "{}")

	runner, logs := newTestRunner(newFakePrompter(nil, nil))
	runner.logPackageManager(dir)

	if !strings.Contains(logs.String(), "Package manager: npm") {
		t.Errorf("expected package manager log:\n%s", logs)
	}

	quiet, quietLogs := newTestRunner(newFakePrompter(nil, nil))
	quiet.logPackageManager(t.TempDir())

	if strings.Contains(quietLogs.String(), "Package manager") {
		t.Errorf("non-Node directory should not log a package manager:\n%s", quietLogs)
	}
}

func TestCurrentDir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	got, err := filepath.EvalSymlinks(currentDir())
	if err != nil {
		t.Fatal(err)
	}

	if got != want {
		t.Errorf("currentDir = %q, want %q", got, want)
	}
}

func TestIsRegularFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	writeTestFile(t, file, "")

	if !isRegularFile(file) {
		t.Error("regular file not detected")
	}

	if isRegularFile(dir) {
		t.Error("directory reported as a regular file")
	}

	if isRegularFile(filepath.Join(dir, "missing")) {
		t.Error("missing path reported as a regular file")
	}
}
