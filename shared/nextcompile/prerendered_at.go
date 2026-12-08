package nextcompile

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// standaloneDirName is the folder `next build` writes output: "standalone"
// into, inside the dist dir.
const standaloneDirName = "standalone"

// PrerenderedAt is a time no prerendered page of the build predates: the
// earliest server chunk `next build` compiled, which it writes before it
// generates static pages. The SSG fast path compares tag revalidations with
// it; a revalidation after it may be missing from the R2 HTML.
//
// It reads the ORIGINAL build (the dist dir that holds standaloneDir), never
// the standalone copy: copying stamps every file with the copy's time, which
// is after the pages were rendered. That build must be the same one, by
// BUILD_ID. Zero when it cannot be found or proven (an extracted tarball, a
// rebuilt dist): the runtime then counts every revalidation, which costs a
// render, never a stale page.
func PrerenderedAt(standaloneDir, distDir string) time.Time {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	buildDist := originalDistDir(standaloneDir)
	if buildDist == "" || !sameBuild(buildDist, filepath.Join(standaloneDir, distDir)) {
		return time.Time{}
	}

	earliest, err := earliestServerChunk(filepath.Join(buildDist, "server"))
	if err != nil {
		return time.Time{}
	}

	return earliest.UTC()
}

// earliestServerChunk is the oldest modification time of a .js file under
// dir; zero when there is none.
func earliestServerChunk(dir string) (time.Time, error) {
	var earliest time.Time

	walkErr := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".js") {
			return nil
		}

		info, infoErr := entry.Info()
		if infoErr != nil {
			return fmt.Errorf("stat %s: %w", entry.Name(), infoErr)
		}

		if earliest.IsZero() || info.ModTime().Before(earliest) {
			earliest = info.ModTime()
		}

		return nil
	})
	if walkErr != nil {
		return time.Time{}, fmt.Errorf("walk %s: %w", dir, walkErr)
	}

	return earliest, nil
}

// originalDistDir is the dist dir whose standalone/ holds standaloneDir (a
// monorepo app sits deeper inside it), or "" when there is none.
func originalDistDir(standaloneDir string) string {
	dir, err := filepath.Abs(standaloneDir)
	if err != nil {
		return ""
	}

	for {
		if filepath.Base(dir) == standaloneDirName {
			return filepath.Dir(dir)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}

		dir = parent
	}
}

// sameBuild reports whether two dist dirs hold the same, non-empty BUILD_ID.
func sameBuild(distA, distB string) bool {
	idA, errA := os.ReadFile(filepath.Join(distA, "BUILD_ID")) // #nosec G304 -- the build's own output
	idB, errB := os.ReadFile(filepath.Join(distB, "BUILD_ID")) // #nosec G304 -- the build's own output

	return errA == nil && errB == nil && len(bytes.TrimSpace(idA)) > 0 &&
		bytes.Equal(bytes.TrimSpace(idA), bytes.TrimSpace(idB))
}
