// Package aws implements the AWS Lambda, S3, and CloudFront serverless provider.
package aws

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	smtypes "github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/aynaash/nextdeploy/v2/assets"
	"github.com/aynaash/nextdeploy/v2/cli/internal/dns"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared"
	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/credstore"
	"github.com/aynaash/nextdeploy/v2/shared/sensitive"
)

const (
	// awsDefaultEnvironmentName is used when nextdeploy.yml sets no
	// app.environment, and as NODE_ENV for the Lambda runtime.
	awsDefaultEnvironmentName = "production"
	// awsDefaultOriginReadTimeout is the CloudFront origin read timeout (in
	// seconds) used when no Lambda timeout is configured.
	awsDefaultOriginReadTimeout int32 = 30
	// awsMaxOriginReadTimeout is the largest origin read timeout CloudFront
	// accepts without a quota increase.
	awsMaxOriginReadTimeout int32 = 60
	// awsCloudFrontDistributionQuota is the default per-account CloudFront
	// distribution limit, used when Service Quotas can't be read.
	awsCloudFrontDistributionQuota int32 = 200
	// awsLambdaBootstrapFileMode is the mode of the bootstrap executable inside
	// an embedded Lambda zip.
	awsLambdaBootstrapFileMode = 0o755
	// awsACMRegion is the only region CloudFront accepts certificates from.
	awsACMRegion = "us-east-1"
	// awsLambdaLastModifiedLayout is the timestamp layout Lambda uses for
	// FunctionConfiguration.LastModified.
	awsLambdaLastModifiedLayout = "2006-01-02T15:04:05.000-0700"
)

// errAWSCloudFrontQuotaReached is returned by CheckServiceQuotas when the
// account is at its CloudFront distribution limit.
var errAWSCloudFrontQuotaReached = errors.New("CloudFront distribution limit reached")

// AWSProvider deploys a Next.js app to AWS Lambda, S3 and CloudFront.
type AWSProvider struct {
	log                 *shared.Logger
	cfg                 aws.Config
	accountID           string
	callerArn           string
	environment         string
	lambdaTimeout       int32
	secretsLayerVersion string
	secretsKmsKeyID     string
	verbose             bool
	// appRole and appRoleARN are this deploy's per-app execution role
	// (prepareAppRole). mainRoleOverride: serverless.iam_role runs the main
	// function instead.
	appRole          *appRoleScope
	appRoleARN       string
	mainRoleOverride bool
}

// Compile-time check that AWSProvider satisfies the serverless contract. The
// contract also fixes the signatures of Destroy and GetResourceMap.
var _ core.Provider = (*AWSProvider)(nil)

// NewAWSProvider returns a provider with logging set up. Initialize must be
// called before any other method.
func NewAWSProvider(verbose bool) *AWSProvider {
	return &AWSProvider{
		log:                 shared.PackageLogger("aws_serverless", "☁️  AWS::"),
		cfg:                 aws.Config{},
		accountID:           "",
		callerArn:           "",
		environment:         "",
		lambdaTimeout:       0,
		secretsLayerVersion: "",
		secretsKmsKeyID:     "",
		verbose:             verbose,
		appRole:             nil,
		appRoleARN:          "",
		mainRoleOverride:    false,
	}
}

// Initialize loads AWS credentials, resolves the caller identity and runs the
// pre-deploy checks.
func (p *AWSProvider) Initialize(ctx context.Context, appCfg *cfgtypes.NextDeployConfig) error {
	p.log.Info("Initializing AWS Serverless Deployment session...")

	p.applyServerlessSettings(appCfg)

	cfg, err := config.LoadDefaultConfig(ctx, p.awsLoadOptions(appCfg)...)
	if err != nil {
		return fmt.Errorf("unable to load AWS SDK config: %w", err)
	}

	p.cfg = cfg
	p.loadCallerIdentity(ctx)

	quotaErr := p.CheckServiceQuotas(ctx)
	if quotaErr != nil {
		p.log.Warn("Quota check: %v", quotaErr)
	}

	return p.probeSecretsExtensionLayer(ctx, appCfg)
}

