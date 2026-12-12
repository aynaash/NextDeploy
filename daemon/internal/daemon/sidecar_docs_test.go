package daemon

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sidecarDocsDir is the docs tree, from this package's directory.
const sidecarDocsDir = "../../../frontend/content/docs"

// sidecarOverclaim matches what the sidecar does not do: it encodes JPEG
// only (sidecar_image.go) and makes no latency promise.
var sidecarOverclaim = regexp.MustCompile(
	`(?i)transcod\w*[^.]*\b(webp|avif)\b|\b(webp|avif)\b[^.]*transcod|under a millisecond|sub-?ms`)

// Regression: vps/overview.md and concepts/architecture.md still said the
// Go sidecar serves pages "in under a millisecond" and "transcodes images
// to WebP/AVIF" after go-sidecar.md was corrected: it resizes to JPEG only
// and leaves WebP and AVIF to Node.js. No docs line about the sidecar may
// say either again.
func TestDocsDoNotOverstateTheSidecar(t *testing.T) {
	t.Parallel()

	docs := os.DirFS(sidecarDocsDir)

	err := fs.WalkDir(docs, ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk %s: %w", path, walkErr)
		}

		if entry.IsDir() || filepath.Ext(path) != ".md" {
			return nil
		}

		data, err := fs.ReadFile(docs, path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}

		for line, text := range strings.Split(string(data), "\n") {
			if strings.Contains(strings.ToLower(text), "sidecar") && sidecarOverclaim.MatchString(text) {
				t.Errorf("%s:%d overstates the Go sidecar: %s", path, line+1, text)
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
