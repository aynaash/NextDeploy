package nextcompile

import (
	"os"
	"path/filepath"
	"testing"
)

// writeDist writes files (slash-separated, relative to the dist dir) into a
// fresh <project>/.next and returns that dist dir.
func writeDist(t *testing.T, files map[string]string) string {
	t.Helper()

	dist := filepath.Join(t.TempDir(), ".next")
	for name, body := range files {
		writeFile(t, filepath.Join(dist, filepath.FromSlash(name)), body)
	}

	return dist
}

func TestRouterLayerFilesAreTheManifestsRouterLayerEmptyReads(t *testing.T) {
	want := []string{
		"routes-manifest.json",
		"required-server-files.json",
		"server/middleware-manifest.json",
		"server/functions-config-manifest.json",
	}

	got := routerLayerFiles()
	if len(got) != len(want) {
		t.Fatalf("routerLayerFiles() = %v, want %v", got, want)
	}

	for i := range want {
		if got[i] != want[i] {
			t.Errorf("routerLayerFiles()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestRouterLayerEmptyOnDisk(t *testing.T) {
	emptyEdge := `{"version":3,"middleware":{},"functions":{},"sortedMiddleware":[]}`
	emptyNode := `{"version":1,"functions":{}}`

	cases := []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{"nothing in the router layer (no rewrites key)", map[string]string{
			"routes-manifest.json":                  `{"version":3,"headers":[],"redirects":[{"internal":true}]}`,
			"server/middleware-manifest.json":       emptyEdge,
			"server/functions-config-manifest.json": emptyNode,
		}, true},
		{"no routes manifest counts as rules present", map[string]string{
			"server/middleware-manifest.json":       emptyEdge,
			"server/functions-config-manifest.json": emptyNode,
		}, false},
		{"a user rewrite", map[string]string{
			"routes-manifest.json":            `{"version":3,"rewrites":[{"source":"/a","destination":"/b"}]}`,
			"server/middleware-manifest.json": emptyEdge,
		}, false},
		{"trailingSlash in the resolved config", map[string]string{
			"routes-manifest.json":            `{"version":3}`,
			"required-server-files.json":      `{"version":1,"config":{"trailingSlash":true}}`,
			"server/middleware-manifest.json": emptyEdge,
		}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RouterLayerEmptyOnDisk(writeDist(t, tc.files)); got != tc.want {
				t.Errorf("RouterLayerEmptyOnDisk = %v, want %v", got, tc.want)
			}
		})
	}
}

// A dist dir that does not exist reads as rules present.
func TestRouterLayerEmptyOnDiskMissingDist(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-dist")

	_, err := os.Stat(missing)
	if !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v", missing, err)
	}

	if RouterLayerEmptyOnDisk(missing) {
		t.Error("RouterLayerEmptyOnDisk(missing) = true, want false")
	}
}
