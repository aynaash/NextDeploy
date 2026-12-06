package cloudflare

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/internal/packaging"
	"github.com/aynaash/nextdeploy/shared/config"
)

func staticAssetsUseWorkers(cf *config.CloudflareConfig) bool {
	return cf != nil && cf.StaticAssets != nil && strings.EqualFold(strings.TrimSpace(cf.StaticAssets.Mode), "workers_assets")
}

type workersAssetEntry struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

// uploadWorkersStaticAssets uploads packaged static files via Cloudflare's
// native Workers Static Assets upload session API and returns the completion
// JWT to attach to script metadata (`metadata.assets.jwt`).
func (p *CloudflareProvider) uploadWorkersStaticAssets(ctx context.Context, workerName string, assets []packaging.S3Asset) (string, error) {
	manifest := make(map[string]workersAssetEntry, len(assets))
	hashToAsset := make(map[string]packaging.S3Asset, len(assets))

	for _, a := range assets {
		hashHex, size, err := hashAssetForWorkers(a.LocalPath)
		if err != nil {
			return "", fmt.Errorf("hash static asset %s: %w", a.S3Key, err)
		}

		key := "/" + strings.TrimLeft(a.S3Key, "/")
		manifest[key] = workersAssetEntry{Hash: hashHex, Size: size}
		hashToAsset[hashHex] = a
	}

	sessionPath := fmt.Sprintf("/accounts/%s/workers/scripts/%s/assets-upload-session", p.accountID, workerName)

	var sessionResp struct {
		Success bool `json:"success"`
		Result  struct {
			JWT     string     `json:"jwt"`
			Buckets [][]string `json:"buckets"`
		} `json:"result"`
		Errors []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	err := p.cf.Post(ctx, sessionPath, map[string]any{"manifest": manifest}, &sessionResp)
	if err != nil {
		return "", fmt.Errorf("create workers assets upload session: %w", err)
	}

	if !sessionResp.Success {
		return "", fmt.Errorf("create workers assets upload session failed: %+v", sessionResp.Errors)
	}

	completionJWT := sessionResp.Result.JWT
	if len(sessionResp.Result.Buckets) == 0 {
		p.log.Info("Workers Static Assets: all %d file(s) already cached at edge", len(assets))

		return completionJWT, nil
	}

	uploadURL := fmt.Sprintf("https://api.cloudflare.com/client/v4/accounts/%s/workers/assets/upload?base64=true", p.accountID)
	httpClient := &http.Client{Timeout: 5 * time.Minute}
	uploaded := 0

	for idx, bucket := range sessionResp.Result.Buckets {
		var body bytes.Buffer

		mw := multipart.NewWriter(&body)

		for _, h := range bucket {
			asset, ok := hashToAsset[h]
			if !ok {
				_ = mw.Close()

				return "", fmt.Errorf("workers assets upload: server requested unknown hash %s", h)
			}

			raw, err := os.ReadFile(asset.LocalPath) // #nosec G304 — packager output
			if err != nil {
				_ = mw.Close()

				return "", fmt.Errorf("read static asset %s: %w", asset.LocalPath, err)
			}

			fw, err := mw.CreateFormField(h)
			if err != nil {
				_ = mw.Close()

				return "", err
			}

			if _, err := io.WriteString(fw, base64.StdEncoding.EncodeToString(raw)); err != nil {
				_ = mw.Close()

				return "", err
			}

			uploaded++
		}

		if err := mw.Close(); err != nil {
			return "", err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, &body)
		if err != nil {
			return "", err
		}

		req.Header.Set("Authorization", "Bearer "+completionJWT)
		req.Header.Set("Content-Type", mw.FormDataContentType())

		resp, err := httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("upload assets bucket %d/%d: %w", idx+1, len(sessionResp.Result.Buckets), err)
		}

		respBytes, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		if readErr != nil {
			return "", fmt.Errorf("read assets bucket %d response: %w", idx+1, readErr)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("upload assets bucket %d/%d returned HTTP %d: %s", idx+1, len(sessionResp.Result.Buckets), resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}

		var upResp struct {
			Success bool `json:"success"`
			Result  struct {
				JWT string `json:"jwt"`
			} `json:"result"`
		}
		if err := json.Unmarshal(respBytes, &upResp); err == nil && upResp.Result.JWT != "" {
			completionJWT = upResp.Result.JWT
		}
	}

	p.log.Info("Workers Static Assets: uploaded %d/%d file(s) in %d batch(es)", uploaded, len(assets), len(sessionResp.Result.Buckets))

	return completionJWT, nil
}

// hashAssetForWorkers computes the 32-hex-char SHA-256 prefix and byte size
// expected by Cloudflare's Workers Static Assets manifest API.
func hashAssetForWorkers(path string) (string, int64, error) {
	f, err := os.Open(path) // #nosec G304 — packager output
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()

	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}

	return hex.EncodeToString(h.Sum(nil))[:32], n, nil
}

func buildWorkersAssetsMetadata(jwt string, cfg *config.CFStaticAssets) workers.ScriptUpdateParamsMetadataAssets {
	out := workers.ScriptUpdateParamsMetadataAssets{
		JWT: cloudflare.F(jwt),
	}
	if cfg == nil {
		return out
	}

	ac := workers.ScriptUpdateParamsMetadataAssetsConfig{}
	hasConfig := false

	if cfg.NotFoundHandling != "" {
		ac.NotFoundHandling = cloudflare.F(workers.ScriptUpdateParamsMetadataAssetsConfigNotFoundHandling(cfg.NotFoundHandling))
		hasConfig = true
	}

	if len(cfg.RunWorkerFirst) > 0 {
		ac.RunWorkerFirst = cloudflare.F[workers.ScriptUpdateParamsMetadataAssetsConfigRunWorkerFirstUnion](
			workers.ScriptUpdateParamsMetadataAssetsConfigRunWorkerFirstArray(cfg.RunWorkerFirst),
		)
		hasConfig = true
	}

	if hasConfig {
		out.Config = cloudflare.F(ac)
	}

	return out
}
