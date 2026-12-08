package cloudflare

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	// workersAssetsModeNative is the static_assets.mode value that opts into
	// Cloudflare's native Workers Static Assets.
	workersAssetsModeNative = "workers_assets"
	// workersAssetsImmutableCacheControl is what R2 mode serves _next/static with.
	workersAssetsImmutableCacheControl = "public, max-age=31536000, immutable"
	// workersAssetsUploadTimeout bounds one bucket upload request.
	workersAssetsUploadTimeout = 5 * time.Minute
	// workersAssetsHashHexLen is the manifest hash length Cloudflare expects:
	// the first 32 hex characters of the file's SHA-256.
	workersAssetsHashHexLen = 32
	// workersAssetsUploadURLFormat is the bucket upload endpoint; the only
	// argument is the account ID.
	workersAssetsUploadURLFormat = "https://api.cloudflare.com/client/v4/accounts/%s/workers/assets/upload?base64=true"
)

var (
	errWorkersAssetsSessionFailed = errors.New("create workers assets upload session failed")
	errWorkersAssetsUnknownHash   = errors.New("workers assets upload: server requested unknown hash")
	// errWorkersAssetsBucketHTTPStatus is rendered inside
	// "upload assets bucket i/n returned HTTP <code>: <body>".
	errWorkersAssetsBucketHTTPStatus = errors.New("returned HTTP")
)

func staticAssetsUseWorkers(cfCfg *config.CloudflareConfig) bool {
	return cfCfg != nil && cfCfg.StaticAssets != nil &&
		strings.EqualFold(strings.TrimSpace(cfCfg.StaticAssets.Mode), workersAssetsModeNative)
}

type workersAssetEntry struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

// workersAssetsSessionResponse is the assets-upload-session API envelope.
type workersAssetsSessionResponse struct {
	Success bool                       `json:"success"`
	Result  workersAssetsSessionResult `json:"result"`
	Errors  []workersAssetsAPIError    `json:"errors"`
}

// workersAssetsSessionResult carries the upload JWT and the hash buckets the
// edge does not have yet (empty when everything is already cached).
type workersAssetsSessionResult struct {
	JWT     string     `json:"jwt"`
	Buckets [][]string `json:"buckets"`
}

type workersAssetsAPIError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// workersAssetsUploadResponse is the bucket upload API envelope. The final
// bucket's response carries the completion JWT.
type workersAssetsUploadResponse struct {
	Success bool                      `json:"success"`
	Result  workersAssetsUploadResult `json:"result"`
}

type workersAssetsUploadResult struct {
	JWT string `json:"jwt"`
}

// uploadWorkersStaticAssets uploads packaged static files via Cloudflare's
// native Workers Static Assets upload session API and returns the completion
// JWT to attach to script metadata (`metadata.assets.jwt`).
func (p *CloudflareProvider) uploadWorkersStaticAssets(
	ctx context.Context,
	workerName string,
	assets []packaging.S3Asset,
) (string, error) {
	uploader := &workersAssetsUploader{
		httpClient:  &http.Client{Timeout: workersAssetsUploadTimeout},
		uploadURL:   fmt.Sprintf(workersAssetsUploadURLFormat, p.accountID),
		hashToAsset: nil,
	}

	return p.uploadWorkersStaticAssetsWith(ctx, workerName, assets, uploader)
}

// uploadWorkersStaticAssetsWith is uploadWorkersStaticAssets with the bucket
// upload endpoint injected (tests point it at an httptest server).
func (p *CloudflareProvider) uploadWorkersStaticAssetsWith(
	ctx context.Context,
	workerName string,
	assets []packaging.S3Asset,
	uploader *workersAssetsUploader,
) (string, error) {
	manifest, hashToAsset, err := buildWorkersAssetsManifest(assets)
	if err != nil {
		return "", err
	}

	session, err := p.createWorkersAssetsUploadSession(ctx, workerName, manifest)
	if err != nil {
		return "", err
	}

	if len(session.Buckets) == 0 {
		p.log.Info("Workers Static Assets: all %d file(s) already cached at edge", len(assets))

		return session.JWT, nil
	}

	uploader.hashToAsset = hashToAsset

	completionJWT, uploaded, err := uploader.uploadBuckets(ctx, session.JWT, session.Buckets)
	if err != nil {
		return "", err
	}

	p.log.Info("Workers Static Assets: uploaded %d/%d file(s) in %d batch(es)",
		uploaded, len(assets), len(session.Buckets))

	return completionJWT, nil
}

