package hostsec

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testNow() time.Time { return time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC) }

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeWritable(t *testing.T) {
	t.Parallel()

	distDirs := []string{".next", "apps/web/build"}

	tests := map[string]bool{
		".env.nextdeploy":                       true,
		".nextdeploy/state.json":                true,
		".next/cache/fetch/abc":                 true,
		"apps/web/build/cache/images/x.webp":    true,
		".next/server/app/index.html":           true,
		".next/server/app/page.rsc":             true,
		".next/server/pages/about.json":         true,
		".next/server/app/blog.segments/a.txt":  true,
		".next/server/app/page.js":              false,
		"server.js":                             false,
		"public/index.html":                     false,
		"node_modules/next/dist/server/next.js": false,
		// Only a dist dir's cache is exempt, not any directory named cache.
		"cache/images/x.webp":         false,
		"node_modules/x/cache/a.js":   false,
		"public/cache/shell.php":      false,
		".next/server/cache/route.js": false,
	}
	for rel, want := range tests {
		if got := runtimeWritable(rel, distDirs); got != want {
			t.Errorf("runtimeWritable(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestBuildManifest(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "server.js"), "x")
	writeFile(t, filepath.Join(dir, ".env.nextdeploy"), "SECRET=1")

	err := os.Symlink("server.js", filepath.Join(dir, "alias.js"))
	if err != nil {
		t.Fatal(err)
	}

	manifest, err := BuildManifest("web", "r1", dir)
	if err != nil {
		t.Fatal(err)
	}

	if manifest.App != "web" || manifest.Release != "r1" || len(manifest.Files) != 2 {
		t.Fatalf("manifest = %+v", manifest)
	}

	if manifest.Files["alias.js"] != "link:server.js" || len(manifest.Files["server.js"]) != 64 {
		t.Errorf("files = %v", manifest.Files)
	}

	_, err = BuildManifest("web", "r1", filepath.Join(dir, "missing"))
	if err == nil || !strings.Contains(err.Error(), "fingerprint release") {
		t.Errorf("missing dir: %v", err)
	}
}

func TestBuildManifestSpecialFile(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("no FIFOs on windows")
	}

	dir := t.TempDir()

	err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600)
	if err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	manifest, err := BuildManifest("web", "r1", dir)
	if err != nil {
		t.Fatal(err)
	}

	if manifest.Files["pipe"] != "special" {
		t.Errorf("files = %v", manifest.Files)
	}
}

func TestFingerprintFileUnreadable(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root can read anything")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	writeFile(t, path, "x")

	err := os.Chmod(path, 0o000)
	if err != nil {
		t.Fatal(err)
	}

	_, err = BuildManifest("web", "r1", dir)
	if err == nil || !strings.Contains(err.Error(), "open ") {
		t.Errorf("unreadable file: %v", err)
	}
}

func TestWriteReleaseManifestPrunesStale(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	integrityDir := filepath.Join(root, "integrity")
	appsDir := filepath.Join(root, "apps")

	for _, release := range []string{"old", "live"} {
		writeFile(t, filepath.Join(appsDir, "web", "releases", release, "server.js"), release)

		err := WriteReleaseManifest(integrityDir, appsDir, "web", release, filepath.Join(appsDir, "web", "releases", release))
		if err != nil {
			t.Fatal(err)
		}
	}

	err := os.RemoveAll(filepath.Join(appsDir, "web", "releases", "old"))
	if err != nil {
		t.Fatal(err)
	}

	err = pruneManifests(integrityDir, appsDir, "web")
	if err != nil {
		t.Fatal(err)
	}

	matches, err := filepath.Glob(filepath.Join(integrityDir, "web", "*.json"))
	if err != nil {
		t.Fatal(err)
	}

	if len(matches) != 1 || filepath.Base(matches[0]) != "live.json" {
		t.Errorf("manifests after prune = %v", matches)
	}

	info, err := os.Stat(matches[0])
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Errorf("manifest must be root-only, got %v", info.Mode().Perm())
	}
}

