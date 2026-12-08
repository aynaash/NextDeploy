package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// A rollback re-activates an older release the app could write while it was
// live. The root daemon copied its .next/static into shared_static (served
// publicly by Caddy) with `cp -R src/.`, which follows a symlinked static dir
// and copies whatever root can read. Links are now skipped.
func TestSyncSharedStaticSkipsSymlinksInRelease(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release")
	shared := filepath.Join(root, "shared_static")
	secret := filepath.Join(root, "shadow")
	mustWrite(t, secret, "root:*:")
	mustWrite(t, filepath.Join(release, ".next", "static", "chunks", "app.js"), "js")

	err := os.Symlink(secret, filepath.Join(release, ".next", "static", "chunks", "leak.js"))
	if err != nil {
		t.Fatal(err)
	}

	err = syncSharedStatic(release, ".next/static", shared)
	if err != nil {
		t.Fatal(err)
	}

	if got := readString(t, filepath.Join(shared, "chunks", "app.js")); got != "js" {
		t.Errorf("app.js = %q", got)
	}

	_, err = os.Lstat(filepath.Join(shared, "chunks", "leak.js"))
	if !os.IsNotExist(err) {
		t.Errorf("symlinked file was published to shared_static (%v)", err)
	}
}

func TestSyncSharedStaticRefusesSymlinkedStaticDir(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release")
	shared := filepath.Join(root, "shared_static")
	outside := filepath.Join(root, "etc")
	mustWrite(t, filepath.Join(outside, "shadow"), "root:*:")

	err := os.MkdirAll(filepath.Join(release, ".next"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(outside, filepath.Join(release, ".next", "static"))
	if err != nil {
		t.Fatal(err)
	}

	err = syncSharedStatic(release, ".next/static", shared)
	if err == nil {
		t.Error("a static dir symlinked outside the release was accepted")
	}

	_, err = os.Lstat(filepath.Join(shared, "shadow"))
	if !os.IsNotExist(err) {
		t.Errorf("files behind a symlinked static dir were published (%v)", err)
	}
}

// shared_static was owned by nextdeploy, so the app could plant a link where
// the next copy writes; cp then wrote through it as root.
func TestSyncSharedStaticReplacesPlantedLinkInShared(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release")
	shared := filepath.Join(root, "shared_static")
	victim := filepath.Join(root, "victim")
	mustWrite(t, victim, "keep")
	mustWrite(t, filepath.Join(release, ".next", "static", "chunks", "app.js"), "js")

	err := os.MkdirAll(filepath.Join(shared, "chunks"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(victim, filepath.Join(shared, "chunks", "app.js"))
	if err != nil {
		t.Fatal(err)
	}

	err = syncSharedStatic(release, ".next/static", shared)
	if err != nil {
		t.Fatal(err)
	}

	if got := readString(t, victim); got != "keep" {
		t.Errorf("victim = %q, written through the planted link", got)
	}

	info, err := os.Lstat(filepath.Join(shared, "chunks", "app.js"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("shared app.js = %v, %v; want a regular file", info, err)
	}
}

// A .nextdeploy symlink planted in a release the app ran in cannot steer the
// root daemon's port write outside the release.
func TestWriteReleasePortInStaysInRelease(t *testing.T) {
	root := t.TempDir()
	release := filepath.Join(root, "release")
	outside := filepath.Join(root, "etc")

	err := os.MkdirAll(release, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.MkdirAll(outside, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(outside, filepath.Join(release, nextdeployDir))
	if err != nil {
		t.Fatal(err)
	}

	err = writeReleasePortIn(release, 3001)
	if err == nil {
		t.Fatal("port written through a symlink leaving the release")
	}

	_, err = os.Lstat(filepath.Join(outside, "node.port"))
	if !os.IsNotExist(err) {
		t.Errorf("node.port created outside the release (%v)", err)
	}

	err = os.Remove(filepath.Join(release, nextdeployDir))
	if err != nil {
		t.Fatal(err)
	}

	err = writeReleasePortIn(release, 3001)
	if err != nil {
		t.Fatal(err)
	}

	if got := readString(t, filepath.Join(release, nextdeployDir, "node.port")); got != "3001\n" {
		t.Errorf("node.port = %q", got)
	}
}
