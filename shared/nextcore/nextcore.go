// Package nextcore introspects Next.js projects, build manifests, routes, and static assets.
package nextcore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	sharedfs "github.com/aynaash/nextdeploy/v2/shared/fs"
	"github.com/aynaash/nextdeploy/v2/shared/git"
)

// Standard paths generated and read by NextDeploy's build metadata pipeline.
const (
	BuildLockFileName = ".nextdeploy/build.lock"
	MetadataFileName  = ".nextdeploy/metadata.json"
	AssetsOutputDir   = ".nextdeploy/assets"
	PublicDir         = "public"
)

// nextcoreDefaultDistDir is the Next.js build output directory used when
// next.config does not set distDir.
const nextcoreDefaultDistDir = ".next"

// Permissions for everything nextcore writes under .nextdeploy/.
const (
	nextdeployOutputDirPerm  os.FileMode = 0o750
	nextdeployOutputFilePerm os.FileMode = 0o600
)

// NextCoreLogger is the package-level logger for nextcore operations.
//
//nolint:gochecknoglobals // shared, exported package logger used by every file in nextcore.
var NextCoreLogger = shared.PackageLogger("nextcore", "📦 NEXTCORE")

// Errors returned by ValidateBuildState when the previous build cannot be reused.
var (
	errBuildLockCommitMismatch = errors.New("git commit mismatch")
	errBuildLockDirtyMismatch  = errors.New("working directory is dirty but build lock expects clean state")
	errBuildConfigChanged      = errors.New(
		"config changed since last build (app, target, cdn, or GoSidecar settings) — rebuilding")
)

// errUnsupportedPackageManager is returned by buildCommand for an unknown package manager.
var errUnsupportedPackageManager = errors.New("unsupported package manager")

// GenerateMetadata runs `next build`, reads the emitted manifests, and writes
// .nextdeploy/metadata.json and .nextdeploy/build.lock.
func GenerateMetadata() (metadata NextCorePayload, err error) {
	return runMetadataPipeline(runNextBuildForMetadata)
}

// RefreshMetadata regenerates .nextdeploy/metadata.json and build.lock from
// the existing Next.js build output without re-running `next build`. Falls
// back to a full build if the existing output has no BUILD_ID.
func RefreshMetadata() (metadata NextCorePayload, err error) {
	return runMetadataPipeline(reuseExistingBuildMetadata)
}

// metadataProject is what the metadata pipeline knows about the project
// before it looks at any build output.
type metadataProject struct {
	cfg            *config.NextDeployConfig
	cwd            string
	nextConfig     *NextConfig
	features       *DetectedFeatures
	packageManager string
}

// buildMetadataSource produces the Next.js build manifests for a project,
// either by running `next build` or by reading an existing build.
type buildMetadataSource func(project metadataProject) (*NextBuildMetadata, error)

// metadataPayloadInputs carries everything buildMetadataPayload projects into
// the final NextCorePayload.
type metadataPayloadInputs struct {
	project          metadataProject
	buildMeta        *NextBuildMetadata
	routeInfo        *RouteInfo
	imagesAssets     *ImageAssets
	middlewareConfig *MiddlewareConfig
	proxyConfig      *MiddlewareConfig
	staticAssets     *StaticAssets
	outputMode       OutputMode
	gitCommit        string
}

func runMetadataPipeline(source buildMetadataSource) (NextCorePayload, error) {
	// Fingerprint the uncommitted changes before the build reads them, so an
	// edit made while it runs is seen as a change by the next ship.
	dirtyHash := treeFingerprintOrUnknown(context.Background())

	project, err := loadMetadataProject()
	if err != nil {
		return NextCorePayload{}, err
	}

	// The build below rewrites the output the old lock vouches for.
	err = invalidateBuildLock()
	if err != nil {
		return NextCorePayload{}, err
	}

	inputs, err := collectMetadataInputs(project, source)
	if err != nil {
		return NextCorePayload{}, err
	}

	inputs.gitCommit, err = resolveReleaseCommit()
	if err != nil {
		return NextCorePayload{}, err
	}

	err = copyStaticAssets()
	if err != nil {
		NextCoreLogger.Error("Failed to copy static assets: %v", err)

		return NextCorePayload{}, fmt.Errorf("failed to copy static assets: %w", err)
	}

	metadata := buildMetadataPayload(&inputs)

	err = writeISRTagMap(project.cwd, metadata.RouteInfo.ISRDetail)
	if err != nil {
		// The tag map only speeds up tag-based invalidation; a missing one is not fatal.
		NextCoreLogger.Warn("Failed to write ISR tag map: %v", err)
	}

	err = createBuildLock(&metadata, ConfigFingerprint(project.cfg), dirtyHash)
	if err != nil {
		NextCoreLogger.Error("Failed to create build lock: %v", err)

		return NextCorePayload{}, fmt.Errorf("failed to create build lock: %w", err)
	}

	return metadata, nil
}

// loadMetadataProject reads nextdeploy.yml, next.config and the package
// manager for the project in the current working directory.
func loadMetadataProject() (metadataProject, error) {
	cfg, err := config.Load()
	if err != nil {
		NextCoreLogger.Error("Failed to load configuration: %v", err)

		return metadataProject{}, fmt.Errorf("load nextdeploy config: %w", err)
	}

	cwd, err := os.Getwd()
	if err != nil {
		NextCoreLogger.Error("Error getting current working directory")

		return metadataProject{}, fmt.Errorf("get working directory: %w", err)
	}

	nextConfig, err := ParseNextConfigFile(filepath.Join(cwd, "next.config.mjs"))
	if err != nil {
		NextCoreLogger.Error("Failed to parse next config (non-fatal): %v", err)
	}

	features := DetectFeatures(nextConfig)

	packageManager, err := DetectPackageManager(cwd)
	if err != nil {
		NextCoreLogger.Error("Failed to detect package manager: %v", err)

		return metadataProject{}, err
	}

	return metadataProject{
		cfg:            cfg,
		cwd:            cwd,
		nextConfig:     nextConfig,
		features:       features,
		packageManager: packageManager.String(),
	}, nil
}

