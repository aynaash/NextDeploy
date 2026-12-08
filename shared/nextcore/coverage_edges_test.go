package nextcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ResolvedImageConfig is nil when required-server-files.json is not JSON,
// has no config, or cannot be read.
func TestResolvedImageConfigUnusableFile(t *testing.T) {
	for name, body := range map[string]string{
		"not json":  "{not json",
		"no config": `{"version":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			err := os.WriteFile(filepath.Join(dir, requiredServerFilesName), []byte(body), 0o600)
			if err != nil {
				t.Fatal(err)
			}

			if got := ResolvedImageConfig(dir); got != nil {
				t.Errorf("ResolvedImageConfig = %+v, want nil", got)
			}
		})
	}

	t.Run("unreadable", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode-000 file")
		}

		dir := t.TempDir()
		path := filepath.Join(dir, requiredServerFilesName)

		err := os.WriteFile(path, []byte(`{"config":{"images":{}}}`), 0o000)
		if err != nil {
			t.Fatal(err)
		}

		if got := ResolvedImageConfig(dir); got != nil {
			t.Errorf("ResolvedImageConfig = %+v, want nil", got)
		}
	})
}

func TestPageExtensionsOf(t *testing.T) {
	if got := pageExtensionsOf(nil); got != nil {
		t.Errorf("pageExtensionsOf(nil) = %v, want nil", got)
	}

	var cfg NextConfig

	cfg.PageExtensions = []string{"page.tsx", "mdx"}
	if got := pageExtensionsOf(&cfg); strings.Join(got, ",") != "page.tsx,mdx" {
		t.Errorf("pageExtensionsOf = %v, want [page.tsx mdx]", got)
	}
}

// A build lock that exists but cannot be read is an error, not "no lock yet".
func TestReadBuildLockUnreadable(t *testing.T) {
	t.Chdir(t.TempDir())

	err := os.MkdirAll(filepath.Join(".nextdeploy", "build.lock"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	data, err := readBuildLock()
	if err == nil || data != nil {
		t.Fatalf("readBuildLock() = %q, %v; want an error", data, err)
	}
}

// initialHeaders without an x-next-cache-tags header means no tags.
func TestPageCacheTagsInitialHeadersWithoutTags(t *testing.T) {
	detail := map[string]any{"initialHeaders": map[string]any{"content-type": "application/json"}}
	if got := pageCacheTags(t.TempDir(), "/api/data", detail); got != nil {
		t.Errorf("pageCacheTags = %v, want nil", got)
	}
}

// A number too large for float64 is not a size.
func TestParseByteSizeStringOutOfRange(t *testing.T) {
	huge := strings.Repeat("9", 400)
	for _, text := range []string{huge + "mb", huge} {
		if got := parseByteSizeString(text); got != 0 {
			t.Errorf("parseByteSizeString(%.10s...) = %v, want 0", text, got)
		}
	}
}

func TestStandaloneAppDescribe(t *testing.T) {
	flat := StandaloneApp{Root: "/s", Subdir: "", Dir: "/s", WorkspaceRoot: ""}
	if got := flat.Describe(); !strings.Contains(got, "standalone root") {
		t.Errorf("flat Describe() = %q", got)
	}

	nested := StandaloneApp{Root: "/s", Subdir: filepath.Join("apps", "web"), Dir: "/s/apps/web", WorkspaceRoot: ""}
	if got := nested.Describe(); !strings.Contains(got, "a parent directory") || !strings.Contains(got, "standalone/apps/web") {
		t.Errorf("nested Describe() without a root = %q", got)
	}

	nested.WorkspaceRoot = "/repo"
	if got := nested.Describe(); !strings.Contains(got, "traced from /repo") {
		t.Errorf("nested Describe() = %q", got)
	}
}

func TestCleanRelativeAppDirDot(t *testing.T) {
	got, err := cleanRelativeAppDir("./")
	if err != nil || got != "" {
		t.Errorf(`cleanRelativeAppDir("./") = %q, %v; want "", nil`, got, err)
	}
}

// A required-server-files.json that exists but cannot be read is an error.
func TestReadRequiredServerFilesUnreadable(t *testing.T) {
	project := t.TempDir()

	err := os.MkdirAll(filepath.Join(project, ".next", requiredServerFilesName), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	_, err = readRequiredServerFiles(project, "")
	if err == nil {
		t.Fatal("readRequiredServerFiles: want an error for an unreadable file")
	}
}

// A recorded appDir that cannot be resolved for a reason other than not
// existing (a path through a regular file) is an error, not a pass.
func TestCheckBuiltHereUnresolvableAppDir(t *testing.T) {
	project := t.TempDir()
	file := filepath.Join(project, "file")

	err := os.WriteFile(file, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	files := requiredServerFiles{AppDir: filepath.Join(file, "app"), RelativeAppDir: "", Config: requiredServerFilesConfig{OutputFileTracingRoot: ""}}

	err = checkBuiltHere(files, project)
	if err == nil {
		t.Fatal("checkBuiltHere: want an error for an appDir below a file")
	}
}
