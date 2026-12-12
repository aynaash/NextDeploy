package packaging

import (
	"archive/zip"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// bridgeJS is the Node.js shim that the Lambda runtime executes. It:
//   - Fetches secrets from the AWS Parameters & Secrets Lambda Extension
//     (localhost:2773) and merges them into process.env before spawning
//     `node server.js`.
//   - Forwards the Lambda proxy event to the Next.js server over HTTP.
//
// Source of truth is `runtime/bridge.js` — edit there, not here.
//
//go:embed runtime/bridge.js
var bridgeJS string

type PackageResult struct {
	LambdaZipPath string
	LambdaZipSize int64
	// StandaloneTarPath is the provider-agnostic artifact: a gzipped tar of
	// the raw Next.js standalone directory, with no target-specific shims
	// baked in. AWS ignores this (it deploys LambdaZipPath directly);
	// Cloudflare extracts it before running its adapter. Empty if tar
	// creation failed (a warning is logged but packaging does not fail —
	// providers that need it will surface a clear error themselves).
	StandaloneTarPath string
	StandaloneTarSize int64
	S3Assets          []S3Asset
	SizeWarning       string
}

type S3Asset struct {
	LocalPath    string
	S3Key        string
	CacheControl string
	ContentType  string
}

const (
	bytesPerMB                  = 1024 * 1024
	lambdaZipWarnThresholdBytes = 200 * bytesPerMB
	lambdaZipHardLimitBytes     = 250 * bytesPerMB

	targetCloudflare = "cloudflare"
	targetAWS        = "aws"
	// lambdaPublicDir is where Next's standalone server.js serves public/
	// from: beside it, in the app's directory.
	lambdaPublicDir = "public"

	pkgLogName    = "packaging"
	pkgLogDisplay = "📦 PKG"
)

// walkReasonUnreadable is the lambdaWalkStopError reason for a path the walk
// could not read.
const walkReasonUnreadable = "it could not be read"

// lambdaBridgeFile is the Lambda handler module (handler "bridge.handler").
const lambdaBridgeFile = "bridge.js"

var (
	errStandaloneNotFound = errors.New("standalone directory not found")
	errLambdaZipTooLarge  = errors.New("exceeds Lambda's 250MB unzipped limit")
)

type Packager struct {
	projectRoot   string
	buildDir      string
	standaloneDir string
	// app is where Next placed the app inside standaloneDir: the root, or
	// standalone/<subdir> when Next traced from a parent directory.
	app       nextcore.StandaloneApp
	publicDir string
	payload   *nextcore.NextCorePayload
	tmpDir    string
	// target is the provider Package was called for ("aws", "cloudflare").
	target string
}

func NewPackager(projectRoot string, payload *nextcore.NextCorePayload) (*Packager, error) {
	buildDir := filepath.Join(projectRoot, payload.DistDir)
	standaloneDir := filepath.Join(buildDir, "standalone")

	_, statErr := os.Stat(standaloneDir)
	if errors.Is(statErr, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w at %s", errStandaloneNotFound, standaloneDir)
	}

	app, err := nextcore.ResolveStandaloneApp(projectRoot, payload.DistDir)
	if err != nil {
		return nil, fmt.Errorf("locate app in standalone output: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "nextdeploy-pkg-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp dir: %w", err)
	}

	return &Packager{
		projectRoot:   projectRoot,
		buildDir:      buildDir,
		standaloneDir: standaloneDir,
		app:           app,
		publicDir:     filepath.Join(projectRoot, "public"),
		payload:       payload,
		tmpDir:        tmpDir,
		target:        "",
	}, nil
}

// Cleanup removes the packager's temp directory. Failure is reported on
// stderr but never fatal: the OS reclaims the temp dir eventually.
func (p *Packager) Cleanup() {
	err := os.RemoveAll(p.tmpDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not remove packaging temp dir %s: %v\n", p.tmpDir, err)
	}
}

// Package splits the build for target. On AWS the Lambda zip is the deploy
// artifact (it is uploaded and Lambda runs it), so it must be complete: any
// failure building it is fatal. It carries public/ and the prerendered
// pages, which Next serves itself; S3 only gets what CloudFront serves from
// the bucket (.next/static) and the revalidator's tag map. Cloudflare
// uploads public/ and the prerendered pages to R2 and only size-checks the
// zip.
func (p *Packager) Package(target string) (*PackageResult, error) {
	p.target = target

	s3Assets, err := p.collectS3Assets()
	if err != nil {
		return nil, err
	}

	result := &PackageResult{
		LambdaZipPath:     "",
		LambdaZipSize:     0,
		StandaloneTarPath: "",
		StandaloneTarSize: 0,
		S3Assets:          s3Assets,
		SizeWarning:       "",
	}

	// Only AWS deploys the Lambda zip. Building it for Cloudflare cost a full
	// walk of the standalone tree, printed "lambda zip may be incomplete"
	// warnings, and held Workers apps to Lambda's 250MB limit.
	if target == targetAWS {
		zipPath := filepath.Join(p.tmpDir, "lambda.zip")

		size, zipErr := p.buildLambdaZip(zipPath)
		if zipErr != nil {
			return nil, zipErr
		}

		result.LambdaZipPath = zipPath
		result.LambdaZipSize = size

		// Lambda's 250MB limit is on the unzipped package, so that is what
		// is checked, not the (much smaller) zip.
		unzipped, unzipErr := zipUncompressedSize(zipPath)
		if unzipErr != nil {
			return nil, unzipErr
		}

		warning, sizeErr := lambdaZipSizeCheck(unzipped)
		if sizeErr != nil {
			return nil, sizeErr
		}

		result.SizeWarning = warning
	}

	p.attachStandaloneTar(result)

	return result, nil
}

// lambdaZipSizeCheck takes the unzipped size of the Lambda package and
// returns an error when it is over Lambda's hard limit and a warning string
// when it is close to it.
func lambdaZipSizeCheck(unzippedSize int64) (string, error) {
	sizeMB := float64(unzippedSize) / bytesPerMB
	if unzippedSize > lambdaZipHardLimitBytes {
		return "", fmt.Errorf("lambda package unzips to %.1fMB — %w", sizeMB, errLambdaZipTooLarge)
	}

	if unzippedSize > lambdaZipWarnThresholdBytes {
		return fmt.Sprintf("lambda package unzips to %.1fMB — approaching Lambda's 250MB unzipped limit", sizeMB), nil
	}

	return "", nil
}

// zipUncompressedSize is the total size of the files in the zip at path once
// extracted, read from its central directory.
func zipUncompressedSize(path string) (size int64, err error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return 0, fmt.Errorf("read lambda zip %s: %w", path, err)
	}

	defer func() {
		closeErr := reader.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close lambda zip: %w", closeErr))
		}
	}()

	var total uint64
	for _, file := range reader.File {
		total += file.UncompressedSize64
	}

	if total > math.MaxInt64 {
		return math.MaxInt64, nil
	}

	return int64(total), nil
}

