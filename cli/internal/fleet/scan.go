package fleet

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"
)

// maxScanFileBytes skips files too big to be hand-written source.
const maxScanFileBytes = 1 << 20

// dataCachePattern matches source that caches pages or data in a way a
// revalidate on one server must reach the others: the revalidate and cache
// APIs, and a revalidate time above zero (route segment config, fetch's
// next.revalidate, getStaticProps).
var dataCachePattern = regexp.MustCompile(
	`\b(revalidateTag|revalidatePath|unstable_cache|updateTag|unstable_expireTag|unstable_expirePath)\s*\(` +
		`|export\s+const\s+revalidate\s*=\s*[1-9]` +
		`|\brevalidate\s*:\s*[1-9]`)

// useCachePattern matches a "use cache" directive at the start of a line
// ("use cache", "use cache: remote", "use cache: private"); group 1 is the
// kind after the colon.
var useCachePattern = regexp.MustCompile(`(?m)^\s*['"]use cache(?::\s*([\w-]+))?['"]`)

// privateUseCache is the kind Next keeps per request in memory, never in
// cacheHandlers: there is nothing for the servers to share.
const privateUseCache = "private"

// usesSharedUseCache reports whether body has a "use cache" directive whose
// entries go through cacheHandlers (any kind but private).
func usesSharedUseCache(body []byte) bool {
	for _, match := range useCachePattern.FindAllSubmatch(body, -1) {
		if string(match[1]) != privateUseCache {
			return true
		}
	}

	return false
}

// cacheHandlerPattern matches next.config's cacheHandler (singular, the
// incremental cache). cacheHandlers (plural, "use cache") is a different hook.
var cacheHandlerPattern = regexp.MustCompile(`\bcacheHandler\s*:`)

// SourceScan is what ScanSource found: the first file of each kind.
type SourceScan struct {
	DataCacheFile string
	UseCacheFile  string
}

// skipDir reports whether a directory holds no app source of ours.
func skipDir(name string) bool {
	switch name {
	case "node_modules", ".next", ".git", "out", "dist", "build", ".nextdeploy", ".turbo", ".vercel", "coverage":
		return true
	default:
		return false
	}
}

func isSourceFile(name string) bool {
	switch path.Ext(name) {
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".mts", ".cts":
		return true
	default:
		return false
	}
}

// ScanSource walks the project's own source (not node_modules, build
// output or hidden tool directories) for Next cache use that has to be
// shared across servers. It stops once it has found one file of each kind.
func ScanSource(fsys fs.FS) (SourceScan, error) {
	var scan SourceScan

	err := fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		return scan.visit(fsys, name, entry, walkErr)
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return scan, fmt.Errorf("scan the project source: %w", err)
	}

	return scan, nil
}

// visit is the WalkDir callback: it skips build output and tool folders,
// matches source files, and stops once both kinds are found.
func (s *SourceScan) visit(fsys fs.FS, name string, entry fs.DirEntry, walkErr error) error {
	switch {
	case walkErr != nil:
		// The project itself must be readable; an unreadable folder
		// inside it is skipped like any file the scan cannot read.
		if name == "." {
			return walkErr
		}

		return fs.SkipDir
	case entry.IsDir():
		if name != "." && skipDir(entry.Name()) {
			return fs.SkipDir
		}

		return nil
	case !isSourceFile(name):
		return nil
	}

	s.match(fsys, name, entry)

	if s.DataCacheFile != "" && s.UseCacheFile != "" {
		return fs.SkipAll
	}

	return nil
}

// match records name if it is the first file of a kind. A file that cannot
// be read is left out: the scan is a heuristic, and the build reads the
// source for real.
func (s *SourceScan) match(fsys fs.FS, name string, entry fs.DirEntry) {
	info, err := entry.Info()
	if err != nil || info.Size() > maxScanFileBytes {
		return
	}

	body, err := fs.ReadFile(fsys, name)
	if err != nil {
		return
	}

	if s.DataCacheFile == "" && dataCachePattern.Match(body) {
		s.DataCacheFile = name
	}

	if s.UseCacheFile == "" && usesSharedUseCache(body) {
		s.UseCacheFile = name
	}
}

// ConfigSetsCacheHandler reports whether next.config's text sets its own
// cacheHandler. Commented-out lines do not count.
func ConfigSetsCacheHandler(nextConfig string) bool {
	for line := range strings.SplitSeq(nextConfig, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
			continue
		}

		if cacheHandlerPattern.MatchString(trimmed) {
			return true
		}
	}

	return false
}
