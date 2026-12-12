package packaging

import (
	"archive/zip"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// testPayload builds a payload with only the fields the packager reads.
func testPayload(ssg, isr map[string]string, static []string) *nextcore.NextCorePayload {
	var routes nextcore.RouteInfo

	routes.SSGRoutes = ssg
	routes.ISRRoutes = isr
	routes.StaticRoutes = static

	var payload nextcore.NextCorePayload

	payload.DistDir = ".next"
	payload.RouteInfo = routes

	return &payload
}

// newTestPackager creates a project with a standalone dir and a packager
// whose temp dir lives under t.TempDir().
func newTestPackager(t *testing.T, payload *nextcore.NextCorePayload) (packager *Packager, projectRoot string) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())

	projectRoot = t.TempDir()
	writePkgFile(t, filepath.Join(projectRoot, ".next", "standalone", "server.js"), "console.log(1)")

	packager, err := NewPackager(projectRoot, payload)
	if err != nil {
		t.Fatalf("NewPackager: %v", err)
	}

	t.Cleanup(packager.Cleanup)

	return packager, projectRoot
}

func TestAddPrerenderedAsset_QueuesHTMLRSCAndSegmentRSC(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(
		map[string]string{"/docs": "docs.html", "/routes": "routes.html"}, nil, nil))
	buildDir := filepath.Join(projectRoot, ".next")
	standaloneDir := filepath.Join(buildDir, "standalone")

	writePkgFile(t, filepath.Join(standaloneDir, ".next", "server", "app", "docs.html"), "<html>docs</html>")
	writePkgFile(t, filepath.Join(standaloneDir, ".next", "server", "app", "docs.rsc"), "flight-docs")
	writePkgFile(t, filepath.Join(standaloneDir, ".next", "server", "app", "docs.segments", "_tree.segment.rsc"), "tree-seg")
	writePkgFile(t, filepath.Join(standaloneDir, ".next", "server", "app", "docs.segments", "docs",
		"__PAGE__.segment.rsc"), "page-seg")
	writePkgFile(t, filepath.Join(standaloneDir, ".next", "server", "app", "docs.segments", "notes.txt"), "skip")

	// Fallback test: route files present in .next/server/app even if omitted from standalone.
	writePkgFile(t, filepath.Join(buildDir, "server", "app", "routes.html"), "<html>routes</html>")
	writePkgFile(t, filepath.Join(buildDir, "server", "app", "routes.segments", "_tree.segment.rsc"), "routes-tree")

	assets := packager.collectPrerenderedAssets()

	byKey := make(map[string]S3Asset, len(assets))
	for _, asset := range assets {
		if _, dup := byKey[asset.S3Key]; dup {
			t.Fatalf("duplicate S3Key queued: %s", asset.S3Key)
		}

		byKey[asset.S3Key] = asset
	}

	wants := map[string]string{
		"docs.html":                       "text/html; charset=utf-8",
		"docs.rsc":                        "text/x-component",
		"docs.segments/_tree.segment.rsc": "text/x-component",
		"docs.segments/docs/__PAGE__.segment.rsc": "text/x-component",
		"routes.html":                       "text/html; charset=utf-8",
		"routes.segments/_tree.segment.rsc": "text/x-component",
	}
	for key, wantCT := range wants {
		got, ok := byKey[key]
		if !ok {
			t.Errorf("missing expected S3Asset key %q; got keys=%v", key, keysOf(byKey))

			continue
		}

		if got.ContentType != wantCT {
			t.Errorf("asset %q ContentType = %q, want %q", key, got.ContentType, wantCT)
		}

		if got.CacheControl != cacheControlMustRevalidate {
			t.Errorf("asset %q CacheControl = %q", key, got.CacheControl)
		}
	}

	if len(byKey) != len(wants) {
		t.Errorf("got %d assets, want %d: %v", len(byKey), len(wants), keysOf(byKey))
	}
}