// attachStandaloneTar builds the provider-agnostic standalone tarball. It is
// non-fatal: AWS doesn't need it. On failure the fields stay zero-valued so
// Cloudflare's DeployCompute falls back to reading standalone from disk and
// can decide how loudly to complain.
func (p *Packager) attachStandaloneTar(result *PackageResult) {
	tarPath := filepath.Join(p.tmpDir, "app.tar.gz")

	err := shared.CreateTarGz(p.standaloneDir, tarPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not tar standalone dir for portable artifact: %v\n", err)

		return
	}

	info, statErr := os.Stat(tarPath)
	if statErr != nil {
		return
	}

	result.StandaloneTarPath = tarPath
	result.StandaloneTarSize = info.Size()
}

func (p *Packager) collectS3Assets() ([]S3Asset, error) {
	var assets []S3Asset

	// 1. public/. On AWS it ships in the Lambda zip instead: CloudFront only
	// serves /_next/static/* from the bucket, so a root-level copy is never
	// read, and Next must serve public/ after middleware.
	if p.target != targetAWS {
		publicAssets, err := walkAssetDir(p.publicDir, p.publicAsset)
		if err != nil {
			return nil, fmt.Errorf("collect public assets: %w", err)
		}

		assets = publicAssets
	}

	// 2. .next/static/.
	staticAssets, err := walkAssetDir(filepath.Join(p.buildDir, "static"), p.staticAsset)
	if err != nil {
		return nil, fmt.Errorf("collect static assets: %w", err)
	}

	assets = append(assets, staticAssets...)

	// 3. Prerendered routes. On AWS nothing reads them from S3: Next serves
	// them from the zip.
	if p.target != targetAWS {
		assets = append(assets, p.collectPrerenderedAssets()...)
	}

	// 4. ISR Tag Map (if enabled/built).
	tagMapPath := filepath.Join(p.projectRoot, ".nextdeploy", "assets", "isr-tag-map.json")

	_, statErr := os.Stat(tagMapPath)
	if statErr == nil {
		assets = append(assets, S3Asset{
			LocalPath:    tagMapPath,
			S3Key:        "isr-tag-map.json",
			CacheControl: cacheControlMustRevalidate,
			ContentType:  "application/json",
		})
	}

	return assets, nil
}