// collectMetadataInputs gathers the build manifests, routes, images,
// interceptors and static assets the payload is built from.
func collectMetadataInputs(project metadataProject, source buildMetadataSource) (metadataPayloadInputs, error) {
	distDir := project.features.DistDir

	buildMeta, err := source(project)
	if err != nil {
		NextCoreLogger.Error("Failed to collect build metadata: %v", err)

		return metadataPayloadInputs{}, err
	}

	outputMode := detectOutputMode(project.cwd, project.nextConfig, distDir)
	routeInfo := getRoutesFromManifests(buildMeta, distDir)

	// next.config can't say whether the app has Server Actions (no flag since
	// Next 14); the build can.
	if !project.features.HasServerActions {
		project.features.HasServerActions = buildHasServerActions(project.cwd, distDir)
	}

	imagesAssets, err := detectImageAssets(buildMeta, project.cwd, distDir)
	if err != nil {
		NextCoreLogger.Error("Failed to detect image assets: %v", err)

		return metadataPayloadInputs{}, err
	}

	middlewareConfig, proxyConfig, err := parseInterceptors(project.cwd, pageExtensionsOf(project.nextConfig))
	if err != nil {
		return metadataPayloadInputs{}, err
	}

	staticAssets, err := ParseStaticAssets(project.cwd, distDir)
	if err != nil {
		NextCoreLogger.Error("Failed to parse static assets: %v", err)

		return metadataPayloadInputs{}, err
	}

	return metadataPayloadInputs{
		project:          project,
		buildMeta:        buildMeta,
		routeInfo:        routeInfo,
		imagesAssets:     imagesAssets,
		middlewareConfig: middlewareConfig,
		proxyConfig:      proxyConfig,
		staticAssets:     staticAssets,
		outputMode:       outputMode,
		gitCommit:        "",
	}, nil
}

// resolveReleaseCommit returns the commit every release is tagged with.
func resolveReleaseCommit() (string, error) {
	gitCommit, err := git.GetCommitHash(context.Background())
	if err != nil {
		// Each release is tagged with its commit (rollback --to, build cache).
		err = fmt.Errorf("NextDeploy needs a git repository with at least one commit, "+
			"because each release is tagged with its commit. "+
			"Run `git init && git add -A && git commit -m \"initial\"` and try again (%w)", err)
		NextCoreLogger.Error("%v", err)

		return "", err
	}

	NextCoreLogger.Debug("Git commit hash: %s", gitCommit)

	return gitCommit, nil
}

func buildMetadataPayload(inputs *metadataPayloadInputs) NextCorePayload {
	cfg := inputs.project.cfg
	features := inputs.project.features

	metadata := NextCorePayload{
		AppName:           cfg.App.Name,
		NextBuildMetadata: *inputs.buildMeta,
		Config: config.SafeConfig{
			AppName:     cfg.App.Name,
			Domain:      cfg.App.Domain.Name,
			Port:        cfg.App.Port,
			Environment: cfg.App.Environment,
			TargetType:  cfg.ResolveTargetType(""),
			// Caddy on the VPS renders these (app.hsts, app.behind_cloudflare,
			// app.waf, app.csp).
			HSTS:             cfg.App.HSTS,
			BehindCloudflare: cfg.App.BehindCloudflare,
			WAF:              cfg.App.WAF,
			CSP:              cfg.App.CSP,
			// ingress.type external: the load balancer's addresses (Caddy
			// trusts X-Forwarded-For from them) and its PROXY protocol.
			TrustedProxies: cfg.Ingress.Proxies(),
			ProxyProtocol:  cfg.Ingress.External() && cfg.Ingress.ProxyProtocol,
			OriginCA:       cfg.Ingress.OriginCA(),
			DNSProvider:    cfg.DNSProviderName(),
		},
		CDNEnabled:       cfg.App.CDNEnabled,
		Domain:           cfg.App.Domain.Name,
		RouteInfo:        *inputs.routeInfo,
		DetectedFeatures: features,
		DistDir:          features.DistDir,
		ExportDir:        features.ExportDir,
		Middleware:       inputs.middlewareConfig,
		Proxy:            inputs.proxyConfig,
		StaticAssets:     inputs.staticAssets,
		GitCommit:        inputs.gitCommit,
		AssetVersion:     "",
		GitDirty:         git.IsDirty(context.Background()),
		GeneratedAt:      time.Now().Format(time.RFC3339),
		PackageManager:   inputs.project.packageManager,
		OutputMode:       inputs.outputMode,
		ImageAssets:      *inputs.imagesAssets,
		ImageConfig:      nil,
		BasePath:         "",
		AssetPrefix:      "",
		// Set from next.config by applyNextConfigProjection below.
		TrailingSlash:             false,
		SkipTrailingSlashRedirect: false,
		ServerActions:             nil,
		I18n:                      nil,
		Resources:                 cfg.App.Resources,
		GoSidecar:                 cfg.ResolveGoSidecar(),
		// deployment.health_path; empty keeps the daemon's "/" probe.
		HealthPath: cfg.Deployment.Health(),
	}
	applyNextConfigProjection(&metadata, inputs.project.nextConfig)

	return metadata
}

func applyNextConfigProjection(metadata *NextCorePayload, nextConfig *NextConfig) {
	if nextConfig == nil {
		return
	}

	metadata.BasePath = nextConfig.BasePath
	metadata.AssetPrefix = nextConfig.AssetPrefix
	metadata.TrailingSlash = nextConfig.TrailingSlash
	metadata.SkipTrailingSlashRedirect = nextConfig.SkipTrailingSlashRedirect
	metadata.I18n = nextConfig.I18n
	metadata.ImageConfig = nextConfig.Images

	if nextConfig.Experimental != nil {
		metadata.ServerActions = nextConfig.Experimental.ServerActionsOptions
	}
}

