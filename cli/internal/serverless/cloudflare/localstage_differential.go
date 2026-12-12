//go:build differential

package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/adapter"
	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// This file exists only under the differential build tag. It runs the part
// of `ship` that turns a Next.js build into what Cloudflare receives (the R2
// asset set and the Worker bundle with its bindings) and writes it to disk
// instead of uploading it, so cli/internal/differential can run the release
// in workerd. It calls the same functions DeployStatic and DeployCompute do.

const (
	// localStagePackageTarget is the packager target `ship` passes for
	// Cloudflare (serverless.provider).
	localStagePackageTarget = "cloudflare"

	localStageDirPerm  = 0o750
	localStageFilePerm = 0o600
)

var errLocalStageNoCloudflare = errors.New("nextdeploy.yml has no serverless.cloudflare block")

// LocalAsset is one object the release would put in the ASSETS bucket.
type LocalAsset struct {
	ContentType  string `json:"contentType,omitempty"`
	CacheControl string `json:"cacheControl,omitempty"`
	ETag         string `json:"etag"`
}

// LocalBinding is one Worker binding as the upload metadata declares it.
// Type is Cloudflare's binding type ("r2_bucket", "d1", "plain_text", ...).
type LocalBinding struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Queue string `json:"queue,omitempty"`
	Text  string `json:"-"`
}

// LocalStage is a Cloudflare release staged on disk.
type LocalStage struct {
	// BundlePath is the Worker bundle `ship` would upload as worker.mjs.
	BundlePath string
	// AssetsDir holds the ASSETS objects, one file per R2 key.
	AssetsDir          string
	Assets             map[string]LocalAsset
	AssetsBinding      string
	CompatibilityDate  string
	CompatibilityFlags []string
	Bindings           []LocalBinding
	// UploadedAt is when the assets were staged, Unix milliseconds: the R2
	// upload time `ship` would give them, which starts a prerendered page's
	// revalidate window on Cloudflare.
	UploadedAt int64
}

// StageLocalRelease packages the build in the current directory the way
// `ship` does and writes the Cloudflare release under outDir. meta is the
// build's payload; its AssetVersion is set here, as DeployStatic sets it.
// Bindings that name a resource by ref get a "local-<ref>" id, which is all a
// local runtime needs. secrets become secret_text bindings.
func StageLocalRelease(
	ctx context.Context,
	outDir string,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	secrets map[string]string,
	log *shared.Logger,
) (*LocalStage, error) {
	cfBlock := providerCloudflareBlock(cfg)
	if cfBlock == nil {
		return nil, errLocalStageNoCloudflare
	}

	projectDir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("get project dir: %w", err)
	}

	packager, err := packaging.NewPackager(projectDir, meta)
	if err != nil {
		return nil, fmt.Errorf("init packager: %w", err)
	}
	defer packager.Cleanup()

	pkg, err := packager.Package(localStagePackageTarget)
	if err != nil {
		return nil, fmt.Errorf("package: %w", err)
	}

	stage := &LocalStage{
		BundlePath:         "",
		AssetsDir:          filepath.Join(outDir, "r2"),
		Assets:             map[string]LocalAsset{},
		AssetsBinding:      defaultR2AssetsBindingName,
		CompatibilityDate:  "",
		CompatibilityFlags: nil,
		Bindings:           nil,
		UploadedAt:         time.Now().UnixMilli(),
	}

	err = stage.writeAssets(pkg, meta)
	if err != nil {
		return nil, err
	}

	err = stage.buildBundle(ctx, outDir, pkg, cfg, meta, log)
	if err != nil {
		return nil, err
	}

	err = stage.describeBindings(cfBlock, CloudflareAssetBucketName(cfg.App.Name, cfg.App.Environment), secrets)
	if err != nil {
		return nil, err
	}

	return stage, nil
}