// publicAsset maps a file under public/ to its CDN asset.
func (p *Packager) publicAsset(path string) (S3Asset, error) {
	rel, err := filepath.Rel(p.publicDir, path)
	if err != nil {
		return S3Asset{}, fmt.Errorf("relative path of %s: %w", path, err)
	}

	return S3Asset{
		LocalPath:    path,
		S3Key:        rel,
		CacheControl: cacheControlForPublicFile(rel),
		ContentType:  mimeForExt(filepath.Ext(path)),
	}, nil
}

// staticAsset maps a file under .next/static/ to its immutable CDN asset.
func (p *Packager) staticAsset(path string) (S3Asset, error) {
	rel, err := filepath.Rel(p.buildDir, path)
	if err != nil {
		return S3Asset{}, fmt.Errorf("relative path of %s: %w", path, err)
	}

	return S3Asset{
		LocalPath:    path,
		S3Key:        filepath.Join("_next", rel),
		CacheControl: cacheControlImmutable,
		ContentType:  mimeForExt(filepath.Ext(path)),
	}, nil
}

// walkAssetDir turns every regular file under root into an S3Asset via
// toAsset. A missing root yields no assets and no error; any walk error is
// returned so a partially-read tree never silently ships as complete.
func walkAssetDir(root string, toAsset func(path string) (S3Asset, error)) ([]S3Asset, error) {
	if !pathExists(root) {
		return nil, nil
	}

	var assets []S3Asset

	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() {
			return walkErr
		}

		asset, assetErr := toAsset(path)
		if assetErr != nil {
			return assetErr
		}

		assets = append(assets, asset)

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", root, err)
	}

	return assets, nil
}

