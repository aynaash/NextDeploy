package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/shared/config"
)

// SetCanaryPercent configures a gradual percentage rollout (1..99) for the
// next DeployCompute call. 0 or 100 performs a standard 100% deploy.
func (p *CloudflareProvider) SetCanaryPercent(pct int) {
	p.canaryPercent = pct
}

// deployCanaryVersion uploads a new Worker version via the Versions API and
// splits traffic between the currently live version (100-pct%) and the new
// version (pct%). If no live deployment exists yet, returns fallbackToFull=true
// so DeployCompute performs a standard initial 100% upload.
func (p *CloudflareProvider) deployCanaryVersion(
	ctx context.Context,
	workerName string,
	bundlePath string,
	wasmPaths []string,
	entryName string,
	scriptMeta workers.ScriptUpdateParamsMetadata,
	pct int,
) (fallbackToFull bool, err error) {
	list, err := p.cf.Workers.Scripts.Deployments.List(ctx, workerName, workers.ScriptDeploymentListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	// Only a Worker that genuinely has no deployment yet may fall back to a
	// full 100% upload. Any other failure (403 missing scope, 5xx, timeout)
	// must abort: silently promoting an untested build to all traffic is the
	// exact outcome a canary exists to prevent.
	if err != nil && !isCFNotFound(err) {
		return false, fmt.Errorf("canary: could not read live deployments for %s (refusing to fall back to a 100%% rollout): %w", workerName, err)
	}

	if err != nil || list == nil || len(list.Deployments) == 0 || len(list.Deployments[0].Versions) == 0 {
		p.log.Info("No active Worker deployment found for %s — deploying initial version at 100%% instead of %d%% canary", workerName, pct)

		return true, nil
	}

	currentVersionID := pickActiveVersion(list.Deployments[0].Versions)

	newVersionID, err := p.uploadWorkerVersionMultipart(ctx, workerName, bundlePath, wasmPaths, entryName, scriptMeta)
	if err != nil {
		return false, fmt.Errorf("upload canary version: %w", err)
	}

	basePct := float64(100 - pct)
	canaryPct := float64(pct)

	_, err = p.cf.Workers.Scripts.Deployments.New(ctx, workerName, workers.ScriptDeploymentNewParams{
		AccountID: cloudflare.F(p.accountID),
		Deployment: workers.DeploymentParam{
			Strategy: cloudflare.F(workers.DeploymentStrategyPercentage),
			Versions: cloudflare.F([]workers.DeploymentVersionParam{
				{VersionID: cloudflare.F(currentVersionID), Percentage: cloudflare.F(basePct)},
				{VersionID: cloudflare.F(newVersionID), Percentage: cloudflare.F(canaryPct)},
			}),
		},
	})
	if err != nil {
		return false, fmt.Errorf("create canary deployment (%d%% → %s): %w", pct, newVersionID, err)
	}

	p.log.Info("Canary rollout active on %s: %d%% → %s, %d%% → %s (run `nextdeploy promote` to shift 100%%)",
		workerName, pct, newVersionID, 100-pct, currentVersionID)
	p.invalidateDeployHash(ctx, workerName, "canary")

	return false, nil
}

// uploadWorkerVersionMultipart posts the worker bundle + companion wasm files +
// metadata JSON to POST /accounts/:id/workers/scripts/:name/versions and
// returns the newly created version ID.
func (p *CloudflareProvider) uploadWorkerVersionMultipart(
	ctx context.Context,
	workerName string,
	bundlePath string,
	wasmPaths []string,
	entryName string,
	scriptMeta workers.ScriptUpdateParamsMetadata,
) (string, error) {
	metaBytes, err := json.Marshal(scriptMeta)
	if err != nil {
		return "", fmt.Errorf("marshal version metadata: %w", err)
	}

	bundleBytes, err := os.ReadFile(bundlePath) // #nosec G304 — packager output
	if err != nil {
		return "", fmt.Errorf("read worker bundle: %w", err)
	}

	var body bytes.Buffer

	mw := multipart.NewWriter(&body)

	metaHeader := make(textproto.MIMEHeader)
	metaHeader.Set("Content-Disposition", `form-data; name="metadata"`)
	metaHeader.Set("Content-Type", "application/json")

	metaPart, err := mw.CreatePart(metaHeader)
	if err != nil {
		return "", err
	}

	if _, err := metaPart.Write(metaBytes); err != nil {
		return "", err
	}

	modHeader := make(textproto.MIMEHeader)
	modHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, entryName, entryName))
	modHeader.Set("Content-Type", "application/javascript+module")

	modPart, err := mw.CreatePart(modHeader)
	if err != nil {
		return "", err
	}

	if _, err := modPart.Write(bundleBytes); err != nil {
		return "", err
	}

	for _, wp := range wasmPaths {
		wb, err := os.ReadFile(wp) // #nosec G304 — build output
		if err != nil {
			return "", fmt.Errorf("read wasm module %s: %w", wp, err)
		}

		base := filepath.Base(wp)
		wh := make(textproto.MIMEHeader)
		wh.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, base, base))
		wh.Set("Content-Type", "application/wasm")

		wpPart, err := mw.CreatePart(wh)
		if err != nil {
			return "", err
		}

		if _, err := wpPart.Write(wb); err != nil {
			return "", err
		}
	}

	if err := mw.Close(); err != nil {
		return "", err
	}

	url := fmt.Sprintf("https://api.cloudflare.com/client/v4/accounts/%s/workers/scripts/%s/versions", p.accountID, workerName)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	if err != nil {
		return "", err
	}

	req.Header.Set("Authorization", "Bearer "+p.apiToken)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	client := &http.Client{Timeout: 15 * time.Minute}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	var parsed struct {
		Success bool `json:"success"`
		Result  struct {
			ID string `json:"id"`
		} `json:"result"`
		Errors []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", fmt.Errorf("decode version response (HTTP %d): %w", resp.StatusCode, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !parsed.Success || parsed.Result.ID == "" {
		return "", fmt.Errorf("version upload failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	return parsed.Result.ID, nil
}

// Promote shifts 100% of Worker traffic to the canary (or newest) version.
func (p *CloudflareProvider) Promote(ctx context.Context, cfg *config.NextDeployConfig) (string, error) {
	workerName := p.getWorkerName(cfg)

	list, err := p.cf.Workers.Scripts.Deployments.List(ctx, workerName, workers.ScriptDeploymentListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if err != nil {
		return "", fmt.Errorf("list deployments for %s: %w", workerName, err)
	}

	if len(list.Deployments) == 0 || len(list.Deployments[0].Versions) == 0 {
		return "", fmt.Errorf("worker %s has no deployments to promote", workerName)
	}

	latest := list.Deployments[0]
	if len(latest.Versions) == 1 {
		p.log.Info("Worker %s version %s is already receiving 100%% of traffic", workerName, latest.Versions[0].VersionID)

		return latest.Versions[0].VersionID, nil
	}

	targetVersionID, err := p.newestVersionInDeployment(ctx, workerName, latest.Versions)
	if err != nil {
		return "", err
	}

	_, err = p.cf.Workers.Scripts.Deployments.New(ctx, workerName, workers.ScriptDeploymentNewParams{
		AccountID: cloudflare.F(p.accountID),
		Deployment: workers.DeploymentParam{
			Strategy: cloudflare.F(workers.DeploymentStrategyPercentage),
			Versions: cloudflare.F([]workers.DeploymentVersionParam{
				{VersionID: cloudflare.F(targetVersionID), Percentage: cloudflare.F(100.0)},
			}),
		},
	})
	if err != nil {
		return "", fmt.Errorf("promote version %s on %s: %w", targetVersionID, workerName, err)
	}

	p.invalidateDeployHash(ctx, workerName, "promote")

	if err := p.InvalidateCache(ctx, cfg); err != nil {
		p.log.Warn("Promote: cache invalidation failed (non-fatal): %v", err)
	}

	p.log.Info("Promoted %s to 100%% traffic on version %s", workerName, targetVersionID)

	return targetVersionID, nil
}

// newestVersionInDeployment returns the most recently uploaded version in a
// split deployment — the canary `promote` should advance to 100%. Traffic share
// says nothing about which version is new (a `--canary 60` gives the new build
// the majority), so it compares the per-script version numbers, which
// Cloudflare increments on every upload.
func (p *CloudflareProvider) newestVersionInDeployment(ctx context.Context, workerName string, versions []workers.DeploymentVersion) (string, error) {
	numbers := make(map[string]float64, len(versions))
	for _, v := range versions {
		info, err := p.cf.Workers.Scripts.Versions.Get(ctx, workerName, v.VersionID, workers.ScriptVersionGetParams{
			AccountID: cloudflare.F(p.accountID),
		})
		if err != nil {
			return "", fmt.Errorf("promote: read version %s of %s: %w", v.VersionID, workerName, err)
		}

		numbers[v.VersionID] = info.Number
	}

	return pickNewestVersion(versions, numbers)
}

// pickNewestVersion returns the version with the highest version number.
func pickNewestVersion(versions []workers.DeploymentVersion, numbers map[string]float64) (string, error) {
	best, bestNum := "", -1.0

	for _, v := range versions {
		n, ok := numbers[v.VersionID]
		if !ok {
			return "", fmt.Errorf("no version number for %s", v.VersionID)
		}

		if n > bestNum {
			best, bestNum = v.VersionID, n
		}
	}

	if best == "" {
		return "", errors.New("deployment has no versions")
	}

	return best, nil
}
