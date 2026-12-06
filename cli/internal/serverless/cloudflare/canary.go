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

// workerCanaryFullTraffic is the whole of a Worker's traffic, in percent.
const workerCanaryFullTraffic = 100

// workerVersionUploadTimeout bounds a single multipart version upload. Bundles
// can be tens of MB over slow links, so this is generous on purpose.
const workerVersionUploadTimeout = 15 * time.Minute

// workerVersionsAPIBaseURL is the Cloudflare v4 API root used for the raw
// multipart version upload (the SDK has no Versions upload helper).
const workerVersionsAPIBaseURL = "https://api.cloudflare.com/client/v4"

var (
	// errWorkerVersionUploadFailed is returned when Cloudflare rejects a
	// version upload or answers without a version ID.
	errWorkerVersionUploadFailed = errors.New("version upload failed")
	// errPromoteNoDeployments is returned by Promote for a Worker that has
	// never been deployed.
	errPromoteNoDeployments = errors.New("has no deployments to promote")
	// errWorkerVersionNumberMissing is returned when a deployment names a
	// version whose number could not be read.
	errWorkerVersionNumberMissing = errors.New("no version number for")
	// errWorkerDeploymentHasNoVersions is returned for an empty deployment.
	errWorkerDeploymentHasNoVersions = errors.New("deployment has no versions")
)

// workerVersionUploadResponse is the v4 envelope returned by the versions
// upload endpoint.
type workerVersionUploadResponse struct {
	Success bool                       `json:"success"`
	Result  workerVersionUploadResult  `json:"result"`
	Errors  []workerVersionUploadError `json:"errors"`
}

// workerVersionUploadResult carries the ID of the uploaded version.
type workerVersionUploadResult struct {
	ID string `json:"id"`
}

// workerVersionUploadError is one entry of the envelope's errors array.
type workerVersionUploadError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// SetCanaryPercent configures a gradual percentage rollout (1..99) for the
// next DeployCompute call. 0 or 100 performs a standard 100% deploy.
func (p *CloudflareProvider) SetCanaryPercent(pct int) {
	p.canaryPercent = pct
}

// deployCanaryVersion uploads a new Worker version via the Versions API and
// splits traffic between the currently live version (100-pct%) and the new
// version (pct%). If no live deployment exists yet, returns fallbackToFull=true
// so DeployCompute performs a standard initial 100% upload.
//
// scriptMeta by value and the always-"worker.mjs" entryName both mirror the
// provider.go call site (owned by another change); fix them together there.
//
//nolint:gocritic,unparam // hugeParam/constant entryName: signature fixed by the provider.go call site.
func (p *CloudflareProvider) deployCanaryVersion(
	ctx context.Context,
	workerName string,
	bundlePath string,
	wasmPaths []string,
	entryName string,
	scriptMeta workers.ScriptUpdateParamsMetadata,
	pct int,
) (fallbackToFull bool, err error) {
	currentVersionID, hasLive, err := p.liveCanaryBaseVersion(ctx, workerName)
	if err != nil {
		return false, err
	}

	if !hasLive {
		p.log.Info("No active Worker deployment found for %s — deploying initial version at 100%% instead of %d%% canary",
			workerName, pct)

		return true, nil
	}

	newVersionID, err := p.uploadWorkerVersionMultipart(ctx, workerName, bundlePath, wasmPaths, entryName, &scriptMeta)
	if err != nil {
		return false, fmt.Errorf("upload canary version: %w", err)
	}

	err = p.newWorkerPercentageDeployment(ctx, workerName, []workers.DeploymentVersionParam{
		{
			VersionID:  cloudflare.F(currentVersionID),
			Percentage: cloudflare.F(float64(workerCanaryFullTraffic - pct)),
		},
		{VersionID: cloudflare.F(newVersionID), Percentage: cloudflare.F(float64(pct))},
	})
	if err != nil {
		return false, fmt.Errorf("create canary deployment (%d%% → %s): %w", pct, newVersionID, err)
	}

	p.log.Info("Canary rollout active on %s: %d%% → %s, %d%% → %s (run `nextdeploy promote` to shift 100%%)",
		workerName, pct, newVersionID, workerCanaryFullTraffic-pct, currentVersionID)
	p.invalidateDeployHash(ctx, workerName, "canary")

	return false, nil
}