// pathExists reports whether path can be stat'd.
func pathExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// collectPrerenderedAssets queues the prerendered HTML/RSC for every route.
//
// Three separate sources can declare a prerendered HTML for a route:
//   - StaticRoutes: routes-manifest.json's staticRoutes (mostly Pages
//     Router; in App Router this is often just /_app, /_error).
//   - SSGRoutes:    prerender-manifest.json entries with no revalidate
//     window (Next 16 App Router default for fully-static pages).
//   - ISRRoutes:    prerender-manifest.json entries with a revalidate
//     window.
//
// Iterating only the first two missed App Router landing pages — the
// manifest then claimed an SSG entry the runtime tried to fetch from
// R2 but the packager never uploaded, producing a silent fall-through
// to the compiled-module dispatch path (which can't invoke an App
// Router page). Dedupe by route so a path isn't stat'd and queued twice.
//
// Only prerender-manifest routes (SSG/ISR) are *expected* to have HTML
// on disk. routes-manifest staticRoutes also lists every non-dynamic
// path — route handlers, metadata routes (icon.png, sitemap.xml) and
// dynamically rendered pages — so a missing file there is normal and
// must not warn. Queue prerender-manifest routes first so the
// "expected" routes win the dedupe.
func (p *Packager) collectPrerenderedAssets() []S3Asset {
	seen := make(map[string]struct{})

	var assets []S3Asset

	for _, route := range p.expectedPrerenderedRoutes() {
		if markSeen(seen, route) {
			continue
		}

		routeAssets, htmlFound := p.prerenderedRouteAssets(route)
		if !htmlFound {
			p.warnMissingPrerender(route)
		}

		assets = append(assets, routeAssets...)
	}

	for _, route := range p.payload.RouteInfo.StaticRoutes {
		if markSeen(seen, route) {
			continue
		}

		routeAssets, _ := p.prerenderedRouteAssets(route)
		assets = append(assets, routeAssets...)
	}

	return assets
}

// expectedPrerenderedRoutes lists the SSG then ISR routes: the ones whose
// HTML must exist on disk.
func (p *Packager) expectedPrerenderedRoutes() []string {
	routeInfo := p.payload.RouteInfo

	routes := make([]string, 0, len(routeInfo.SSGRoutes)+len(routeInfo.ISRRoutes))
	for route := range routeInfo.SSGRoutes {
		routes = append(routes, route)
	}

	for route := range routeInfo.ISRRoutes {
		routes = append(routes, route)
	}

	return routes
}

// markSeen records route in seen and reports whether it was already there.
func markSeen(seen map[string]struct{}, route string) bool {
	if _, dup := seen[route]; dup {
		return true
	}

	seen[route] = struct{}{}

	return false
}

func (p *Packager) warnMissingPrerender(routePath string) {
	prefixes := p.serverPrefixes()
	shared.PackageLogger(pkgLogName, pkgLogDisplay).Warn(
		"Prerendered HTML missing for route %s — looked under %s and %s. "+
			"The runtime will fall through to the live dispatcher.",
		routePath, prefixes[0], prefixes[1])
}

// routeKeyAndFSPath maps a route to its R2 key base and on-disk probe path.
//
// Root route "/" maps to index.html — both for the R2 key and for
// locating the on-disk file. filepath.Join(prefix, "/") collapses to
// just `prefix`, which would make us look for `.next/server/app.html`
// (doesn't exist) instead of `.next/server/app/index.html`. We
// normalize routePath to "/index" for the FS probe but keep the R2
// key at "index.html" — the runtime's lookup pulls it by R2 key.
func routeKeyAndFSPath(routePath string) (keyBase, fsPath string) {
	keyBase = strings.TrimPrefix(routePath, "/")
	if keyBase == "" {
		keyBase = "index"
	}

	fsPath = routePath
	if fsPath == "/" || fsPath == "" {
		fsPath = "/index"
	}

	return keyBase, fsPath
}

// serverPrefixes returns the server/app and server/pages dirs to probe.
// Both standalone/.next and buildDir (.next) are checked so prerendered
// .html, .rsc, and Next.js 16 .segments/**/*.segment.rsc files are always
// packaged.
func (p *Packager) serverPrefixes() []string {
	nextDirs := []string{filepath.Join(p.appDir(), ".next")}
	if p.buildDir != "" && filepath.Clean(p.buildDir) != filepath.Clean(nextDirs[0]) {
		nextDirs = append(nextDirs, p.buildDir)
	}

	routers := []string{"app", "pages"}

	prefixes := make([]string, 0, len(nextDirs)*len(routers))
	for _, nextDir := range nextDirs {
		for _, router := range routers {
			prefixes = append(prefixes, filepath.Join(nextDir, "server", router))
		}
	}

	return prefixes
}

