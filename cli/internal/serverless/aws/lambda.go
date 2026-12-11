package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// secretsExtensionLayerAccount is the AWS-published account ID that hosts the
// Parameters & Secrets Lambda Extension layer. Pinned per AWS documentation.
// The *version* is resolved at deploy time via ListLayerVersions and cached on
// the provider (p.secretsLayerVersion); the default below is only used as a
// fallback when lambda:ListLayerVersions is unavailable. Last verified: 2026-04.
const (
	secretsExtensionLayerAccount        = "177933130628"
	secretsExtensionLayerName           = "AWS-Parameters-and-Secrets-Lambda-Extension"
	defaultSecretsExtensionLayerVersion = "11"
)

// Lambda defaults, environment variable names and permission identifiers.
const (
	lambdaDefaultHandler        = "bridge.handler"
	lambdaDefaultMemoryMB int32 = 1024
	lambdaDefaultTimeout  int32 = 30
	// lambdaAuxiliaryMemoryMB sizes the Go imgopt / revalidator functions.
	lambdaAuxiliaryMemoryMB int32 = 512

	lambdaEnvSecretName     = "ND_SECRET_NAME"
	lambdaEnvNodeEnv        = "NODE_ENV"
	lambdaEnvSecretsMode    = "ND_SECRETS_MODE" //nolint:gosec // G101 false positive: an env var name, not a credential
	lambdaEnvDistributionID = "DISTRIBUTION_ID"
	// lambdaEnvCustomDomain is the public host bridge.js gives Next.
	lambdaEnvCustomDomain = "ND_CUSTOM_DOMAIN"
	// lambdaEnvCloudFrontDomain is the distribution's *.cloudfront.net host,
	// bridge.js's public host when the app has no custom domain.
	lambdaEnvCloudFrontDomain = "ND_CF_DOMAIN"
	// lambdaEnvOriginGuard holds the origin secret bridge.js and imgopt
	// require in cfOriginSecretHeader.
	lambdaEnvOriginGuard = "ND_ORIGIN_SECRET"
	// lambdaSecretsModeEnv tells bridge.js that secrets live in env vars.
	lambdaSecretsModeEnv = "env"

	lambdaStatementCloudFrontOAC       = "AllowCloudFrontOACAccess"
	lambdaStatementCloudFrontOACInvoke = "AllowCloudFrontOACAccessInvoke"
	lambdaStatementPublicFunctionURL   = "AllowPublicFunctionUrl"
	// lambdaStatementPublicInvoke is the InvokeFunction grant that AWS
	// requires, next to InvokeFunctionUrl, for public Function URLs.
	lambdaStatementPublicInvoke = "AllowPublicFunctionUrlInvoke"
	// lambdaStalePublicURLStatements is how many numbered legacy
	// AllowPublicFunctionUrl-N statements are purged.
	lambdaStalePublicURLStatements = 20
	// staleFunctionURLFixedStatements counts the un-numbered statements purged.
	staleFunctionURLFixedStatements = 2
	lambdaActionInvokeFunctionURL   = "lambda:InvokeFunctionUrl"
	lambdaActionInvokeFunction      = "lambda:InvokeFunction"

	// lambdaLayerVersionRadix is the base of layer version numbers.
	lambdaLayerVersionRadix = 10

	lambdaLogRetentionDays int32 = 30
	// lambdaErrorAlarmPeriodSeconds is the alarm evaluation window (5 minutes).
	lambdaErrorAlarmPeriodSeconds int32 = 300
	// lambdaErrorRateThresholdPercent is the error rate the alarm fires above.
	lambdaErrorRateThresholdPercent = 1.0

	imageOptFormatWebP = "image/webp"
)

// Retry budgets. Delays are passed into the helpers so tests can use tiny
// ones.
const (
	lambdaConfigUpdateAttempts   = 5
	lambdaConfigUpdateRetryDelay = 2 * time.Second
	lambdaCreateAttempts         = 10
	lambdaCreateRetryDelay       = 5 * time.Second
	lambdaStablePollAttempts     = 20
	lambdaStablePollDelay        = 2 * time.Second
	lambdaPermissionAttempts     = 5
	lambdaPermissionRetryDelay   = 2 * time.Second
)

// missingLayerBlockedErr is the error returned to the caller when a deploy is
// refused for lack of lambda:GetLayerVersion. Wrapped with %w at the call site
// so errors.Is/As keep working.
const missingLayerBlockedErr = "missing lambda:GetLayerVersion IAM permission; refusing to leak secrets into " +
	"Lambda env (set serverless.allow_secrets_in_env to override)"

var (
	// errMissingLayerBlocked is the sentinel form of missingLayerBlockedErr.
	errMissingLayerBlocked = errors.New(missingLayerBlockedErr)
	// errLambdaRoleNotPropagated means CreateFunction kept rejecting a new role.
	errLambdaRoleNotPropagated = errors.New("IAM role did not propagate in time")
	// errLambdaUpdateFailed means Lambda reported LastUpdateStatus=Failed.
	errLambdaUpdateFailed = errors.New("lambda update failed")
	// errLambdaStabilityTimeout means the function never left InProgress.
	errLambdaStabilityTimeout = errors.New("timed out waiting for lambda stability")
	// errAuxLambdaCreateFailed prefixes auxiliary CreateFunction failures.
	errAuxLambdaCreateFailed = errors.New("failed to create Auxiliary Lambda")
)

// lambdaRetryPolicy bounds a retry loop.
type lambdaRetryPolicy struct {
	attempts int
	delay    time.Duration
}

// ImageOptConfig is the JSON contract consumed by the imgopt Lambda binary.
// AllowedDomains is the flattened list of every Next.js image source — both
// the legacy `images.domains[]` and the hostnames extracted from
// `images.remotePatterns[]`. The nextcore feature detector merges both into
// HasExternalImages, so the imgopt lambda only needs the flat list.
type ImageOptConfig struct {
	Domains                []string                `json:"domains"`
	RemotePatterns         []imageOptRemotePattern `json:"remotePatterns"`
	LocalPatterns          []imageOptLocalPattern  `json:"localPatterns,omitempty"`
	DeviceSizes            []int                   `json:"deviceSizes,omitempty"`
	ImageSizes             []int                   `json:"imageSizes,omitempty"`
	Qualities              []int                   `json:"qualities,omitempty"`
	Formats                []string                `json:"formats"`
	DangerouslyAllowSVG    bool                    `json:"dangerouslyAllowSVG,omitempty"`
	ContentSecurityPolicy  string                  `json:"contentSecurityPolicy,omitempty"`
	ContentDispositionType string                  `json:"contentDispositionType,omitempty"`
}

// imageOptRemotePattern is one images.remotePatterns entry as imgopt reads
// it; nil fields were absent.
type imageOptRemotePattern struct {
	Protocol string  `json:"protocol,omitempty"`
	Hostname string  `json:"hostname"`
	Port     *string `json:"port,omitempty"`
	Pathname *string `json:"pathname,omitempty"`
	Search   *string `json:"search,omitempty"`
}

// imageOptLocalPattern is one images.localPatterns entry.
type imageOptLocalPattern struct {
	Pathname *string `json:"pathname,omitempty"`
	Search   *string `json:"search,omitempty"`
}

// mainLambdaConfig is everything UpdateFunctionConfiguration needs for the
// main (bridge) function.
type mainLambdaConfig struct {
	functionName      string
	appName           string
	handler           string
	runtime           lambdatypes.Runtime
	layerARN          string
	envVars           map[string]string
	allowSecretsInEnv bool
	// roleARN, when set, moves the function to this execution role.
	roleARN string
}

// DeployCompute deploys the Lambda function, its auxiliary functions and the
// CloudFront distribution in front of them.
func (p *AWSProvider) DeployCompute(
	ctx context.Context,
	pkg *packaging.PackageResult,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
) error {
	if meta.OutputMode == nextcore.OutputModeExport {
		return p.deployStaticOnlyDistribution(ctx, appCfg, meta)
	}

	p.log.Info("Deploying Compute Layer to AWS Lambda for app: %s...", appCfg.App.Name)
	p.warnOutdatedRuntime(appCfg.Serverless)

	client := lambda.NewFromConfig(p.cfg)
	functionName := p.getLambdaFunctionName(appCfg)
	p.verboseLog("  Lambda function name: %s", functionName)

	staged, err := p.prepareMainFunction(ctx, client, pkg, appCfg, meta, functionName)
	if err != nil {
		return err
	}

	edge, err := p.deployEdge(ctx, client, appCfg, meta, functionName, staged.functionURL)
	if err != nil {
		return err
	}

	err = p.makeStagedCodeLive(ctx, client, appCfg, functionName, staged)
	if err != nil {
		return err
	}

	mainCfg := p.mainLambdaConfigFor(appCfg, functionName, edge)

	err = p.configureMainLambda(ctx, client, &mainCfg,
		lambdaRetryPolicy{attempts: lambdaConfigUpdateAttempts, delay: lambdaConfigUpdateRetryDelay})
	if err != nil {
		return err
	}

	err = p.finishOriginAccess(ctx, client, appCfg, meta, edge)
	if err != nil {
		return err
	}

	p.deployRevalidator(ctx, client, appCfg, functionName, edge.queueURL, edge.queueARN)
	p.refreshAppRoleScope(ctx, edge.distributionID)
	p.publishDeployVersion(ctx, client, functionName)

	// Invalidate only now that the new code is live: earlier, edges would
	// refill from the old function. See item 12 in AWS1.md.
	err = p.invalidateCloudFront(ctx, edge.distributionID)
	if err != nil {
		p.log.Warn("Cache invalidation failed (non-fatal): %v", err)
	}

	return nil
}