// Destroy removes the app's CloudFront distributions, Lambda function, S3
// bucket and secret. Every step is best-effort: failures are logged and the
// next resource is still attempted, so the method always returns nil.
func (p *AWSProvider) Destroy(ctx context.Context, appCfg *cfgtypes.NextDeployConfig) error {
	p.log.Info("Destroying AWS Serverless resources for app: %s...", appCfg.App.Name)

	bucketName := p.getS3BucketName(appCfg)

	p.destroyCloudFrontDistributions(ctx, cloudfront.NewFromConfig(p.cfg),
		"nextdeploy-"+strings.ToLower(bucketName), appCfg.App.Domain.Name)
	p.destroyLambdaFunction(ctx, p.getLambdaFunctionName(appCfg))
	p.destroyAssetBucket(ctx, bucketName)
	p.destroyAssetBucket(ctx, p.getDeployBucketName(appCfg))
	p.destroyAppSecret(ctx, p.secretName(appCfg.App.Name))

	p.log.Info("AWS Serverless resources destruction initiated.")
	p.log.Info("Note: IAM role %s was preserved (delete it in IAM once no function uses it).",
		appRoleName(p.getLambdaFunctionName(appCfg)))

	return nil
}

// GetResourceMap summarizes every AWS resource that belongs to the app.
// Lookups that fail leave their fields empty; the error is always nil.
func (p *AWSProvider) GetResourceMap(
	ctx context.Context,
	appCfg *cfgtypes.NextDeployConfig,
) (core.ServerlessResourceMap, error) {
	functionName := p.getLambdaFunctionName(appCfg)
	bucketName := p.getS3BucketName(appCfg)

	res := core.ServerlessResourceMap{
		Provider:             "",
		AppName:              appCfg.App.Name,
		Environment:          awsDefaultEnvironmentName,
		Region:               p.cfg.Region,
		WorkerName:           functionName,
		WorkerURL:            "",
		ActiveVersion:        "",
		Status:               "Unknown",
		BundleSizeKB:         0,
		BundleGzipKB:         0,
		PlacementMode:        "",
		Bindings:             nil,
		ProvisionedResources: nil,
		LambdaARN:            "",
		FunctionURL:          "",
		S3BucketName:         bucketName,
		CloudFrontID:         "",
		CloudFrontDomain:     "",
		CustomDomain:         appCfg.App.Domain.Name,
		CertificateARN:       "",
		CertificateStatus:    "",
		ValidationRecords:    nil,
		DeploymentTime:       time.Now(),
		DNSProvider:          resourceMapDNSProvider(appCfg),
	}

	fillLambdaResourceInfo(ctx, lambda.NewFromConfig(p.cfg), functionName, &res)
	p.fillCloudFrontResourceInfo(ctx, cloudfront.NewFromConfig(p.cfg), "nextdeploy-"+strings.ToLower(bucketName), &res)

	if res.CustomDomain != "" {
		p.fillCertificateResourceInfo(ctx, &res)
	}

	return res, nil
}

// CheckServiceQuotas warns and returns an error when the account has no
// CloudFront distributions left. It counts every page of distributions and
// compares against the account's own quota from Service Quotas (so a raised
// limit is honored), falling back to the AWS default.
func (p *AWSProvider) CheckServiceQuotas(ctx context.Context) error {
	return p.checkCloudFrontQuota(ctx, cloudfront.NewFromConfig(p.cfg), p.serviceQuotasClient())
}

// checkCloudFrontQuota is CheckServiceQuotas with the clients injected.
func (p *AWSProvider) checkCloudFrontQuota(
	ctx context.Context,
	distributions cloudfront.ListDistributionsAPIClient,
	quotas serviceQuotaReader,
) error {
	p.log.Info("Checking AWS service quotas (CloudFront distribution limit)...")

	currentCount, err := countCloudFrontDistributions(ctx, distributions)
	if err != nil {
		return fmt.Errorf("failed to list distributions for quota check: %w", err)
	}

	limit := p.cloudFrontDistributionLimit(ctx, quotas)

	if currentCount >= limit {
		p.log.Warn("CloudFront distribution limit reached (%d/%d used). Deploys may fail.", currentCount, limit)

		return fmt.Errorf("%w (%d/%d)", errAWSCloudFrontQuotaReached, currentCount, limit)
	}

	p.log.Info("CloudFront quota check passed (%d/%d used).", currentCount, limit)

	return nil
}

func (p *AWSProvider) originReadTimeout() int32 {
	timeout := p.lambdaTimeout
	if timeout <= 0 {
		timeout = awsDefaultOriginReadTimeout
	}

	if timeout > awsMaxOriginReadTimeout {
		timeout = awsMaxOriginReadTimeout
	}

	return timeout
}

func (p *AWSProvider) secretName(appName string) string {
	env := p.environment
	if env == "" {
		env = awsDefaultEnvironmentName
	}

	return fmt.Sprintf("nextdeploy/apps/%s/%s", appName, env)
}