// assetQueue collects assets for one route, deduplicated by S3 key.
type assetQueue struct {
	keys   map[string]struct{}
	assets []S3Asset
}

func newAssetQueue() *assetQueue {
	return &assetQueue{keys: make(map[string]struct{}), assets: nil}
}

// add queues asset unless its key is already queued; it reports whether
// the asset was added.
func (q *assetQueue) add(asset S3Asset) bool {
	if _, exists := q.keys[asset.S3Key]; exists {
		return false
	}

	q.keys[asset.S3Key] = struct{}{}
	q.assets = append(q.assets, asset)

	return true
}

// prerenderedRouteAssets returns the prerendered files for routePath and
// whether its prerender (HTML, or a route handler's body) was found on disk.
func (p *Packager) prerenderedRouteAssets(routePath string) ([]S3Asset, bool) {
	keyBase, fsRoutePath := routeKeyAndFSPath(routePath)
	queue := newAssetQueue()
	htmlFound := false

	for _, prefix := range p.serverPrefixes() {
		if queueRouteFiles(queue, filepath.Join(prefix, fsRoutePath), keyBase, routePath) {
			htmlFound = true
		}
	}

	return queue.assets, htmlFound
}

// queueRouteFiles queues the .html, .rsc and .segments/*.rsc files that sit
// next to serverPath, and the .body of a prerendered route handler. It
// reports whether the route's prerender (its HTML or body) exists.
func queueRouteFiles(queue *assetQueue, serverPath, keyBase, routePath string) bool {
	htmlFound := false
	htmlPath := serverPath + ".html"

	_, htmlErr := os.Stat(htmlPath)
	if htmlErr == nil {
		added := queue.add(S3Asset{
			LocalPath:    htmlPath,
			S3Key:        keyBase + ".html",
			CacheControl: cacheControlMustRevalidate,
			ContentType:  contentTypeHTML,
		})
		if added {
			shared.PackageLogger(pkgLogName, pkgLogDisplay).Debug(
				"Prerendered HTML queued: %s → %s", routePath, keyBase+".html")
		}

		htmlFound = true
	}

	rscPath := serverPath + ".rsc"

	_, rscErr := os.Stat(rscPath)
	if rscErr == nil {
		queue.add(S3Asset{
			LocalPath:    rscPath,
			S3Key:        keyBase + ".rsc",
			CacheControl: cacheControlMustRevalidate,
			ContentType:  contentTypeRSC,
		})
	}

	queueSegments(queue, serverPath+".segments", keyBase)

	// A prerendered route handler (robots.txt, icon.png, a force-static
	// GET) is <route>.body plus <route>.meta. Next serves the body from the
	// build; the Worker's cache handler reads it from R2 (the .meta is in
	// the VFS).
	bodyPath := serverPath + ".body"

	_, bodyErr := os.Stat(bodyPath)
	if bodyErr == nil {
		queue.add(S3Asset{
			LocalPath:    bodyPath,
			S3Key:        keyBase + ".body",
			CacheControl: cacheControlMustRevalidate,
			ContentType:  contentTypeOctetStream,
		})

		htmlFound = true
	}

	return htmlFound
}

// queueSegments queues every *.rsc under segmentsDir (Next.js 16 segment
// prefetch files). A missing dir is normal; a walk error is logged and the
// files found so far stay queued.
func queueSegments(queue *assetQueue, segmentsDir, keyBase string) {
	info, statErr := os.Stat(segmentsDir)
	if statErr != nil || !info.IsDir() {
		return
	}

	err := filepath.WalkDir(segmentsDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}

		if !strings.HasSuffix(entry.Name(), ".rsc") {
			return nil
		}

		rel, relErr := filepath.Rel(segmentsDir, path)
		if relErr != nil {
			return fmt.Errorf("relative path of %s: %w", path, relErr)
		}

		queue.add(S3Asset{
			LocalPath:    path,
			S3Key:        keyBase + ".segments/" + filepath.ToSlash(rel),
			CacheControl: cacheControlMustRevalidate,
			ContentType:  contentTypeRSC,
		})

		return nil
	})
	if err != nil {
		shared.PackageLogger(pkgLogName, pkgLogDisplay).Warn(
			"Could not read segment files under %s: %v", segmentsDir, err)
	}
}