// buildWorkersAssetsManifest hashes every asset into the upload-session
// manifest (keyed by "/"-rooted path) and indexes the assets by hash.
func buildWorkersAssetsManifest(
	assets []packaging.S3Asset,
) (manifest map[string]workersAssetEntry, hashToAsset map[string]packaging.S3Asset, err error) {
	manifest = make(map[string]workersAssetEntry, len(assets))
	hashToAsset = make(map[string]packaging.S3Asset, len(assets))

	for _, asset := range assets {
		hashHex, size, hashErr := hashAssetForWorkers(asset.LocalPath)
		if hashErr != nil {
			return nil, nil, fmt.Errorf("hash static asset %s: %w", asset.S3Key, hashErr)
		}

		key := "/" + strings.TrimLeft(asset.S3Key, "/")
		manifest[key] = workersAssetEntry{Hash: hashHex, Size: size}
		hashToAsset[hashHex] = asset
	}

	return manifest, hashToAsset, nil
}

// createWorkersAssetsUploadSession opens an upload session for the manifest.
func (p *CloudflareProvider) createWorkersAssetsUploadSession(
	ctx context.Context,
	workerName string,
	manifest map[string]workersAssetEntry,
) (*workersAssetsSessionResult, error) {
	sessionPath := fmt.Sprintf("/accounts/%s/workers/scripts/%s/assets-upload-session", p.accountID, workerName)

	var sessionResp workersAssetsSessionResponse

	err := p.cf.Post(ctx, sessionPath, map[string]any{"manifest": manifest}, &sessionResp)
	if err != nil {
		return nil, fmt.Errorf("create workers assets upload session: %w", err)
	}

	if !sessionResp.Success {
		return nil, fmt.Errorf("%w: %+v", errWorkersAssetsSessionFailed, sessionResp.Errors)
	}

	return &sessionResp.Result, nil
}

// workersAssetsUploader posts hash buckets to the Workers assets upload API.
type workersAssetsUploader struct {
	httpClient  *http.Client
	uploadURL   string
	hashToAsset map[string]packaging.S3Asset
}

// uploadBuckets uploads every bucket in order, authenticating each request
// with the latest JWT. It returns the completion JWT and the number of files
// sent.
func (u *workersAssetsUploader) uploadBuckets(
	ctx context.Context,
	sessionJWT string,
	buckets [][]string,
) (completionJWT string, uploaded int, err error) {
	completionJWT = sessionJWT

	for idx, bucket := range buckets {
		nextJWT, bucketErr := u.uploadBucket(ctx, completionJWT, bucket, idx, len(buckets))
		if bucketErr != nil {
			return "", 0, bucketErr
		}

		uploaded += len(bucket)

		if nextJWT != "" {
			completionJWT = nextJWT
		}
	}

	return completionJWT, uploaded, nil
}

