package nextcore

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// errAssetsTestWalkFailed is a stand-in error handed to the Walk callback.
var errAssetsTestWalkFailed = errors.New("walk failed")

func TestStaticAssetTypeForExtension(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		".jpg": "image", ".jpeg": "image", ".png": "image", ".gif": "image",
		".webp": "image", ".avif": "image", ".svg": "image", ".ico": "image",
		".woff": "font", ".woff2": "font", ".ttf": "font", ".otf": "font", ".eot": "font",
		".css": "stylesheet",
		".js":  "script", ".mjs": "script", ".cjs": "script", ".jsx": "script", ".ts": "script", ".tsx": "script",
		".html": "document", ".htm": "document", ".pdf": "document", ".txt": "document",
		".md": "document", ".json": "document", ".xml": "document",
		".wasm": "other", "": "other", ".PNG": "other",
	}
	for ext, want := range cases {
		if got := staticAssetTypeForExtension(ext); got != want {
			t.Errorf("staticAssetTypeForExtension(%q) = %q, want %q", ext, got, want)
		}
	}
}

func TestNewStaticAsset(t *testing.T) {
	t.Parallel()

	got := newStaticAsset("public/Logo.PNG", "/abs/public/Logo.PNG", "/Logo.PNG", 12)

	want := StaticAsset{
		Path:         "public/Logo.PNG",
		AbsolutePath: "/abs/public/Logo.PNG",
		PublicPath:   "/Logo.PNG",
		Type:         "image",
		Extension:    ".png",
		Size:         12,
	}
	if got != want {
		t.Errorf("newStaticAsset = %+v, want %+v", got, want)
	}
}

func TestNewScannedStaticAsset(t *testing.T) {
	t.Parallel()

	got, err := newScannedStaticAsset("/proj/public", "/proj", "/", "/proj/public/img/a.svg", 3)
	if err != nil {
		t.Fatal(err)
	}

	if got.Path != filepath.Join("public", "img", "a.svg") || got.PublicPath != "/img/a.svg" || got.Type != "image" {
		t.Errorf("newScannedStaticAsset = %+v", got)
	}

	_, err = newScannedStaticAsset("relative", "/proj", "/", "/proj/x.css", 1)
	if err == nil {
		t.Error("expected an error mixing relative and absolute paths")
	}

	_, err = newScannedStaticAsset("/proj/public", "relative", "/", "/proj/public/x.css", 1)
	if err == nil {
		t.Error("expected an error for a relative project dir")
	}
}

func writeAssetTestFile(t *testing.T, path, contents string) {
	t.Helper()

	writeInterceptorTestFile(t, path, contents)
}

func TestParseStaticAssets(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()
	writeAssetTestFile(t, filepath.Join(projectDir, "public", "logo.png"), "png")
	writeAssetTestFile(t, filepath.Join(projectDir, "public", "docs", "guide.pdf"), "pdf")
	writeAssetTestFile(t, filepath.Join(projectDir, "static", "old.css"), "css")
	writeAssetTestFile(t, filepath.Join(projectDir, "build", "static", "chunks", "main.js"), "js")
	writeAssetTestFile(t, filepath.Join(projectDir, "robots.txt"), "robots")

	assets, err := ParseStaticAssets(projectDir, "build")
	if err != nil {
		t.Fatal(err)
	}

	publicPaths := make([]string, 0, len(assets.PublicDir))
	for _, asset := range assets.PublicDir {
		publicPaths = append(publicPaths, asset.PublicPath)
	}

	slices.Sort(publicPaths)

	if !slices.Equal(publicPaths, []string{"/docs/guide.pdf", "/logo.png"}) {
		t.Errorf("public paths = %v", publicPaths)
	}

	if len(assets.StaticFolder) != 1 || assets.StaticFolder[0].PublicPath != "/static/old.css" {
		t.Errorf("StaticFolder = %+v", assets.StaticFolder)
	}

	if len(assets.NextStatic) != 1 || assets.NextStatic[0].PublicPath != "/_next/static/chunks/main.js" {
		t.Errorf("NextStatic = %+v", assets.NextStatic)
	}

	wantRoot := []StaticAsset{{
		Path:         "robots.txt",
		AbsolutePath: filepath.Join(projectDir, "robots.txt"),
		PublicPath:   "/robots.txt",
		Type:         "document",
		Extension:    ".txt",
		Size:         int64(len("robots")),
	}}
	if !reflect.DeepEqual(assets.OtherAssets, wantRoot) {
		t.Errorf("OtherAssets = %+v, want %+v", assets.OtherAssets, wantRoot)
	}
}