// pageExtensionsOf is next.config pageExtensions, or nil for Next's default.
func pageExtensionsOf(nextConfig *NextConfig) []string {
	if nextConfig == nil {
		return nil
	}

	return nextConfig.PageExtensions
}

func parseInterceptors(cwd string, pageExtensions []string) (middlewareCfg, proxyCfg *MiddlewareConfig, err error) {
	middlewareCfg, err = ParseMiddleware(cwd, pageExtensions...)
	if err != nil {
		NextCoreLogger.Error("Failed to parse middleware configuration: %v", err)

		return nil, nil, err
	}

	proxyCfg, err = ParseProxy(cwd, pageExtensions...)
	if err != nil {
		NextCoreLogger.Error("Failed to parse proxy configuration: %v", err)

		return nil, nil, err
	}

	return middlewareCfg, proxyCfg, nil
}

// writeISRTagMap writes .nextdeploy/assets/isr-tag-map.json for the ISR
// routes. It is a no-op when there are none.
func writeISRTagMap(cwd string, isrDetail []ISRRoute) error {
	if len(isrDetail) == 0 {
		return nil
	}

	tagMapData, err := json.MarshalIndent(BuildTagMap(isrDetail), "", "  ")
	if err != nil {
		return fmt.Errorf("marshal ISR tag map: %w", err)
	}

	assetsDir := filepath.Join(cwd, AssetsOutputDir)

	err = os.MkdirAll(assetsDir, nextdeployOutputDirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", assetsDir, err)
	}

	tagMapPath := filepath.Join(assetsDir, "isr-tag-map.json")

	err = os.WriteFile(tagMapPath, tagMapData, nextdeployOutputFilePerm)
	if err != nil {
		return fmt.Errorf("write %s: %w", tagMapPath, err)
	}

	return nil
}

// reuseExistingBuildMetadata reads the manifests of an existing build and
// only runs `next build` when that output is incomplete.
func reuseExistingBuildMetadata(project metadataProject) (*NextBuildMetadata, error) {
	buildMeta, err := ReadBuildMetadata(project.cwd, project.features.DistDir)
	if err == nil {
		return buildMeta, nil
	}

	NextCoreLogger.Warn("Existing build output incomplete (%v) — running Next.js build.", err)

	return runNextBuildForMetadata(project)
}

// runNextBuildForMetadata runs the project's build script (forcing webpack
// when Next 16 would otherwise fail under Turbopack) and reads its manifests.
func runNextBuildForMetadata(project metadataProject) (*NextBuildMetadata, error) {
	buildCmd, err := buildCommand(project.packageManager)
	if err != nil {
		NextCoreLogger.Error("Failed to get build command: %v", err)

		return nil, err
	}

	nextVersion, err := GetNextJsVersion(filepath.Join(project.cwd, "package.json"))
	if err != nil {
		// An unknown version only disables the Next 16 webpack workaround.
		NextCoreLogger.Debug("Could not read the Next.js version: %v", err)
	}

	buildCmd = MaybeInjectWebpackFlag(buildCmd, project.cwd, project.nextConfig, nextVersion, NextCoreLogger)

	return CollectBuildMetadata(buildCmd, project.features.DistDir)
}

// LoadMetadata reads and unmarshals the generated .nextdeploy/metadata.json file.
func LoadMetadata() (NextCorePayload, error) {
	data, err := os.ReadFile(MetadataFileName)
	if err != nil {
		return NextCorePayload{}, fmt.Errorf("failed to read metadata file: %w (did you run 'nextdeploy build'?)", err)
	}

	var metadata NextCorePayload

	err = json.Unmarshal(data, &metadata)
	if err != nil {
		return NextCorePayload{}, fmt.Errorf("failed to unmarshal metadata: %w", err)
	}

	return metadata, nil
}

func copyStaticAssets() error {
	srcDir := PublicDir
	dstDir := filepath.Join(".nextdeploy", "assets")

	// public/ is optional in Next.js.
	_, statErr := os.Stat(srcDir)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil
	}

	// Create destination directory.
	err := os.MkdirAll(dstDir, nextdeployOutputDirPerm)
	if err != nil {
		NextCoreLogger.Error("Failed to create destination directory: %v", err)

		return fmt.Errorf("create %s: %w", dstDir, err)
	}

	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, walkErr error) error {
		return copyPublicAssetEntry(srcDir, dstDir, path, info, walkErr)
	})
	if err != nil {
		return fmt.Errorf("copy %s to %s: %w", srcDir, dstDir, err)
	}

	return nil
}

// copyPublicAssetEntry is the filepath.Walk callback of copyStaticAssets: it
// mirrors one file from srcDir into dstDir, keeping its relative path.
func copyPublicAssetEntry(srcDir, dstDir, path string, info os.FileInfo, walkErr error) error {
	if walkErr != nil {
		NextCoreLogger.Error("Error walking path %s: %v", path, walkErr)

		return walkErr
	}

	// Skip directories.
	if info.IsDir() {
		return nil
	}

	relPath, err := filepath.Rel(srcDir, path)
	if err != nil {
		NextCoreLogger.Error("Failed to get relative path for %s: %v", path, err)

		return fmt.Errorf("relative path of %s: %w", path, err)
	}

	dstPath := filepath.Join(dstDir, relPath)

	err = os.MkdirAll(filepath.Dir(dstPath), nextdeployOutputDirPerm)
	if err != nil {
		NextCoreLogger.Error("Failed to create directory for %s: %v", dstPath, err)

		return fmt.Errorf("create directory for %s: %w", dstPath, err)
	}

	return copyFile(path, dstPath)
}