func (p *AWSProvider) verboseLog(msg string, args ...any) {
	if p.verbose {
		p.log.Info(msg, args...)
	}
}

// applyServerlessSettings copies the provider-relevant settings out of the
// app config.
func (p *AWSProvider) applyServerlessSettings(appCfg *cfgtypes.NextDeployConfig) {
	p.environment = appCfg.App.Environment
	if appCfg.Serverless != nil {
		p.lambdaTimeout = appCfg.Serverless.Timeout
		p.secretsKmsKeyID = appCfg.Serverless.KMSKeyID
	}
}

// awsLoadOptions turns the region, profile and static credentials found in
// the app config (or the credential store) into SDK load options.
func (p *AWSProvider) awsLoadOptions(appCfg *cfgtypes.NextDeployConfig) []func(*config.LoadOptions) error {
	var opts []func(*config.LoadOptions) error

	region, profile := awsRegionAndProfile(appCfg)
	if region != "" {
		opts = append(opts, config.WithRegion(region))
	}

	if profile != "" {
		p.log.Info("Using AWS Profile: %s", profile)
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}

	staticCreds := loadAWSStaticCreds(appCfg, p.log)
	if staticCreds.accessKey != "" && staticCreds.secretKey != "" {
		sensitive.Register(staticCreds.accessKey, staticCreds.secretKey, staticCreds.sessionToken)
		p.log.Info("Using explicit credentials from %s.", staticCreds.source)
		opts = append(opts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(
				staticCreds.accessKey,
				staticCreds.secretKey,
				staticCreds.sessionToken,
			),
		))
	} else if profile == "" {
		p.log.Info("No profile or explicit credentials found, falling back to default SDK resolution (env/IAM).")
	}

	return opts
}

// awsRegionAndProfile picks the region and profile, preferring the
// serverless block over the generic cloud provider block.
func awsRegionAndProfile(appCfg *cfgtypes.NextDeployConfig) (region, profile string) {
	if appCfg.Serverless != nil {
		region = appCfg.Serverless.Region
		profile = appCfg.Serverless.Profile
	}

	if appCfg.CloudProvider != nil {
		if region == "" {
			region = appCfg.CloudProvider.Region
		}

		if profile == "" {
			profile = appCfg.CloudProvider.Profile
		}
	}

	return region, profile
}

// loadCallerIdentity records the account ID and caller ARN. Failure is only
// a warning because a few auto-generated names depend on it.
func (p *AWSProvider) loadCallerIdentity(ctx context.Context) {
	stsClient := sts.NewFromConfig(p.cfg)

	identity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		p.log.Warn("Unable to fetch AWS Account ID (some auto-naming may fail): %v", err)

		return
	}

	if identity.Account != nil {
		p.accountID = *identity.Account
	}

	if identity.Arn != nil {
		p.callerArn = *identity.Arn
	}
}

// destroyCloudFrontDistributions disables and deletes every distribution
// owned by the app. Like the original loop, the first failure stops the
// remaining distributions from being processed.
func (p *AWSProvider) destroyCloudFrontDistributions(
	ctx context.Context,
	client *cloudfront.Client,
	callerRef, domain string,
) {
	dists, err := p.findManagedDistributions(ctx, client, callerRef, domain)
	if err != nil {
		p.log.Warn("Failed to list CloudFront distributions: %v", err)
	}

	for _, distID := range dists {
		if !p.destroyCloudFrontDistribution(ctx, client, distID) {
			break
		}
	}
}

// destroyCloudFrontDistribution disables (if needed) and deletes one
// distribution. It returns false when the remaining distributions should be
// skipped because this one could not be prepared for deletion.
func (p *AWSProvider) destroyCloudFrontDistribution(
	ctx context.Context,
	client *cloudfront.Client,
	distID string,
) bool {
	p.log.Info("Found CloudFront Distribution to destroy: %s", distID)

	getDist, err := client.GetDistributionConfig(ctx, &cloudfront.GetDistributionConfigInput{Id: aws.String(distID)})
	if err != nil {
		p.log.Warn("Failed to fetch CloudFront distribution config (non-fatal): %v", err)

		return false
	}

	etag := getDist.ETag

	if getDist.DistributionConfig.Enabled != nil && *getDist.DistributionConfig.Enabled {
		var ok bool

		etag, ok = p.disableCloudFrontDistribution(ctx, client, distID, etag, getDist.DistributionConfig)
		if !ok {
			return false
		}
	}

	p.log.Info("Deleting CloudFront Distribution: %s...", distID)

	_, err = client.DeleteDistribution(ctx, &cloudfront.DeleteDistributionInput{
		Id:      aws.String(distID),
		IfMatch: etag,
	})
	if err != nil {
		p.log.Warn("Failed to delete CloudFront distribution (non-fatal): %v", err)
	} else {
		p.log.Info("CloudFront distribution %s deleted.", distID)
	}

	return true
}