// uploadBucket posts one bucket as base64 multipart form fields named by hash.
// It returns the JWT from the response, or "" if the response carried none.
func (u *workersAssetsUploader) uploadBucket(
	ctx context.Context,
	jwt string,
	hashes []string,
	idx, total int,
) (string, error) {
	body, contentType, err := u.encodeBucket(hashes)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.uploadURL, body)
	if err != nil {
		return "", fmt.Errorf("build assets bucket %d request: %w", idx+1, err)
	}

	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Content-Type", contentType)

	resp, err := u.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload assets bucket %d/%d: %w", idx+1, total, err)
	}

	respBytes, err := readAndCloseWorkersAssetsResponse(resp)
	if err != nil {
		return "", fmt.Errorf("read assets bucket %d response: %w", idx+1, err)
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("upload assets bucket %d/%d %w %d: %s",
			idx+1, total, errWorkersAssetsBucketHTTPStatus, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	return workersAssetsResponseJWT(respBytes), nil
}

// workersAssetsResponseJWT extracts result.jwt from a bucket upload response.
// A response without a parsable JWT yields "": only the final bucket's
// response is required to carry the completion token.
func workersAssetsResponseJWT(respBytes []byte) string {
	var upResp workersAssetsUploadResponse
	if json.Unmarshal(respBytes, &upResp) == nil {
		return upResp.Result.JWT
	}

	return ""
}

// readAndCloseWorkersAssetsResponse reads the whole response body and closes
// it, reporting either failure.
func readAndCloseWorkersAssetsResponse(resp *http.Response) ([]byte, error) {
	data, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()

	if readErr != nil {
		return nil, fmt.Errorf("read body: %w", readErr)
	}

	if closeErr != nil {
		return nil, fmt.Errorf("close body: %w", closeErr)
	}

	return data, nil
}

// encodeBucket builds the multipart body for one bucket and returns it with
// its Content-Type.
func (u *workersAssetsUploader) encodeBucket(hashes []string) (*bytes.Buffer, string, error) {
	var body bytes.Buffer

	writer := multipart.NewWriter(&body)

	for _, hash := range hashes {
		err := u.writeAssetField(writer, hash)
		if err != nil {
			return nil, "", errors.Join(err, writer.Close())
		}
	}

	err := writer.Close()
	if err != nil {
		return nil, "", fmt.Errorf("close multipart body: %w", err)
	}

	return &body, writer.FormDataContentType(), nil
}

// writeAssetField appends one asset, base64-encoded, as a form field named by
// its hash.
func (u *workersAssetsUploader) writeAssetField(writer *multipart.Writer, hash string) error {
	asset, ok := u.hashToAsset[hash]
	if !ok {
		return fmt.Errorf("%w %s", errWorkersAssetsUnknownHash, hash)
	}

	raw, err := os.ReadFile(asset.LocalPath) // #nosec G304 — packager output
	if err != nil {
		return fmt.Errorf("read static asset %s: %w", asset.LocalPath, err)
	}

	field, err := writer.CreateFormField(hash)
	if err != nil {
		return fmt.Errorf("create form field %s: %w", hash, err)
	}

	_, err = io.WriteString(field, base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		return fmt.Errorf("write form field %s: %w", hash, err)
	}

	return nil
}

// hashAssetForWorkers computes the 32-hex-char SHA-256 prefix and byte size
// expected by Cloudflare's Workers Static Assets manifest API.
func hashAssetForWorkers(path string) (hashHex string, size int64, err error) {
	file, err := os.Open(path) // #nosec G304 — packager output
	if err != nil {
		return "", 0, fmt.Errorf("open asset: %w", err)
	}

	defer func() {
		closeErr := file.Close()
		if closeErr != nil && err == nil {
			hashHex, size, err = "", 0, fmt.Errorf("close asset: %w", closeErr)
		}
	}()

	hasher := sha256.New()

	size, err = io.Copy(hasher, file)
	if err != nil {
		return "", 0, fmt.Errorf("read asset: %w", err)
	}

	return hex.EncodeToString(hasher.Sum(nil))[:workersAssetsHashHexLen], size, nil
}

// buildWorkersAssetsMetadata is the script's assets block for the Workers
// Static Assets upload. html_handling is always "none": the default
// ("auto-trailing-slash") answers /x with x.html or x/index.html and
// redirects /x.html, which would put a public .html file at a path Next
// never serves it at. The uploaded set holds no page output, but the edge
// must not invent paths either. _next/static gets its immutable
// Cache-Control back (Workers Static Assets defaults to revalidating).
func buildWorkersAssetsMetadata(
	jwt string, cfg *config.CFStaticAssets, basePath string,
) workers.ScriptUpdateParamsMetadataAssets {
	assetsConfig := workers.ScriptUpdateParamsMetadataAssetsConfig{
		HTMLHandling: cloudflare.F(workers.ScriptUpdateParamsMetadataAssetsConfigHTMLHandlingNone),
		Headers: cloudflare.F(strings.TrimRight(basePath, "/") + "/" + immutableKeyPrefix + "*\n" +
			"  Cache-Control: " + workersAssetsImmutableCacheControl + "\n"),
	}

	if cfg != nil && cfg.NotFoundHandling != "" {
		notFound := workers.ScriptUpdateParamsMetadataAssetsConfigNotFoundHandling(
			strings.ToLower(strings.TrimSpace(cfg.NotFoundHandling)))
		assetsConfig.NotFoundHandling = cloudflare.F(notFound)
	}

	// A user's run_worker_first is kept: it can only send more requests to
	// the Worker. Nothing depends on it for safety any more.
	if cfg != nil && len(cfg.RunWorkerFirst) > 0 {
		assetsConfig.RunWorkerFirst = cloudflare.F[workers.ScriptUpdateParamsMetadataAssetsConfigRunWorkerFirstUnion](
			workers.ScriptUpdateParamsMetadataAssetsConfigRunWorkerFirstArray(cfg.RunWorkerFirst),
		)
	}

	return workers.ScriptUpdateParamsMetadataAssets{
		JWT:    cloudflare.F(jwt),
		Config: cloudflare.F(assetsConfig),
	}
}

// workersAssetsBinding is the assets binding (static_assets.binding, default
// STATIC_ASSETS) that `nextdeploy types` declares as a Fetcher. It reaches
// only the edge-safe subset uploaded to Workers Static Assets.
func workersAssetsBinding(
	cfg *config.CFStaticAssets,
) workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAssets {
	name := envDTSStaticAssetsDefault
	if cfg != nil && strings.TrimSpace(cfg.Binding) != "" {
		name = strings.TrimSpace(cfg.Binding)
	}

	return workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAssets{
		Name: cloudflare.F(name),
		Type: cloudflare.F(workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindAssetsTypeAssets),
	}
}