func TestPruneManifestsReportsRemoveFailure(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	integrityDir := filepath.Join(root, "integrity")
	// A non-empty directory named like a manifest can't be removed with os.Remove.
	writeFile(t, filepath.Join(integrityDir, "web", "gone.json", "child"), "")

	err := pruneManifests(integrityDir, filepath.Join(root, "apps"), "web")
	if err == nil || !strings.Contains(err.Error(), "prune stale manifest") {
		t.Errorf("prune error = %v", err)
	}
}

func TestWriteReleaseManifestErrors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	err := WriteReleaseManifest(filepath.Join(root, "integrity"), root, "web", "r1", filepath.Join(root, "missing"))
	if err == nil {
		t.Error("missing release dir should fail")
	}

	blocker := filepath.Join(root, "blocker")
	writeFile(t, blocker, "")
	writeFile(t, filepath.Join(root, "rel", "a"), "")

	err = WriteReleaseManifest(blocker, root, "web", "r1", filepath.Join(root, "rel"))
	if err == nil {
		t.Error("integrity dir under a file should fail")
	}
}

func TestVerifyRelease(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "keep.js"), "same")
	writeFile(t, filepath.Join(dir, "edit.js"), "after")
	writeFile(t, filepath.Join(dir, "new.js"), "x")

	manifest := &Manifest{App: "web", Release: "r1", CreatedAt: testNow(), Version: manifestVersion, Files: map[string]string{
		"keep.js": shortHash([]byte("same")),
		"edit.js": shortHash([]byte("before")),
		"gone.js": shortHash([]byte("x")),
	}}

	drift, err := VerifyRelease(manifest, dir)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(drift.Modified, []string{"edit.js"}) || !slices.Equal(drift.Added, []string{"new.js"}) ||
		!slices.Equal(drift.Removed, []string{"gone.js"}) {
		t.Errorf("drift = %+v", drift)
	}

	_, err = VerifyRelease(manifest, filepath.Join(dir, "missing"))
	if err == nil {
		t.Error("missing dir should fail")
	}
}

func TestDriftFindings(t *testing.T) {
	t.Parallel()

	if got := driftFindings("web", &Drift{Modified: nil, Added: nil, Removed: nil}); len(got) != 0 {
		t.Errorf("clean drift = %+v", got)
	}

	got := driftFindings("web", &Drift{Modified: []string{"a"}, Added: []string{"b"}, Removed: []string{"c"}})
	if len(got) != 2 || got[0].Severity != Critical || got[1].Severity != Medium {
		t.Fatalf("findings = %+v", got)
	}

	if !slices.Equal(got[0].Detail, []string{"modified: a", "added:    b"}) {
		t.Errorf("detail = %v", got[0].Detail)
	}

	if got[0].Title != "web: deployed app files changed after deploy (1 modified, 1 added)" ||
		got[1].Title != "web: 1 deployed file(s) missing" {
		t.Errorf("titles = %q / %q", got[0].Title, got[1].Title)
	}
}

func TestCheckAppIntegrityEdgeCases(t *testing.T) {
	t.Parallel()

	sys := scriptedSystem(t, nil)
	cur := filepath.Join(DefaultAppsDir, "web", "current")

	if _, ok := checkAppIntegrity(sys, DefaultIntegrityDir, cur); ok {
		t.Error("a missing current link should be skipped")
	}

	releaseDir := sys.path(filepath.Join(DefaultAppsDir, "web", "releases", "r1"))
	writeFile(t, filepath.Join(releaseDir, "server.js"), "x")

	err := os.Symlink(releaseDir, sys.path(cur))
	if err != nil {
		t.Fatal(err)
	}

	res, verified := checkAppIntegrity(sys, DefaultIntegrityDir, cur)
	if !verified || res.unprotected != "web (release r1)" {
		t.Errorf("no manifest = %+v verified=%v", res, verified)
	}

	writeRooted(t, sys, ManifestPath(DefaultIntegrityDir, "web", "r1"), "{not json")

	res, verified = checkAppIntegrity(sys, DefaultIntegrityDir, cur)
	if !verified || len(res.findings) != 1 || res.findings[0].Severity != High {
		t.Errorf("corrupt manifest = %+v verified=%v", res, verified)
	}

	noApps := emptyOptions()
	noApps.IntegrityDir, noApps.AppsDir = DefaultIntegrityDir, "/nowhere"

	if got := checkIntegrity(sys, noApps); got != nil {
		t.Errorf("no apps = %+v", got)
	}
}