// disableCloudFrontDistribution flips Enabled to false and waits for the
// change to deploy. It returns the new ETag and whether deletion may proceed.
func (p *AWSProvider) disableCloudFrontDistribution(
	ctx context.Context,
	client *cloudfront.Client,
	distID string,
	etag *string,
	distCfg *cftypes.DistributionConfig,
) (newETag *string, ok bool) {
	p.log.Info("Disabling CloudFront Distribution: %s...", distID)

	distCfg.Enabled = aws.Bool(false)

	updateOut, err := client.UpdateDistribution(ctx, &cloudfront.UpdateDistributionInput{
		Id:                 aws.String(distID),
		IfMatch:            etag,
		DistributionConfig: distCfg,
	})
	if err != nil {
		p.log.Warn("Failed to disable CloudFront distribution (non-fatal): %v", err)

		return etag, false
	}

	p.log.Info("Waiting for CloudFront distribution %s to reach Deployed state before deletion...", distID)

	waitErr := p.waitForCloudFrontDeployed(ctx, client, distID)
	if waitErr != nil {
		p.log.Warn("CloudFront distribution did not reach Deployed state in time, skipping deletion: %v", waitErr)

		return updateOut.ETag, false
	}

	return updateOut.ETag, true
}

func (p *AWSProvider) destroyLambdaFunction(ctx context.Context, functionName string) {
	p.log.Info("Deleting Lambda Function: %s...", functionName)
	clientLambda := lambda.NewFromConfig(p.cfg)

	_, err := clientLambda.DeleteFunction(ctx, &lambda.DeleteFunctionInput{
		FunctionName: aws.String(functionName),
	})
	if err == nil {
		return
	}

	if _, ok := errors.AsType[*lambdatypes.ResourceNotFoundException](err); ok {
		p.log.Info("Lambda function %s not found.", functionName)
	} else {
		p.log.Warn("Failed to delete Lambda function: %v", err)
	}
}

func (p *AWSProvider) destroyAssetBucket(ctx context.Context, bucketName string) {
	p.log.Info("Emptying and deleting S3 Bucket: %s...", bucketName)

	clientS3 := s3.NewFromConfig(p.cfg)

	emptyErr := p.emptyS3Bucket(ctx, clientS3, bucketName)
	if emptyErr != nil {
		p.log.Warn("Failed to empty S3 bucket: %v", emptyErr)

		return
	}

	_, err := clientS3.DeleteBucket(ctx, &s3.DeleteBucketInput{
		Bucket: aws.String(bucketName),
	})
	if err == nil {
		return
	}

	if isS3NoSuchBucket(err) {
		p.log.Info("S3 bucket %s not found.", bucketName)
	} else {
		p.log.Warn("Failed to delete S3 bucket: %v", err)
	}
}

func (p *AWSProvider) destroyAppSecret(ctx context.Context, secretName string) {
	p.log.Info("Deleting Secret: %s...", secretName)
	clientSM := secretsmanager.NewFromConfig(p.cfg)

	_, err := clientSM.DeleteSecret(ctx, &secretsmanager.DeleteSecretInput{
		SecretId:                   aws.String(secretName),
		ForceDeleteWithoutRecovery: aws.Bool(true),
	})
	if err == nil {
		return
	}

	if _, ok := errors.AsType[*smtypes.ResourceNotFoundException](err); ok {
		p.log.Info("Secret %s not found.", secretName)
	} else {
		p.log.Warn("Failed to delete secret: %v", err)
	}
}

// resourceMapDNSProvider returns the DNS provider named in the SSL config,
// preferring the newer ssl_config block.
func resourceMapDNSProvider(appCfg *cfgtypes.NextDeployConfig) string {
	if appCfg.SSLConfig != nil {
		return appCfg.SSLConfig.DNSProvider
	}

	if appCfg.SSL != nil {
		return appCfg.SSL.DNSProvider
	}

	return ""
}

