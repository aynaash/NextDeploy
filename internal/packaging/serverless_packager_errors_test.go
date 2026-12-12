package packaging

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared/nextcore"
)

// A build whose required-server-files.json places the app in a subdir that
// has no server.js cannot be packaged. NewPackager must say where it looked
// and fail before it creates its temp dir, so nothing is left behind.
func TestNewPackager_UnresolvableAppLayout(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	projectRoot := t.TempDir()
	writePkgFile(t, filepath.Join(projectRoot, ".next", "standalone", "server.js"), "x")
	writePkgFile(t, filepath.Join(projectRoot, ".next", "required-server-files.json"),
		`{"relativeAppDir":"apps/web"}`)

	packager, err := NewPackager(projectRoot, testPayload(nil, nil, nil))
	if !errors.Is(err, nextcore.ErrStandaloneServerMissing) {
		t.Fatalf("err = %v, want it to wrap %v", err, nextcore.ErrStandaloneServerMissing)
	}

	if !strings.HasPrefix(err.Error(), "locate app in standalone output: ") {
		t.Errorf("err = %q, want the locate-app prefix", err)
	}

	if packager != nil {
		t.Errorf("packager = %+v, want nil on failure", packager)
	}

	entries, readErr := os.ReadDir(tmp)
	if readErr != nil {
		t.Fatal(readErr)
	}

	if len(entries) != 0 {
		t.Errorf("temp dir holds %d entries, want none: the layout check runs first", len(entries))
	}
}

func TestZipUncompressedSize_UnreadableZip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	notZip := filepath.Join(dir, "lambda.zip")
	writePkgFile(t, notZip, "this is not a zip archive")

	cases := []struct {
		name    string
		path    string
		wantErr error
	}{
		{"missing file", filepath.Join(dir, "missing.zip"), fs.ErrNotExist},
		{"not a zip", notZip, nil},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			size, err := zipUncompressedSize(testCase.path)
			if err == nil {
				t.Fatalf("size = %d, want an error", size)
			}

			if size != 0 {
				t.Errorf("size = %d, want 0 on error", size)
			}

			if !strings.HasPrefix(err.Error(), "read lambda zip "+testCase.path+": ") {
				t.Errorf("err = %q, want it to name the zip", err)
			}

			if testCase.wantErr != nil && !errors.Is(err, testCase.wantErr) {
				t.Errorf("err = %v, want it to wrap %v", err, testCase.wantErr)
			}
		})
	}
}

// filepath.Rel fails when one path is absolute and the other relative. The
// asset mappers must return that error, not an asset with a bogus key.
func TestAssetMappers_RelativePathFailure(t *testing.T) {
	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))

	mappers := map[string]func(string) (S3Asset, error){
		"public": packager.publicAsset,
		"static": packager.staticAsset,
	}

	for name, toAsset := range mappers {
		asset, err := toAsset("relative/file.js")
		if err == nil || !strings.HasPrefix(err.Error(), "relative path of relative/file.js: ") {
			t.Errorf("%s: err = %v, want the relative path error", name, err)
		}

		if asset.LocalPath != "" || asset.S3Key != "" || asset.CacheControl != "" || asset.ContentType != "" {
			t.Errorf("%s: asset = %+v, want the zero asset on error", name, asset)
		}
	}
}