// buildLambdaZip writes the Lambda deployment zip and returns its size.
// On AWS the zip is what Lambda runs, so a file that could not be added is
// an error. Elsewhere (Cloudflare only size-checks it) adding the standalone
// files is best-effort: a failure part-way is reported on stderr and the zip
// is still finalized. Failing to create, finalize or stat the zip is always
// returned as an error.
func (p *Packager) buildLambdaZip(zipPath string) (size int64, err error) {
	file, err := os.Create(filepath.Clean(zipPath))
	if err != nil {
		return 0, fmt.Errorf("create lambda zip: %w", err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close lambda zip: %w", closeErr))
		}
	}()

	zipWriter := zip.NewWriter(file)

	writeErr := p.writeLambdaZipEntries(zipWriter)
	if writeErr != nil {
		if p.target == targetAWS {
			return 0, fmt.Errorf("build lambda zip: %w", writeErr)
		}

		fmt.Fprintln(os.Stderr, lambdaZipWarning(writeErr))
	}

	err = zipWriter.Close()
	if err != nil {
		return 0, fmt.Errorf("finalize lambda zip: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat lambda zip: %w", err)
	}

	return info.Size(), nil
}

// lambdaWalkStopError records the path that stopped the standalone walk for the
// Lambda zip, and why. Files after it in walk order are not in the zip.
type lambdaWalkStopError struct {
	path   string
	reason string
	cause  error
}

func (e *lambdaWalkStopError) Error() string {
	return fmt.Sprintf("walk stopped at %s: %s: %v", e.path, e.reason, e.cause)
}

func (e *lambdaWalkStopError) Unwrap() error { return e.cause }

// lambdaZipWarning is the stderr line printed when the Lambda zip could not
// be written completely. It names the path that stopped the walk and why.
func lambdaZipWarning(err error) string {
	stop, ok := errors.AsType[*lambdaWalkStopError](err)
	if !ok {
		return fmt.Sprintf("warning: lambda zip may be incomplete: %v", err)
	}

	return fmt.Sprintf("warning: lambda zip may be incomplete: the walk stopped at %s because %s (%v); "+
		"files after it were not added, so the size check measures a smaller zip", stop.path, stop.reason, stop.cause)
}

// lambdaAddFailureReason explains why addToZip failed for path, in the terms
// a user can act on. A pnpm node_modules tree is full of symlinks to
// directories, and addToZip only stores regular files.
func lambdaAddFailureReason(path string) string {
	linkInfo, err := os.Lstat(path)
	if err != nil || linkInfo.Mode()&os.ModeSymlink == 0 {
		return "it could not be added to the zip"
	}

	targetInfo, err := os.Stat(path)

	switch {
	case err != nil:
		return "it is a symlink whose target cannot be read"
	case targetInfo.IsDir():
		return "it is a symlink to a directory (as in a pnpm node_modules tree)"
	default:
		return "it is a symlink that could not be added to the zip"
	}
}

// writeLambdaZipEntries adds the standalone tree (minus CDN-served files)
// and the bridge shim. The bridge is added even if the walk failed. A walk
// failure is a *lambdaWalkStopError naming the path that stopped it.
func (p *Packager) writeLambdaZipEntries(zipWriter *zip.Writer) error {
	walkErr := filepath.Walk(p.standaloneDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return &lambdaWalkStopError{path: path, reason: walkReasonUnreadable, cause: err}
		}

		if info.IsDir() {
			return nil
		}

		rel, relErr := filepath.Rel(p.standaloneDir, path)
		if relErr != nil {
			return &lambdaWalkStopError{path: path, reason: "its path is not inside the standalone dir", cause: relErr}
		}

		if p.excludeFromZip(p.appRelative(rel)) {
			return nil
		}

		addErr := addToZip(zipWriter, path, rel)
		if addErr != nil {
			return &lambdaWalkStopError{path: path, reason: lambdaAddFailureReason(path), cause: addErr}
		}

		return nil
	})
	if walkErr != nil {
		walkErr = fmt.Errorf("add standalone files: %w", walkErr)
	}

	return errors.Join(walkErr, p.addLambdaPublic(zipWriter), p.addLambdaCacheLink(zipWriter),
		p.addLambdaBridge(zipWriter))
}

