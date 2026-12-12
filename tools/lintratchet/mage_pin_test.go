package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ciMageVersion matches the MAGE_VERSION CI installs (.github/workflows/ci.yml).
var ciMageVersion = regexp.MustCompile(`(?m)^\s*MAGE_VERSION:\s*"?([^"\s]+)"?`)

// docMageInstall matches a `go install` of mage in the docs.
var docMageInstall = regexp.MustCompile(`magefile/mage@([^\s` + "`" + `"]+)`)

// Regression: CONTRIBUTING.md and docs/advanced/local-development.md told
// contributors to install mage@latest while CI pins MAGE_VERSION, so a
// local `mage` could differ from the one CI runs. Every documented install
// must name CI's version.
func TestDocsPinMageToCI(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")

	ci, err := os.ReadFile(filepath.Clean(filepath.Join(root, ".github", "workflows", "ci.yml")))
	must(t, err)

	match := ciMageVersion.FindSubmatch(ci)
	if match == nil {
		t.Fatal("ci.yml sets no MAGE_VERSION")
	}

	want := string(match[1])

	files := []string{filepath.Join(root, "CONTRIBUTING.md")}

	docs := filepath.Join(root, "frontend", "content", "docs")

	must(t, filepath.WalkDir(docs, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr == nil && !entry.IsDir() && strings.HasSuffix(path, ".md") {
			files = append(files, path)
		}

		return walkErr
	}))

	for _, path := range files {
		data, readErr := os.ReadFile(filepath.Clean(path))
		must(t, readErr)

		for _, found := range docMageInstall.FindAllSubmatch(data, -1) {
			if got := string(found[1]); got != want {
				t.Errorf("%s installs mage@%s, but CI pins %s", path, got, want)
			}
		}
	}
}