// stagedMainFunction is the main function after prepareMainFunction: where
// its new code is staged, whether it was just created (with that code) and
// its Function URL.
type stagedMainFunction struct {
	entry       DeploymentEntry
	justCreated bool
	functionURL string
}

// prepareMainFunction runs everything before the edge: the app's execution
// role, the staged zip, logs and alarm, the function (created if missing)
// and its Function URL. Without a Function URL CloudFront has no origin for
// the app, so a failure there is fatal: going on would leave a distribution
// that serves only the bucket.
func (p *AWSProvider) prepareMainFunction(
	ctx context.Context,
	client *lambda.Client,
	pkg *packaging.PackageResult,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	functionName string,
) (*stagedMainFunction, error) {
	err := p.prepareAppRole(ctx, appCfg, functionName)
	if err != nil {
		return nil, err
	}

	entry, err := p.stageLambdaZip(ctx, appCfg, pkg, functionName, meta)
	if err != nil {
		return nil, err
	}

	p.ensureLambdaObservability(ctx, functionName, alarmTopicARN(appCfg.Serverless))

	justCreated, err := p.ensureLambdaFunctionExists(
		ctx, client, functionName, appCfg.App.Name, appCfg.Serverless, entry.S3Bucket, entry.S3Key)
	if err != nil {
		return nil, err
	}

	functionURL, err := p.ensureLambdaFunctionURLExists(ctx, client, functionName)
	if err != nil {
		return nil, fmt.Errorf("lambda function URL for %s: %w", functionName, err)
	}

	return &stagedMainFunction{entry: entry, justCreated: justCreated, functionURL: functionURL}, nil
}

// makeStagedCodeLive points an existing function at the staged zip (a just
// created function already runs it) and only then adds the zip to the
// rollback history, so a deploy that fails earlier leaves no entry.
func (p *AWSProvider) makeStagedCodeLive(
	ctx context.Context,
	client *lambda.Client,
	appCfg *cfgtypes.NextDeployConfig,
	functionName string,
	staged *stagedMainFunction,
) error {
	if !staged.justCreated {
		err := p.updateMainLambdaCode(ctx, client, functionName, staged.entry.S3Bucket, staged.entry.S3Key)
		if err != nil {
			return err
		}
	}

	err := p.recordLiveDeployment(ctx,
		deployBuckets{current: staged.entry.S3Bucket, legacy: p.getS3BucketName(appCfg)}, functionName, staged.entry)
	if err != nil {
		return fmt.Errorf("the new code is live, but recording it in the rollback history failed: %w", err)
	}

	return nil
}

// Rollback reverts the Lambda function to a previous deployed zip using the S3
// deployment history. Target selection:
//   - opts.ToCommit: prefix-match against history GitCommit (errors if not found
//     within retention).
//   - opts.Steps (default 1): walk N entries back from the current (last) one.
//
// This is instant — no HTTP download required.
func (p *AWSProvider) Rollback(
	ctx context.Context,
	appCfg *cfgtypes.NextDeployConfig,
	opts core.RollbackOptions,
) error {
	client := lambda.NewFromConfig(p.cfg)
	functionName := p.getLambdaFunctionName(appCfg)

	p.log.Info("Rolling back Lambda function %s...", functionName)

	// Fetch deployment history from S3 manifest: the deploys bucket, or the
	// assets bucket for apps not deployed since the move.
	history, err := p.getLambdaDeploymentHistory(ctx, p.getDeployBucketName(appCfg), p.getS3BucketName(appCfg),
		functionName)
	if err != nil {
		return fmt.Errorf("rollback failed: %w", err)
	}

	target, err := selectRollbackTarget(history.Entries, history.Active, opts)
	if err != nil {
		return err
	}

	if target.GitDirty {
		p.log.Warn("Target deployment %s was built from a dirty working tree", shortCommit(target.GitCommit))
	}

	label := target.S3Key
	if target.GitCommit != "" {
		label = fmt.Sprintf("%s (commit %s)", target.S3Key, shortCommit(target.GitCommit))
	}

	p.log.Info("Rolling back to: %s", label)

	// Update Lambda code directly from S3 — no download needed.
	_, err = client.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{
		FunctionName: aws.String(functionName),
		S3Bucket:     aws.String(target.S3Bucket),
		S3Key:        aws.String(target.S3Key),
	})
	if err != nil {
		return fmt.Errorf("failed to restore Lambda code from S3: %w", err)
	}

	p.log.Info("Lambda code restored. Waiting for stabilization...")

	waitErr := p.waitForLambdaStable(ctx, client, functionName)
	if waitErr != nil {
		p.log.Warn("Timed out waiting for Lambda stability after rollback: %v", waitErr)
	}

	p.publishRollbackVersion(ctx, client, functionName, target.GitCommit)
	p.recordRollback(ctx, appCfg, functionName, history.Entries, target)

	// Invalidate CloudFront cache.
	invalidateErr := p.InvalidateCache(ctx, appCfg)
	if invalidateErr != nil {
		p.log.Warn("Cache invalidation after rollback failed (non-fatal): %v", invalidateErr)
	}

	p.log.Info("Rollback complete! Lambda is running the previous deployment.")

	return nil
}

// recordRollback marks target as the active deployment in the history, so
// the next rollback counts back from it. Lambda already runs target, so a
// failure is only logged.
func (p *AWSProvider) recordRollback(
	ctx context.Context,
	appCfg *cfgtypes.NextDeployConfig,
	functionName string,
	history []DeploymentEntry,
	target DeploymentEntry,
) {
	err := markRollbackActive(ctx, s3.NewFromConfig(p.cfg), p.getDeployBucketName(appCfg), functionName, history, target)
	if err != nil {
		p.log.Warn("Rolled back, but the deploy history still names the previous deployment as active: %v", err)
	}
}

// isMissingGetLayerVersion reports whether err is an IAM AccessDenied on
// lambda:GetLayerVersion — the one error code we want to react to with the
// opt-in allow_secrets_in_env fallback. Typed API check + substring match:
// defense in depth in case AWS reformats the message.
func isMissingGetLayerVersion(err error) bool {
	if err == nil {
		return false
	}

	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return false
	}

	if apiErr.ErrorCode() != "AccessDeniedException" {
		return false
	}

	return strings.Contains(err.Error(), "lambda:GetLayerVersion")
}

// isLambdaResourceConflict reports whether Lambda rejected a call because
// another update is still in progress.
func isLambdaResourceConflict(err error) bool {
	var conflict *lambdatypes.ResourceConflictException

	return errors.As(err, &conflict)
}

// isIAMRolePropagationError reports whether CreateFunction rejected the role,
// which happens for a few seconds after a role is created.
func isIAMRolePropagationError(err error) bool {
	var invalidParam *lambdatypes.InvalidParameterValueException

	return errors.As(err, &invalidParam) && strings.Contains(err.Error(), "role")
}

