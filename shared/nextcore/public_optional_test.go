package nextcore

import (
	"os"
	"path/filepath"
	"testing"
)

// public/ is optional in Next.js; an app without one must still deploy.
func TestFindPublicImagesWithoutPublicDir(t *testing.T) {
	dir := t.TempDir()

	images, err := findPublicImages(filepath.Join(dir, "public"), dir)
	if err != nil {
		t.Fatalf("missing public/ should not be an error: %v", err)
	}

	if len(images) != 0 {
		t.Errorf("expected no images, got %v", images)
	}
}

func TestFindPublicImagesFindsImages(t *testing.T) {
	dir := t.TempDir()

	pub := filepath.Join(dir, "public")

	err := os.MkdirAll(filepath.Join(pub, "img"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{"img/logo.png", "robots.txt"} {
		err = os.WriteFile(filepath.Join(pub, f), []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	images, err := findPublicImages(pub, dir)
	if err != nil || len(images) != 1 || images[0].PublicPath != "/img/logo.png" {
		t.Fatalf("got %v, %v", images, err)
	}
}

func TestCopyStaticAssetsWithoutPublicDir(t *testing.T) {
	t.Chdir(t.TempDir())

	err := copyStaticAssets()
	if err != nil {
		t.Fatalf("missing public/ should not be an error: %v", err)
	}
}