// copyFile copies a file from src to dst.
func copyFile(src, dst string) (err error) {
	// #nosec G304
	source, err := os.Open(src)
	if err != nil {
		NextCoreLogger.Error("Failed to open source file %s: %v", src, err)

		return fmt.Errorf("open %s: %w", src, err)
	}

	defer func() {
		closeErr := source.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", src, closeErr)
		}
	}()

	// #nosec G304
	destination, err := os.Create(dst)
	if err != nil {
		NextCoreLogger.Error("Failed to create destination file %s: %v", dst, err)

		return fmt.Errorf("create %s: %w", dst, err)
	}

	defer func() {
		closeErr := destination.Close()
		if closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", dst, closeErr)
		}
	}()

	_, err = io.Copy(destination, source)
	if err != nil {
		return fmt.Errorf("copy %s to %s: %w", src, dst, err)
	}

	return nil
}

// createBuildLock writes the metadata payload and a build.lock using the git
// state already captured on the payload, plus a fingerprint of the config
// inputs (configHash) so ValidateBuildState can detect an uncommitted config
// edit that the git commit alone would miss, and of the uncommitted changes
// (dirtyHash) so it can detect a second edit on an already dirty tree.
//
// Both files are replaced atomically, metadata first: the lock is the commit
// point, so a crash never leaves a lock vouching for a truncated metadata.json.
func createBuildLock(metadata *NextCorePayload, configHash, dirtyHash string) error {
	payloadData, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		NextCoreLogger.Error("Failed to marshal metadata: %v", err)

		return fmt.Errorf("marshal metadata: %w", err)
	}

	err = sharedfs.WriteFileAtomic(MetadataFileName, payloadData, nextdeployOutputFilePerm, sharedfs.AtomicOptions{
		TempPattern: "", Prepare: nil, Check: nil,
	})
	if err != nil {
		NextCoreLogger.Error("Failed to write metadata json: %v", err)

		return fmt.Errorf("write %s: %w", MetadataFileName, err)
	}

	lockData, err := json.MarshalIndent(BuildLock{
		GitCommit:   metadata.GitCommit,
		GitDirty:    metadata.GitDirty,
		GeneratedAt: metadata.GeneratedAt,
		Metadata:    MetadataFileName,
		ConfigHash:  configHash,
		DirtyHash:   dirtyHash,
	}, "", "  ")
	if err != nil {
		NextCoreLogger.Error("Failed to marshal build lock: %v", err)

		return fmt.Errorf("marshal build lock: %w", err)
	}

	err = sharedfs.WriteFileAtomic(BuildLockFileName, lockData, nextdeployOutputFilePerm, sharedfs.AtomicOptions{
		TempPattern: "", Prepare: nil, Check: nil,
	})
	if err != nil {
		return fmt.Errorf("write %s: %w", BuildLockFileName, err)
	}

	return nil
}

// configFingerprintFormat is the exact byte layout hashed by
// ConfigFingerprint. NUL separators so "ab"+"c" and "a"+"bc" can't collide.
// Changing it changes every fingerprint and forces one rebuild everywhere.
const configFingerprintFormat = "v2\x00name=%s\x00domain=%s\x00env=%s\x00port=%d\x00target=%s\x00" +
	"cdn=%t\x00gosidecar=%t\x00isr=%t\x00image=%t\x00imageworkers=%d\x00"

// ConfigFingerprint hashes ONLY the config fields that change the built
// artifact — the ones copied into metadata.json and read by the daemon. An
// unrelated edit (a comment, an SSH setting) must not force a needless rebuild,
// but any of these must.
//
// Every field added here means "changing this triggers a rebuild", so add
// deliberately. Returns "" for a nil config, which callers treat as unknown.
func ConfigFingerprint(cfg *config.NextDeployConfig) string {
	if cfg == nil {
		return ""
	}

	sidecar := cfg.ResolveGoSidecar()
	sidecarEnabled := sidecar != nil && sidecar.Enabled
	isrEnabled := sidecar != nil && sidecar.ISRCacheEnabled()
	imageEnabled := sidecar != nil && sidecar.ImageOptEnabled()

	imageWorkers := 0
	if sidecarEnabled {
		imageWorkers = sidecar.Workers()
	}

	fingerprintInput := fmt.Appendf(nil, configFingerprintFormat,
		cfg.App.Name,
		cfg.App.Domain.Name,
		cfg.App.Environment,
		cfg.App.Port,
		cfg.ResolveTargetType(""),
		cfg.App.CDNEnabled,
		sidecarEnabled,
		isrEnabled,
		imageEnabled,
		imageWorkers,
	)
	sum := sha256.Sum256(fingerprintInput)

	return hex.EncodeToString(sum[:])
}

// readBuildLock reads .nextdeploy/build.lock. A missing lock is the normal
// first-build state (or .nextdeploy was cleaned), so it is logged at debug.
func readBuildLock() ([]byte, error) {
	lockPath := filepath.Join(".nextdeploy", "build.lock")
	// #nosec G304
	data, err := os.ReadFile(lockPath)
	if errors.Is(err, fs.ErrNotExist) {
		NextCoreLogger.Debug("No build lock yet (%s); a fresh build is needed", lockPath)

		return nil, fmt.Errorf("failed to read build lock: %w", err)
	}

	if err != nil {
		NextCoreLogger.Error("Failed to read build lock file: %v", err)

		return nil, fmt.Errorf("failed to read build lock: %w", err)
	}

	return data, nil
}