// sleepWithContext waits for delay or until ctx is canceled.
func sleepWithContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("retry wait interrupted: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

// secretsExtensionLayerARN returns the layer ARN for the given region using
// the version cached on the provider, falling back to the pinned default when
// none has been resolved yet.
func (p *AWSProvider) secretsExtensionLayerARN(region string) string {
	version := p.secretsLayerVersion
	if version == "" {
		version = defaultSecretsExtensionLayerVersion
	}

	return fmt.Sprintf(
		"arn:aws:lambda:%s:%s:layer:%s:%s",
		region,
		secretsExtensionLayerAccount,
		secretsExtensionLayerName,
		version,
	)
}

// resolveSecretsExtensionLayerVersion asks AWS for the latest published version
// of the Secrets Extension layer. Returns the version as a string, or "" when
// the caller lacks lambda:ListLayerVersions or the call fails — the caller
// should then fall back to defaultSecretsExtensionLayerVersion.
func (p *AWSProvider) resolveSecretsExtensionLayerVersion(
	ctx context.Context,
	client *lambda.Client,
	region string,
) string {
	layerNameARN := fmt.Sprintf(
		"arn:aws:lambda:%s:%s:layer:%s",
		region,
		secretsExtensionLayerAccount,
		secretsExtensionLayerName,
	)

	out, err := client.ListLayerVersions(ctx, &lambda.ListLayerVersionsInput{
		LayerName: aws.String(layerNameARN),
		MaxItems:  aws.Int32(1),
	})
	if err != nil {
		p.log.Warn("Could not list Secrets Extension layer versions (falling back to pinned :%s): %v",
			defaultSecretsExtensionLayerVersion, err)

		return ""
	}

	if len(out.LayerVersions) == 0 {
		return ""
	}

	return strconv.FormatInt(out.LayerVersions[0].Version, lambdaLayerVersionRadix)
}

// probeSecretsExtensionLayer calls GetLayerVersion as a lightweight IAM probe.
// Runs at Initialize time, before any S3 upload or Lambda mutation, so a
// misconfigured deploy fails before it leaves partial state behind.
//
//   - layer resolves + read succeeds → nil (happy path)
//   - AccessDenied on lambda:GetLayerVersion + AllowSecretsInEnv=false → error
//     (bail before mutating anything)
//   - AccessDenied + AllowSecretsInEnv=true → nil (warn now; the existing
//     retry path in ensureMainLambdaUpdatedToCurrentZip handles the fallback
//     layer drop — defense in depth).
//   - any other error → nil (probe is advisory; don't block deploys on
//     transient list/describe failures)
func (p *AWSProvider) probeSecretsExtensionLayer(ctx context.Context, appCfg *cfgtypes.NextDeployConfig) error {
	if appCfg == nil || appCfg.Serverless == nil {
		return nil
	}

	region := p.cfg.Region
	if region == "" {
		return nil
	}

	client := lambda.NewFromConfig(p.cfg)

	// Resolve the latest version up front so every subsequent CreateFunction /
	// UpdateFunctionConfiguration uses the same ARN. Silent fallback to the
	// pinned default if List is unavailable — non-fatal.
	if version := p.resolveSecretsExtensionLayerVersion(ctx, client, region); version != "" {
		p.secretsLayerVersion = version
	}

	layerARN := p.secretsExtensionLayerARN(region)

	probeVersion := p.secretsLayerVersion
	if probeVersion == "" {
		probeVersion = defaultSecretsExtensionLayerVersion
	}

	_, err := client.GetLayerVersion(ctx, &lambda.GetLayerVersionInput{
		LayerName:     aws.String(layerARN),
		VersionNumber: mustAtoi64(probeVersion),
	})
	if err == nil {
		return nil
	}

	if isMissingGetLayerVersion(err) {
		if !appCfg.Serverless.AllowSecretsInEnv {
			p.log.Error("\n%s", missingLayerBlockedBanner)

			return errMissingLayerBlocked
		}

		p.log.Warn("\n%s", missingLayerFallbackBanner)

		return nil
	}

	p.log.Warn("Secrets Extension layer probe returned a non-IAM error (continuing anyway): %v", err)

	return nil
}

// mustAtoi64 parses a non-negative decimal string, returning nil when it
// contains anything but digits.
func mustAtoi64(digits string) *int64 {
	var value int64

	for _, char := range digits {
		if char < '0' || char > '9' {
			return nil
		}

		value = value*lambdaLayerVersionRadix + int64(char-'0')
	}

	return &value
}

// missingLayerBlockedBanner is shown when the IAM principal lacks
// `lambda:GetLayerVersion` AND `serverless.allow_secrets_in_env` is NOT set.
// We fail loudly rather than silently leaking secrets into Lambda env vars.
const missingLayerBlockedBanner = `════════════════════ DEPLOYMENT BLOCKED ════════════════════
IAM user lacks 'lambda:GetLayerVersion' for the AWS Secrets Extension Layer.

Recommended fix: add this permission to your IAM policy:
    {
      "Effect": "Allow",
      "Action": "lambda:GetLayerVersion",
      "Resource": "arn:aws:lambda:*:177933130628:layer:AWS-Parameters-and-Secrets-Lambda-Extension:*"
    }

Insecure escape hatch (NOT RECOMMENDED): set ` + "`serverless.allow_secrets_in_env: true`" + `
in nextdeploy.yml. This injects every secret directly into Lambda environment
variables, where they are visible in the AWS console, CloudTrail, and persist
in every published Lambda version forever (you cannot redact a published version).
════════════════════════════════════════════════════════════`

// missingLayerFallbackBanner is shown when the user has opted into the
// insecure fallback and we're about to drop the Secrets Extension layer.
const missingLayerFallbackBanner = `════════════════════ INSECURE FALLBACK ════════════════════
` + "`serverless.allow_secrets_in_env`" + ` is enabled.
Injecting secrets directly into Lambda env vars.
These will be visible in the AWS console and persist in every Lambda version.
Add lambda:GetLayerVersion to IAM and unset this flag as soon as possible.
════════════════════════════════════════════════════════════`

// lambdaImageOptConfigJSON renders the imgopt Lambda's IMAGE_CONFIG_JSON:
// the app's next.config images block in Next's own shape (imgopt enforces it
// as Next's optimizer does). Empty sizes and qualities fall back to Next's
// defaults inside imgopt. Undeclared localPatterns stay absent (any local
// path), since local sources are fetched through the app and its middleware.
func lambdaImageOptConfigJSON(meta *nextcore.NextCorePayload) (string, error) {
	cfg := ImageOptConfig{
		Domains:                []string{},
		RemotePatterns:         []imageOptRemotePattern{},
		LocalPatterns:          nil,
		DeviceSizes:            nil,
		ImageSizes:             nil,
		Qualities:              nil,
		Formats:                []string{imageOptFormatWebP},
		DangerouslyAllowSVG:    false,
		ContentSecurityPolicy:  "",
		ContentDispositionType: "",
	}

	if images := meta.ImageConfig; images != nil {
		cfg.Domains = append(cfg.Domains, images.Domains...)
		cfg.DeviceSizes = images.DeviceSizes
		cfg.ImageSizes = images.ImageSizes
		cfg.Qualities = images.Qualities
		cfg.DangerouslyAllowSVG = images.DangerouslyAllowSVG
		cfg.ContentSecurityPolicy = images.ContentSecurityPolicy
		cfg.ContentDispositionType = images.ContentDispositionType

		for i := range images.RemotePatterns {
			cfg.RemotePatterns = append(cfg.RemotePatterns, newImageOptRemotePattern(&images.RemotePatterns[i]))
		}

		if images.LocalPatternsConfigured {
			cfg.LocalPatterns = make([]imageOptLocalPattern, 0, len(images.LocalPatterns))
			for i := range images.LocalPatterns {
				cfg.LocalPatterns = append(cfg.LocalPatterns, newImageOptLocalPattern(&images.LocalPatterns[i]))
			}
		}
	}

	jsonBytes, err := json.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("encode image optimization config: %w", err)
	}

	return string(jsonBytes), nil
}

// newImageOptRemotePattern converts one remotePatterns entry; absent fields
// stay absent (nil), which imgopt reads as "any".
func newImageOptRemotePattern(pattern *nextcore.ImageRemotePattern) imageOptRemotePattern {
	out := imageOptRemotePattern{
		Protocol: pattern.Protocol, Hostname: pattern.Hostname, Port: nil, Pathname: nil, Search: nil,
	}

	if pattern.PortConfigured {
		out.Port = aws.String(pattern.Port)
	}

	if pattern.Pathname != "" {
		out.Pathname = aws.String(pattern.Pathname)
	}

	if pattern.SearchConfigured {
		out.Search = aws.String(pattern.Search)
	}

	return out
}

// newImageOptLocalPattern converts one localPatterns entry.
func newImageOptLocalPattern(pattern *nextcore.ImageLocalPattern) imageOptLocalPattern {
	out := imageOptLocalPattern{Pathname: nil, Search: nil}

	if pattern.Pathname != "" {
		out.Pathname = aws.String(pattern.Pathname)
	}

	if pattern.SearchConfigured {
		out.Search = aws.String(pattern.Search)
	}

	return out
}

func (*AWSProvider) getLambdaFunctionName(appCfg *cfgtypes.NextDeployConfig) string {
	return strings.ToLower(fmt.Sprintf("%s-%s", appCfg.App.Name, appCfg.App.Environment))
}

// deploymentDomain prefers the domain detected in the build over the one in
// nextdeploy.yml.
func deploymentDomain(appCfg *cfgtypes.NextDeployConfig, meta *nextcore.NextCorePayload) string {
	if meta.Domain != "" {
		return meta.Domain
	}

	return appCfg.App.Domain.Name
}