// liveCanaryBaseVersion returns the version currently taking most of the
// Worker's traffic. hasLive is false only when the Worker genuinely has no
// deployment yet; any other failure (403 missing scope, 5xx, timeout) is an
// error, because silently promoting an untested build to all traffic is the
// exact outcome a canary exists to prevent.
func (p *CloudflareProvider) liveCanaryBaseVersion(
	ctx context.Context, workerName string,
) (versionID string, hasLive bool, err error) {
	list, err := p.cf.Workers.Scripts.Deployments.List(ctx, workerName, workers.ScriptDeploymentListParams{
		AccountID: cloudflare.F(p.accountID),
	})
	if isCFNotFound(err) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("canary: could not read live deployments for %s "+
			"(refusing to fall back to a 100%% rollout): %w", workerName, err)
	}

	if list == nil || len(list.Deployments) == 0 || len(list.Deployments[0].Versions) == 0 {
		return "", false, nil
	}

	return pickActiveVersion(list.Deployments[0].Versions), true, nil
}

// newWorkerPercentageDeployment creates a percentage-strategy deployment that
// routes traffic across versions.
func (p *CloudflareProvider) newWorkerPercentageDeployment(
	ctx context.Context, workerName string, versions []workers.DeploymentVersionParam,
) error {
	_, err := p.cf.Workers.Scripts.Deployments.New(ctx, workerName, workers.ScriptDeploymentNewParams{
		AccountID: cloudflare.F(p.accountID),
		Deployment: workers.DeploymentParam{
			Strategy: cloudflare.F(workers.DeploymentStrategyPercentage),
			Versions: cloudflare.F(versions),
		},
	})
	if err != nil {
		return fmt.Errorf("new deployment for %s: %w", workerName, err)
	}

	return nil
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
	scriptMeta *workers.ScriptUpdateParamsMetadata,
) (string, error) {
	body, contentType, err := buildWorkerVersionMultipart(scriptMeta, bundlePath, wasmPaths, entryName)
	if err != nil {
		return "", err
	}

	endpoint := fmt.Sprintf("%s/accounts/%s/workers/scripts/%s/versions",
		workerVersionsAPIBaseURL, p.accountID, workerName)

	return p.postWorkerVersion(ctx, endpoint, body, contentType)
}

// buildWorkerVersionMultipart assembles the multipart body for a version
// upload: the metadata part, the entry module, then each wasm module. It
// returns the body and its Content-Type (which carries the boundary).
func buildWorkerVersionMultipart(
	scriptMeta *workers.ScriptUpdateParamsMetadata, bundlePath string, wasmPaths []string, entryName string,
) (body *bytes.Buffer, contentType string, err error) {
	metaBytes, err := json.Marshal(scriptMeta)
	if err != nil {
		return nil, "", fmt.Errorf("marshal version metadata: %w", err)
	}

	bundleBytes, err := os.ReadFile(bundlePath) // #nosec G304 — packager output
	if err != nil {
		return nil, "", fmt.Errorf("read worker bundle: %w", err)
	}

	body = new(bytes.Buffer)
	writer := multipart.NewWriter(body)

	err = writeWorkerVersionPart(writer, `form-data; name="metadata"`, "application/json", metaBytes)
	if err != nil {
		return nil, "", err
	}

	err = writeWorkerVersionPart(writer, workerVersionFileDisposition(entryName),
		"application/javascript+module", bundleBytes)
	if err != nil {
		return nil, "", err
	}

	for _, wasmPath := range wasmPaths {
		wasmBytes, readErr := os.ReadFile(wasmPath) // #nosec G304 — build output
		if readErr != nil {
			return nil, "", fmt.Errorf("read wasm module %s: %w", wasmPath, readErr)
		}

		base := filepath.Base(wasmPath)

		err = writeWorkerVersionPart(writer, workerVersionFileDisposition(base), "application/wasm", wasmBytes)
		if err != nil {
			return nil, "", err
		}
	}

	err = writer.Close()
	if err != nil {
		return nil, "", fmt.Errorf("close version multipart body: %w", err)
	}

	return body, writer.FormDataContentType(), nil
}

// workerVersionFileDisposition is the Content-Disposition of a module part,
// whose form field name and filename are both the module name.
func workerVersionFileDisposition(name string) string {
	return `form-data; name="` + name + `"; filename="` + name + `"`
}

