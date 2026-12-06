package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// makeTarball writes a .tar.gz containing the given name→content entries.
func makeTarball(t *testing.T, entries map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	tarballPath := filepath.Join(dir, "app.tar.gz")

	// os.Root keeps the write inside the test's temp dir.
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer shipCloseForTest(t, root.Close)

	file, err := root.Create("app.tar.gz")
	if err != nil {
		t.Fatal(err)
	}

	gzWriter := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gzWriter)

	for name, body := range entries {
		err = tarWriter.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o600,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = tarWriter.Write([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
	}

	shipCloseForTest(t, tarWriter.Close)
	shipCloseForTest(t, gzWriter.Close)
	shipCloseForTest(t, file.Close)

	return tarballPath
}

// shipCloseForTest closes something a test wrote and fails the test if that fails.
func shipCloseForTest(t *testing.T, closeFn func() error) {
	t.Helper()

	err := closeFn()
	if err != nil {
		t.Fatal(err)
	}
}

// shipTestLog is a logger whose output the test throws away.
func shipTestLog() *shared.Logger {
	return shared.New(&bytes.Buffer{}, "", 0, shared.LevelDebug)
}

func TestTarballAppNameReadsMetadata(t *testing.T) {
	for _, entry := range []string{
		".nextdeploy/metadata.json",
		"./.nextdeploy/metadata.json",
		"metadata.json",
		"./metadata.json",
	} {
		tarballPath := makeTarball(t, map[string]string{
			entry:            `{"app_name":"exampleapp","domain":"example.com"}`,
			"server.js":      "console.log(1)",
			"public/x.txt":   "x",
			"other/note.txt": "n",
		})

		got, err := tarballAppName(shipTestLog(), tarballPath)
		if err != nil {
			t.Errorf("entry %q: %v", entry, err)

			continue
		}

		if got != "exampleapp" {
			t.Errorf("entry %q: got %q, want exampleapp", entry, got)
		}
	}
}

func TestTarballAppNameStaleArtifactIsDetectable(t *testing.T) {
	// The failure this guards: config says "exampleapp", the cached
	// tarball still carries the old domain-shaped name the daemon rejects.
	tarballPath := makeTarball(t, map[string]string{
		".nextdeploy/metadata.json": `{"app_name":"example.com"}`,
	})

	got, err := tarballAppName(shipTestLog(), tarballPath)
	if err != nil {
		t.Fatal(err)
	}

	if got == "exampleapp" {
		t.Fatal("stale name was not surfaced")
	}

	if got != "example.com" {
		t.Errorf("got %q, want example.com", got)
	}
}

func TestTarballAppNameMissingMetadata(t *testing.T) {
	tarballPath := makeTarball(t, map[string]string{"server.js": "x"})

	_, err := tarballAppName(shipTestLog(), tarballPath)
	if !errors.Is(err, errNoMetadata) {
		t.Errorf("want errNoMetadata, got %v", err)
	}
}

func TestTarballAppNameIgnoresUnrelatedMetadataJSON(t *testing.T) {
	// A nested metadata.json (e.g. inside node_modules) must not be mistaken
	// for the artifact's own — the daemon only reads the two canonical paths.
	tarballPath := makeTarball(t, map[string]string{
		"node_modules/pkg/metadata.json": `{"app_name":"not-the-app"}`,
	})

	_, err := tarballAppName(shipTestLog(), tarballPath)
	if !errors.Is(err, errNoMetadata) {
		t.Errorf("want errNoMetadata for a nested metadata.json, got %v", err)
	}
}

func TestTarballAppNameNotAnArchive(t *testing.T) {
	tarballPath := filepath.Join(t.TempDir(), "bogus.tar.gz")

	err := os.WriteFile(tarballPath, []byte("definitely not gzip"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = tarballAppName(shipTestLog(), tarballPath)
	if err == nil {
		t.Error("want an error for a non-archive")
	}
}

func TestTarballAppNameMissingFile(t *testing.T) {
	_, err := tarballAppName(shipTestLog(), filepath.Join(t.TempDir(), "absent.tar.gz"))
	if err == nil {
		t.Error("want an error for a missing file")
	}
}

func TestTarballAppNameBadMetadata(t *testing.T) {
	tarballPath := makeTarball(t, map[string]string{".nextdeploy/metadata.json": "{not json"})

	_, err := tarballAppName(shipTestLog(), tarballPath)
	if err == nil || errors.Is(err, errNoMetadata) {
		t.Errorf("want a parse error, got %v", err)
	}
}

func TestTarballAppNameSkipsEmptyAppName(t *testing.T) {
	tarballPath := makeTarball(t, map[string]string{"metadata.json": `{"app_name":""}`})

	_, err := tarballAppName(shipTestLog(), tarballPath)
	if !errors.Is(err, errNoMetadata) {
		t.Errorf("an empty app_name must not count, got %v", err)
	}
}

func TestTarballAppNameCorruptTar(t *testing.T) {
	var buf bytes.Buffer

	gzWriter := gzip.NewWriter(&buf)

	_, err := gzWriter.Write([]byte("this is gzip, but not a tar stream at all, and long enough to fail"))
	if err != nil {
		t.Fatal(err)
	}

	shipCloseForTest(t, gzWriter.Close)

	tarballPath := filepath.Join(t.TempDir(), "corrupt.tar.gz")

	err = os.WriteFile(tarballPath, buf.Bytes(), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = tarballAppName(shipTestLog(), tarballPath)
	if err == nil || errors.Is(err, errNoMetadata) {
		t.Errorf("want a tar read error, got %v", err)
	}
}