// deployStaticOnlyDistribution points CloudFront at the bucket for a static
// export, with index.html as the root object.
func (p *AWSProvider) deployStaticOnlyDistribution(
	ctx context.Context,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
) error {
	p.log.Info("Export Mode detected. Skipping Lambda deployment (static only).")

	bucketName := p.getS3BucketName(appCfg)
	opts := &distributionOptions{originSecret: "", keepLambdaOAC: false, staticOnly: true, userCSP: userDefinedCSP(meta)}

	distributionID, err := p.ensureCloudFrontDistributionExists(ctx, opts, bucketName, "", "",
		deploymentDomain(appCfg, meta))
	if err != nil {
		return fmt.Errorf("CloudFront distribution for the static site: %w", err)
	}

	err = p.updateS3BucketPolicyForOAC(ctx, bucketName, distributionID, s3AllObjects)
	if err != nil {
		p.log.Warn("Failed to update S3 Bucket Policy for OAC: %v", err)
	}

	err = p.invalidateCloudFront(ctx, distributionID)
	if err != nil {
		p.log.Warn("Cache invalidation failed (non-fatal): %v", err)
	}

	return nil
}

// userDefinedCSP reports whether the app sets its own
// Content-Security-Policy (next.config headers).
func userDefinedCSP(meta *nextcore.NextCorePayload) bool {
	return meta != nil && meta.DetectedFeatures != nil && meta.DetectedFeatures.UserDefinedCSP
}

// usesManagedExecutionRole reports whether the deploy relies on the
// NextDeploy-managed IAM role rather than a user-supplied one.
func usesManagedExecutionRole(sCfg *cfgtypes.ServerlessConfig) bool {
	return sCfg == nil || sCfg.IAMRole == "" || strings.Contains(sCfg.IAMRole, "role-name")
}

// stageLambdaZip streams the packaged zip to the deploy bucket. We never read
// it into memory: Lambda is pointed at the S3 object via FunctionCode.S3Key,
// which keeps a 250MB-class zip off the heap and sidesteps the 50MB ceiling on
// direct ZipFile uploads. The object is the deploy artifact, so a failure
// here is fatal. It joins the rollback history once its code is live.
func (p *AWSProvider) stageLambdaZip(
	ctx context.Context,
	appCfg *cfgtypes.NextDeployConfig,
	pkg *packaging.PackageResult,
	functionName string,
	meta *nextcore.NextCorePayload,
) (DeploymentEntry, error) {
	zipPath := pkg.LambdaZipPath
	p.verboseLog("  Lambda zip size: %s (%s)", formatBytes(pkg.LambdaZipSize), zipPath)

	// Deploy zips (the app's server code) live in their own private bucket,
	// never in the one CloudFront reads from.
	bucket := p.getDeployBucketName(appCfg)

	err := p.ensureBucketExists(ctx, s3.NewFromConfig(p.cfg), bucket, appCfg.Serverless.Region)
	if err != nil {
		return DeploymentEntry{}, fmt.Errorf("failed to ensure deploy bucket exists: %w", err)
	}

	entry, err := p.stageLambdaZipToS3(ctx, bucket, functionName, zipPath, meta)
	if err != nil {
		return DeploymentEntry{}, fmt.Errorf("failed to stage lambda zip in S3: %w", err)
	}

	p.log.Info("Deployment zip staged: s3://%s/%s", entry.S3Bucket, entry.S3Key)

	return entry, nil
}

// ensureLambdaObservability creates the log group and error alarm. Both are
// best-effort. topicARN is the alarm's SNS topic; empty means no one is told.
func (p *AWSProvider) ensureLambdaObservability(ctx context.Context, functionName, topicARN string) {
	logErr := p.ensureLogGroupExists(ctx, functionName)
	if logErr != nil {
		p.log.Warn("Failed to ensure Log Group: %v", logErr)
	}

	alarmErr := p.ensureLambdaErrorAlarm(ctx, functionName, topicARN)
	if alarmErr != nil {
		p.log.Warn("Failed to ensure CloudWatch Alarm: %v", alarmErr)
	}
}

// ensureRevalidationQueueFor creates the ISR SQS queue when ISR is enabled.
// It is the single source of truth for the queue URL and ARN.
func (p *AWSProvider) ensureRevalidationQueueFor(
	ctx context.Context,
	appCfg *cfgtypes.NextDeployConfig,
) (queueURL, queueARN string) {
	if appCfg.Serverless == nil || !appCfg.Serverless.IsrRevalidation {
		return "", ""
	}

	queueURL, queueARN, err := p.ensureRevalidationQueueExists(ctx, appCfg.App.Name, appCfg.App.Environment)
	if err != nil {
		p.log.Warn("Failed to ensure Revalidation SQS Queue: %v", err)

		return "", ""
	}

	return queueURL, queueARN
}

// revalidatorName is the ISR revalidation function of a main function.
func revalidatorName(functionName string) string {
	return functionName + "-reval"
}

// alarmTopicARN is serverless.alarm_sns_topic_arn, or empty.
func alarmTopicARN(sCfg *cfgtypes.ServerlessConfig) string {
	if sCfg == nil {
		return ""
	}

	return sCfg.AlarmSNSTopicARN
}

// errorAlarmName is the CloudWatch error alarm of a main function.
func errorAlarmName(functionName string) string {
	return functionName + "-error-rate"
}

// lambdaLogGroupName is the log group Lambda writes a function's logs to.
func lambdaLogGroupName(functionName string) string {
	return "/aws/lambda/" + functionName
}

// imageOptimizerName is the imgopt function of a main function.
func imageOptimizerName(functionName string) string {
	return functionName + "-imgopt"
}

// imageOptimizerEnv is imgopt's environment. appOrigin is the main Function
// URL (local images are fetched through the app, so middleware runs);
// originSecret is "" while CloudFront does not send it yet.
func (p *AWSProvider) imageOptimizerEnv(
	appCfg *cfgtypes.NextDeployConfig, meta *nextcore.NextCorePayload, appOrigin, originSecret string,
) (map[string]string, error) {
	imageConfigJSON, err := lambdaImageOptConfigJSON(meta)
	if err != nil {
		return nil, err
	}

	envVars := map[string]string{
		lambdaEnvDistributionID: appCfg.Serverless.CloudFrontID,
		"SOURCE_BUCKET":         p.getS3BucketName(appCfg),
		"IMAGE_CONFIG_JSON":     imageConfigJSON,
		"APP_ORIGIN":            strings.TrimSuffix(appOrigin, "/"),
	}

	if originSecret != "" {
		envVars[lambdaEnvOriginGuard] = originSecret
	}

	return envVars, nil
}

// deployImageOptimizer deploys the imgopt Lambda (a CloudFront origin) and
// returns its Function URL, or "" if image optimization is off or failed.
func (p *AWSProvider) deployImageOptimizer(
	ctx context.Context,
	client *lambda.Client,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	functionName, appOrigin, originSecret string,
) string {
	if appCfg.Serverless == nil || !appCfg.Serverless.ImageOptimization {
		return ""
	}

	imgOptName := imageOptimizerName(functionName)
	p.verboseLog("  Image Optimization Lambda name: %s", imgOptName)

	zipBytes, err := getEmbeddedLambdaZip("imgopt")
	if err != nil {
		p.log.Warn("Failed to load embedded imgopt lambda (is it built?): %v", err)

		return ""
	}

	envVars, err := p.imageOptimizerEnv(appCfg, meta, appOrigin, originSecret)
	if err != nil {
		p.log.Warn("Failed to ensure Image Optimization Lambda: %v", err)

		return ""
	}

	err = p.ensureAuxiliaryLambdaExists(ctx, client, imgOptName, zipBytes, envVars)
	if err != nil {
		p.log.Warn("Failed to ensure Image Optimization Lambda: %v", err)

		return ""
	}

	imgOptURL, err := p.ensureLambdaFunctionURLExists(ctx, client, imgOptName)
	if err != nil {
		p.log.Warn("Failed to ensure Function URL for Image Optimization Lambda: %v", err)
	}

	return imgOptURL
}

// deployCloudFrontForLambda creates or updates the distribution in front of
// the Lambda, backfills its ID into the config and wires the bucket policy.
// Invalidation is left to the caller, after the new code is live.
func (p *AWSProvider) deployCloudFrontForLambda(
	ctx context.Context,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	opts *distributionOptions,
	functionURL, imgOptURL string,
) (string, error) {
	bucketName := p.getS3BucketName(appCfg)
	domain := deploymentDomain(appCfg, meta)

	p.log.Info("Ensuring CloudFront distribution exists for Lambda origin (Domain: %s)...", domain)

	distributionID, err := p.ensureCloudFrontDistributionExists(ctx, opts, bucketName, functionURL, imgOptURL, domain)
	if err != nil {
		return "", fmt.Errorf("CloudFront distribution: %w", err)
	}

	p.verboseLog("  CloudFront distribution ID: %s", distributionID)

	// Backfill so downstream consumers (reval lambda env, resource map)
	// see the discovered ID even on first deploy. See C2 in REVIEW.md.
	if appCfg.Serverless != nil {
		appCfg.Serverless.CloudFrontID = distributionID
	}

	// 7. Update S3 Bucket Policy for OAC.
	err = p.updateS3BucketPolicyForOAC(ctx, bucketName, distributionID, s3StaticObjects)
	if err != nil {
		p.log.Warn("Failed to update S3 Bucket Policy for OAC: %v", err)
	}

	return distributionID, nil
}