func TestParseStaticAssets_EmptyProjectDefaultsDistDir(t *testing.T) {
	t.Parallel()

	assets, err := ParseStaticAssets(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}

	if assets.PublicDir != nil || assets.StaticFolder != nil || assets.NextStatic != nil || assets.OtherAssets != nil {
		t.Errorf("expected no assets, got %+v", assets)
	}
}

func TestScanAssetDirIfPresent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	assets, err := scanAssetDirIfPresent(filepath.Join(dir, "missing"), dir, "/", "missing")
	if err != nil || assets != nil {
		t.Fatalf("missing dir: got (%v, %v), want (nil, nil)", assets, err)
	}

	writeAssetTestFile(t, filepath.Join(dir, "present", "a.woff2"), "font")

	assets, err = scanAssetDirIfPresent(filepath.Join(dir, "present"), dir, "/fonts", "present")
	if err != nil || len(assets) != 1 || assets[0].PublicPath != "/fonts/a.woff2" {
		t.Fatalf("present dir: got (%+v, %v)", assets, err)
	}
}

func TestStaticAssetDirExists(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if !staticAssetDirExists(dir) {
		t.Error("temp dir should exist")
	}

	if staticAssetDirExists(filepath.Join(dir, "nope")) {
		t.Error("missing dir reported as existing")
	}
}

func TestScanDirectory_MissingRootIsWrapped(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "gone")

	_, err := scanDirectory(missing, t.TempDir(), "/")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want fs.ErrNotExist", err)
	}

	if !strings.Contains(err.Error(), "walk "+missing) {
		t.Errorf("error %q should name the walked directory", err)
	}
}

func TestScanRootAssets(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeAssetTestFile(t, filepath.Join(dir, "favicon.ico"), "ico")
	writeAssetTestFile(t, filepath.Join(dir, "manifest.json"), "{}")
	writeAssetTestFile(t, filepath.Join(dir, "unrelated.png"), "png")

	got := scanRootAssets(dir)

	names := make([]string, 0, len(got))
	for _, asset := range got {
		names = append(names, asset.Path+":"+asset.Type)
	}

	if !slices.Equal(names, []string{"favicon.ico:image", "manifest.json:document"}) {
		t.Errorf("scanRootAssets = %v", names)
	}
}

