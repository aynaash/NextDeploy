package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// imageCacheEntries counts the files in a handler's image cache dir.
func imageCacheEntries(t *testing.T, dir string) int {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	return len(entries)
}

// A local source is read from public/ without its query string, but the
// cache key hashed the whole url, so /a.jpg?x=1..N each wrote a cached JPEG
// of the same file and a visitor could fill the disk.
func TestImageCacheKeyIgnoresLocalQuery(t *testing.T) {
	handler, publicDir := newImageTestHandler(t, imageTestConfig(func(cfg *nextcore.ImageConfig) { cfg.DeviceSizes = []int{20} }))

	err := os.WriteFile(filepath.Join(publicDir, "a.jpg"), imageTestJPEG(t, 40, 20), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	for i := range 5 {
		target := "/_next/image?url=%2Fa.jpg%3Fx%3D" + strconv.Itoa(i) + "&w=20"
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, http.NoBody))

		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: status %d (%q)", target, recorder.Code, recorder.Body.String())
		}
	}

	if got := imageCacheEntries(t, handler.imageCacheDir); got != 1 {
		t.Errorf("cache holds %d entries for one file at one size, want 1", got)
	}
}

// Expired entries are never served again, but nothing deleted them.
func TestSweepImageCacheRemovesExpiredEntries(t *testing.T) {
	dir := t.TempDir()
	old, fresh := filepath.Join(dir, "old.jpg"), filepath.Join(dir, "fresh.jpg")

	for _, path := range []string{old, fresh} {
		writeCommandHandlerFile(t, path, "jpeg")
	}

	past := time.Now().Add(-2 * time.Hour)

	err := os.Chtimes(old, past, past)
	if err != nil {
		t.Fatal(err)
	}

	sweepImageCache(dir, time.Hour, t.Logf)

	_, err = os.Stat(old)
	if !os.IsNotExist(err) {
		t.Errorf("expired entry still there (%v)", err)
	}

	_, err = os.Stat(fresh)
	if err != nil {
		t.Errorf("fresh entry removed: %v", err)
	}
}

// A pruned release's image cache (apps/<app>/cache/images/<release>) was
// left on disk forever.
func TestPruneReleasesRemovesTheirImageCache(t *testing.T) {
	appDir := t.TempDir()

	names := make([]string, 0, retainedReleaseCount+1)

	for i := range retainedReleaseCount + 1 {
		name := strconv.Itoa(100+i) + "-abc"
		names = append(names, name)

		writeCommandHandlerDir(t, filepath.Join(appDir, "releases", name))
		writeCommandHandlerFile(t, filepath.Join(appDir, imageCacheSubdir, name, "x.jpg"), "jpeg")
	}

	err := pruneReleasesAt(appDir, retainedReleaseCount, "")
	if err != nil {
		t.Fatal(err)
	}

	_, err = os.Stat(filepath.Join(appDir, imageCacheSubdir, names[0]))
	if !os.IsNotExist(err) {
		t.Errorf("pruned release's image cache still there (%v)", err)
	}

	_, err = os.Stat(filepath.Join(appDir, imageCacheSubdir, names[len(names)-1]))
	if err != nil {
		t.Errorf("kept release's image cache removed: %v", err)
	}
}