// ValidateBuildState reports whether the previous build can be reused. A nil
// error means "safe to skip". cfg may be nil, which forces a rebuild — the
// caller couldn't prove the config is unchanged, and skipping on an unproven
// key is the bug this guards against.
func ValidateBuildState(cfg *config.NextDeployConfig) error {
	data, err := readBuildLock()
	if err != nil {
		return err
	}

	var lock BuildLock

	err = json.Unmarshal(data, &lock)
	if err != nil {
		NextCoreLogger.Error("Failed to parse build lock file: %v", err)

		return fmt.Errorf("failed to parse build lock: %w", err)
	}

	currentCommit, err := git.GetCommitHash(context.Background())
	if err != nil {
		NextCoreLogger.Error("Failed to get current git commit: %v", err)

		return fmt.Errorf("failed to get current git commit: %w", err)
	}

	if currentCommit != lock.GitCommit {
		// A new commit since the last build is the ordinary reason to rebuild.
		NextCoreLogger.Info("Code changed since the last build (commit %s, last built %s); rebuilding",
			currentCommit, lock.GitCommit)

		return fmt.Errorf("%w: expected %s, got %s", errBuildLockCommitMismatch, lock.GitCommit, currentCommit)
	}

	err = checkDirtyTree(&lock)
	if err != nil {
		return err
	}

	// The git checks above cover the CODE inputs. The config inputs need their
	// own key: editing app.name in nextdeploy.yml without committing leaves the
	// commit and the dirty flag unchanged, so the build was skipped and the
	// previous tarball — carrying the OLD app name in its metadata.json — was
	// shipped and rejected by the daemon.
	current := ConfigFingerprint(cfg)
	if current == "" || lock.ConfigHash == "" || lock.ConfigHash != current {
		return errBuildConfigChanged
	}

	return nil
}

// Static asset categories reported in StaticAsset.Type.
const (
	staticAssetTypeImage      = "image"
	staticAssetTypeFont       = "font"
	staticAssetTypeStylesheet = "stylesheet"
	staticAssetTypeScript     = "script"
	staticAssetTypeDocument   = "document"
	staticAssetTypeOther      = "other"
)

// staticAssetTypeForExtension maps a lower-case file extension (with the
// leading dot) to its static asset category.
func staticAssetTypeForExtension(ext string) string {
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".avif", ".svg", ".ico":
		return staticAssetTypeImage
	case ".woff", ".woff2", ".ttf", ".otf", ".eot":
		return staticAssetTypeFont
	case ".css":
		return staticAssetTypeStylesheet
	case ".js", ".mjs", ".cjs", ".jsx", ".ts", ".tsx":
		return staticAssetTypeScript
	case ".html", ".htm", ".pdf", ".txt", ".md", ".json", ".xml":
		return staticAssetTypeDocument
	default:
		return staticAssetTypeOther
	}
}

// ParseStaticAssets scans the project for static assets.
func ParseStaticAssets(projectDir, distDir string) (*StaticAssets, error) {
	if distDir == "" {
		distDir = nextcoreDefaultDistDir
	}

	// 1. Scan public directory.
	publicAssets, err := scanAssetDirIfPresent(filepath.Join(projectDir, PublicDir), projectDir, "/", PublicDir)
	if err != nil {
		NextCoreLogger.Error("Failed to scan public directory: %v", err)

		return nil, fmt.Errorf("failed to scan public directory: %w", err)
	}

	// 2. Scan static directory (legacy).
	staticAssets, err := scanAssetDirIfPresent(filepath.Join(projectDir, "static"), projectDir, "/static", "static")
	if err != nil {
		NextCoreLogger.Error("Failed to scan static directory: %v", err)

		return nil, fmt.Errorf("failed to scan static directory: %w", err)
	}

	// 3. Scan distDir/static directory.
	nextStaticAssets, err := scanAssetDirIfPresent(
		filepath.Join(projectDir, distDir, "static"), projectDir, "/_next/static", distDir+"/static")
	if err != nil {
		return nil, fmt.Errorf("failed to scan .next/static directory: %w", err)
	}

	// 4. Scan for other common static assets in root.
	return &StaticAssets{
		PublicDir:    publicAssets,
		StaticFolder: staticAssets,
		NextStatic:   nextStaticAssets,
		OtherAssets:  scanRootAssets(projectDir),
	}, nil
}

// scanAssetDirIfPresent scans dir with scanDirectory when it exists and
// returns no assets when it does not. label names the directory in logs.
func scanAssetDirIfPresent(dir, projectDir, publicPathPrefix, label string) ([]StaticAsset, error) {
	if !staticAssetDirExists(dir) {
		return nil, nil
	}

	NextCoreLogger.Debug("Scanning %s directory: %s", label, dir)

	return scanDirectory(dir, projectDir, publicPathPrefix)
}

// staticAssetDirExists reports whether dir can be stat'ed; any error
// (missing, permission denied) means "skip this directory".
func staticAssetDirExists(dir string) bool {
	_, err := os.Stat(dir)

	return err == nil
}

// scanDirectory recursively scans a directory for static assets.
func scanDirectory(dirPath, projectDir, publicPathPrefix string) ([]StaticAsset, error) {
	var assets []StaticAsset

	err := filepath.Walk(dirPath, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			NextCoreLogger.Error("Error accessing path %s: %v", path, walkErr)

			return walkErr
		}

		if info.IsDir() {
			return nil
		}

		asset, err := newScannedStaticAsset(dirPath, projectDir, publicPathPrefix, path, info.Size())
		if err != nil {
			return err
		}

		assets = append(assets, asset)

		return nil
	})
	if err != nil {
		return assets, fmt.Errorf("walk %s: %w", dirPath, err)
	}

	return assets, nil
}

// newScannedStaticAsset describes the file at path found while scanning
// dirPath, which is served under publicPathPrefix.
func newScannedStaticAsset(dirPath, projectDir, publicPathPrefix, path string, size int64) (StaticAsset, error) {
	relPath, err := filepath.Rel(dirPath, path)
	if err != nil {
		NextCoreLogger.Error("Failed to get relative path for %s: %v", path, err)

		return StaticAsset{}, fmt.Errorf("relative path of %s: %w", path, err)
	}

	relProjectPath, err := filepath.Rel(projectDir, path)
	if err != nil {
		return StaticAsset{}, fmt.Errorf("project-relative path of %s: %w", path, err)
	}

	// Convert path separators to forward slashes for URLs.
	publicPath := filepath.ToSlash(filepath.Join(publicPathPrefix, relPath))

	return newStaticAsset(relProjectPath, path, publicPath, size), nil
}