// A prerendered route handler (robots.txt, icon.png, a force-static GET) is
// <route>.body plus <route>.meta: Next serves the body from the build, so
// the Worker's cache handler needs it in R2. It was never uploaded, and the
// route was reported as a missing prerender.
func TestCollectPrerenderedAssets_QueuesRouteHandlerBody(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(
		map[string]string{"/robots.txt": "", "/icon.png": ""}, nil, nil))
	appDir := filepath.Join(projectRoot, ".next", "standalone", ".next", "server", "app")
	writePkgFile(t, filepath.Join(appDir, "robots.txt.body"), "User-Agent: *")
	writePkgFile(t, filepath.Join(appDir, "robots.txt.meta"), `{"status":200}`)
	writePkgFile(t, filepath.Join(appDir, "icon.png.body"), "\x89PNG")

	assets := packager.collectPrerenderedAssets()

	byKey := make(map[string]S3Asset, len(assets))
	for _, asset := range assets {
		byKey[asset.S3Key] = asset
	}

	for _, key := range []string{"robots.txt.body", "icon.png.body"} {
		got, ok := byKey[key]
		if !ok {
			t.Errorf("missing %q; got keys=%v", key, keysOf(byKey))

			continue
		}

		if got.ContentType != contentTypeOctetStream || got.CacheControl != cacheControlMustRevalidate {
			t.Errorf("asset %q = %+v, want octet-stream, must-revalidate", key, got)
		}
	}

	if len(byKey) != 2 {
		t.Errorf("got %d assets, want 2 (the .meta stays in the VFS): %v", len(byKey), keysOf(byKey))
	}

	_, found := packager.prerenderedRouteAssets("/robots.txt")
	if !found {
		t.Error("a route handler's body was not counted as its prerender: the deploy warns it is missing")
	}
}

func TestCollectPrerenderedAssets_DedupesRoutesAcrossSources(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(
		map[string]string{"/": "index.html"},
		map[string]string{"/": "index.html", "/blog": "blog.html"},
		[]string{"/", "/api/health"}))
	writePkgFile(t, filepath.Join(projectRoot, ".next", "server", "app", "index.html"), "<html/>")

	assets := packager.collectPrerenderedAssets()
	if len(assets) != 1 || assets[0].S3Key != "index.html" {
		t.Fatalf("assets = %+v, want only index.html", assets)
	}
}

func TestNewPackager_MissingStandalone(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())

	_, err := NewPackager(t.TempDir(), testPayload(nil, nil, nil))
	if !errors.Is(err, errStandaloneNotFound) {
		t.Fatalf("err = %v, want errStandaloneNotFound", err)
	}
}

func TestCleanup_RemovesTempDir(t *testing.T) {
	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))

	packager.Cleanup()

	_, err := os.Stat(packager.tmpDir)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp dir still present: %v", err)
	}
}

func TestPackage_CloudflareCollectsAssetsAndArtifacts(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	writePkgFile(t, filepath.Join(projectRoot, "public", "logo.svg"), "<svg/>")
	writePkgFile(t, filepath.Join(projectRoot, "public", "app.1a2b3c4d5e.js"), "x")
	writePkgFile(t, filepath.Join(projectRoot, ".next", "static", "chunks", "main.js"), "y")
	writePkgFile(t, filepath.Join(projectRoot, ".nextdeploy", "assets", "isr-tag-map.json"), "{}")

	result, err := packager.Package("cloudflare")
	if err != nil {
		t.Fatalf("Package: %v", err)
	}

	// Workers never run the Lambda zip, so Cloudflare doesn't build it.
	if result.LambdaZipPath != "" || result.LambdaZipSize != 0 {
		t.Errorf("cloudflare built a lambda zip: %+v", result)
	}

	if result.StandaloneTarPath == "" || result.StandaloneTarSize <= 0 {
		t.Errorf("standalone tar not recorded: %+v", result)
	}

	if result.SizeWarning != "" {
		t.Errorf("unexpected size warning %q", result.SizeWarning)
	}

	want := map[string]string{
		"logo.svg":                    cacheControlPublicHour,
		"app.1a2b3c4d5e.js":           cacheControlImmutable,
		"_next/static/chunks/main.js": cacheControlImmutable,
		"isr-tag-map.json":            cacheControlMustRevalidate,
	}

	got := make(map[string]string, len(result.S3Assets))
	for _, asset := range result.S3Assets {
		got[asset.S3Key] = asset.CacheControl
	}

	for key, cache := range want {
		if got[key] != cache {
			t.Errorf("asset %q cache = %q, want %q (all=%v)", key, got[key], cache, got)
		}
	}
}

// Regression: Package("aws") left LambdaZipPath empty, so the AWS deploy
// failed opening "" before anything reached Lambda.
func TestPackage_AWSRecordsTheZip(t *testing.T) {
	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))

	result, err := packager.Package("aws")
	if err != nil {
		t.Fatalf("Package: %v", err)
	}

	if result.LambdaZipPath == "" || result.LambdaZipSize <= 0 {
		t.Errorf("zip fields not set for aws: %+v", result)
	}

	if result.StandaloneTarPath == "" {
		t.Error("standalone tar missing for aws")
	}
}