func TestCopyStaticAssets_CopiesPublicTree(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeAssetTestFile(t, filepath.Join(dir, "public", "img", "a.png"), "png-bytes")
	writeAssetTestFile(t, filepath.Join(dir, "public", "robots.txt"), "robots")

	err := copyStaticAssets()
	if err != nil {
		t.Fatal(err)
	}

	for rel, want := range map[string]string{"img/a.png": "png-bytes", "robots.txt": "robots"} {
		got, readErr := os.ReadFile(filepath.Clean(filepath.Join(dir, ".nextdeploy", "assets", filepath.FromSlash(rel))))
		if readErr != nil {
			t.Fatalf("read copied %s: %v", rel, readErr)
		}

		if string(got) != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
}

func TestCopyStaticAssets_DestinationBlocked(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	writeAssetTestFile(t, filepath.Join(dir, "public", "a.txt"), "a")
	// A regular file where the .nextdeploy directory should be.
	writeAssetTestFile(t, filepath.Join(dir, ".nextdeploy"), "not a dir")

	err := copyStaticAssets()
	if err == nil {
		t.Fatal("expected an error when .nextdeploy is a file")
	}
}

func TestCopyPublicAssetEntry(t *testing.T) {
	t.Parallel()

	t.Run("walk error is returned", func(t *testing.T) {
		t.Parallel()

		err := copyPublicAssetEntry("src", "dst", "src/a", nil, errAssetsTestWalkFailed)
		if !errors.Is(err, errAssetsTestWalkFailed) {
			t.Fatalf("err = %v, want %v", err, errAssetsTestWalkFailed)
		}
	})

	t.Run("directories are skipped", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}

		err = copyPublicAssetEntry(dir, filepath.Join(dir, "out"), dir, info, nil)
		if err != nil {
			t.Fatal(err)
		}

		if staticAssetDirExists(filepath.Join(dir, "out")) {
			t.Error("a directory entry must not create anything")
		}
	})

	t.Run("relative path failure", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		file := filepath.Join(dir, "a.txt")
		writeAssetTestFile(t, file, "a")

		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}

		err = copyPublicAssetEntry("relative-src", dir, file, info, nil)
		if err == nil || !strings.Contains(err.Error(), "relative path of") {
			t.Fatalf("err = %v, want relative path error", err)
		}
	})

	t.Run("destination directory blocked", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		src := filepath.Join(dir, "src")
		file := filepath.Join(src, "sub", "a.txt")
		writeAssetTestFile(t, file, "a")

		dst := filepath.Join(dir, "dst")
		writeAssetTestFile(t, filepath.Join(dst, "sub"), "file where a dir should go")

		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}

		err = copyPublicAssetEntry(src, dst, file, info, nil)
		if err == nil || !strings.Contains(err.Error(), "create directory for") {
			t.Fatalf("err = %v, want create directory error", err)
		}
	})
}

func TestCopyFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	writeAssetTestFile(t, src, "hello")

	t.Run("copies bytes", func(t *testing.T) {
		t.Parallel()

		dst := filepath.Join(t.TempDir(), "dst.txt")

		err := copyFile(src, dst)
		if err != nil {
			t.Fatal(err)
		}

		got, err := os.ReadFile(filepath.Clean(dst))
		if err != nil || string(got) != "hello" {
			t.Fatalf("copied = %q, %v", got, err)
		}
	})

	t.Run("missing source", func(t *testing.T) {
		t.Parallel()

		err := copyFile(filepath.Join(dir, "nope"), filepath.Join(t.TempDir(), "dst"))
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v, want fs.ErrNotExist", err)
		}
	})

	t.Run("destination parent missing", func(t *testing.T) {
		t.Parallel()

		err := copyFile(src, filepath.Join(t.TempDir(), "no", "such", "dst"))
		if err == nil || !strings.Contains(err.Error(), "create ") {
			t.Fatalf("err = %v, want create error", err)
		}
	})

	t.Run("source is a directory", func(t *testing.T) {
		t.Parallel()

		err := copyFile(dir, filepath.Join(t.TempDir(), "dst"))
		if err == nil || !strings.Contains(err.Error(), "copy ") {
			t.Fatalf("err = %v, want copy error", err)
		}
	})
}

func TestImageManifestFields(t *testing.T) {
	t.Parallel()

	manifest := map[string]any{"path": "a.png", "width": 640.7, "bad": 3, "height": "tall"}

	if got := imageManifestString(manifest, "path"); got != "a.png" {
		t.Errorf("imageManifestString(path) = %q", got)
	}

	if got := imageManifestString(manifest, "bad"); got != "" {
		t.Errorf("imageManifestString(bad) = %q, want empty", got)
	}

	if got := imageManifestInt(manifest, "width"); got != 640 {
		t.Errorf("imageManifestInt(width) = %d, want 640", got)
	}

	if got := imageManifestInt(manifest, "height"); got != 0 {
		t.Errorf("imageManifestInt(height) = %d, want 0", got)
	}
}

