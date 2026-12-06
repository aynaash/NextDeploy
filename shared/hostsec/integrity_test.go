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

	tests := map[string]bool{
		".env.nextdeploy":                       true,
		".nextdeploy/state.json":                true,
		"cache/images/x.webp":                   true,
		".next/cache/fetch/abc":                 true,
		".next/server/app/index.html":           true,
		".next/server/app/page.rsc":             true,
		".next/server/pages/about.json":         true,
		".next/server/app/blog.segments/a.txt":  true,
		".next/server/app/page.js":              false,
		"server.js":                             false,
		"public/index.html":                     false,
		"node_modules/next/dist/server/next.js": false,
	}
	for rel, want := range tests {
		if got := runtimeWritable(rel); got != want {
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

	manifest := &Manifest{App: "web", Release: "r1", CreatedAt: testNow(), Files: map[string]string{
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