// Regression: walk errors under public/ used to be swallowed, so an
// unreadable directory silently shipped a deploy without its assets.
func TestPackage_PublicWalkErrorIsReturned(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	locked := filepath.Join(projectRoot, "public", "locked")
	writePkgFile(t, filepath.Join(locked, "a.txt"), "a")

	err := os.Chmod(locked, 0o000)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G302: a directory needs its search bit back so t.TempDir cleanup can remove it.
		chmodErr := os.Chmod(locked, 0o700)
		if chmodErr != nil {
			t.Error(chmodErr)
		}
	})

	_, err = packager.Package("cloudflare")
	if err == nil || !strings.Contains(err.Error(), "collect public assets") {
		t.Fatalf("err = %v, want collect public assets error", err)
	}
}

func TestLambdaZipSizeCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		size        int64
		wantWarning bool
		wantErr     error
	}{
		{name: "small", size: 1, wantWarning: false, wantErr: nil},
		{name: "at warn threshold", size: lambdaZipWarnThresholdBytes, wantWarning: false, wantErr: nil},
		{name: "near limit", size: lambdaZipWarnThresholdBytes + 1, wantWarning: true, wantErr: nil},
		{name: "at hard limit", size: lambdaZipHardLimitBytes, wantWarning: true, wantErr: nil},
		{name: "over limit", size: lambdaZipHardLimitBytes + 1, wantWarning: false, wantErr: errLambdaZipTooLarge},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			warning, err := lambdaZipSizeCheck(testCase.size)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if (warning != "") != testCase.wantWarning {
				t.Fatalf("warning = %q, wantWarning %v", warning, testCase.wantWarning)
			}
		})
	}
}

func TestLambdaZipSizeCheck_MessageText(t *testing.T) {
	t.Parallel()

	warning, err := lambdaZipSizeCheck(210 * bytesPerMB)
	if err != nil || warning != "lambda package unzips to 210.0MB — approaching Lambda's 250MB unzipped limit" {
		t.Fatalf("warning = %q, err = %v", warning, err)
	}

	_, err = lambdaZipSizeCheck(260 * bytesPerMB)
	if err == nil || err.Error() != "lambda package unzips to 260.0MB — exceeds Lambda's 250MB unzipped limit" {
		t.Fatalf("err = %v", err)
	}
}

func TestAttachStandaloneTar_FailureLeavesFieldsEmpty(t *testing.T) {
	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))
	packager.standaloneDir = filepath.Join(t.TempDir(), "missing")

	var result PackageResult
	packager.attachStandaloneTar(&result)

	if result.StandaloneTarPath != "" || result.StandaloneTarSize != 0 {
		t.Fatalf("tar fields set on failure: %+v", result)
	}
}

func TestWalkAssetDir_MissingRoot(t *testing.T) {
	t.Parallel()

	assets, err := walkAssetDir(filepath.Join(t.TempDir(), "nope"), func(string) (S3Asset, error) {
		t.Error("toAsset must not be called")

		var zero S3Asset

		return zero, nil
	})
	if err != nil || assets != nil {
		t.Fatalf("assets = %v, err = %v", assets, err)
	}
}

var errTestAsset = errors.New("bad asset")

func TestWalkAssetDir_PropagatesCallbackError(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePkgFile(t, filepath.Join(root, "a.txt"), "a")

	_, err := walkAssetDir(root, func(string) (S3Asset, error) { return S3Asset{}, errTestAsset })
	if !errors.Is(err, errTestAsset) {
		t.Fatalf("err = %v, want errTestAsset", err)
	}
}

func TestRouteKeyAndFSPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		route, wantKey, wantFS string
	}{
		{route: "/", wantKey: "index", wantFS: "/index"},
		{route: "", wantKey: "index", wantFS: "/index"},
		{route: "/docs", wantKey: "docs", wantFS: "/docs"},
		{route: "/blog/post", wantKey: "blog/post", wantFS: "/blog/post"},
	}
	for _, testCase := range tests {
		t.Run(testCase.route, func(t *testing.T) {
			t.Parallel()

			key, fsPath := routeKeyAndFSPath(testCase.route)
			if key != testCase.wantKey || fsPath != testCase.wantFS {
				t.Fatalf("routeKeyAndFSPath(%q) = %q, %q", testCase.route, key, fsPath)
			}
		})
	}
}