// logDistributionDomain tells the user where the app is reachable and
// returns the distribution's *.cloudfront.net host ("" if unknown).
func (p *AWSProvider) logDistributionDomain(ctx context.Context, distributionID string) string {
	cfClient := cloudfront.NewFromConfig(p.cfg)

	dist, err := cfClient.GetDistribution(ctx, &cloudfront.GetDistributionInput{Id: aws.String(distributionID)})
	if err != nil {
		p.verboseLog("  Could not describe CloudFront distribution %s: %v", distributionID, err)

		return ""
	}

	if dist.Distribution == nil {
		return ""
	}

	domain := aws.ToString(dist.Distribution.DomainName)
	p.log.Info("🚀 Application is accessible at: https://%s", domain)

	return domain
}

// deployRevalidator deploys the ISR revalidation Lambda. It runs AFTER
// CloudFront so DISTRIBUTION_ID is real, and reuses the queue from
// ensureRevalidationQueueFor.
func (p *AWSProvider) deployRevalidator(
	ctx context.Context,
	client *lambda.Client,
	appCfg *cfgtypes.NextDeployConfig,
	functionName, queueURL, queueARN string,
) {
	if appCfg.Serverless == nil || !appCfg.Serverless.IsrRevalidation || queueURL == "" {
		return
	}

	revalName := revalidatorName(functionName)
	p.verboseLog("  ISR Revalidation Lambda name: %s", revalName)

	zipBytes, err := getEmbeddedLambdaZip("revalidator")
	if err != nil {
		p.log.Warn("Failed to load embedded revalidator lambda (is it built?): %v", err)

		return
	}

	envVars := map[string]string{
		lambdaEnvDistributionID: appCfg.Serverless.CloudFrontID,
		"CACHE_BUCKET":          p.getS3BucketName(appCfg),
		"QUEUE_URL":             queueURL,
	}

	err = p.ensureAuxiliaryLambdaExists(ctx, client, revalName, zipBytes, envVars)
	if err != nil {
		p.log.Warn("Failed to ensure Revalidation Lambda: %v", err)

		return
	}

	err = p.ensureLambdaSQSTrigger(ctx, client, revalName, queueARN)
	if err != nil {
		p.log.Warn("Failed to ensure SQS mapping for Revalidation Lambda: %v", err)
	}
}

// updateMainLambdaCode points an existing function at the freshly staged zip.
func (p *AWSProvider) updateMainLambdaCode(
	ctx context.Context,
	client *lambda.Client,
	functionName, bucket, key string,
) error {
	p.log.Info("Updating Lambda function code...")

	_, err := client.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{
		FunctionName: aws.String(functionName),
		S3Bucket:     aws.String(bucket),
		S3Key:        aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("failed to update Lambda code: %w", err)
	}

	p.log.Info("Lambda code updated successfully. Waiting for update to stabilize...")

	waitErr := p.waitForLambdaStable(ctx, client, functionName)
	if waitErr != nil {
		p.log.Warn("Timed out waiting for Lambda stability: %v", waitErr)
	}

	return nil
}

// mainLambdaConfigFor builds the configuration for the main function. The
// queue URL cached by ensureRevalidationQueueFor is reused, which avoids a
// second AWS API call and ensures ND_REVALIDATION_QUEUE is never silently
// dropped on transient errors.
func (p *AWSProvider) mainLambdaConfigFor(
	appCfg *cfgtypes.NextDeployConfig,
	functionName string,
	edge *edgeDeployment,
) mainLambdaConfig {
	handler := lambdaDefaultHandler
	if appCfg.Serverless != nil && appCfg.Serverless.Handler != "" {
		handler = appCfg.Serverless.Handler
	}

	envVars := map[string]string{
		lambdaEnvSecretName: p.secretName(appCfg.App.Name),
		lambdaEnvNodeEnv:    awsDefaultEnvironmentName,
	}

	if edge.queueURL != "" {
		envVars["ND_REVALIDATION_QUEUE"] = edge.queueURL
	}

	if edge.originSecret != "" {
		envVars[lambdaEnvOriginGuard] = edge.originSecret
	}

	if edge.cloudFrontDomain != "" {
		envVars[lambdaEnvCloudFrontDomain] = edge.cloudFrontDomain
	}

	// bridge.js uses the public domain as Host for Next. Behind CloudFront the
	// Lambda only sees its own Function URL host, so without this Next builds
	// absolute URLs (redirects, metadata) on the internal hostname.
	if appCfg.App.Domain.Name != "" {
		envVars[lambdaEnvCustomDomain] = appCfg.App.Domain.Name
	}

	return mainLambdaConfig{
		functionName:      functionName,
		appName:           appCfg.App.Name,
		handler:           handler,
		runtime:           mainLambdaRuntime(appCfg.Serverless),
		layerARN:          p.secretsExtensionLayerARN(p.cfg.Region),
		envVars:           envVars,
		allowSecretsInEnv: appCfg.Serverless.AllowSecretsInEnv,
		roleARN:           p.mainRoleARN(),
	}
}

// mainRoleARN is the role the main function is moved to: the app role,
// unless serverless.iam_role names one (left as the user set it).
func (p *AWSProvider) mainRoleARN() string {
	if p.mainRoleOverride {
		return ""
	}

	return p.appRoleARN
}

// configureMainLambda applies handler, env vars and the Secrets Extension
// layer, retrying while Lambda is busy.
//
// Insecure fallback: only triggered when the IAM principal lacks
// lambda:GetLayerVersion AND the user has explicitly opted in via
// `serverless.allow_secrets_in_env`. Without opt-in we fail loudly so secrets
// are never silently leaked into Lambda env vars / console / CloudTrail /
// version history. Usually the S5 precheck in Initialize has already bailed;
// this branch is defense in depth.
func (p *AWSProvider) configureMainLambda(
	ctx context.Context,
	client *lambda.Client,
	cfg *mainLambdaConfig,
	retry lambdaRetryPolicy,
) error {
	p.log.Info("Updating Lambda configuration (Handler: %s, Runtime: %s)...", cfg.handler, cfg.runtime)

	layers := []string{cfg.layerARN}
	fallbackApplied := false

	for attempt := 0; attempt < retry.attempts; attempt++ {
		// In fallback mode, secrets are fetched and merged into the environment.
		if fallbackApplied {
			p.mergeCloudSecretsIntoEnv(ctx, cfg.appName, cfg.envVars)
		}

		_, err := client.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
			FunctionName: aws.String(cfg.functionName),
			Handler:      aws.String(cfg.handler),
			Runtime:      cfg.runtime,
			Environment:  &lambdatypes.Environment{Variables: cfg.envVars},
			Layers:       layers,
			Role:         optionalString(cfg.roleARN),
		})
		if err == nil {
			return nil
		}

		if isMissingGetLayerVersion(err) && len(layers) > 0 {
			fallbackErr := p.enableSecretsEnvFallback(cfg)
			if fallbackErr != nil {
				return fallbackErr
			}

			layers = nil // remove the layer and retry immediately.
			fallbackApplied = true
			attempt-- // safe: only happens once, the layer is gone afterwards.

			continue
		}

		stopErr := p.waitToRetryConfigUpdate(ctx, err, attempt, retry)
		if stopErr != nil {
			return stopErr
		}
	}

	return nil
}

// waitToRetryConfigUpdate returns nil after waiting when a failed
// configuration update should be retried (Lambda busy, attempts left), or the
// error to give up with.
func (p *AWSProvider) waitToRetryConfigUpdate(
	ctx context.Context,
	updateErr error,
	attempt int,
	retry lambdaRetryPolicy,
) error {
	retryable := isLambdaResourceConflict(updateErr) || isIAMRolePropagationError(updateErr)
	if !retryable || attempt >= retry.attempts-1 {
		p.log.Error("Failed to update Lambda configuration: %v", updateErr)

		return fmt.Errorf("failed to update Lambda configuration: %w", updateErr)
	}

	p.log.Warn("Lambda is busy, retrying configuration update (%d/%d)...", attempt+1, retry.attempts)

	return sleepWithContext(ctx, retry.delay)
}

// enableSecretsEnvFallback refuses the insecure fallback unless the user
// opted in; otherwise it warns and signals the fallback to bridge.js so it
// skips the extension fetch and does not FATAL on "no secrets returned".
func (p *AWSProvider) enableSecretsEnvFallback(cfg *mainLambdaConfig) error {
	if !cfg.allowSecretsInEnv {
		p.log.Error("\n%s", missingLayerBlockedBanner)

		return errMissingLayerBlocked
	}

	p.log.Warn("\n%s", missingLayerFallbackBanner)

	cfg.envVars[lambdaEnvSecretsMode] = lambdaSecretsModeEnv

	return nil
}