// lambdaNextCacheTarget is where .next/cache points on AWS. Lambda's code
// directory is read-only and /tmp is the only writable path, so Next's image
// and fetch caches (and ISR's data cache) live there, per sandbox. bridge.js
// creates the directory before server.js starts (NEXT_CACHE_DIR).
const lambdaNextCacheTarget = "/tmp/nextdeploy-next-cache"

// symlinkMode is a zip entry's mode for a symbolic link.
const symlinkMode = os.ModeSymlink | 0o777

// addLambdaCacheLink adds <app>/.next/cache as a symlink to
// lambdaNextCacheTarget on AWS. Lambda keeps symlinks from the zip.
func (p *Packager) addLambdaCacheLink(zipWriter *zip.Writer) error {
	if p.target != targetAWS {
		return nil
	}

	header := &zip.FileHeader{Name: filepath.ToSlash(filepath.Join(p.app.Subdir, ".next", "cache")), Method: zip.Store}
	header.SetMode(symlinkMode)

	writer, err := zipWriter.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("zip entry .next/cache: %w", err)
	}

	_, err = writer.Write([]byte(lambdaNextCacheTarget))
	if err != nil {
		return fmt.Errorf("write zip entry .next/cache: %w", err)
	}

	return nil
}

// excludeFromZip reports whether an app-relative standalone path stays out
// of the zip. AWS keeps the prerendered .html/.rsc (Next serves them; nothing
// reads an S3 copy) and replaces any public/ in the standalone tree with the
// project's own (addLambdaPublic), so a stale copy never wins.
func (p *Packager) excludeFromZip(appRel string) bool {
	if p.target != targetAWS {
		return shouldExcludeFromLambda(appRel)
	}

	if strings.HasPrefix(filepath.ToSlash(appRel), lambdaPublicDir+"/") {
		return true
	}

	return shouldExcludeFromAWSLambda(appRel)
}

// addLambdaPublic adds the project's public/ beside server.js on AWS, where
// Next serves it after middleware runs, exactly as `next start` does.
// Dotfiles are kept: Next itself answers 404 for them. Dotenv files never
// ship (isDotenvFile).
func (p *Packager) addLambdaPublic(zipWriter *zip.Writer) error {
	if p.target != targetAWS || !pathExists(p.publicDir) {
		return nil
	}

	zipDir := filepath.Join(p.app.Subdir, lambdaPublicDir)

	err := filepath.Walk(p.publicDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return &lambdaWalkStopError{path: path, reason: walkReasonUnreadable, cause: walkErr}
		}

		if info.IsDir() || isDotenvFile(path) {
			return nil
		}

		rel, relErr := filepath.Rel(p.publicDir, path)
		if relErr != nil {
			return &lambdaWalkStopError{path: path, reason: "its path is not inside public/", cause: relErr}
		}

		addErr := addToZip(zipWriter, path, filepath.ToSlash(filepath.Join(zipDir, rel)))
		if addErr != nil {
			return &lambdaWalkStopError{path: path, reason: lambdaAddFailureReason(path), cause: addErr}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("add public files: %w", err)
	}

	return nil
}