func TestServerPrefixes(t *testing.T) {
	t.Parallel()

	packager := &Packager{
		projectRoot:   "/p",
		buildDir:      "/p/.next",
		standaloneDir: "/p/.next/standalone",
		app:           nextcore.StandaloneApp{Root: "", Subdir: "", Dir: "", WorkspaceRoot: ""},
		target:        "",
		publicDir:     "/p/public",
		payload:       nil,
		tmpDir:        "",
	}

	want := []string{
		"/p/.next/standalone/.next/server/app",
		"/p/.next/standalone/.next/server/pages",
		"/p/.next/server/app",
		"/p/.next/server/pages",
	}
	if got := packager.serverPrefixes(); !slices.Equal(got, want) {
		t.Fatalf("serverPrefixes = %v, want %v", got, want)
	}

	packager.buildDir = "/p/.next/standalone/.next"
	if got := packager.serverPrefixes(); len(got) != 2 {
		t.Fatalf("same dir should not be probed twice: %v", got)
	}
}

func TestMarkSeenAndAssetQueue(t *testing.T) {
	t.Parallel()

	seen := map[string]struct{}{}
	if markSeen(seen, "/a") {
		t.Fatal("first markSeen reported dup")
	}

	if !markSeen(seen, "/a") {
		t.Fatal("second markSeen did not report dup")
	}

	queue := newAssetQueue()
	asset := S3Asset{LocalPath: "x", S3Key: "k", CacheControl: "", ContentType: ""}

	if !queue.add(asset) || queue.add(asset) {
		t.Fatal("assetQueue.add did not dedupe by key")
	}

	if len(queue.assets) != 1 {
		t.Fatalf("queue has %d assets", len(queue.assets))
	}
}

func TestQueueSegments_IgnoresFileInsteadOfDir(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "docs.segments")
	writePkgFile(t, path, "not a dir")

	queue := newAssetQueue()
	queueSegments(queue, path, "docs")

	if len(queue.assets) != 0 {
		t.Fatalf("queued %v from a regular file", queue.assets)
	}
}

func TestBuildLambdaZip_ExcludesCDNFilesAndAddsBridge(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	standalone := filepath.Join(projectRoot, ".next", "standalone")
	writePkgFile(t, filepath.Join(standalone, ".next", "static", "a.js"), "static")
	writePkgFile(t, filepath.Join(standalone, ".next", "server", "app", "page.html"), "html")
	writePkgFile(t, filepath.Join(standalone, ".next", "server", "app", "page.js"), "code")
	writePkgFile(t, filepath.Join(standalone, "lib.js.map"), "map")

	zipPath := filepath.Join(t.TempDir(), "out.zip")

	size, err := packager.buildLambdaZip(zipPath)
	if err != nil {
		t.Fatalf("buildLambdaZip: %v", err)
	}

	info, err := os.Stat(zipPath)
	if err != nil || info.Size() != size {
		t.Fatalf("size = %d, stat = %v %v", size, info, err)
	}

	names := zipEntryNames(t, zipPath)
	want := []string{".next/server/app/page.js", "bridge.js", "server.js"}

	if !slices.Equal(names, want) {
		t.Fatalf("zip entries = %v, want %v", names, want)
	}
}

func TestBuildLambdaZip_NestedAppGetsBridgeBesideServerJS(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())

	// A lockfile above the project makes Next nest the app at
	// standalone/frontend, with hoisted packages at standalone/node_modules.
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	projectRoot := filepath.Join(repo, "frontend")
	standalone := filepath.Join(projectRoot, ".next", "standalone")
	writePkgFile(t, filepath.Join(projectRoot, ".next", "required-server-files.json"),
		`{"appDir":"`+projectRoot+`","relativeAppDir":"frontend","config":{"outputFileTracingRoot":"`+repo+`"}}`)
	writePkgFile(t, filepath.Join(standalone, "frontend", "server.js"), "console.log(1)")
	writePkgFile(t, filepath.Join(standalone, "frontend", ".next", "static", "a.js"), "static")
	writePkgFile(t, filepath.Join(standalone, "frontend", ".next", "server", "app", "page.html"), "html")
	writePkgFile(t, filepath.Join(standalone, "frontend", ".next", "server", "app", "page.js"), "code")
	writePkgFile(t, filepath.Join(standalone, "node_modules", "semver", "index.js"), "hoisted")
	writePkgFile(t, filepath.Join(standalone, "frontend", ".env"), "SECRET=1")

	packager, err := NewPackager(projectRoot, testPayload(nil, nil, nil))
	if err != nil {
		t.Fatalf("NewPackager: %v", err)
	}

	t.Cleanup(packager.Cleanup)

	zipPath := filepath.Join(t.TempDir(), "out.zip")

	_, err = packager.buildLambdaZip(zipPath)
	if err != nil {
		t.Fatalf("buildLambdaZip: %v", err)
	}

	names := zipEntryNames(t, zipPath)
	want := []string{
		"bridge.js",
		"frontend/.next/server/app/page.js",
		"frontend/bridge.js",
		"frontend/server.js",
		"node_modules/semver/index.js",
	}

	if !slices.Equal(names, want) {
		t.Fatalf("zip entries = %v, want %v", names, want)
	}
}