// newStaticAsset builds a StaticAsset, deriving the extension and type from absolutePath.
func newStaticAsset(path, absolutePath, publicPath string, size int64) StaticAsset {
	ext := strings.ToLower(filepath.Ext(absolutePath))

	return StaticAsset{
		Path:         path,
		AbsolutePath: absolutePath,
		PublicPath:   publicPath,
		Type:         staticAssetTypeForExtension(ext),
		Extension:    ext,
		Size:         size,
	}
}

// scanRootAssets scans for common static files in project root.
func scanRootAssets(projectDir string) []StaticAsset {
	var assets []StaticAsset

	rootFiles := []string{
		"favicon.ico",
		"robots.txt",
		"sitemap.xml",
		"manifest.json",
	}

	for _, file := range rootFiles {
		path := filepath.Join(projectDir, file)

		info, err := os.Stat(path)
		if err != nil {
			continue
		}

		assets = append(assets, newStaticAsset(file, path, "/"+file, info.Size()))
	}

	return assets
}

// ParseMiddleware parses Next.js middleware.{ts,js} configuration (at root or src/).
// Falls back to proxy.{ts,js} (at root or src/) only when no middleware file exists
// so callers reading payload.Middleware directly remain backward compatible.
func ParseMiddleware(projectDir string, pageExtensions ...string) (*MiddlewareConfig, error) {
	candidates := interceptorCandidates(projectDir, "middleware", pageExtensions)

	return parseInterceptorFiles(append(candidates, interceptorCandidates(projectDir, "proxy", pageExtensions)...))
}

// ParseProxy parses Next 16+ proxy configuration independently (at root or
// src/), under the same file-name rule as ParseMiddleware.
func ParseProxy(projectDir string, pageExtensions ...string) (*MiddlewareConfig, error) {
	return parseInterceptorFiles(interceptorCandidates(projectDir, "proxy", pageExtensions))
}

// defaultPageExtensions is next.config pageExtensions when unset.
func defaultPageExtensions() []string {
	return []string{"tsx", "ts", "jsx", "js"}
}

// interceptorDirs is how many directories Next looks in for middleware /
// proxy: the project root and src/.
const interceptorDirs = 2

// interceptorCandidates lists the files Next accepts as the app's middleware
// or proxy: ^<name>\.(<pageExtensions>)$ at the project root, then in src/
// (Next's isMiddlewareFilename over config.pageExtensions). An empty
// pageExtensions is Next's default.
func interceptorCandidates(projectDir, name string, pageExtensions []string) []string {
	exts := pageExtensions
	if len(exts) == 0 {
		exts = defaultPageExtensions()
	}

	candidates := make([]string, 0, interceptorDirs*len(exts))

	for _, dir := range []string{projectDir, filepath.Join(projectDir, "src")} {
		for _, ext := range exts {
			ext = strings.TrimPrefix(ext, ".")
			if ext != "" {
				candidates = append(candidates, filepath.Join(dir, name+"."+ext))
			}
		}
	}

	return candidates
}

// firstExistingInterceptorPath returns the first candidate that exists, or "".
func firstExistingInterceptorPath(candidates []string) string {
	for _, candidate := range candidates {
		_, err := os.Stat(candidate)
		if err == nil {
			return candidate
		}
	}

	return ""
}

func parseInterceptorFiles(candidates []string) (*MiddlewareConfig, error) {
	found := firstExistingInterceptorPath(candidates)
	if found == "" {
		//nolint:nilnil // documented contract of ParseMiddleware/ParseProxy: no file means no config and no error.
		return nil, nil
	}

	content, err := os.ReadFile(found) // #nosec G304
	if err != nil {
		NextCoreLogger.Error("Failed to read interceptor file %s: %v", found, err)

		return nil, fmt.Errorf("failed to read %s: %w", filepath.Base(found), err)
	}

	source := string(content)

	return &MiddlewareConfig{
		Path:         found,
		Matchers:     parseMiddlewareMatchers(source),
		Runtime:      interceptorRuntime(source),
		UnstableFlag: parseUnstableFlag(source),
	}, nil
}

// interceptorRuntime returns "edge" when the interceptor opts into the edge
// runtime and "nodejs" otherwise.
func interceptorRuntime(source string) string {
	if strings.Contains(source, "runtime: 'edge'") || strings.Contains(source, `runtime: "edge"`) {
		return "edge"
	}

	return "nodejs"
}

// parseMiddlewareMatchers extracts route matchers from middleware file.
func parseMiddlewareMatchers(content string) []MiddlewareRoute {
	matchers, matched := parseConfigObjectMatchers(content)
	if matched {
		return matchers
	}

	matchers, matched = parseInlineMatcher(content)
	if matched {
		return matchers
	}

	return parseSimplePathMatchers(content)
}

// interceptorMatcherRoute builds a MiddlewareRoute that matches on pathname
// and/or pattern only.
func interceptorMatcherRoute(pathname, pattern string) MiddlewareRoute {
	return MiddlewareRoute{
		Pathname: pathname,
		Pattern:  pattern,
		Has:      nil,
		Missing:  nil,
		Type:     "",
		Key:      "",
		Value:    "",
	}
}

// interceptorMatcherRoutes builds one pathname matcher per path.
func interceptorMatcherRoutes(paths []string) []MiddlewareRoute {
	matchers := make([]MiddlewareRoute, 0, len(paths))
	for _, path := range paths {
		matchers = append(matchers, interceptorMatcherRoute(path, ""))
	}

	return matchers
}