func TestDistDirsOf(t *testing.T) {
	t.Parallel()

	got := distDirsOf([]string{
		"server.js", ".next/BUILD_ID", "apps/web/.next/BUILD_ID", "BUILD_ID",
		"node_modules/evil/BUILD_ID", "node_modules/a/.next/BUILD_ID", ".next/BUILD_ID.bak",
	})
	if !slices.Equal(got, []string{".", ".next", "apps/web/.next"}) {
		t.Errorf("distDirsOf = %v", got)
	}

	_, err := findDistDirs(filepath.Join(t.TempDir(), "missing"))
	if err == nil || !strings.Contains(err.Error(), "find Next.js dist dirs") {
		t.Errorf("missing dir: %v", err)
	}
}

// TestIntegrityCatchesEditsUnderAnyOtherCache is finding D21: only the
// Next.js build cache (<distDir>/cache/) is exempt from tamper detection.
// An edit to node_modules/x/cache/a.js is a finding, and a BUILD_ID planted
// after deploy can't make a new cache/ directory exempt.
func TestIntegrityCatchesEditsUnderAnyOtherCache(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".next", "BUILD_ID"), "b1")
	writeFile(t, filepath.Join(dir, ".next", "cache", "fetch", "a"), "v1")
	writeFile(t, filepath.Join(dir, "node_modules", "x", "cache", "a.js"), "ok")
	writeFile(t, filepath.Join(dir, "node_modules", "y", "BUILD_ID"), "y")
	writeFile(t, filepath.Join(dir, "node_modules", "y", "cache", "b.js"), "ok")

	manifest, err := BuildManifest("web", "r1", dir)
	if err != nil {
		t.Fatal(err)
	}

	if manifest.Version != manifestVersion {
		t.Errorf("version = %d", manifest.Version)
	}

	for _, rel := range []string{"node_modules/x/cache/a.js", "node_modules/y/cache/b.js", ".next/BUILD_ID"} {
		if _, ok := manifest.Files[rel]; !ok {
			t.Errorf("%s is not fingerprinted: %v", rel, manifest.Files)
		}
	}

	if _, ok := manifest.Files[".next/cache/fetch/a"]; ok {
		t.Error("the Next.js build cache is fingerprinted")
	}

	writeFile(t, filepath.Join(dir, ".next", "cache", "fetch", "a"), "v2")
	writeFile(t, filepath.Join(dir, "node_modules", "x", "cache", "a.js"), "evil")
	writeFile(t, filepath.Join(dir, "public", "BUILD_ID"), "x")
	writeFile(t, filepath.Join(dir, "public", "cache", "shell.php"), "x")

	drift, err := VerifyRelease(manifest, dir)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(drift.Modified, []string{"node_modules/x/cache/a.js"}) ||
		!slices.Equal(drift.Added, []string{"public/BUILD_ID", "public/cache/shell.php"}) || drift.Removed != nil {
		t.Errorf("drift = %+v", drift)
	}

	findings := driftFindings("web", &drift)
	if len(findings) == 0 || findings[0].Severity != Critical {
		t.Errorf("findings = %+v", findings)
	}
}

// TestVerifyReleaseLegacyManifest: a manifest written before D21 left out
// every path with a /cache/ segment; those files must not read as added
// until the next ship records a version 1 manifest.
func TestVerifyReleaseLegacyManifest(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "server.js"), "s")
	writeFile(t, filepath.Join(dir, "node_modules", "x", "cache", "a.js"), "ok")

	legacy := &Manifest{
		App: "web", Release: "r1", CreatedAt: testNow(), Version: 0,
		Files: map[string]string{"server.js": shortHash([]byte("s"))},
	}

	drift, err := VerifyRelease(legacy, dir)
	if err != nil {
		t.Fatal(err)
	}

	if drift.Added != nil || drift.Modified != nil || drift.Removed != nil {
		t.Errorf("legacy drift = %+v", drift)
	}
}