// fillLambdaResourceInfo records the Lambda ARN, status, deploy time and
// Function URL.
func fillLambdaResourceInfo(
	ctx context.Context,
	client *lambda.Client,
	functionName string,
	res *core.ServerlessResourceMap,
) {
	fnOut, err := client.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(functionName)})

	switch {
	case err != nil:
		res.Status = "Not Deployed"
	case fnOut.Configuration != nil:
		res.LambdaARN = aws.ToString(fnOut.Configuration.FunctionArn)
		res.Status = "Online"

		if deployedAt, ok := parseLambdaLastModified(aws.ToString(fnOut.Configuration.LastModified)); ok {
			res.DeploymentTime = deployedAt
		}
	default:
		// GetFunction succeeded without a configuration: keep "Unknown".
	}

	urlOut, err := client.GetFunctionUrlConfig(ctx, &lambda.GetFunctionUrlConfigInput{
		FunctionName: aws.String(functionName),
	})
	if err == nil {
		res.FunctionURL = aws.ToString(urlOut.FunctionUrl)
	}
}

// parseLambdaLastModified parses Lambda's LastModified timestamp, accepting
// RFC 3339 as a fallback.
func parseLambdaLastModified(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}

	parsed, err := time.Parse(awsLambdaLastModifiedLayout, value)
	if err == nil {
		return parsed, true
	}

	parsed, err = time.Parse(time.RFC3339, value)
	if err == nil {
		return parsed, true
	}

	return time.Time{}, false
}

// fillCloudFrontResourceInfo records the first managed distribution's ID and
// domain name.
func (p *AWSProvider) fillCloudFrontResourceInfo(
	ctx context.Context,
	client *cloudfront.Client,
	callerRef string,
	res *core.ServerlessResourceMap,
) {
	cfDists, err := p.findManagedDistributions(ctx, client, callerRef, res.CustomDomain)
	if err != nil {
		p.verboseLog("  Could not list CloudFront distributions: %v", err)
	}

	if len(cfDists) == 0 {
		return
	}

	distID := cfDists[0]
	res.CloudFrontID = distID

	getDist, err := client.GetDistribution(ctx, &cloudfront.GetDistributionInput{Id: aws.String(distID)})
	if err != nil {
		p.verboseLog("  Could not describe CloudFront distribution %s: %v", distID, err)

		return
	}

	if getDist.Distribution != nil {
		res.CloudFrontDomain = aws.ToString(getDist.Distribution.DomainName)
	}
}

// fillCertificateResourceInfo looks up the ACM certificate for the custom
// domain. ACM certificates for CloudFront always live in us-east-1.
func (p *AWSProvider) fillCertificateResourceInfo(ctx context.Context, res *core.ServerlessResourceMap) {
	acmCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(awsACMRegion))
	if err != nil {
		p.verboseLog("  Could not load AWS config for ACM: %v", err)

		return
	}

	p.describeCertificateInto(ctx, acm.NewFromConfig(acmCfg), res)
}

// describeCertificateInto records the certificate ARN, status and DNS
// validation records for res.CustomDomain.
func (p *AWSProvider) describeCertificateInto(
	ctx context.Context,
	acmClient *acm.Client,
	res *core.ServerlessResourceMap,
) {
	certARN, err := p.findExistingCertificate(ctx, acmClient, res.CustomDomain)
	if err != nil {
		p.verboseLog("  Could not look up ACM certificate for %s: %v", res.CustomDomain, err)
	}

	if certARN == "" {
		return
	}

	res.CertificateARN = certARN

	desc, err := acmClient.DescribeCertificate(ctx, &acm.DescribeCertificateInput{
		CertificateArn: aws.String(certARN),
	})
	if err != nil || desc.Certificate == nil {
		return
	}

	res.CertificateStatus = string(desc.Certificate.Status)

	options := desc.Certificate.DomainValidationOptions
	for i := range options {
		record := options[i].ResourceRecord
		if record == nil {
			continue
		}

		res.ValidationRecords = append(res.ValidationRecords, dns.ValidationRecord{
			Name:   aws.ToString(record.Name),
			Value:  aws.ToString(record.Value),
			Domain: "",
		})
	}
}