func TestBuildLambdaZip_CreateError(t *testing.T) {
	packager, _ := newTestPackager(t, testPayload(nil, nil, nil))

	_, err := packager.buildLambdaZip(filepath.Join(t.TempDir(), "missing", "out.zip"))
	if err == nil || !strings.Contains(err.Error(), "create lambda zip") {
		t.Fatalf("err = %v", err)
	}
}

func TestBuildLambdaZip_BrokenSymlinkStillFinalizes(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
	standalone := filepath.Join(projectRoot, ".next", "standalone")

	err := os.Symlink(filepath.Join(standalone, "nowhere"), filepath.Join(standalone, "a-broken"))
	if err != nil {
		t.Fatal(err)
	}

	zipPath := filepath.Join(t.TempDir(), "out.zip")

	_, err = packager.buildLambdaZip(zipPath)
	if err != nil {
		t.Fatalf("buildLambdaZip should stay best-effort, got %v", err)
	}

	if names := zipEntryNames(t, zipPath); !slices.Contains(names, "bridge.js") {
		t.Fatalf("bridge.js missing after walk error: %v", names)
	}
}

// writeZipEntriesErr runs writeLambdaZipEntries into a throwaway zip and
// returns its error.
func writeZipEntriesErr(t *testing.T, packager *Packager) error {
	t.Helper()

	var buf bytes.Buffer

	zipWriter := zip.NewWriter(&buf)
	err := packager.writeLambdaZipEntries(zipWriter)

	closeErr := zipWriter.Close()
	if closeErr != nil {
		t.Fatal(closeErr)
	}

	return err
}

var errPkgTestBridge = errors.New("bridge write failed")

func TestWriteLambdaZipEntries_NamesThePathThatStoppedTheWalk(t *testing.T) {
	tests := []struct {
		name       string
		link       func(t *testing.T, standalone string) string
		wantReason string
	}{
		{
			name: "symlink to a directory (pnpm)",
			link: func(t *testing.T, standalone string) string {
				t.Helper()
				writePkgFile(t, filepath.Join(standalone, "node_modules", ".pnpm", "next", "index.js"), "x")

				linkPath := filepath.Join(standalone, "node_modules", "next")

				err := os.Symlink(filepath.Join(standalone, "node_modules", ".pnpm", "next"), linkPath)
				if err != nil {
					t.Fatal(err)
				}

				return linkPath
			},
			wantReason: "it is a symlink to a directory (as in a pnpm node_modules tree)",
		},
		{
			name: "broken symlink",
			link: func(t *testing.T, standalone string) string {
				t.Helper()

				linkPath := filepath.Join(standalone, "a-broken")

				err := os.Symlink(filepath.Join(standalone, "nowhere"), linkPath)
				if err != nil {
					t.Fatal(err)
				}

				return linkPath
			},
			wantReason: "it is a symlink whose target cannot be read",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))
			standalone := filepath.Join(projectRoot, ".next", "standalone")
			linkPath := testCase.link(t, standalone)

			err := writeZipEntriesErr(t, packager)

			stop, ok := errors.AsType[*lambdaWalkStopError](err)
			if !ok {
				t.Fatalf("err = %v, want a *lambdaWalkStopError", err)
			}

			if stop.path != linkPath || stop.reason != testCase.wantReason {
				t.Errorf("stop = %q / %q, want %q / %q", stop.path, stop.reason, linkPath, testCase.wantReason)
			}

			warning := lambdaZipWarning(err)
			if !strings.Contains(warning, "the walk stopped at "+linkPath+" because "+testCase.wantReason) {
				t.Errorf("warning does not name the path and reason: %q", warning)
			}
		})
	}
}