var (
	configObjectStart = regexp.MustCompile(`(?:export\s+const\s+)?config\s*=\s*{`)
	inlineMatcherKey  = regexp.MustCompile(`matcher:\s*`)
	jsObjectKey       = regexp.MustCompile(`([{,]\s*)([A-Za-z_$][\w$]*)\s*:`)
	jsTrailingComma   = regexp.MustCompile(`,(\s*[}\]])`)
)

// parseConfigObjectMatchers reads the matcher out of `export const config =
// {...}`. The object is cut out by matching braces, so nested matcher objects
// ({source, has, missing}) survive.
func parseConfigObjectMatchers(content string) ([]MiddlewareRoute, bool) {
	loc := configObjectStart.FindStringIndex(content)
	if loc == nil {
		return nil, false
	}

	object, ok := balancedSpan(content, loc[1]-1)
	if !ok {
		return nil, false
	}

	return decodeMatcherConfig(normalizeJSObjectToJSON(object[1 : len(object)-1]))
}

// parseInlineMatcher reads a `matcher: ...` value found outside a config
// object: a string, an array, or an object.
func parseInlineMatcher(content string) ([]MiddlewareRoute, bool) {
	loc := inlineMatcherKey.FindStringIndex(content)
	if len(loc) < 2 || loc[1] >= len(content) {
		return nil, false
	}

	value, ok := matcherValue(content, loc[1])
	if !ok {
		return nil, false
	}

	return decodeMatcherConfig(normalizeJSObjectToJSON("matcher: " + value))
}

// matcherValue returns the JS value that starts at content[start]: a balanced
// [...] or {...}, or a quoted string.
func matcherValue(content string, start int) (string, bool) {
	switch content[start] {
	case '[', '{':
		return balancedSpan(content, start)
	case '"', '\'':
		end := strings.IndexByte(content[start+1:], content[start])
		if end < 0 {
			return "", false
		}

		return content[start : start+end+2], true
	default:
		return "", false
	}
}

// balancedSpan returns content[open:] up to and including the bracket that
// closes content[open]. Brackets inside quoted strings are ignored.
func balancedSpan(content string, open int) (string, bool) {
	var scan jsBracketScanner

	for idx := open; idx < len(content); idx++ {
		if scan.step(content[idx]) {
			return content[open : idx+1], true
		}
	}

	return "", false
}

// jsBracketScanner tracks bracket depth through JS source, skipping string
// and template literals.
type jsBracketScanner struct {
	depth   int
	quote   byte
	escaped bool
}

// step consumes one byte and reports whether it closed the outermost bracket.
func (s *jsBracketScanner) step(char byte) bool {
	if s.quote != 0 {
		s.stepQuoted(char)

		return false
	}

	switch char {
	case '"', '\'', '`':
		s.quote = char
	case '{', '[':
		s.depth++
	case '}', ']':
		s.depth--

		return s.depth == 0
	default:
	}

	return false
}

// stepQuoted consumes one byte inside a string literal.
func (s *jsBracketScanner) stepQuoted(char byte) {
	switch {
	case s.escaped:
		s.escaped = false
	case char == '\\':
		s.escaped = true
	case char == s.quote:
		s.quote = 0
	default:
	}
}

// normalizeJSObjectToJSON turns the body of a simple JS object literal
// (single quotes, bare keys, trailing commas) into a JSON object.
func normalizeJSObjectToJSON(body string) string {
	cleaned := "{" + strings.ReplaceAll(body, "'", `"`) + "}"
	cleaned = jsObjectKey.ReplaceAllString(cleaned, `$1"$2":`)
	cleaned = strings.ReplaceAll(cleaned, "\n", "")

	return jsTrailingComma.ReplaceAllString(cleaned, `$1`)
}

// decodeMatcherConfig decodes {"matcher": ...} where the matcher is a path,
// a matcher object, or an array mixing both, as Next.js allows.
func decodeMatcherConfig(cleaned string) ([]MiddlewareRoute, bool) {
	var cfg struct {
		Matcher json.RawMessage `json:"matcher"`
	}

	err := json.Unmarshal([]byte(cleaned), &cfg)
	if err != nil || len(cfg.Matcher) == 0 {
		return nil, false
	}

	var items []json.RawMessage

	err = json.Unmarshal(cfg.Matcher, &items)
	if err != nil {
		items = []json.RawMessage{cfg.Matcher}
	}

	routes := make([]MiddlewareRoute, 0, len(items))

	for _, item := range items {
		route, ok := decodeMatcherItem(item)
		if !ok {
			return nil, false
		}

		routes = append(routes, route)
	}

	return routes, true
}

// matcherObject is one Next.js matcher object. Next.js names the path
// `source` and the compiled pattern `regexp`; pathname/pattern are accepted
// too.
type matcherObject struct {
	Source   string                `json:"source"`
	Pathname string                `json:"pathname"`
	Regexp   string                `json:"regexp"`
	Pattern  string                `json:"pattern"`
	Has      []MiddlewareCondition `json:"has"`
	Missing  []MiddlewareCondition `json:"missing"`
}

// decodeMatcherItem decodes one matcher entry: a path string or an object.
func decodeMatcherItem(item json.RawMessage) (MiddlewareRoute, bool) {
	var path string

	err := json.Unmarshal(item, &path)
	if err == nil {
		return interceptorMatcherRoute(path, ""), true
	}

	var obj matcherObject

	err = json.Unmarshal(item, &obj)
	if err != nil {
		return interceptorMatcherRoute("", ""), false
	}

	route := interceptorMatcherRoute(cmp.Or(obj.Source, obj.Pathname), cmp.Or(obj.Regexp, obj.Pattern))
	route.Has = obj.Has
	route.Missing = obj.Missing

	return route, route.Pathname != "" || route.Pattern != ""
}