func (p *AWSProvider) findManagedDistributions(
	ctx context.Context,
	client *cloudfront.Client,
	callerRef, domain string,
) ([]string, error) {
	var (
		distIDs []string
		marker  *string
	)

	for {
		listOutput, err := client.ListDistributions(ctx, &cloudfront.ListDistributionsInput{
			Marker: marker,
		})
		if err != nil {
			return nil, fmt.Errorf("list CloudFront distributions: %w", err)
		}

		if listOutput.DistributionList == nil {
			break
		}

		distIDs = append(distIDs, p.matchManagedDistributions(listOutput.DistributionList.Items, callerRef, domain)...)

		marker = listOutput.DistributionList.NextMarker
		if aws.ToString(marker) == "" {
			break
		}
	}

	return distIDs, nil
}

// matchManagedDistributions returns the IDs of distributions created by
// NextDeploy (Comment == callerRef) or serving domain as an alias.
func (p *AWSProvider) matchManagedDistributions(
	items []cftypes.DistributionSummary,
	callerRef, domain string,
) []string {
	var distIDs []string

	for i := range items {
		dist := &items[i]

		if dist.Comment != nil && *dist.Comment == callerRef {
			distIDs = append(distIDs, aws.ToString(dist.Id))

			continue
		}

		if domain != "" && dist.Aliases != nil && slices.Contains(dist.Aliases.Items, domain) {
			p.log.Warn("Found distribution %s matching domain alias %s", aws.ToString(dist.Id), domain)

			distIDs = append(distIDs, aws.ToString(dist.Id))
		}
	}

	return distIDs
}

func getEmbeddedLambdaZip(name string) ([]byte, error) {
	binPath := fmt.Sprintf("lambda/%s/bootstrap", name)

	content, err := assets.LambdaBinaries.ReadFile(binPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read embedded lambda %s: %w", name, err)
	}

	return zipLambdaBootstrap(content)
}

// zipLambdaBootstrap wraps an executable as the "bootstrap" entry of a Lambda
// deployment zip.
func zipLambdaBootstrap(content []byte) ([]byte, error) {
	var buf bytes.Buffer

	zipWriter := zip.NewWriter(&buf)

	header := &zip.FileHeader{
		Name:   "bootstrap",
		Method: zip.Deflate,
	}
	header.SetMode(awsLambdaBootstrapFileMode)

	entry, err := zipWriter.CreateHeader(header)
	if err != nil {
		return nil, fmt.Errorf("create bootstrap zip entry: %w", err)
	}

	_, err = entry.Write(content)
	if err != nil {
		return nil, fmt.Errorf("write bootstrap zip entry: %w", err)
	}

	err = zipWriter.Close()
	if err != nil {
		return nil, fmt.Errorf("finish bootstrap zip: %w", err)
	}

	return buf.Bytes(), nil
}

type awsStaticCreds struct {
	accessKey    string
	secretKey    string
	sessionToken string
	source       string
}

func loadAWSStaticCreds(cfg *cfgtypes.NextDeployConfig, log *shared.Logger) awsStaticCreds {
	stored, err := credstore.Load("aws")
	if err == nil {
		if creds, ok := awsStaticCredsFromStore(stored); ok {
			return creds
		}
	}

	return awsStaticCredsFromConfig(cfg, log)
}

// awsStaticCredsFromStore reads a credential-store entry. It reports false
// unless both the access key and the secret key are present.
func awsStaticCredsFromStore(stored map[string]string) (awsStaticCreds, bool) {
	accessKey := stored["access_key_id"]
	secretKey := stored["secret_access_key"]

	if accessKey == "" || secretKey == "" {
		return awsStaticCreds{accessKey: "", secretKey: "", sessionToken: "", source: ""}, false
	}

	return awsStaticCreds{
		accessKey:    accessKey,
		secretKey:    secretKey,
		sessionToken: stored["session_token"],
		source:       "credstore",
	}, true
}

// awsStaticCredsFromConfig reads keys committed to nextdeploy.yml, warning
// that they should move into the encrypted credential store.
func awsStaticCredsFromConfig(cfg *cfgtypes.NextDeployConfig, log *shared.Logger) awsStaticCreds {
	if cfg.CloudProvider == nil || cfg.CloudProvider.AccessKey == "" || cfg.CloudProvider.SecretKey == "" {
		return awsStaticCreds{accessKey: "", secretKey: "", sessionToken: "", source: ""}
	}

	log.Warn("AWS access key loaded from nextdeploy.yml — committing this file leaks creds.")
	log.Warn("Recommended: 'nextdeploy creds set --provider aws' (encrypted, mode 0600).")

	return awsStaticCreds{
		accessKey:    cfg.CloudProvider.AccessKey,
		secretKey:    cfg.CloudProvider.SecretKey,
		sessionToken: "",
		source:       "nextdeploy.yml",
	}
}