// writeWorkerVersionPart adds one part with the given headers and payload.
func writeWorkerVersionPart(writer *multipart.Writer, disposition, contentType string, data []byte) error {
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", disposition)
	header.Set("Content-Type", contentType)

	part, err := writer.CreatePart(header)
	if err != nil {
		return fmt.Errorf("create version part (%s): %w", disposition, err)
	}

	_, err = part.Write(data)
	if err != nil {
		return fmt.Errorf("write version part (%s): %w", disposition, err)
	}

	return nil
}

// postWorkerVersion sends a prepared multipart body to endpoint and returns
// the created version ID.
func (p *CloudflareProvider) postWorkerVersion(
	ctx context.Context, endpoint string, body io.Reader, contentType string,
) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return "", fmt.Errorf("build version upload request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+p.apiToken)
	req.Header.Set("Content-Type", contentType)

	client := &http.Client{Timeout: workerVersionUploadTimeout}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("send version upload: %w", err)
	}

	defer func() {
		closeErr := resp.Body.Close()
		if closeErr != nil {
			p.log.Warn("Closing version upload response failed (non-fatal): %v", closeErr)
		}
	}()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read version upload response: %w", err)
	}

	return parseWorkerVersionResponse(resp.StatusCode, respBytes)
}

// parseWorkerVersionResponse extracts the version ID from an upload response,
// failing on non-2xx, success=false or a missing ID.
func parseWorkerVersionResponse(status int, respBytes []byte) (string, error) {
	var parsed workerVersionUploadResponse

	err := json.Unmarshal(respBytes, &parsed)
	if err != nil {
		return "", fmt.Errorf("decode version response (HTTP %d): %w", status, err)
	}

	if status < http.StatusOK || status >= http.StatusMultipleChoices || !parsed.Success || parsed.Result.ID == "" {
		return "", fmt.Errorf("%w (HTTP %d): %s", errWorkerVersionUploadFailed, status, strings.TrimSpace(string(respBytes)))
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
		return "", fmt.Errorf("worker %s %w", workerName, errPromoteNoDeployments)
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

	err = p.newWorkerPercentageDeployment(ctx, workerName, []workers.DeploymentVersionParam{
		{VersionID: cloudflare.F(targetVersionID), Percentage: cloudflare.F(float64(workerCanaryFullTraffic))},
	})
	if err != nil {
		return "", fmt.Errorf("promote version %s on %s: %w", targetVersionID, workerName, err)
	}

	p.invalidateDeployHash(ctx, workerName, "promote")

	cacheErr := p.InvalidateCache(ctx, cfg)
	if cacheErr != nil {
		p.log.Warn("Promote: cache invalidation failed (non-fatal): %v", cacheErr)
	}

	p.log.Info("Promoted %s to 100%% traffic on version %s", workerName, targetVersionID)

	return targetVersionID, nil
}

// newestVersionInDeployment returns the most recently uploaded version in a
// split deployment — the canary `promote` should advance to 100%. Traffic share
// says nothing about which version is new (a `--canary 60` gives the new build
// the majority), so it compares the per-script version numbers, which
// Cloudflare increments on every upload.
func (p *CloudflareProvider) newestVersionInDeployment(
	ctx context.Context, workerName string, versions []workers.DeploymentVersion,
) (string, error) {
	numbers := make(map[string]float64, len(versions))

	for i := range versions {
		versionID := versions[i].VersionID

		info, err := p.cf.Workers.Scripts.Versions.Get(ctx, workerName, versionID, workers.ScriptVersionGetParams{
			AccountID: cloudflare.F(p.accountID),
		})
		if err != nil {
			return "", fmt.Errorf("promote: read version %s of %s: %w", versionID, workerName, err)
		}

		numbers[versionID] = info.Number
	}

	return pickNewestVersion(versions, numbers)
}

// pickNewestVersion returns the version with the highest version number.
func pickNewestVersion(versions []workers.DeploymentVersion, numbers map[string]float64) (string, error) {
	best, bestNum := "", -1.0

	for i := range versions {
		versionID := versions[i].VersionID

		number, ok := numbers[versionID]
		if !ok {
			return "", fmt.Errorf("%w %s", errWorkerVersionNumberMissing, versionID)
		}

		if number > bestNum {
			best, bestNum = versionID, number
		}
	}

	if best == "" {
		return "", errWorkerDeploymentHasNoVersions
	}

	return best, nil
}
