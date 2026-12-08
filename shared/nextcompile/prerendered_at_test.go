package nextcompile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// setMtime stamps path with at, failing the test on error.
func setMtime(t *testing.T, path string, at time.Time) {
	t.Helper()

	err := os.Chtimes(path, at, at)
	if err != nil {
		t.Fatal(err)
	}
}

// prerenderFixture lays out a project whose `next build` compiled its server
// chunks at compiled and whose standalone copy was written later, at copied.
func prerenderFixture(t *testing.T, compiled, copied time.Time) (project, standalone string) {
	t.Helper()

	project = t.TempDir()
	standalone = filepath.Join(project, ".next", "standalone")

	for _, rel := range []string{".next/server/app/page.js", ".next/server/chunks/ssr/a.js"} {
		setMtime(t, writeScannerTestFile(t, project, rel, "x"), compiled.Add(time.Duration(len(rel))*time.Second))
	}

	writeScannerTestFile(t, project, ".next/BUILD_ID", "b1")
	setMtime(t, writeScannerTestFile(t, project, ".next/server/app/about.html", "<p/>"), compiled.Add(time.Minute))
	setMtime(t, writeScannerTestFile(t, standalone, ".next/server/app/page.js", "x"), copied)
	writeScannerTestFile(t, standalone, ".next/BUILD_ID", "b1")

	return project, standalone
}

// The SSG fast path compares tag revalidations with when the deploy's HTML
// was rendered. The compile time is later than that: a tag revalidated on
// the old deploy while the new one was still building counted as "already
// in the new HTML", and the stale prerender was served until the next
// revalidation. The earliest compiled server chunk of the original build is
// a time no prerender predates.
func TestPrerenderedAt_EarliestServerChunkOfTheBuild(t *testing.T) {
	compiled := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	_, standalone := prerenderFixture(t, compiled, compiled.Add(time.Hour))

	got := PrerenderedAt(standalone, ".next")
	if want := compiled.Add(time.Duration(len(".next/server/app/page.js")) * time.Second); !got.Equal(want) {
		t.Errorf("PrerenderedAt = %v, want %v (the earliest server chunk, never the standalone copy)", got, want)
	}
}

// A monorepo's standalone app dir is nested: the build is found above it.
func TestPrerenderedAt_NestedStandaloneApp(t *testing.T) {
	compiled := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	_, standalone := prerenderFixture(t, compiled, compiled.Add(time.Hour))
	nested := filepath.Join(standalone, "apps", "web")
	writeScannerTestFile(t, nested, ".next/BUILD_ID", "b1")

	if got := PrerenderedAt(nested, ".next"); got.IsZero() {
		t.Error("PrerenderedAt = zero for a nested standalone app, want the build's time")
	}
}

// Unknown is zero, which counts every revalidation: never stale HTML.
func TestPrerenderedAt_UnknownIsZero(t *testing.T) {
	compiled := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	t.Run("extracted tarball, no build above it", func(t *testing.T) {
		dir := t.TempDir()
		writeScannerTestFile(t, dir, ".next/BUILD_ID", "b1")
		writeScannerTestFile(t, dir, ".next/server/app/page.js", "x")

		if got := PrerenderedAt(dir, ".next"); !got.IsZero() {
			t.Errorf("PrerenderedAt = %v, want zero", got)
		}
	})

	t.Run("the build above is another build", func(t *testing.T) {
		project, standalone := prerenderFixture(t, compiled, compiled.Add(time.Hour))
		writeScannerTestFile(t, project, ".next/BUILD_ID", "b2")

		if got := PrerenderedAt(standalone, ".next"); !got.IsZero() {
			t.Errorf("PrerenderedAt = %v, want zero for a BUILD_ID mismatch", got)
		}
	})

	t.Run("no compiled chunks", func(t *testing.T) {
		project, standalone := prerenderFixture(t, compiled, compiled.Add(time.Hour))

		err := os.RemoveAll(filepath.Join(project, ".next", "server"))
		if err != nil {
			t.Fatal(err)
		}

		if got := PrerenderedAt(standalone, ".next"); !got.IsZero() {
			t.Errorf("PrerenderedAt = %v, want zero", got)
		}
	})
}