// mergeCloudSecretsIntoEnv copies the app's secrets into envVars for the
// insecure env-var fallback.
func (p *AWSProvider) mergeCloudSecretsIntoEnv(ctx context.Context, appName string, envVars map[string]string) {
	p.log.Info("Fallback mode active: Fetching and merging secrets into Lambda environment...")

	cloudSecrets, err := p.GetSecrets(ctx, appName)
	if err != nil {
		p.log.Warn("Failed to fetch cloud secrets for environment injection: %v", err)

		return
	}

	maps.Copy(envVars, cloudSecrets)
	p.log.Success("Injected %d secrets directly into Lambda environment.", len(cloudSecrets))
}

// publishDeployVersion waits for the configuration update to settle and
// publishes a numbered version for rollback support.
func (p *AWSProvider) publishDeployVersion(ctx context.Context, client *lambda.Client, functionName string) {
	p.log.Info("Waiting for Lambda configuration update to stabilize...")

	waitErr := p.waitForLambdaStable(ctx, client, functionName)
	if waitErr != nil {
		p.log.Warn("Timed out waiting for Lambda stability after config update: %v", waitErr)
	}

	pubOutput, err := client.PublishVersion(ctx, &lambda.PublishVersionInput{
		FunctionName: aws.String(functionName),
		Description:  aws.String("nextdeploy deploy " + time.Now().Format(time.RFC3339)),
	})
	if err != nil {
		p.log.Warn("Failed to publish Lambda version (rollback may not work): %v", err)

		return
	}

	p.log.Info("Published Lambda version %s for rollback support.", aws.ToString(pubOutput.Version))
}

// publishRollbackVersion publishes the rollback as a new version, tagged with
// the target commit so the Lambda console shows what is actually running.
func (p *AWSProvider) publishRollbackVersion(
	ctx context.Context,
	client *lambda.Client,
	functionName, gitCommit string,
) {
	_, err := client.PublishVersion(ctx, &lambda.PublishVersionInput{
		FunctionName: aws.String(functionName),
		Description:  aws.String(rollbackVersionDescription(gitCommit, time.Now())),
	})
	if err != nil {
		p.log.Warn("Failed to publish Lambda version for rollback (non-fatal): %v", err)
	}
}

// rollbackVersionDescription labels the version published by a rollback.
func rollbackVersionDescription(gitCommit string, now time.Time) string {
	if gitCommit == "" {
		return "nextdeploy rollback at " + now.Format(time.RFC3339)
	}

	return fmt.Sprintf("nextdeploy rollback to %s at %s", shortCommit(gitCommit), now.Format(time.RFC3339))
}

func (p *AWSProvider) ensureLambdaFunctionExists(
	ctx context.Context,
	client *lambda.Client,
	name, appName string,
	sCfg *cfgtypes.ServerlessConfig,
	s3Bucket, s3Key string,
) (justCreated bool, err error) {
	_, err = client.GetFunction(ctx, &lambda.GetFunctionInput{
		FunctionName: aws.String(name),
	})
	if err == nil {
		return false, nil // Already exists.
	}

	if _, ok := errors.AsType[*lambdatypes.ResourceNotFoundException](err); !ok {
		return false, fmt.Errorf("failed to check Lambda function status: %w", err)
	}

	roleArn, err := p.resolveLambdaRoleARN(sCfg)
	if err != nil {
		return false, err
	}

	createInput := p.mainLambdaCreateInput(name, appName, roleArn, sCfg, s3Bucket, s3Key)

	p.log.Info("Lambda function %s does not exist, creating with role %s (Handler: %s, Runtime: %s)...",
		name, roleArn, aws.ToString(createInput.Handler), createInput.Runtime)

	err = p.createMainLambda(ctx, client, createInput, sCfg,
		lambdaRetryPolicy{attempts: lambdaCreateAttempts, delay: lambdaCreateRetryDelay})
	if err != nil {
		return false, err
	}

	return true, nil
}

// resolveLambdaRoleARN returns the user-supplied role (with ACCOUNT_ID filled
// in) or the managed NextDeploy role.
func (p *AWSProvider) resolveLambdaRoleARN(sCfg *cfgtypes.ServerlessConfig) (string, error) {
	if sCfg.IAMRole != "" && !strings.Contains(sCfg.IAMRole, "role-name") {
		roleArn := sCfg.IAMRole
		if strings.Contains(roleArn, "ACCOUNT_ID") && p.accountID != "" {
			roleArn = strings.ReplaceAll(roleArn, "ACCOUNT_ID", p.accountID)
			p.log.Info("Automatically replaced ACCOUNT_ID placeholder in IAM Role ARN.")
		}

		return roleArn, nil
	}

	if p.appRoleARN != "" {
		return p.appRoleARN, nil
	}

	return "", errNoAppRole
}

// mainLambdaCreateInput builds CreateFunction for the main function with the
// configured handler, runtime, memory and timeout (or their defaults) and the
// managed Secrets Extension layer (Node.js 20 compatible).
func (p *AWSProvider) mainLambdaCreateInput(
	name, appName, roleArn string,
	sCfg *cfgtypes.ServerlessConfig,
	s3Bucket, s3Key string,
) *lambda.CreateFunctionInput {
	handler := lambdaDefaultHandler
	if sCfg.Handler != "" {
		handler = sCfg.Handler
	}

	runtime := mainLambdaRuntime(sCfg)

	memory := lambdaDefaultMemoryMB
	if sCfg.MemorySize != 0 {
		memory = sCfg.MemorySize
	}

	timeout := lambdaDefaultTimeout
	if sCfg.Timeout != 0 {
		timeout = sCfg.Timeout
	}

	return &lambda.CreateFunctionInput{
		Code: &lambdatypes.FunctionCode{
			S3Bucket: aws.String(s3Bucket),
			S3Key:    aws.String(s3Key),
		},
		FunctionName: aws.String(name),
		Role:         aws.String(roleArn),
		Handler:      aws.String(handler),
		Runtime:      runtime,
		Environment: &lambdatypes.Environment{
			Variables: map[string]string{
				lambdaEnvNodeEnv:    awsDefaultEnvironmentName,
				lambdaEnvSecretName: p.secretName(appName),
			},
		},
		Timeout:    aws.Int32(timeout),
		MemorySize: aws.Int32(memory),
		Layers:     []string{p.secretsExtensionLayerARN(p.cfg.Region)},
	}
}

// createMainLambda calls CreateFunction, retrying while a new IAM role
// propagates and dropping the Secrets Extension layer if the user opted into
// the env-var fallback. See configureMainLambda for the security rationale.
func (p *AWSProvider) createMainLambda(
	ctx context.Context,
	client *lambda.Client,
	createInput *lambda.CreateFunctionInput,
	sCfg *cfgtypes.ServerlessConfig,
	retry lambdaRetryPolicy,
) error {
	for attempt := 0; attempt < retry.attempts; attempt++ {
		_, createErr := client.CreateFunction(ctx, createInput)
		if createErr == nil {
			p.log.Info("Lambda function %s created successfully.", aws.ToString(createInput.FunctionName))

			return nil
		}

		if isMissingGetLayerVersion(createErr) && len(createInput.Layers) > 0 {
			if !sCfg.AllowSecretsInEnv {
				p.log.Error("\n%s", missingLayerBlockedBanner)

				return fmt.Errorf("%w. underlying: %w", errMissingLayerBlocked, createErr)
			}

			p.log.Warn("\n%s", missingLayerFallbackBanner)
			dropSecretsLayer(createInput)

			attempt-- // safe: only happens once, the layer is gone afterwards.

			continue
		}

		if isIAMRolePropagationError(createErr) && attempt < retry.attempts-1 {
			p.log.Warn("IAM role not yet propagated, retrying CreateFunction (%d/%d) in %s...",
				attempt+1, retry.attempts, retry.delay)

			sleepErr := sleepWithContext(ctx, retry.delay)
			if sleepErr != nil {
				return sleepErr
			}

			continue
		}

		return fmt.Errorf("failed to create Lambda function: %w", createErr)
	}

	return fmt.Errorf("failed to create Lambda function after %d retries: %w",
		retry.attempts, errLambdaRoleNotPropagated)
}

// dropSecretsLayer removes the Secrets Extension layer and, mirroring the
// UpdateFunctionConfiguration fallback, tells bridge.js to skip the extension
// fetch and avoid the FATAL-on-empty guard.
func dropSecretsLayer(createInput *lambda.CreateFunctionInput) {
	createInput.Layers = nil

	if createInput.Environment != nil && createInput.Environment.Variables != nil {
		createInput.Environment.Variables[lambdaEnvSecretsMode] = lambdaSecretsModeEnv
	}
}

func (p *AWSProvider) waitForLambdaStable(ctx context.Context, client *lambda.Client, functionName string) error {
	return p.waitForLambdaStableWithPolicy(ctx, client, functionName,
		lambdaRetryPolicy{attempts: lambdaStablePollAttempts, delay: lambdaStablePollDelay})
}

