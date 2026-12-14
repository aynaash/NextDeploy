package packaging

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared"
)

// prerenderLine is the per-page line queueRouteFiles logs.
const prerenderLine = "Prerendered HTML queued"

// queuePagesCapturingStderr queues pages prerendered routes at the given
// process log level and returns what the package logger wrote to stderr.
// It swaps os.Stderr and the process level, so it does not run in parallel.
func queuePagesCapturingStderr(t *testing.T, level shared.LogLevel, pages int) string {
	t.Helper()

	dir := t.TempDir()
	for page := range pages {
		writePkgFile(t, filepath.Join(dir, fmt.Sprintf("p%d.html", page)), "<html></html>")
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	stderr := os.Stderr
	os.Stderr = writer
	previous := shared.SetDefaultLevel(level)

	for page := range pages {
		route := fmt.Sprintf("/p%d", page)
		queueRouteFiles(newAssetQueue(), filepath.Join(dir, fmt.Sprintf("p%d", page)), route, route)
	}

	shared.SetDefaultLevel(previous)

	os.Stderr = stderr

	closeErr := writer.Close()
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

// A 216-route app printed one DEBUG line per prerendered page (#172). At
// `ship`'s default level there are none; -v (debug) brings every one back.
func TestPrerenderLinesAreVerboseOnly(t *testing.T) {
	const pages = 5

	quiet := queuePagesCapturingStderr(t, shared.LevelInfo, pages)
	if strings.Contains(quiet, prerenderLine) {
		t.Errorf("default output has per-page prerender lines:\n%s", quiet)
	}

	verbose := queuePagesCapturingStderr(t, shared.LevelDebug, pages)
	if got := strings.Count(verbose, prerenderLine); got != pages {
		t.Errorf("-v output has %d prerender lines, want %d:\n%s", got, pages, verbose)
	}
}