func parseSimplePathMatchers(content string) []MiddlewareRoute {
	var matchers []MiddlewareRoute

	pathRegex := regexp.MustCompile(`path:\s*['"]([^'"]+)['"]`)
	for _, match := range pathRegex.FindAllStringSubmatch(content, -1) {
		if len(match) > 1 {
			matchers = append(matchers, interceptorMatcherRoute(match[1], ""))
		}
	}

	return matchers
}

// parseUnstableFlag extracts unstable configuration flags.
func parseUnstableFlag(content string) string {
	flagRegex := regexp.MustCompile(`unstable_(\w+):\s*true`)

	matches := flagRegex.FindStringSubmatch(content)
	if len(matches) > 1 {
		return matches[1]
	}

	return ""
}

func detectImageAssets(buildMeta *NextBuildMetadata, projectDir, distDir string) (*ImageAssets, error) {
	publicImages, err := findPublicImages(filepath.Join(projectDir, PublicDir), projectDir)
	if err != nil {
		NextCoreLogger.Error("Failed to find public images: %v", err)

		return nil, err
	}

	assets := &ImageAssets{
		PublicImages:    publicImages,
		OptimizedImages: nil,
		StaticImports:   nil,
	}

	imagesManifest, isManifest := buildMeta.ImagesManifest.(map[string]any)
	if isManifest {
		manifestImages := parseImagesManifest(imagesManifest, projectDir, distDir)
		assets.OptimizedImages = append(assets.OptimizedImages, manifestImages...)
	}

	buildManifest, isBuildManifest := buildMeta.BuildManifest.(map[string]any)
	if isBuildManifest {
		assets.StaticImports = parseStaticImageImports(buildManifest, projectDir)
	}

	return assets, nil
}

func findPublicImages(publicDir, projectDir string) ([]ImageAsset, error) {
	_ = projectDir // retained for signature parity; paths are public-relative.

	var images []ImageAsset

	// public/ is optional in Next.js. No folder means no public images.
	_, statErr := os.Stat(publicDir)
	if errors.Is(statErr, os.ErrNotExist) {
		return nil, nil
	}

	err := filepath.Walk(publicDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if info.IsDir() {
			return nil
		}

		ext := strings.ToLower(filepath.Ext(path))
		if staticAssetTypeForExtension(ext) != staticAssetTypeImage {
			return nil
		}

		relPath, err := filepath.Rel(publicDir, path)
		if err != nil {
			return fmt.Errorf("relative path of %s: %w", path, err)
		}

		images = append(images, ImageAsset{
			Path:           relPath,
			AbsolutePath:   path,
			PublicPath:     "/" + filepath.ToSlash(relPath),
			Format:         strings.TrimPrefix(ext, "."),
			IsOptimized:    false,
			IsStaticImport: false,
			Width:          0,
			Height:         0,
		})

		return nil
	})
	if err != nil {
		return images, fmt.Errorf("walk %s: %w", publicDir, err)
	}

	return images, nil
}

// imageManifestString returns manifest[key] when it is a string, else "".
func imageManifestString(manifest map[string]any, key string) string {
	value, isString := manifest[key].(string)
	if !isString {
		return ""
	}

	return value
}

// imageManifestInt returns manifest[key] truncated to int when it is a JSON
// number (float64), else 0.
func imageManifestInt(manifest map[string]any, key string) int {
	value, isNumber := manifest[key].(float64)
	if !isNumber {
		return 0
	}

	return int(value)
}

func parseImagesManifest(manifest map[string]any, projectDir, distDir string) []ImageAsset {
	if distDir == "" {
		distDir = nextcoreDefaultDistDir
	}

	var images []ImageAsset

	imagesMap, isMap := manifest["images"].(map[string]any)
	if !isMap {
		return images
	}

	for _, img := range imagesMap {
		imgMap, isImgMap := img.(map[string]any)
		if !isImgMap {
			continue
		}

		path := imageManifestString(imgMap, "path")

		images = append(images, ImageAsset{
			Path:           path,
			AbsolutePath:   filepath.Join(projectDir, distDir, "server", path),
			PublicPath:     "/_next/image?url=" + path + "&w=3840&q=75", // Example URL.
			Format:         imageManifestString(imgMap, "format"),
			IsOptimized:    true,
			IsStaticImport: false,
			Width:          imageManifestInt(imgMap, "width"),
			Height:         imageManifestInt(imgMap, "height"),
		})
	}

	return images
}

func parseStaticImageImports(buildManifest map[string]any, projectDir string) []ImageAsset {
	var images []ImageAsset

	files, isMap := buildManifest["staticImageImports"].(map[string]any)
	if !isMap {
		return images
	}

	for path, data := range files {
		dataMap, isDataMap := data.(map[string]any)
		if !isDataMap {
			continue
		}

		images = append(images, ImageAsset{
			Path:           path,
			AbsolutePath:   filepath.Join(projectDir, path),
			PublicPath:     path, // This will be hashed in the actual build.
			Format:         strings.TrimPrefix(filepath.Ext(path), "."),
			IsOptimized:    true,
			IsStaticImport: true,
			Width:          imageManifestInt(dataMap, "width"),
			Height:         imageManifestInt(dataMap, "height"),
		})
	}

	return images
}

// npmRunBuildCommand is the build command for npm, also the fallback.
const npmRunBuildCommand = "npm run build"

func buildCommand(packageManager string) (string, error) {
	switch packageManager {
	case "", NPM.String(): // default to npm if not specified.
		return npmRunBuildCommand, nil
	case Yarn.String():
		return "yarn build", nil
	case PNPM.String():
		return "pnpm run build", nil
	case BUN.String():
		return "bun run build", nil
	default:
		return npmRunBuildCommand, fmt.Errorf("%w: %s", errUnsupportedPackageManager, packageManager)
	}
}
