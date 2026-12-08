package packaging

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Regression: on AWS public/ went to the bucket root, which CloudFront never
// reads (only /_next/* and /assets/* went to S3), and the zip had no
// public/, so /robots.txt and /favicon.ico were 404. Prerendered pages were
// stripped from the zip, though nothing on AWS reads the S3 copies.
func TestPackage_AWSZipCarriesPublicAndPrerender(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(map[string]string{"/docs": "docs.html"}, nil, nil))
	standalone := filepath.Join(projectRoot, ".next", "standalone")
	writePkgFile(t, filepath.Join(projectRoot, "public", "robots.txt"), "User-agent: *")
	writePkgFile(t, filepath.Join(projectRoot, "public", "img", "logo.png"), "png")
	writePkgFile(t, filepath.Join(projectRoot, "public", ".well-known", "security.txt"), "x")
	writePkgFile(t, filepath.Join(projectRoot, "public", ".env"), "SECRET=1")
	writePkgFile(t, filepath.Join(standalone, "public", "stale.txt"), "old copy")
	writePkgFile(t, filepath.Join(standalone, ".next", "server", "app", "docs.html"), "<html>")
	writePkgFile(t, filepath.Join(standalone, ".next", "server", "app", "docs.rsc"), "flight")
	writePkgFile(t, filepath.Join(standalone, ".next", "static", "chunks", "a.js"), "js")
	writePkgFile(t, filepath.Join(projectRoot, ".next", "static", "chunks", "a.js"), "js")
	writePkgFile(t, filepath.Join(standalone, ".env.production"), "SECRET=1")

	result, err := packager.Package("aws")
	if err != nil {
		t.Fatalf("Package: %v", err)
	}

	names := zipEntryNames(t, result.LambdaZipPath)
	for _, want := range []string{
		"public/robots.txt", "public/img/logo.png", "public/.well-known/security.txt",
		".next/server/app/docs.html", ".next/server/app/docs.rsc", "server.js", "bridge.js",
	} {
		if !slices.Contains(names, want) {
			t.Errorf("zip lacks %s: %v", want, names)
		}
	}

	for _, banned := range []string{"public/.env", "public/stale.txt", ".env.production", ".next/static/chunks/a.js"} {
		if slices.Contains(names, banned) {
			t.Errorf("zip has %s", banned)
		}
	}

	keys := make([]string, 0, len(result.S3Assets))
	for _, asset := range result.S3Assets {
		keys = append(keys, asset.S3Key)
	}

	if !slices.Equal(keys, []string{"_next/static/chunks/a.js"}) {
		t.Errorf("S3 keys = %v, want only _next/static", keys)
	}
}

// Cloudflare keeps uploading public/ and prerendered pages to R2.
func TestPackage_CloudflareStillUploadsPublic(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	writePkgFile(t, filepath.Join(projectRoot, "public", "robots.txt"), "x")

	result, err := packager.Package("cloudflare")
	if err != nil {
		t.Fatal(err)
	}

	if len(result.S3Assets) != 1 || result.S3Assets[0].S3Key != "robots.txt" {
		t.Errorf("S3 assets = %+v", result.S3Assets)
	}
}

// The AWS zip is the deploy artifact: a file that cannot be added fails the
// package instead of shipping a partial app.
func TestPackage_AWSPartialZipIsFatal(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	broken := filepath.Join(projectRoot, ".next", "standalone", "a-broken")

	err := os.Symlink(filepath.Join(projectRoot, "nowhere"), broken)
	if err != nil {
		t.Fatal(err)
	}

	_, err = packager.Package("aws")
	if err == nil || !strings.Contains(err.Error(), "build lambda zip") {
		t.Fatalf("err = %v, want the zip build error", err)
	}
}

// Regression: Next's image and fetch caches write under .next/cache, which
// is read-only on Lambda (EACCES on every optimized image). The zip links it
// into /tmp.
func TestPackage_AWSLinksNextCacheIntoTmp(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	writePkgFile(t, filepath.Join(projectRoot, ".next", "standalone", ".next", "cache", "images", "old"), "x")

	result, err := packager.Package("aws")
	if err != nil {
		t.Fatal(err)
	}

	reader, err := zip.OpenReader(result.LambdaZipPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		closeErr := reader.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	})

	var found bool

	for _, file := range reader.File {
		if strings.HasPrefix(file.Name, ".next/cache/") {
			t.Errorf("build cache shipped: %s", file.Name)
		}

		if file.Name != ".next/cache" {
			continue
		}

		found = true

		if file.Mode()&os.ModeSymlink == 0 {
			t.Errorf(".next/cache mode = %v, want a symlink", file.Mode())
		}

		body, openErr := file.Open()
		if openErr != nil {
			t.Fatal(openErr)
		}

		target, readErr := io.ReadAll(body)
		if readErr != nil || string(target) != "/tmp/nextdeploy-next-cache" {
			t.Errorf("link target = %q, %v", target, readErr)
		}
	}

	if !found {
		t.Error("no .next/cache link in the zip")
	}
}

func TestShouldExcludeFromAWSLambda(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]bool{
		".env":                         true,
		".next/static/x.js":            true,
		"a.js.map":                     true,
		".next/cache/images/x":         true,
		"node_modules/x/.next/cache/y": true,
		".next/server/app/index.html":  false,
		".next/server/app/index.rsc":   false,
		".next/server/app/page.js":     false,
	} {
		if got := shouldExcludeFromAWSLambda(path); got != want {
			t.Errorf("shouldExcludeFromAWSLambda(%q) = %v, want %v", path, got, want)
		}
	}
}