// addLambdaBridge adds bridge.js beside the app's server.js, which it starts
// from its own directory. The Lambda handler stays bridge.handler: when the
// app is nested, a root bridge.js re-exports the nested one.
func (p *Packager) addLambdaBridge(zipWriter *zip.Writer) error {
	if !p.app.Nested() {
		return addBytesToZip(zipWriter, lambdaBridgeFile, []byte(bridgeJS))
	}

	nested := filepath.ToSlash(filepath.Join(p.app.Subdir, lambdaBridgeFile))
	shim := fmt.Sprintf("// Next.js placed the app at %s; its bridge starts server.js there.\n"+
		"module.exports = require(%q);\n", filepath.ToSlash(p.app.Subdir), "./"+nested)

	return errors.Join(
		addBytesToZip(zipWriter, nested, []byte(bridgeJS)),
		addBytesToZip(zipWriter, lambdaBridgeFile, []byte(shim)),
	)
}

// appDir is the app's directory in the standalone tree; the standalone root
// when no layout was resolved.
func (p *Packager) appDir() string {
	if p.app.Dir == "" {
		return p.standaloneDir
	}

	return p.app.Dir
}

// appRelative turns a path relative to the standalone root into one relative
// to the app, so app paths like .next/static/ match in a nested layout too.
// Paths outside the app (hoisted node_modules) are returned unchanged.
func (p *Packager) appRelative(rel string) string {
	if !p.app.Nested() {
		return rel
	}

	prefix := filepath.ToSlash(p.app.Subdir) + "/"
	if after, ok := strings.CutPrefix(filepath.ToSlash(rel), prefix); ok {
		return after
	}

	return rel
}

// shouldExcludeFromAWSLambda is the AWS zip filter: secrets, the CDN-served
// .next/static, source maps and the build cache stay out; prerendered pages
// stay in.
func shouldExcludeFromAWSLambda(relPath string) bool {
	return isDotenvFile(relPath) ||
		strings.HasPrefix(relPath, ".next/static/") ||
		strings.HasSuffix(relPath, ".js.map") ||
		strings.HasPrefix(relPath, ".next/cache/") ||
		strings.Contains(relPath, "/.next/cache/")
}

func shouldExcludeFromLambda(relPath string) bool {
	if isDotenvFile(relPath) {
		return true
	}

	if strings.HasPrefix(relPath, ".next/static/") {
		return true
	}

	if strings.HasSuffix(relPath, ".html") && strings.HasPrefix(relPath, ".next/server/") {
		return true
	}

	if strings.HasSuffix(relPath, ".rsc") && strings.HasPrefix(relPath, ".next/server/") {
		return true
	}

	if strings.HasSuffix(relPath, ".js.map") {
		return true
	}

	if strings.Contains(relPath, "/.next/cache/") {
		return true
	}

	return false
}

// isDotenvFile reports whether relPath is a dotenv file (.env, .env.local,
// .env.production...). Next copies them into the standalone output, but they
// hold secrets: the deploy pushes their values to the provider's secret store
// and the bridge passes them to server.js, so they never belong in the zip.
func isDotenvFile(relPath string) bool {
	base := filepath.Base(relPath)

	return base == ".env" || strings.HasPrefix(base, ".env.")
}

func addToZip(zipWriter *zip.Writer, path, relPath string) (err error) {
	cleanPath := filepath.Clean(path)

	info, err := os.Stat(cleanPath)
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}

	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return fmt.Errorf("zip header for %s: %w", path, err)
	}

	header.Name = relPath
	header.Method = zip.Deflate

	writer, err := zipWriter.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("zip entry %s: %w", relPath, err)
	}

	file, err := os.Open(cleanPath)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", path, closeErr))
		}
	}()

	_, err = io.Copy(writer, file)
	if err != nil {
		return fmt.Errorf("copy %s into zip: %w", path, err)
	}

	return nil
}

func addBytesToZip(zipWriter *zip.Writer, name string, data []byte) error {
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}

	writer, err := zipWriter.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("zip entry %s: %w", name, err)
	}

	_, err = writer.Write(data)
	if err != nil {
		return fmt.Errorf("write zip entry %s: %w", name, err)
	}

	return nil
}