func TestParseImagesManifest(t *testing.T) {
	t.Parallel()

	projectDir, imagePath := "/proj", "img/hero.webp"

	if empty := parseImagesManifest(map[string]any{}, projectDir, ""); empty != nil {
		t.Errorf("manifest without images = %v, want nil", empty)
	}

	got := parseImagesManifest(map[string]any{
		"images": map[string]any{
			"hero": map[string]any{"path": "img/hero.webp", "format": "webp", "width": 1200.0, "height": 600.0},
			"bad":  "x",
		},
	}, "/proj", "")

	want := []ImageAsset{{
		Path:           "img/hero.webp",
		AbsolutePath:   filepath.Join(projectDir, ".next", "server", imagePath),
		PublicPath:     "/_next/image?url=img/hero.webp&w=3840&q=75",
		Format:         "webp",
		IsOptimized:    true,
		IsStaticImport: false,
		Width:          1200,
		Height:         600,
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseImagesManifest = %+v, want %+v", got, want)
	}
}

func TestParseStaticImageImports(t *testing.T) {
	t.Parallel()

	projectDir, importPath := "/proj", "assets/logo.png"

	if empty := parseStaticImageImports(map[string]any{}, projectDir); empty != nil {
		t.Errorf("manifest without imports = %v, want nil", empty)
	}

	got := parseStaticImageImports(map[string]any{
		"staticImageImports": map[string]any{
			"assets/logo.png": map[string]any{"width": 32.0, "height": 16.0},
			"assets/bad.png":  true,
		},
	}, "/proj")

	want := []ImageAsset{{
		Path:           "assets/logo.png",
		AbsolutePath:   filepath.Join(projectDir, importPath),
		PublicPath:     "assets/logo.png",
		Format:         "png",
		IsOptimized:    true,
		IsStaticImport: true,
		Width:          32,
		Height:         16,
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseStaticImageImports = %+v, want %+v", got, want)
	}
}

func TestDetectImageAssets(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()
	writeAssetTestFile(t, filepath.Join(projectDir, "public", "a.png"), "png")
	writeAssetTestFile(t, filepath.Join(projectDir, "public", "notes.txt"), "txt")

	var buildMeta NextBuildMetadata

	buildMeta.ImagesManifest = map[string]any{
		"images": map[string]any{"x": map[string]any{"path": "x.png", "format": "png"}},
	}
	buildMeta.BuildManifest = map[string]any{
		"staticImageImports": map[string]any{"y.jpg": map[string]any{}},
	}

	assets, err := detectImageAssets(&buildMeta, projectDir, "dist")
	if err != nil {
		t.Fatal(err)
	}

	if len(assets.PublicImages) != 1 || assets.PublicImages[0].PublicPath != "/a.png" {
		t.Errorf("PublicImages = %+v", assets.PublicImages)
	}

	if len(assets.OptimizedImages) != 1 || assets.OptimizedImages[0].AbsolutePath != filepath.Join(projectDir, "dist", "server", "x.png") {
		t.Errorf("OptimizedImages = %+v", assets.OptimizedImages)
	}

	if len(assets.StaticImports) != 1 || assets.StaticImports[0].Format != "jpg" {
		t.Errorf("StaticImports = %+v", assets.StaticImports)
	}
}

func TestDetectImageAssets_NoManifests(t *testing.T) {
	t.Parallel()

	var buildMeta NextBuildMetadata

	assets, err := detectImageAssets(&buildMeta, t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}

	if assets.PublicImages != nil || assets.OptimizedImages != nil || assets.StaticImports != nil {
		t.Errorf("expected empty image assets, got %+v", assets)
	}
}

func TestDetectImageAssets_PublicIsAFile(t *testing.T) {
	t.Parallel()

	projectDir := t.TempDir()
	writeAssetTestFile(t, filepath.Join(projectDir, "public"), "not a directory")

	var buildMeta NextBuildMetadata

	// Walking a regular file visits just that file; a non-image is ignored.
	assets, err := detectImageAssets(&buildMeta, projectDir, "")
	if err != nil {
		t.Fatal(err)
	}

	if assets.PublicImages != nil {
		t.Errorf("PublicImages = %+v, want nil", assets.PublicImages)
	}
}