// writeAssets puts every asset under its R2 key, mutable ones under the
// release version, exactly as deployStaticToR2 uploads them.
func (s *LocalStage) writeAssets(pkg *packaging.PackageResult, meta *nextcore.NextCorePayload) error {
	immutable, mutable := partitionAssets(workerAssets(pkg.S3Assets))

	if meta.OutputMode != nextcore.OutputModeExport && len(mutable) > 0 {
		version, err := assetVersionForAssets(mutable)
		if err != nil {
			return fmt.Errorf("fingerprint mutable assets: %w", err)
		}

		meta.AssetVersion = version
		mutable = versionMutableAssets(mutable, version)
	}

	for _, asset := range append(immutable, mutable...) {
		key := strings.TrimLeft(asset.S3Key, "/")

		err := copyLocalAsset(asset.LocalPath, filepath.Join(s.AssetsDir, filepath.FromSlash(key)))
		if err != nil {
			return err
		}

		etag, err := md5OfFile(asset.LocalPath)
		if err != nil {
			return err
		}

		s.Assets[key] = LocalAsset{ContentType: asset.ContentType, CacheControl: asset.CacheControl, ETag: etag}
	}

	return nil
}

// buildBundle runs the adapter on the packaged standalone tree and moves the
// bundle into outDir.
func (s *LocalStage) buildBundle(
	ctx context.Context,
	outDir string,
	pkg *packaging.PackageResult,
	cfg *config.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	log *shared.Logger,
) error {
	standaloneDir, cleanup, err := resolveStandaloneDir(pkg, meta, log)
	if err != nil {
		return err
	}
	defer cleanup()

	bundlePath, err := adapter.BuildWorkerBundle(ctx, standaloneDir, meta, cfg, log)
	if err != nil {
		return fmt.Errorf("worker bundle build failed: %w", err)
	}

	s.BundlePath = filepath.Join(outDir, workerBundleEntryName)

	return copyLocalAsset(bundlePath, s.BundlePath)
}

// describeBindings reads the bindings, compatibility date and flags from the
// same upload metadata DeployCompute sends.
func (s *LocalStage) describeBindings(
	cfBlock *config.CloudflareConfig,
	bucket string,
	secrets map[string]string,
) error {
	localRef := func(_, name string) (string, bool) { return "local-" + name, true }

	scriptMeta, err := buildScriptMetadata(cfBlock, bucket, localRef, secrets)
	if err != nil {
		return fmt.Errorf("build script metadata: %w", err)
	}

	s.CompatibilityDate = scriptMeta.CompatibilityDate.Value
	s.CompatibilityFlags = scriptMeta.CompatibilityFlags.Value

	for _, union := range scriptMeta.Bindings.Value {
		s.Bindings = append(s.Bindings, LocalBinding{
			Name:  bindingName(union),
			Type:  bindingStringField(union, "Type"),
			Queue: bindingStringField(union, "QueueName"),
			Text:  bindingStringField(union, "Text"),
		})
	}

	return nil
}

// bindingStringField reads a param.Field[string-kind] field off a binding
// union by name, the way bindingName reads Name. "" when absent.
func bindingStringField(union workerBindingUnion, field string) string {
	val := reflect.ValueOf(union)
	if val.Kind() == reflect.Pointer {
		if val.IsNil() {
			return ""
		}

		val = val.Elem()
	}

	if val.Kind() != reflect.Struct {
		return ""
	}

	wrapped := val.FieldByName(field)
	if !wrapped.IsValid() || wrapped.Kind() != reflect.Struct {
		return ""
	}

	value := wrapped.FieldByName("Value")
	if !value.IsValid() || value.Kind() != reflect.String {
		return ""
	}

	return value.String()
}

// copyLocalAsset copies src to dst. Never a hard link: the reference server
// rewrites ISR pages under .next in place, which would change the staged R2
// object behind the Worker's back.
func copyLocalAsset(src, dst string) error {
	err := os.MkdirAll(filepath.Dir(dst), localStageDirPerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
	}

	return copyLocalFile(src, dst)
}

func copyLocalFile(src, dst string) (err error) {
	source, err := os.Open(src) // #nosec G304 -- src comes from the packager's own asset list.
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer func() { err = joinProviderCloseErr(err, source, src) }()

	// #nosec G304 -- dst is under the stage dir.
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, localStageFilePerm)
	if err != nil {
		return fmt.Errorf("create %s: %w", dst, err)
	}
	defer func() { err = joinProviderCloseErr(err, out, dst) }()

	_, err = io.Copy(out, source)
	if err != nil {
		return fmt.Errorf("copy %s: %w", src, err)
	}

	return nil
}