// waitForLambdaStableWithPolicy polls GetFunction until the last update has
// succeeded or failed.
func (p *AWSProvider) waitForLambdaStableWithPolicy(
	ctx context.Context,
	client *lambda.Client,
	functionName string,
	poll lambdaRetryPolicy,
) error {
	for range poll.attempts {
		output, err := client.GetFunction(ctx, &lambda.GetFunctionInput{
			FunctionName: aws.String(functionName),
		})
		if err != nil {
			return fmt.Errorf("get Lambda function %s: %w", functionName, err)
		}

		status := output.Configuration.LastUpdateStatus
		p.verboseLog("  Lambda update status: %s", status)

		if status == lambdatypes.LastUpdateStatusSuccessful {
			return nil
		}

		if status == lambdatypes.LastUpdateStatusFailed {
			return fmt.Errorf("%w: %s", errLambdaUpdateFailed, aws.ToString(output.Configuration.LastUpdateStatusReason))
		}

		sleepErr := sleepWithContext(ctx, poll.delay)
		if sleepErr != nil {
			return sleepErr
		}
	}

	return errLambdaStabilityTimeout
}

// ensureLambdaFunctionURLExists returns the function's URL, creating it with
// auth type NONE when missing. An existing URL keeps its auth type until
// openFunctionURL switches it, after CloudFront sends the origin secret.
func (p *AWSProvider) ensureLambdaFunctionURLExists(
	ctx context.Context,
	client *lambda.Client,
	functionName string,
) (string, error) {
	p.log.Info("Ensuring Lambda Function URL exists for %s...", functionName)

	getOutput, err := client.GetFunctionUrlConfig(ctx, &lambda.GetFunctionUrlConfigInput{
		FunctionName: aws.String(functionName),
	})
	if err == nil {
		functionURL := aws.ToString(getOutput.FunctionUrl)
		p.log.Info("Lambda Function URL found: %s", functionURL)

		return functionURL, nil
	}

	if _, ok := errors.AsType[*lambdatypes.ResourceNotFoundException](err); !ok {
		return "", fmt.Errorf("failed to check for Function URL: %w", err)
	}

	p.log.Info("Creating new Function URL for %s...", functionName)

	// NONE, with no resource policy yet: the URL refuses every request until
	// openFunctionURL grants access at the end of the deploy.
	createOutput, err := client.CreateFunctionUrlConfig(ctx, &lambda.CreateFunctionUrlConfigInput{
		FunctionName: aws.String(functionName),
		AuthType:     lambdatypes.FunctionUrlAuthTypeNone,
	})
	if err != nil {
		return "", fmt.Errorf("failed to create Function URL: %w", err)
	}

	return aws.ToString(createOutput.FunctionUrl), nil
}

// functionURLUsesIAM reports whether the function's URL still has AWS_IAM
// auth (deployed before NextDeploy moved to NONE plus an origin secret).
func (p *AWSProvider) functionURLUsesIAM(ctx context.Context, client *lambda.Client, functionName string) bool {
	out, err := client.GetFunctionUrlConfig(ctx, &lambda.GetFunctionUrlConfigInput{
		FunctionName: aws.String(functionName),
	})
	if err != nil {
		p.verboseLog("  Could not read the Function URL config of %s: %v", functionName, err)

		return false
	}

	return out.AuthType == lambdatypes.FunctionUrlAuthTypeAwsIam
}

// openFunctionURL switches the URL to auth type NONE and grants public
// invoke, replacing the CloudFront OAC statements. Access is then gated by
// the origin secret bridge.js and imgopt check: OAC signing replaced the
// viewer's Authorization header and could not sign request bodies, so it
// broke POSTs and Bearer auth.
func (p *AWSProvider) openFunctionURL(ctx context.Context, client *lambda.Client, functionName string) error {
	return p.openFunctionURLWith(ctx, client, functionName,
		lambdaRetryPolicy{attempts: lambdaPermissionAttempts, delay: lambdaPermissionRetryDelay})
}

// openFunctionURLWith does the work of openFunctionURL with an injectable
// retry policy.
func (p *AWSProvider) openFunctionURLWith(
	ctx context.Context, client *lambda.Client, functionName string, retry lambdaRetryPolicy,
) error {
	if p.functionURLUsesIAM(ctx, client, functionName) {
		p.log.Info("Switching the Function URL of %s to auth type NONE (origin secret)...", functionName)

		_, err := client.UpdateFunctionUrlConfig(ctx, &lambda.UpdateFunctionUrlConfigInput{
			FunctionName: aws.String(functionName),
			AuthType:     lambdatypes.FunctionUrlAuthTypeNone,
		})
		if err != nil {
			return fmt.Errorf("switch the Function URL of %s to auth type NONE: %w", functionName, err)
		}
	}

	p.purgeStaleFunctionURLPermissions(ctx, client, functionName)

	err := p.addPublicInvokePermission(ctx, client, &lambda.AddPermissionInput{
		FunctionName:        aws.String(functionName),
		StatementId:         aws.String(lambdaStatementPublicFunctionURL),
		Action:              aws.String(lambdaActionInvokeFunctionURL),
		Principal:           aws.String("*"),
		FunctionUrlAuthType: lambdatypes.FunctionUrlAuthTypeNone,
	}, retry)
	if err != nil {
		return err
	}

	return p.addPublicInvokePermission(ctx, client, &lambda.AddPermissionInput{
		FunctionName:          aws.String(functionName),
		StatementId:           aws.String(lambdaStatementPublicInvoke),
		Action:                aws.String(lambdaActionInvokeFunction),
		Principal:             aws.String("*"),
		InvokedViaFunctionUrl: aws.Bool(true),
	}, retry)
}

// staleFunctionURLStatementIDs lists the permission statements NextDeploy
// added to a Function URL policy in the past and no longer wants: the
// CloudFront OAC grants and the numbered public ones. The two public
// statements openFunctionURL owns are kept, so a redeploy never has a window
// without access.
func staleFunctionURLStatementIDs() []string {
	sids := make([]string, 0, staleFunctionURLFixedStatements+lambdaStalePublicURLStatements)
	sids = append(sids, lambdaStatementCloudFrontOAC, lambdaStatementCloudFrontOACInvoke)

	for i := range lambdaStalePublicURLStatements {
		sids = append(sids, fmt.Sprintf("%s-%d", lambdaStatementPublicFunctionURL, i))
	}

	return sids
}

// purgeStaleFunctionURLPermissions removes old public and OAC statements to
// avoid collisions and stale states. Best-effort.
func (p *AWSProvider) purgeStaleFunctionURLPermissions(
	ctx context.Context,
	client *lambda.Client,
	functionName string,
) {
	p.log.Info("Hardening Function URL permissions (purging old statements)...")

	policyOutput, err := client.GetPolicy(ctx, &lambda.GetPolicyInput{
		FunctionName: aws.String(functionName),
	})
	if err != nil || policyOutput.Policy == nil {
		return
	}

	for _, sid := range staleFunctionURLStatementIDs() {
		if !strings.Contains(*policyOutput.Policy, sid) {
			continue
		}

		_, removeErr := client.RemovePermission(ctx, &lambda.RemovePermissionInput{
			FunctionName: aws.String(functionName),
			StatementId:  aws.String(sid),
		})
		if removeErr != nil {
			p.verboseLog("  Could not remove permission %s: %v", sid, removeErr)
		}
	}
}

// addPublicInvokePermission adds one resource-policy statement, retrying
// while Lambda is busy. A statement that already exists is success.
func (p *AWSProvider) addPublicInvokePermission(
	ctx context.Context,
	client *lambda.Client,
	input *lambda.AddPermissionInput,
	retry lambdaRetryPolicy,
) error {
	action := aws.ToString(input.Action)

	for attempt := range retry.attempts {
		_, err := client.AddPermission(ctx, input)
		if err == nil || strings.Contains(err.Error(), "already exists") {
			p.verboseLog("  Function URL permission '%s' applied.", action)

			return nil
		}

		busy := isLambdaResourceConflict(err) || strings.Contains(err.Error(), "InProgress")
		if !busy || attempt >= retry.attempts-1 {
			return fmt.Errorf("add Function URL permission %s on %s: %w", action, aws.ToString(input.FunctionName), err)
		}

		p.log.Warn("Lambda is busy, retrying permission application '%s' (%d/%d)...", action, attempt+1, retry.attempts)

		sleepErr := sleepWithContext(ctx, retry.delay)
		if sleepErr != nil {
			return sleepErr
		}
	}

	return nil
}