func TestLambdaAddFailureReason(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "file.js")
	writePkgFile(t, regular, "x")

	fileLink := filepath.Join(dir, "file-link")

	err := os.Symlink(regular, fileLink)
	if err != nil {
		t.Fatal(err)
	}

	tests := map[string]string{
		regular:                       "it could not be added to the zip",
		filepath.Join(dir, "missing"): "it could not be added to the zip",
		fileLink:                      "it is a symlink that could not be added to the zip",
	}
	for path, want := range tests {
		if got := lambdaAddFailureReason(path); got != want {
			t.Errorf("lambdaAddFailureReason(%s) = %q, want %q", path, got, want)
		}
	}
}

func TestLambdaZipWarningWithoutWalkStop(t *testing.T) {
	t.Parallel()

	got := lambdaZipWarning(errPkgTestBridge)
	if got != "warning: lambda zip may be incomplete: "+errPkgTestBridge.Error() {
		t.Errorf("warning = %q", got)
	}
}

func TestLambdaWalkStopUnwraps(t *testing.T) {
	t.Parallel()

	stop := &lambdaWalkStopError{path: "/p", reason: "it could not be read", cause: errPkgTestBridge}
	if !errors.Is(stop, errPkgTestBridge) || stop.Error() != "walk stopped at /p: it could not be read: "+
		errPkgTestBridge.Error() {
		t.Errorf("stop = %v", stop)
	}
}

func TestShouldExcludeFromLambda(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		".next/static/chunks/a.js":   true,
		".next/server/app/page.html": true,
		".next/server/app/page.rsc":  true,
		"lib/a.js.map":               true,
		"apps/web/.next/cache/x":     true,
		".next/server/app/page.js":   false,
		"public/page.html":           false,
		"server.js":                  false,
		".env":                       true,
		".env.production":            true,
		"frontend/.env.local":        true,
		"lib/env.js":                 false,
		".envrc.example.js":          false,
	}
	for path, want := range tests {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			if got := shouldExcludeFromLambda(path); got != want {
				t.Fatalf("shouldExcludeFromLambda(%q) = %v, want %v", path, got, want)
			}
		})
	}
}

func TestAddToZip_MissingFile(t *testing.T) {
	t.Parallel()

	zipWriter := zip.NewWriter(&strings.Builder{})

	err := addToZip(zipWriter, filepath.Join(t.TempDir(), "missing"), "missing")
	if err == nil || !strings.Contains(err.Error(), "stat ") {
		t.Fatalf("err = %v", err)
	}
}

func TestAddBytesToZip_RoundTrip(t *testing.T) {
	t.Parallel()

	zipPath := filepath.Join(t.TempDir(), "bytes.zip")

	file, err := os.Create(filepath.Clean(zipPath))
	if err != nil {
		t.Fatal(err)
	}

	zipWriter := zip.NewWriter(file)

	err = addBytesToZip(zipWriter, "bridge.js", []byte("hello"))
	if err != nil {
		t.Fatalf("addBytesToZip: %v", err)
	}

	err = errors.Join(zipWriter.Close(), file.Close())
	if err != nil {
		t.Fatal(err)
	}

	if names := zipEntryNames(t, zipPath); !slices.Equal(names, []string{"bridge.js"}) {
		t.Fatalf("entries = %v", names)
	}
}

func zipEntryNames(t *testing.T, zipPath string) []string {
	t.Helper()

	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		closeErr := reader.Close()
		if closeErr != nil {
			t.Error(closeErr)
		}
	}()

	names := make([]string, 0, len(reader.File))
	for _, file := range reader.File {
		names = append(names, file.Name)
	}

	slices.Sort(names)

	return names
}

func writePkgFile(t *testing.T, path, content string) {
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

func keysOf(m map[string]S3Asset) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}

// Lambda's 250MB limit is on the unzipped package. The check compared the
// zip's own (compressed) size against it, so a package that unzips past the
// limit but compresses well passed here and failed at deploy. The sparse
// file reads as 260MB of zeros and compresses to well under 1MB.
func TestPackage_AWSChecksTheUnzippedSize(t *testing.T) {
	packager, projectRoot := newTestPackager(t, testPayload(nil, nil, nil))

	big := filepath.Join(projectRoot, ".next", "standalone", "node_modules", "big.bin")
	writePkgFile(t, big, "")

	err := os.Truncate(big, 260*bytesPerMB)
	if err != nil {
		t.Fatal(err)
	}

	_, err = packager.Package("aws")
	if !errors.Is(err, errLambdaZipTooLarge) {
		t.Fatalf("Package err = %v, want %v", err, errLambdaZipTooLarge)
	}
}