// ensureAuxiliaryLambdaExists creates or updates one of the embedded Go
// Lambdas (imgopt, revalidator).
func (p *AWSProvider) ensureAuxiliaryLambdaExists(
	ctx context.Context,
	client *lambda.Client,
	name string,
	zipContents []byte,
	envVars map[string]string,
) error {
	_, err := client.GetFunction(ctx, &lambda.GetFunctionInput{
		FunctionName: aws.String(name),
	})
	if err == nil {
		return p.updateAuxiliaryLambda(ctx, client, name, zipContents, envVars)
	}

	if _, ok := errors.AsType[*lambdatypes.ResourceNotFoundException](err); !ok {
		return fmt.Errorf("failed to check Auxiliary Lambda status: %w", err)
	}

	if p.appRoleARN == "" {
		return errNoAppRole
	}

	roleArn := p.appRoleARN

	p.log.Info("Creating Auxiliary Lambda function %s...", name)

	createInput := &lambda.CreateFunctionInput{
		Code:         &lambdatypes.FunctionCode{ZipFile: zipContents},
		FunctionName: aws.String(name),
		Role:         aws.String(roleArn),
		Handler:      aws.String("bootstrap"),
		Runtime:      lambdatypes.RuntimeProvidedal2023,
		Environment: &lambdatypes.Environment{
			Variables: envVars,
		},
		Timeout:    aws.Int32(lambdaDefaultTimeout),
		MemorySize: aws.Int32(lambdaAuxiliaryMemoryMB),
	}

	return p.createAuxiliaryLambda(ctx, client, createInput,
		lambdaRetryPolicy{attempts: lambdaCreateAttempts, delay: lambdaCreateRetryDelay})
}

// updateAuxiliaryLambda uploads new code and env vars to an existing
// auxiliary function. A failed env update is only a warning.
func (p *AWSProvider) updateAuxiliaryLambda(
	ctx context.Context,
	client *lambda.Client,
	name string,
	zipContents []byte,
	envVars map[string]string,
) error {
	p.verboseLog("Updating Auxiliary Lambda %s code...", name)

	_, err := client.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{
		FunctionName: aws.String(name),
		ZipFile:      zipContents,
	})
	if err != nil {
		return fmt.Errorf("failed to update Auxiliary Lambda code: %w", err)
	}

	waitErr := p.waitForLambdaStable(ctx, client, name)
	if waitErr != nil {
		p.log.Warn("Auxiliary Lambda %s did not stabilize after code update: %v", name, waitErr)
	}

	_, err = client.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(name),
		Environment: &lambdatypes.Environment{
			Variables: envVars,
		},
		Role: optionalString(p.appRoleARN),
	})
	if err != nil {
		p.log.Warn("Failed to update config for auxiliary lambda %s: %v", name, err)
	}

	return nil
}

// createAuxiliaryLambda calls CreateFunction, retrying while a new IAM role
// propagates.
func (p *AWSProvider) createAuxiliaryLambda(
	ctx context.Context,
	client *lambda.Client,
	createInput *lambda.CreateFunctionInput,
	retry lambdaRetryPolicy,
) error {
	name := aws.ToString(createInput.FunctionName)

	for attempt := range retry.attempts {
		_, err := client.CreateFunction(ctx, createInput)
		if err == nil {
			p.log.Info("Auxiliary Lambda function %s created successfully.", name)

			return nil
		}

		if !isIAMRolePropagationError(err) || attempt >= retry.attempts-1 {
			return fmt.Errorf("%w %s: %w", errAuxLambdaCreateFailed, name, err)
		}

		p.log.Warn("IAM role not yet propagated, retrying CreateFunction (%d/%d)...", attempt+1, retry.attempts)

		sleepErr := sleepWithContext(ctx, retry.delay)
		if sleepErr != nil {
			return sleepErr
		}
	}

	return fmt.Errorf("%w %s after retries", errAuxLambdaCreateFailed, name)
}

func (p *AWSProvider) ensureLogGroupExists(ctx context.Context, functionName string) error {
	p.log.Info("Ensuring CloudWatch Log Group exists with 30-day retention for %s...", functionName)
	logGroupName := lambdaLogGroupName(functionName)
	client := cloudwatchlogs.NewFromConfig(p.cfg)

	_, err := client.CreateLogGroup(ctx, &cloudwatchlogs.CreateLogGroupInput{
		LogGroupName: aws.String(logGroupName),
	})
	if err != nil && !strings.Contains(err.Error(), "AlreadyExists") {
		return fmt.Errorf("failed to create log group: %w", err)
	}

	_, err = client.PutRetentionPolicy(ctx, &cloudwatchlogs.PutRetentionPolicyInput{
		LogGroupName:    aws.String(logGroupName),
		RetentionInDays: aws.Int32(lambdaLogRetentionDays),
	})
	if err != nil {
		return fmt.Errorf("failed to set log retention policy: %w", err)
	}

	return nil
}

// ensureLambdaErrorAlarm creates or updates the function's error-rate alarm:
// errors as a percentage of invocations over 5 minutes, above 1%. A window
// with no invocations has no rate and does not breach. With topicARN set the
// alarm notifies that SNS topic when it fires and when it clears. Without
// it the alarm only shows in the CloudWatch console and API, and ship says
// so.
func (p *AWSProvider) ensureLambdaErrorAlarm(ctx context.Context, functionName, topicARN string) error {
	p.log.Info("Ensuring CloudWatch Alarm (Error Rate > 1%%) exists for %s...", functionName)
	client := cloudwatch.NewFromConfig(p.cfg)

	_, err := client.PutMetricAlarm(ctx, lambdaErrorRateAlarmInput(functionName, topicARN))
	if err != nil {
		return fmt.Errorf("failed to create cloudwatch alarm: %w", err)
	}

	if topicARN == "" {
		p.log.Info("The error alarm %s will fire but notify no one. "+
			"To be told, set serverless.alarm_sns_topic_arn to an SNS topic ARN in nextdeploy.yml.",
			errorAlarmName(functionName))
	}

	return nil
}

// lambdaErrorRateAlarmInput is the error-rate alarm: 100 * Errors /
// Invocations (both Sum over 5 minutes) greater than 1. It used to be
// Sum(Errors) >= 1, which one error tripped, under a description that said
// "error rate exceeds 1%".
//
// topicARN becomes both AlarmActions and OKActions. PutMetricAlarm replaces
// the whole alarm, so an empty topicARN sends no actions and clears any a
// previous deploy set, and a new topic replaces the old one.
func lambdaErrorRateAlarmInput(functionName, topicARN string) *cloudwatch.PutMetricAlarmInput {
	dimensions := []cwtypes.Dimension{{Name: aws.String("FunctionName"), Value: aws.String(functionName)}}

	lambdaSum := func(id, metric string) cwtypes.MetricDataQuery {
		return cwtypes.MetricDataQuery{
			Id: aws.String(id),
			MetricStat: &cwtypes.MetricStat{
				Metric: &cwtypes.Metric{
					Namespace:  aws.String("AWS/Lambda"),
					MetricName: aws.String(metric),
					Dimensions: dimensions,
				},
				Period: aws.Int32(lambdaErrorAlarmPeriodSeconds),
				Stat:   aws.String("Sum"),
			},
			ReturnData: aws.Bool(false),
		}
	}

	var actions []string
	if topicARN != "" {
		actions = []string{topicARN}
	}

	return &cloudwatch.PutMetricAlarmInput{
		AlarmName:        aws.String(errorAlarmName(functionName)),
		AlarmActions:     actions,
		OKActions:        actions,
		AlarmDescription: aws.String("Lambda error rate (Errors / Invocations) above 1% over 5 minutes"),
		Metrics: []cwtypes.MetricDataQuery{
			lambdaSum("errors", "Errors"),
			lambdaSum("invocations", "Invocations"),
			{
				Id:         aws.String("error_rate"),
				Expression: aws.String("100 * errors / invocations"),
				Label:      aws.String("Error rate (%)"),
				ReturnData: aws.Bool(true),
			},
		},
		EvaluationPeriods:  aws.Int32(1),
		Threshold:          aws.Float64(lambdaErrorRateThresholdPercent),
		ComparisonOperator: cwtypes.ComparisonOperatorGreaterThanThreshold,
		TreatMissingData:   aws.String("notBreaching"),
	}
}

// mainLambdaRuntime returns serverless.runtime, or the latest Node runtime
// NextDeploy is tested on. It is applied on create and on every update, so a
// config change (or a new default) reaches functions that already exist.
func mainLambdaRuntime(sCfg *cfgtypes.ServerlessConfig) lambdatypes.Runtime {
	if sCfg != nil && sCfg.Runtime != "" {
		return lambdatypes.Runtime(sCfg.Runtime)
	}

	return lambdatypes.Runtime(cfgtypes.LatestLambdaNodeRuntime)
}

// warnOutdatedRuntime is loud on purpose: an old runtime misses security
// patches, and a deprecated one will stop accepting updates.
func (p *AWSProvider) warnOutdatedRuntime(sCfg *cfgtypes.ServerlessConfig) {
	if sCfg == nil {
		return
	}

	if advice := cfgtypes.LambdaRuntimeAdvice(sCfg.Runtime); advice != "" {
		p.log.Warn("%s", advice)
	}
}
