package aws

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"

	cfgtypes "github.com/aynaash/nextdeploy/v3/shared/config"
)

const (
	// Origin IDs inside the managed distribution.
	cfS3OriginID     = "S3Assets"
	cfLambdaOriginID = "LambdaCompute"
	cfImgOptOriginID = "LambdaImgOpt"

	// Lambda function URL origins only speak HTTPS; the HTTP port is unused
	// but CloudFront requires one.
	cfOriginHTTPPort         int32 = 80
	cfOriginHTTPSPort        int32 = 443
	cfOriginKeepaliveSeconds int32 = 5

	// cfPlaceholderDistributionID is the example ID shipped in sample configs.
	cfPlaceholderDistributionID = "E1234567890ABC"
	// cfDistributionStatusDeployed is the status a distribution settles in.
	cfDistributionStatusDeployed = "Deployed"
	// cfDeployPollInterval and cfDeployPollMaxAttempts bound
	// waitForCloudFrontDeployed; CloudFront disable can take several minutes.
	cfDeployPollInterval    = 10 * time.Second
	cfDeployPollMaxAttempts = 60

	cfOneDaySeconds  int64 = 86400
	cfOneYearSeconds int64 = 31536000
	// cfHSTSMaxAgeSeconds is one year, the HSTS preload list minimum.
	cfHSTSMaxAgeSeconds int32 = 31536000

	// Fallback IDs of the AWS managed cache policies, used when discovery fails.
	cfCachingOptimizedFallbackID = "658327ea-f89d-4fab-a63d-7e88639e58f6"
	cfCachingDisabledFallbackID  = "4135ea2d-6df8-44a3-9df3-4b5a84be39ad"

	cfCachingOptimizedPolicyName = "Managed-CachingOptimized"
	cfCachingDisabledPolicyName  = "Managed-CachingDisabled"
	// cfAllViewerPolicyName is the origin request policy of the Lambda
	// origin. Besides every viewer header but Host (a Function URL needs its
	// own Host), it forwards CloudFront's viewer location headers, among them
	// CloudFront-Viewer-Address, from which the bridge rebuilds
	// X-Forwarded-For. A custom policy cannot do both: allViewerAndWhitelist
	// CloudFront also forwards Host, and allExcept adds no CloudFront headers.
	cfAllViewerPolicyName = "Managed-AllViewerExceptHostHeader"
	// Policies are found by name and never updated in place, so a changed
	// config gets a new name (v2, v3...) and every distribution moves to it
	// on its next deploy.
	cfSSRCachePolicyName        = "NextDeploy-SSR-RespectOriginCC-v2"
	cfImageCachePolicyName      = "NextDeploy-NextImage-Cache-v1"
	cfSecurityHeadersPolicyName = "NextDeploy-Security-Headers-v3"
	// cfSecurityHeadersNoCSPPolicyName is the variant for apps that set
	// their own Content-Security-Policy: it sets neither CSP nor framing.
	cfSecurityHeadersNoCSPPolicyName = "NextDeploy-Security-Headers-AppCSP-v3"
	// cfMaxCacheKeyHeaders is CloudFront's limit on headers in a cache key.
	cfMaxCacheKeyHeaders = 10
	// cfOriginSecretHeader carries the per-app origin secret CloudFront adds
	// to every request to the Lambda Function URLs; bridge.js and imgopt
	// refuse requests without it (their URLs have auth type NONE).
	cfOriginSecretHeader = "x-nextdeploy-origin-secret"
	// cfStaticPathPattern is the only path CloudFront serves from S3: the
	// hashed, immutable build output. Everything else goes to Next (public/,
	// /_next/data, /_next/image without the optimizer), so middleware runs.
	cfStaticPathPattern = "/_next/static/*"
	// cfImagePathPattern routes next/image to the image optimizer.
	cfImagePathPattern = "/_next/image*"
	// cfDefaultRootObject serves a static export's home page at /.
	cfDefaultRootObject = "index.html"

	cfS3OACName     = "nextdeploy-s3-oac"
	cfLambdaOACName = "nextdeploy-lambda-oac"

	// cfStrictContentSecurityPolicy is the CSP header value sent by the
	// security headers policy. It is split only to keep lines short; the
	// bytes are pinned by TestCloudFrontStrictContentSecurityPolicyBytes.
	cfStrictContentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; font-src 'self'; connect-src 'self' https:;"
)

var (
	errCloudFrontDeployWaitTimedOut = errors.New("timed out waiting for CloudFront distribution")
	errCloudFrontPolicyNotFound     = errors.New("not found")
	// errNoLambdaOrigin refuses to reconcile an SSR distribution without its
	// Lambda origin: that would turn the site into a view of the bucket.
	errNoLambdaOrigin = errors.New("no Lambda Function URL for an SSR distribution; refusing to point it at S3 only")
)

var cfDistributionIDPattern = regexp.MustCompile(`^E[A-Z0-9]{10,14}$`)

// cloudFrontCachePolicyAPI finds and creates cache policies.
type cloudFrontCachePolicyAPI interface {
	ListCachePolicies(
		ctx context.Context, params *cloudfront.ListCachePoliciesInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.ListCachePoliciesOutput, error)
	CreateCachePolicy(
		ctx context.Context, params *cloudfront.CreateCachePolicyInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.CreateCachePolicyOutput, error)
}

// cloudFrontOriginRequestPolicyLister finds origin request policies.
type cloudFrontOriginRequestPolicyLister interface {
	ListOriginRequestPolicies(
		ctx context.Context, params *cloudfront.ListOriginRequestPoliciesInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.ListOriginRequestPoliciesOutput, error)
}

// cloudFrontResponseHeadersPolicyAPI finds and creates response headers
// policies.
type cloudFrontResponseHeadersPolicyAPI interface {
	ListResponseHeadersPolicies(
		ctx context.Context, params *cloudfront.ListResponseHeadersPoliciesInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.ListResponseHeadersPoliciesOutput, error)
	CreateResponseHeadersPolicy(
		ctx context.Context, params *cloudfront.CreateResponseHeadersPolicyInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.CreateResponseHeadersPolicyOutput, error)
}

// cloudFrontPolicyAPI is everything resolveCloudFrontPolicies needs.
type cloudFrontPolicyAPI interface {
	cloudFrontCachePolicyAPI
	cloudFrontOriginRequestPolicyLister
	cloudFrontResponseHeadersPolicyAPI
}

// cloudFrontOACAPI finds and creates Origin Access Controls.
type cloudFrontOACAPI interface {
	ListOriginAccessControls(
		ctx context.Context, params *cloudfront.ListOriginAccessControlsInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.ListOriginAccessControlsOutput, error)
	CreateOriginAccessControl(
		ctx context.Context, params *cloudfront.CreateOriginAccessControlInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.CreateOriginAccessControlOutput, error)
}

// cloudFrontSetupAPI is everything prepareDistributionSettings needs.
type cloudFrontSetupAPI interface {
	cloudFrontPolicyAPI
	cloudFrontOACAPI
}

// cloudFrontDistributionGetter reads one distribution.
type cloudFrontDistributionGetter interface {
	GetDistribution(
		ctx context.Context, params *cloudfront.GetDistributionInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.GetDistributionOutput, error)
}

// cloudFrontDistributionAPI creates and updates the managed distribution.
type cloudFrontDistributionAPI interface {
	cloudFrontDistributionGetter
	GetDistributionConfig(
		ctx context.Context, params *cloudfront.GetDistributionConfigInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.GetDistributionConfigOutput, error)
	UpdateDistribution(
		ctx context.Context, params *cloudfront.UpdateDistributionInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.UpdateDistributionOutput, error)
	CreateDistribution(
		ctx context.Context, params *cloudfront.CreateDistributionInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.CreateDistributionOutput, error)
}

// cloudFrontDistributionLister lists distributions page by page.
type cloudFrontDistributionLister interface {
	ListDistributions(
		ctx context.Context, params *cloudfront.ListDistributionsInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.ListDistributionsOutput, error)
}

// cloudFrontInvalidator creates cache invalidations.
type cloudFrontInvalidator interface {
	CreateInvalidation(
		ctx context.Context, params *cloudfront.CreateInvalidationInput, optFns ...func(*cloudfront.Options),
	) (*cloudfront.CreateInvalidationOutput, error)
}

// cloudFrontPolicyIDs are the cache, origin request and response headers
// policies the managed distribution's behaviors point at.
type cloudFrontPolicyIDs struct {
	cachingOptimized string
	ssrCache         string
	imageCache       string
	allViewer        string
	securityHeaders  string
}

// distributionOptions are the per-deploy choices for the managed
// distribution beyond its origins. A nil *distributionOptions is the zero
// value.
type distributionOptions struct {
	// originSecret is sent to the Lambda origins as cfOriginSecretHeader.
	originSecret string
	// keepLambdaOAC keeps SigV4 signing (the Lambda OAC) on the Lambda
	// origins: only while their Function URLs still have AWS_IAM auth, during
	// the migration to auth type NONE.
	keepLambdaOAC bool
	// staticOnly is a static export: S3 is the only origin.
	staticOnly bool
	// userCSP: the app sets its own Content-Security-Policy.
	userCSP bool
}

// cloudFrontDistributionSettings is everything applyDistributionConfig needs
// to know to build or reconcile the managed distribution.
type cloudFrontDistributionSettings struct {
	callerRef  string
	domain     string
	certARN    string
	certIssued bool
	// aliases are the hostnames the distribution answers for once the
	// certificate is issued.
	aliases           []string
	bucketName        string
	region            string
	functionURL       string
	imgOptURL         string
	originReadTimeout int32
	s3OacID           string
	lambdaOacID       string
	policies          cloudFrontPolicyIDs
	originSecret      string
	staticOnly        bool
}

func isPlaceholderDistributionID(id string) bool {
	return id == cfPlaceholderDistributionID || !cfDistributionIDPattern.MatchString(id)
}

// ensureCloudFrontDistributionExists creates or reconciles the managed
// distribution. An SSR deploy (opts not staticOnly) without a Function URL is
// refused: reconciling it would drop the Lambda origin and serve the bucket.
func (p *AWSProvider) ensureCloudFrontDistributionExists(
	ctx context.Context, opts *distributionOptions, bucketName, functionURL, imgOptURL, domain string,
) (string, error) {
	if opts == nil {
		opts = &distributionOptions{originSecret: "", keepLambdaOAC: false, staticOnly: false, userCSP: false}
	}

	if !opts.staticOnly && functionURL == "" {
		return "", errNoLambdaOrigin
	}

	client := cloudfront.NewFromConfig(p.cfg)

	settings, err := p.prepareDistributionSettings(ctx, client, opts, bucketName, functionURL, imgOptURL, domain)
	if err != nil {
		return "", err
	}

	p.log.Info("Checking for existing CloudFront distribution...")

	dists, err := p.findManagedDistributions(ctx, client, settings.callerRef, domain)
	if err != nil {
		return "", fmt.Errorf("failed to discover distributions: %w", err)
	}

	if len(dists) > 0 && dists[0] != "" {
		return p.updateManagedDistribution(ctx, client, dists[0], settings)
	}

	return p.createManagedDistribution(ctx, client, settings)
}

// prepareDistributionSettings ensures the OACs, certificate and policies the
// distribution depends on and gathers their IDs.
func (p *AWSProvider) prepareDistributionSettings(
	ctx context.Context, client cloudFrontSetupAPI, opts *distributionOptions,
	bucketName, functionURL, imgOptURL, domain string,
) (*cloudFrontDistributionSettings, error) {
	// 1. Ensure Origin Access Control (OAC) for S3.
	s3OacID, err := ensureOriginAccessControl(ctx, client, cfS3OACName, cftypes.OriginAccessControlOriginTypesS3)
	if err != nil {
		return nil, fmt.Errorf("failed to ensure S3 OAC exists: %w", err)
	}

	// 1.5 The Lambda OAC is kept only while a Function URL still has AWS_IAM
	// auth (the deploy that migrates it to NONE). OAC always-sign replaces
	// the viewer's Authorization header and cannot sign request bodies Lambda
	// accepts, so POSTs and Bearer auth break behind it.
	var lambdaOacID string

	if opts.keepLambdaOAC && (functionURL != "" || imgOptURL != "") {
		lambdaOacID, err = ensureOriginAccessControl(
			ctx, client, cfLambdaOACName, cftypes.OriginAccessControlOriginTypesLambda)
		if err != nil {
			return nil, fmt.Errorf("failed to ensure Lambda OAC exists: %w", err)
		}
	}

	certARN, certNames := p.resolveDistributionCertificate(ctx, domain)

	policies, err := p.resolveCloudFrontPolicies(ctx, client, securityHeadersPolicyFor(opts))
	if err != nil {
		return nil, err
	}

	return &cloudFrontDistributionSettings{
		callerRef:         "nextdeploy-" + strings.ToLower(bucketName),
		domain:            domain,
		certARN:           certARN,
		certIssued:        certNames != nil,
		aliases:           distributionAliases(domain, certNames),
		bucketName:        bucketName,
		region:            p.cfg.Region,
		functionURL:       functionURL,
		imgOptURL:         imgOptURL,
		originReadTimeout: p.originReadTimeout(),
		s3OacID:           s3OacID,
		lambdaOacID:       lambdaOacID,
		policies:          policies,
		originSecret:      opts.originSecret,
		staticOnly:        opts.staticOnly,
	}, nil
}

// resolveDistributionCertificate ensures an ACM certificate for a custom
// domain and returns its ARN and, once it is issued, the names it covers
// (nil while it is pending). No domain means no certificate.
func (p *AWSProvider) resolveDistributionCertificate(
	ctx context.Context, domain string,
) (certARN string, certNames []string) {
	if domain == "" {
		return "", nil
	}

	certARN, err := p.ensureACMCertificateExists(ctx, domain)
	if err != nil {
		p.log.Warn("Failed to ensure ACM certificate for domain %s: %v", domain, err)
	}

	if certARN == "" {
		return "", nil
	}

	return certARN, p.issuedCertificateNames(ctx, certARN)
}

// distributionAliases is the custom domain plus, for a zone apex whose
// certificate covers it, www.<domain>: the DNS guide tells the user to point
// www at CloudFront, which answers 403 for a host it has no alias for.
func distributionAliases(domain string, certNames []string) []string {
	if domain == "" {
		return nil
	}

	aliases := []string{domain}

	www := "www." + normalizeACMDomain(domain)
	if isZoneApexDomain(normalizeACMDomain(domain)) && slices.Contains(certNames, www) {
		aliases = append(aliases, www)
	}

	return aliases
}

// resolveCloudFrontPolicies discovers the managed policies and ensures our
// custom ones, falling back to managed policies where a custom one fails.
func (p *AWSProvider) resolveCloudFrontPolicies(
	ctx context.Context, client cloudFrontPolicyAPI, securityHeaders *cftypes.ResponseHeadersPolicyConfig,
) (cloudFrontPolicyIDs, error) {
	p.log.Info("Discovering CloudFront policy IDs...")

	cachingOptimizedID, err := getManagedCachePolicyID(ctx, client, cfCachingOptimizedPolicyName)
	if err != nil {
		p.log.Warn("Failed to find Managed-CachingOptimized, using default: %v", err)

		cachingOptimizedID = cfCachingOptimizedFallbackID
	}

	cachingDisabledID, err := getManagedCachePolicyID(ctx, client, cfCachingDisabledPolicyName)
	if err != nil {
		p.log.Warn("Failed to find Managed-CachingDisabled, using default: %v", err)

		cachingDisabledID = cfCachingDisabledFallbackID
	}

	allViewerPolicyID, err := getManagedOriginRequestPolicyID(ctx, client, cfAllViewerPolicyName)
	if err != nil {
		return cloudFrontPolicyIDs{}, fmt.Errorf("failed to discover Managed-AllViewerExceptHostHeader: %w", err)
	}

	securityHeadersPolicyID, err := p.ensureSecurityResponseHeadersPolicy(ctx, client, securityHeaders)
	if err != nil {
		p.log.Warn("Failed to ensure Security Response Headers Policy, continuing without it: %v", err)
	}

	// Custom cache policy for /_next/image* — keys on url/w/q query strings
	// to avoid size collisions (see C7 in REVIEW.md).
	imageCachePolicyID, err := p.ensureImageCachePolicy(ctx, client)
	if err != nil {
		p.log.Warn("Failed to ensure Image Cache Policy, falling back to CachingOptimized (sizes may collide): %v", err)

		imageCachePolicyID = cachingOptimizedID
	}

	// Custom SSR cache policy that honors origin Cache-Control headers
	// instead of disabling all SSR caching wholesale (see C18 in REVIEW.md).
	ssrCachePolicyID, err := p.ensureSSRCachePolicy(ctx, client)
	if err != nil {
		p.log.Warn("Failed to ensure SSR Cache Policy, falling back to CachingDisabled (no SSR cache): %v", err)

		ssrCachePolicyID = cachingDisabledID
	}

	return cloudFrontPolicyIDs{
		cachingOptimized: cachingOptimizedID,
		ssrCache:         ssrCachePolicyID,
		imageCache:       imageCachePolicyID,
		allViewer:        allViewerPolicyID,
		securityHeaders:  securityHeadersPolicyID,
	}, nil
}

// updateManagedDistribution reconciles an existing distribution's config
// and pushes it only when something changed.
func (p *AWSProvider) updateManagedDistribution(
	ctx context.Context, client cloudFrontDistributionAPI, distID string, settings *cloudFrontDistributionSettings,
) (string, error) {
	p.log.Info("Existing CloudFront distribution found: %s. Verifying config...", distID)

	getConfig, err := client.GetDistributionConfig(ctx, &cloudfront.GetDistributionConfigInput{
		Id: aws.String(distID),
	})
	if err != nil {
		return "", fmt.Errorf("failed to get distribution config: %w", err)
	}

	distConfig := getConfig.DistributionConfig
	if applyDistributionConfig(distConfig, settings) {
		p.log.Info("CloudFront configuration update required, applying changes...")

		_, err = client.UpdateDistribution(ctx, &cloudfront.UpdateDistributionInput{
			Id:                 aws.String(distID),
			IfMatch:            getConfig.ETag,
			DistributionConfig: distConfig,
		})
		if err != nil {
			return "", fmt.Errorf("failed to update CloudFront distribution: %w", err)
		}

		p.log.Info("CloudFront distribution configuration updated successfully.")
	} else {
		p.log.Info("CloudFront configuration is already up to date.")
	}

	// Re-emit DNS guidance even on update branch so users who re-run
	// `nextdeploy deploy` while their cert is still pending validation
	// continue to see what records they need to add. See C13 in REVIEW.md.
	p.emitDNSGuide(ctx, settings, distributionDomainName(ctx, client, distID))

	return distID, nil
}

// createManagedDistribution creates the distribution from scratch.
func (p *AWSProvider) createManagedDistribution(
	ctx context.Context, client cloudFrontDistributionAPI, settings *cloudFrontDistributionSettings,
) (string, error) {
	p.log.Info("CloudFront distribution not found, creating one (this may take a few minutes to be fully active)...")

	distConfig := &cftypes.DistributionConfig{}
	applyDistributionConfig(distConfig, settings)

	createOutput, err := client.CreateDistribution(ctx, &cloudfront.CreateDistributionInput{
		DistributionConfig: distConfig,
	})
	if err != nil {
		return "", cloudFrontCreateDistributionError(settings.domain, err)
	}

	var distID, cfDomain string
	if createOutput.Distribution != nil {
		distID = aws.ToString(createOutput.Distribution.Id)
		cfDomain = aws.ToString(createOutput.Distribution.DomainName)
	}

	p.log.Info("CloudFront distribution created: %s (%s)", distID, cfDomain)
	p.emitDNSGuide(ctx, settings, cfDomain)

	return distID, nil
}

// cloudFrontCreateDistributionError explains the common CNAME conflict and
// wraps anything else.
func cloudFrontCreateDistributionError(domain string, err error) error {
	if strings.Contains(err.Error(), "CNAMEAlreadyExists") {
		return fmt.Errorf("CNAME conflict: The domain %s is already associated with another CloudFront distribution. "+
			"Please ensure this domain is not being used by another project in this or another AWS account. "+
			"Error: %w", domain, err)
	}

	return fmt.Errorf("failed to create CloudFront distribution: %w", err)
}

// distributionDomainName fetches the *.cloudfront.net domain for an
// existing distribution. Returns "" on any failure (caller treats it as
// "we couldn't enrich the DNS guide with the CF host").
func distributionDomainName(ctx context.Context, client cloudFrontDistributionGetter, distID string) string {
	out, err := client.GetDistribution(ctx, &cloudfront.GetDistributionInput{
		Id: aws.String(distID),
	})
	if err != nil || out.Distribution == nil || out.Distribution.DomainName == nil {
		return ""
	}

	return *out.Distribution.DomainName
}

// emitDNSGuide writes/refreshes dns.md and prints the action-required banner.
// Safe to call from both the create and update branches; no-ops if there is
// no domain or no cert (i.e. the user is on the default cloudfront.net host).
func (p *AWSProvider) emitDNSGuide(ctx context.Context, settings *cloudFrontDistributionSettings, cfDomain string) {
	if settings.domain == "" || settings.certARN == "" {
		return
	}

	if settings.certIssued {
		p.writeDNSFileCloudFrontOnly(settings.domain, cfDomain)

		return
	}

	p.printDNSValidationRecordsWithCF(ctx, acm.NewFromConfig(p.acmConfig()), settings.certARN, settings.domain, cfDomain)
}

// applyDistributionConfig makes distConfig match settings and reports whether
// anything changed (i.e. whether an UpdateDistribution call is needed).
func applyDistributionConfig(distConfig *cftypes.DistributionConfig, settings *cloudFrontDistributionSettings) bool {
	lambdaHost := originHostFromURL(settings.functionURL)
	imgOptHost := originHostFromURL(settings.imgOptURL)

	changed := applyDistributionIdentity(distConfig, settings.callerRef)

	// 1. Handle Domain Aliases and the viewer certificate.
	if applyViewerCertificate(distConfig, settings) {
		changed = true
	}

	// 3. Handle Origins.
	if reconcileDistributionOrigins(distConfig, expectedDistributionOrigins(settings, lambdaHost, imgOptHost)) {
		changed = true
	}

	// 4. Handle Default Cache Behavior.
	if reconcileDefaultCacheBehavior(distConfig, newDefaultCacheBehavior(settings, lambdaHost)) {
		changed = true
	}

	if applyDefaultRootObject(distConfig, settings) {
		changed = true
	}

	// 5. Handle Cache Behaviors (for static assets when Lambda is active).
	if lambdaHost == "" {
		return clearCacheBehaviors(distConfig) || changed
	}

	if reconcileCacheBehaviors(distConfig, expectedCacheBehaviors(settings, imgOptHost)) {
		changed = true
	}

	return changed
}

// applyDefaultRootObject serves index.html at / for a static export (S3 has
// no directory index) and clears it for SSR, where Next answers /.
func applyDefaultRootObject(distConfig *cftypes.DistributionConfig, settings *cloudFrontDistributionSettings) bool {
	want := ""
	if settings.staticOnly {
		want = cfDefaultRootObject
	}

	if aws.ToString(distConfig.DefaultRootObject) == want {
		return false
	}

	distConfig.DefaultRootObject = aws.String(want)

	return true
}

// applyDistributionIdentity sets the caller reference (once), the comment we
// find the distribution by, and enables it.
func applyDistributionIdentity(distConfig *cftypes.DistributionConfig, callerRef string) bool {
	changed := false

	if distConfig.CallerReference == nil || *distConfig.CallerReference == "" {
		distConfig.CallerReference = aws.String(callerRef)
		changed = true
	}

	if distConfig.Comment == nil || *distConfig.Comment != callerRef {
		distConfig.Comment = aws.String(callerRef)
		changed = true
	}

	if distConfig.Enabled == nil || !*distConfig.Enabled {
		distConfig.Enabled = aws.Bool(true)
		changed = true
	}

	return changed
}

// applyViewerCertificate attaches the custom domain and its certificate once
// the certificate is issued. Until then (or with no custom domain) the
// distribution keeps the default *.cloudfront.net certificate and NO aliases.
func applyViewerCertificate(distConfig *cftypes.DistributionConfig, settings *cloudFrontDistributionSettings) bool {
	if settings.domain != "" && settings.certARN != "" && settings.certIssued {
		aliasChanged := false

		for _, alias := range append([]string{settings.domain}, settings.aliases...) {
			if ensureDistributionAlias(distConfig, alias) {
				aliasChanged = true
			}
		}

		certChanged := ensureACMViewerCertificate(distConfig, settings.certARN)

		return aliasChanged || certChanged
	}

	if distConfig.ViewerCertificate != nil {
		return false
	}

	distConfig.ViewerCertificate = &cftypes.ViewerCertificate{
		CloudFrontDefaultCertificate: aws.Bool(true),
	}

	return true
}

// ensureDistributionAlias adds domain to the distribution's aliases.
func ensureDistributionAlias(distConfig *cftypes.DistributionConfig, domain string) bool {
	if distConfig.Aliases != nil && slices.Contains(distConfig.Aliases.Items, domain) {
		return false
	}

	if distConfig.Aliases == nil {
		distConfig.Aliases = &cftypes.Aliases{Items: []string{}, Quantity: aws.Int32(0)}
	}

	distConfig.Aliases.Items = append(distConfig.Aliases.Items, domain)
	distConfig.Aliases.Quantity = aws.Int32(int32Len(len(distConfig.Aliases.Items)))

	return true
}

// ensureACMViewerCertificate points the distribution at certARN (SNI, TLS 1.2+).
func ensureACMViewerCertificate(distConfig *cftypes.DistributionConfig, certARN string) bool {
	current := distConfig.ViewerCertificate
	if current != nil && current.ACMCertificateArn != nil && *current.ACMCertificateArn == certARN {
		return false
	}

	distConfig.ViewerCertificate = &cftypes.ViewerCertificate{
		ACMCertificateArn:            aws.String(certARN),
		SSLSupportMethod:             cftypes.SSLSupportMethodSniOnly,
		MinimumProtocolVersion:       cftypes.MinimumProtocolVersionTLSv122021,
		CloudFrontDefaultCertificate: aws.Bool(false),
	}

	return true
}

// originHostFromURL turns a Lambda function URL into the bare host
// CloudFront wants as an origin domain. An empty URL gives "".
func originHostFromURL(functionURL string) string {
	host := strings.TrimPrefix(functionURL, "https://")

	return strings.TrimSuffix(host, "/")
}

// expectedDistributionOrigins lists the origins the distribution should
// have: always S3, plus the Lambda and image optimizer origins when present.
func expectedDistributionOrigins(
	settings *cloudFrontDistributionSettings, lambdaHost, imgOptHost string,
) []cftypes.Origin {
	origins := []cftypes.Origin{
		{
			Id:                    aws.String(cfS3OriginID),
			DomainName:            aws.String(fmt.Sprintf("%s.s3.%s.amazonaws.com", settings.bucketName, settings.region)),
			OriginPath:            aws.String(""),
			OriginAccessControlId: aws.String(settings.s3OacID),
			CustomHeaders:         &cftypes.CustomHeaders{Quantity: aws.Int32(0)},
			S3OriginConfig: &cftypes.S3OriginConfig{
				OriginAccessIdentity: aws.String(""),
			},
		},
	}

	if lambdaHost != "" {
		origins = append(origins, newLambdaURLOrigin(cfLambdaOriginID, lambdaHost, settings))
	}

	if imgOptHost != "" {
		origins = append(origins, newLambdaURLOrigin(cfImgOptOriginID, imgOptHost, settings))
	}

	return origins
}

// newLambdaURLOrigin builds an HTTPS-only custom origin for a Lambda URL
// that sends the origin secret header.
func newLambdaURLOrigin(originID, host string, settings *cloudFrontDistributionSettings) cftypes.Origin {
	return cftypes.Origin{
		Id:                    aws.String(originID),
		DomainName:            aws.String(host),
		OriginPath:            aws.String(""),
		OriginAccessControlId: aws.String(settings.lambdaOacID),
		CustomHeaders:         originSecretHeaders(settings.originSecret),
		CustomOriginConfig: &cftypes.CustomOriginConfig{
			HTTPPort:             aws.Int32(cfOriginHTTPPort),
			HTTPSPort:            aws.Int32(cfOriginHTTPSPort),
			OriginProtocolPolicy: cftypes.OriginProtocolPolicyHttpsOnly,
			OriginSslProtocols: &cftypes.OriginSslProtocols{
				Quantity: aws.Int32(1),
				Items:    []cftypes.SslProtocol{cftypes.SslProtocolTLSv12},
			},
			OriginReadTimeout:      aws.Int32(settings.originReadTimeout),
			OriginKeepaliveTimeout: aws.Int32(cfOriginKeepaliveSeconds),
		},
	}
}

// originSecretHeaders is the origin custom header list carrying secret
// (none when secret is "").
func originSecretHeaders(secret string) *cftypes.CustomHeaders {
	if secret == "" {
		return &cftypes.CustomHeaders{Quantity: aws.Int32(0)}
	}

	return &cftypes.CustomHeaders{
		Quantity: aws.Int32(1),
		Items: []cftypes.OriginCustomHeader{
			{HeaderName: aws.String(cfOriginSecretHeader), HeaderValue: aws.String(secret)},
		},
	}
}

// originSecretOf returns the origin secret a distribution config sends to
// its Lambda origin, or "" when it sends none.
func originSecretOf(distConfig *cftypes.DistributionConfig) string {
	if distConfig == nil || distConfig.Origins == nil {
		return ""
	}

	for i := range distConfig.Origins.Items {
		if aws.ToString(distConfig.Origins.Items[i].Id) == cfLambdaOriginID {
			return originHeaderSecret(&distConfig.Origins.Items[i])
		}
	}

	return ""
}

// originHeaderSecret is the origin secret header one origin sends, or "".
func originHeaderSecret(origin *cftypes.Origin) string {
	if origin.CustomHeaders == nil {
		return ""
	}

	for _, header := range origin.CustomHeaders.Items {
		if strings.EqualFold(aws.ToString(header.HeaderName), cfOriginSecretHeader) {
			return aws.ToString(header.HeaderValue)
		}
	}

	return ""
}

// reconcileDistributionOrigins replaces the origins when their count is off,
// otherwise patches each known origin's host, OAC and Lambda config.
func reconcileDistributionOrigins(distConfig *cftypes.DistributionConfig, expected []cftypes.Origin) bool {
	if distConfig.Origins == nil || int(aws.ToInt32(distConfig.Origins.Quantity)) != len(expected) {
		distConfig.Origins = &cftypes.Origins{
			Quantity: aws.Int32(int32Len(len(expected))),
			Items:    expected,
		}

		return true
	}

	changed := false

	for i := range distConfig.Origins.Items {
		if reconcileOrigin(&distConfig.Origins.Items[i], expected) {
			changed = true
		}
	}

	return changed
}

// reconcileOrigin patches origin from the expected origin with the same ID.
func reconcileOrigin(origin *cftypes.Origin, expected []cftypes.Origin) bool {
	changed := false

	for i := range expected {
		want := &expected[i]
		if aws.ToString(origin.Id) != aws.ToString(want.Id) {
			continue
		}

		if aws.ToString(origin.DomainName) != aws.ToString(want.DomainName) {
			origin.DomainName = want.DomainName
			changed = true
		}

		if aws.ToString(origin.OriginAccessControlId) != aws.ToString(want.OriginAccessControlId) {
			origin.OriginAccessControlId = want.OriginAccessControlId
			changed = true
		}

		if originHeaderSecret(origin) != originHeaderSecret(want) || customHeaderCount(origin) != customHeaderCount(want) {
			origin.CustomHeaders = want.CustomHeaders
			changed = true
		}

		// Ensure CustomOriginConfig for Lambda if missing.
		if isLambdaOriginID(aws.ToString(origin.Id)) && origin.CustomOriginConfig == nil {
			origin.CustomOriginConfig = want.CustomOriginConfig
			changed = true
		}
	}

	return changed
}

// customHeaderCount is how many custom headers an origin sends.
func customHeaderCount(origin *cftypes.Origin) int32 {
	if origin.CustomHeaders == nil {
		return 0
	}

	return aws.ToInt32(origin.CustomHeaders.Quantity)
}

// isLambdaOriginID reports whether originID is one of the Lambda URL origins.
func isLambdaOriginID(originID string) bool {
	return originID == cfLambdaOriginID || originID == cfImgOptOriginID
}

// readOnlyAllowedMethods allows and caches GET and HEAD.
func readOnlyAllowedMethods() *cftypes.AllowedMethods {
	methods := []cftypes.Method{cftypes.MethodGet, cftypes.MethodHead}

	return &cftypes.AllowedMethods{
		Quantity:      aws.Int32(int32Len(len(methods))),
		Items:         methods,
		CachedMethods: cachedReadMethods(),
	}
}

// allHTTPAllowedMethods allows every method SSR needs but caches only reads.
func allHTTPAllowedMethods() *cftypes.AllowedMethods {
	methods := []cftypes.Method{
		cftypes.MethodGet, cftypes.MethodHead, cftypes.MethodOptions, cftypes.MethodPut,
		cftypes.MethodPatch, cftypes.MethodPost, cftypes.MethodDelete,
	}

	return &cftypes.AllowedMethods{
		Quantity:      aws.Int32(int32Len(len(methods))),
		Items:         methods,
		CachedMethods: cachedReadMethods(),
	}
}

// cachedReadMethods caches GET and HEAD responses.
func cachedReadMethods() *cftypes.CachedMethods {
	methods := []cftypes.Method{cftypes.MethodGet, cftypes.MethodHead}

	return &cftypes.CachedMethods{
		Quantity: aws.Int32(int32Len(len(methods))),
		Items:    methods,
	}
}

// newDefaultCacheBehavior is the default behavior the distribution should
// have. For Lambda-backed SSR we use the custom SSR cache policy which honors
// origin Cache-Control headers (so the app can opt cacheable responses into
// edge caching) instead of CachingDisabled which forces every request to hit
// Lambda. See C18 in REVIEW.md.
func newDefaultCacheBehavior(
	settings *cloudFrontDistributionSettings, lambdaHost string,
) *cftypes.DefaultCacheBehavior {
	behavior := &cftypes.DefaultCacheBehavior{
		TargetOriginId:             aws.String(cfS3OriginID),
		ViewerProtocolPolicy:       cftypes.ViewerProtocolPolicyRedirectToHttps,
		CachePolicyId:              aws.String(settings.policies.cachingOptimized),
		OriginRequestPolicyId:      nil,
		AllowedMethods:             readOnlyAllowedMethods(),
		FieldLevelEncryptionId:     aws.String(""),
		LambdaFunctionAssociations: &cftypes.LambdaFunctionAssociations{Quantity: aws.Int32(0)},
		FunctionAssociations:       &cftypes.FunctionAssociations{Quantity: aws.Int32(0)},
		ResponseHeadersPolicyId:    optionalString(settings.policies.securityHeaders),
	}

	if lambdaHost != "" {
		behavior.TargetOriginId = aws.String(cfLambdaOriginID)
		behavior.CachePolicyId = aws.String(settings.policies.ssrCache)
		behavior.OriginRequestPolicyId = aws.String(settings.policies.allViewer)
		behavior.AllowedMethods = allHTTPAllowedMethods()
	}

	return behavior
}

// reconcileDefaultCacheBehavior installs want when there is no default
// behavior, otherwise patches the fields we manage.
func reconcileDefaultCacheBehavior(distConfig *cftypes.DistributionConfig, want *cftypes.DefaultCacheBehavior) bool {
	current := distConfig.DefaultCacheBehavior
	if current == nil {
		distConfig.DefaultCacheBehavior = want

		return true
	}

	changed := false

	if aws.ToString(current.TargetOriginId) != aws.ToString(want.TargetOriginId) {
		current.TargetOriginId = want.TargetOriginId
		changed = true
	}

	if aws.ToString(current.CachePolicyId) != aws.ToString(want.CachePolicyId) {
		current.CachePolicyId = want.CachePolicyId
		changed = true
	}

	if aws.ToString(current.ResponseHeadersPolicyId) != aws.ToString(want.ResponseHeadersPolicyId) {
		current.ResponseHeadersPolicyId = want.ResponseHeadersPolicyId
		changed = true
	}

	if aws.ToString(current.OriginRequestPolicyId) != aws.ToString(want.OriginRequestPolicyId) {
		current.OriginRequestPolicyId = want.OriginRequestPolicyId
		changed = true
	}

	if current.AllowedMethods == nil ||
		aws.ToInt32(current.AllowedMethods.Quantity) != aws.ToInt32(want.AllowedMethods.Quantity) {
		current.AllowedMethods = want.AllowedMethods
		changed = true
	}

	return changed
}

// expectedCacheBehaviors lists the path behaviors used when a Lambda origin
// is active: /_next/image* (only with an image optimizer), then
// /_next/static/* served from S3. Nothing else goes to the bucket: a wider
// pattern (/_next/*, /assets/*) shadowed app routes, skipped middleware and
// sent /_next/data and /_next/image to S3.
func expectedCacheBehaviors(settings *cloudFrontDistributionSettings, imgOptHost string) []cftypes.CacheBehavior {
	policies := settings.policies
	staticBehaviors := []cftypes.CacheBehavior{
		newCacheBehavior(cfStaticPathPattern, cfS3OriginID, policies.cachingOptimized, nil, policies.securityHeaders),
	}

	// If no imgOpt URL, we don't intercept /_next/image*.
	if imgOptHost == "" {
		return staticBehaviors
	}

	// Custom policy keys on url/w/q so different sizes don't collide
	// (see C7 in REVIEW.md).
	imageBehavior := newCacheBehavior(
		cfImagePathPattern, cfImgOptOriginID, policies.imageCache, aws.String(policies.allViewer),
		policies.securityHeaders)

	return append([]cftypes.CacheBehavior{imageBehavior}, staticBehaviors...)
}

// newCacheBehavior builds a compressed, HTTPS-redirecting, read-only path
// behavior.
func newCacheBehavior(
	pathPattern, targetOriginID, cachePolicyID string, originRequestPolicyID *string, responseHeadersPolicyID string,
) cftypes.CacheBehavior {
	return cftypes.CacheBehavior{
		PathPattern:                aws.String(pathPattern),
		TargetOriginId:             aws.String(targetOriginID),
		ViewerProtocolPolicy:       cftypes.ViewerProtocolPolicyRedirectToHttps,
		CachePolicyId:              aws.String(cachePolicyID),
		OriginRequestPolicyId:      originRequestPolicyID,
		SmoothStreaming:            aws.Bool(false),
		Compress:                   aws.Bool(true),
		AllowedMethods:             readOnlyAllowedMethods(),
		FieldLevelEncryptionId:     aws.String(""),
		LambdaFunctionAssociations: &cftypes.LambdaFunctionAssociations{Quantity: aws.Int32(0)},
		FunctionAssociations:       &cftypes.FunctionAssociations{Quantity: aws.Int32(0)},
		ResponseHeadersPolicyId:    optionalString(responseHeadersPolicyID),
	}
}

// reconcileCacheBehaviors replaces the path behaviors when they differ from
// expected.
func reconcileCacheBehaviors(distConfig *cftypes.DistributionConfig, expected []cftypes.CacheBehavior) bool {
	if !cacheBehaviorsDiffer(distConfig.CacheBehaviors, expected) {
		return false
	}

	distConfig.CacheBehaviors = &cftypes.CacheBehaviors{
		Quantity: aws.Int32(int32Len(len(expected))),
		Items:    expected,
	}

	return true
}

// cacheBehaviorsDiffer compares the fields we manage, in order.
func cacheBehaviorsDiffer(actual *cftypes.CacheBehaviors, expected []cftypes.CacheBehavior) bool {
	if actual == nil || int(aws.ToInt32(actual.Quantity)) != len(expected) || len(actual.Items) < len(expected) {
		return true
	}

	for i := range expected {
		have, want := &actual.Items[i], &expected[i]
		if aws.ToString(have.PathPattern) != aws.ToString(want.PathPattern) ||
			aws.ToString(have.TargetOriginId) != aws.ToString(want.TargetOriginId) ||
			aws.ToString(have.CachePolicyId) != aws.ToString(want.CachePolicyId) ||
			aws.ToString(have.ResponseHeadersPolicyId) != aws.ToString(want.ResponseHeadersPolicyId) {
			return true
		}
	}

	return false
}

// clearCacheBehaviors removes all path behaviors (static-only deployments
// serve everything through the default behavior).
func clearCacheBehaviors(distConfig *cftypes.DistributionConfig) bool {
	if distConfig.CacheBehaviors == nil || aws.ToInt32(distConfig.CacheBehaviors.Quantity) <= 0 {
		return false
	}

	distConfig.CacheBehaviors = &cftypes.CacheBehaviors{Quantity: aws.Int32(0), Items: []cftypes.CacheBehavior{}}

	return true
}

// waitForCloudFrontDeployed polls until a distribution reaches the Deployed
// state. This is required before a DeleteDistribution call can succeed.
func (p *AWSProvider) waitForCloudFrontDeployed(
	ctx context.Context, client *cloudfront.Client, distributionID string,
) error {
	return p.waitForCloudFrontDeployedEvery(ctx, client, distributionID, cfDeployPollInterval, cfDeployPollMaxAttempts)
}

// waitForCloudFrontDeployedEvery does the work of waitForCloudFrontDeployed
// with an injectable client, poll interval and attempt budget.
func (p *AWSProvider) waitForCloudFrontDeployedEvery(
	ctx context.Context,
	client cloudFrontDistributionGetter,
	distributionID string,
	interval time.Duration,
	maxAttempts int,
) error {
	for range maxAttempts {
		out, err := client.GetDistribution(ctx, &cloudfront.GetDistributionInput{
			Id: aws.String(distributionID),
		})
		if err != nil {
			return fmt.Errorf("get CloudFront distribution %s: %w", distributionID, err)
		}

		var status string
		if out.Distribution != nil {
			status = aws.ToString(out.Distribution.Status)
		}

		if status == cfDistributionStatusDeployed {
			return nil
		}

		p.log.Info("CloudFront distribution %s status: %s — waiting...", distributionID, status)

		if !pauseUnlessContextDone(ctx, interval) {
			return fmt.Errorf("wait for CloudFront distribution %s: %w", distributionID, ctx.Err())
		}
	}

	return fmt.Errorf("%w %s to reach Deployed state", errCloudFrontDeployWaitTimedOut, distributionID)
}

// InvalidateCache invalidates every path on the app's distribution: the one
// configured in nextdeploy.yml, or else the one NextDeploy manages. Having no
// distribution is not an error.
func (p *AWSProvider) InvalidateCache(ctx context.Context, appCfg *cfgtypes.NextDeployConfig) error {
	// 1. Prioritize configured CloudFront ID.
	distID := configuredDistributionID(appCfg)

	if distID == "" {
		// 2. Fallback to discovering the managed distribution.
		callerRef := "nextdeploy-" + strings.ToLower(p.getS3BucketName(appCfg))
		distID = p.findDistributionIDByComment(ctx, cloudfront.NewFromConfig(p.cfg), callerRef)
	}

	if distID == "" {
		p.log.Info("No CloudFront distribution found to invalidate.")

		return nil
	}

	return p.invalidateCloudFront(ctx, distID)
}

// configuredDistributionID returns the CloudFront ID from nextdeploy.yml, or
// "" when it is missing or still the sample placeholder.
func configuredDistributionID(appCfg *cfgtypes.NextDeployConfig) string {
	if appCfg.Serverless == nil || isPlaceholderDistributionID(appCfg.Serverless.CloudFrontID) {
		return ""
	}

	return appCfg.Serverless.CloudFrontID
}

// findDistributionIDByComment pages through distributions and returns the
// first whose comment is callerRef, or "" if none is found or listing fails.
func (p *AWSProvider) findDistributionIDByComment(
	ctx context.Context, client cloudFrontDistributionLister, callerRef string,
) string {
	var marker *string

	for {
		listOutput, err := client.ListDistributions(ctx, &cloudfront.ListDistributionsInput{
			Marker: marker,
		})
		if err != nil {
			p.log.Warn("Could not list CloudFront distributions: %v", err)

			return ""
		}

		list := listOutput.DistributionList
		if list == nil {
			return ""
		}

		distID := distributionIDWithComment(list, callerRef)
		if distID != "" || aws.ToString(list.NextMarker) == "" {
			return distID
		}

		marker = list.NextMarker
	}
}

// distributionIDWithComment returns the ID of the first distribution on the
// page whose comment is callerRef.
func distributionIDWithComment(list *cftypes.DistributionList, callerRef string) string {
	for i := range list.Items {
		dist := &list.Items[i]
		if dist.Comment != nil && *dist.Comment == callerRef {
			return aws.ToString(dist.Id)
		}
	}

	return ""
}

func (p *AWSProvider) invalidateCloudFront(ctx context.Context, distributionID string) error {
	return p.createCloudFrontInvalidation(ctx, cloudfront.NewFromConfig(p.cfg), distributionID)
}

// createCloudFrontInvalidation invalidates /* on the distribution.
func (p *AWSProvider) createCloudFrontInvalidation(
	ctx context.Context, client cloudFrontInvalidator, distributionID string,
) error {
	p.log.Info("Invalidating CloudFront Distribution (%s)...", distributionID)

	callerRef := fmt.Sprintf("nextdeploy-%d", time.Now().UnixNano())

	out, err := client.CreateInvalidation(ctx, &cloudfront.CreateInvalidationInput{
		DistributionId: aws.String(distributionID),
		InvalidationBatch: &cftypes.InvalidationBatch{
			CallerReference: aws.String(callerRef),
			Paths: &cftypes.Paths{
				Quantity: aws.Int32(1),
				Items: []string{
					"/*",
				},
			},
		},
	})
	if err != nil {
		return fmt.Errorf("failed to create invalidation: %w", err)
	}

	p.log.Info("CloudFront invalidation triggered successfully.")

	if out != nil && out.Invalidation != nil {
		p.verboseLog("  Invalidation ID: %s (distribution: %s)", aws.ToString(out.Invalidation.Id), distributionID)
	}

	return nil
}

// findCachePolicyIDByName pages through cache policies and returns the ID of
// the one called name, or "" when there is none.
func findCachePolicyIDByName(ctx context.Context, client cloudFrontCachePolicyAPI, name string) (string, error) {
	var marker *string

	for {
		list, err := client.ListCachePolicies(ctx, &cloudfront.ListCachePoliciesInput{Marker: marker})
		if err != nil {
			return "", fmt.Errorf("list cache policies: %w", err)
		}

		if list.CachePolicyList == nil {
			return "", nil
		}

		policyID := cachePolicyIDWithName(list.CachePolicyList, name)
		if policyID != "" || aws.ToString(list.CachePolicyList.NextMarker) == "" {
			return policyID, nil
		}

		marker = list.CachePolicyList.NextMarker
	}
}

// cachePolicyIDWithName returns the ID of the policy called name on one page.
func cachePolicyIDWithName(list *cftypes.CachePolicyList, name string) string {
	for i := range list.Items {
		policy := list.Items[i].CachePolicy
		if policy != nil && policy.CachePolicyConfig != nil && aws.ToString(policy.CachePolicyConfig.Name) == name {
			return aws.ToString(policy.Id)
		}
	}

	return ""
}

// getManagedCachePolicyID finds a managed CloudFront cache policy by name.
func getManagedCachePolicyID(ctx context.Context, client cloudFrontCachePolicyAPI, name string) (string, error) {
	policyID, err := findCachePolicyIDByName(ctx, client, name)
	if err != nil {
		return "", err
	}

	if policyID == "" {
		return "", fmt.Errorf("managed cache policy %s %w", name, errCloudFrontPolicyNotFound)
	}

	return policyID, nil
}

// getManagedOriginRequestPolicyID finds a managed CloudFront origin request
// policy by name.
func getManagedOriginRequestPolicyID(
	ctx context.Context, client cloudFrontOriginRequestPolicyLister, name string,
) (string, error) {
	var marker *string

	for {
		list, err := client.ListOriginRequestPolicies(ctx, &cloudfront.ListOriginRequestPoliciesInput{
			Marker: marker,
		})
		if err != nil {
			return "", fmt.Errorf("list origin request policies: %w", err)
		}

		if list.OriginRequestPolicyList == nil {
			break
		}

		policyID := originRequestPolicyIDWithName(list.OriginRequestPolicyList, name)
		if policyID != "" {
			return policyID, nil
		}

		if aws.ToString(list.OriginRequestPolicyList.NextMarker) == "" {
			break
		}

		marker = list.OriginRequestPolicyList.NextMarker
	}

	return "", fmt.Errorf("managed origin request policy %s %w", name, errCloudFrontPolicyNotFound)
}

// originRequestPolicyIDWithName returns the ID of the policy called name on
// one page.
func originRequestPolicyIDWithName(list *cftypes.OriginRequestPolicyList, name string) string {
	for i := range list.Items {
		policy := list.Items[i].OriginRequestPolicy
		if policy != nil && policy.OriginRequestPolicyConfig != nil &&
			aws.ToString(policy.OriginRequestPolicyConfig.Name) == name {
			return aws.ToString(policy.Id)
		}
	}

	return ""
}

// ensureOriginAccessControl returns the ID of the OAC called name, creating
// it (always-sign, SigV4) for originType if it does not exist.
func ensureOriginAccessControl(
	ctx context.Context, client cloudFrontOACAPI, name string, originType cftypes.OriginAccessControlOriginTypes,
) (string, error) {
	listOutput, err := client.ListOriginAccessControls(ctx, &cloudfront.ListOriginAccessControlsInput{})
	if err != nil {
		return "", fmt.Errorf("list origin access controls: %w", err)
	}

	if listOutput.OriginAccessControlList != nil {
		items := listOutput.OriginAccessControlList.Items
		for i := range items {
			if items[i].Name != nil && *items[i].Name == name {
				return aws.ToString(items[i].Id), nil
			}
		}
	}

	createOutput, err := client.CreateOriginAccessControl(ctx, &cloudfront.CreateOriginAccessControlInput{
		OriginAccessControlConfig: &cftypes.OriginAccessControlConfig{
			Name:                          aws.String(name),
			OriginAccessControlOriginType: originType,
			SigningBehavior:               cftypes.OriginAccessControlSigningBehaviorsAlways,
			SigningProtocol:               cftypes.OriginAccessControlSigningProtocolsSigv4,
		},
	})
	if err != nil {
		return "", fmt.Errorf("create origin access control %s: %w", name, err)
	}

	return aws.ToString(createOutput.OriginAccessControl.Id), nil
}

// ensureCachePolicy returns the ID of the cache policy called
// config.Name, creating it from config if it does not exist.
func (p *AWSProvider) ensureCachePolicy(
	ctx context.Context, client cloudFrontCachePolicyAPI, config *cftypes.CachePolicyConfig,
) (string, error) {
	policyName := aws.ToString(config.Name)

	policyID, err := findCachePolicyIDByName(ctx, client, policyName)
	if err != nil {
		return "", err
	}

	if policyID != "" {
		return policyID, nil
	}

	p.log.Info("Creating CloudFront cache policy: %s", policyName)

	out, err := client.CreateCachePolicy(ctx, &cloudfront.CreateCachePolicyInput{CachePolicyConfig: config})
	if err != nil {
		return "", fmt.Errorf("create cache policy %s: %w", policyName, err)
	}

	return aws.ToString(out.CachePolicy.Id), nil
}

// ensureSSRCachePolicy returns the ID of a custom cache policy used as the
// default behavior when a Lambda origin is active. Unlike the AWS-managed
// `Managed-CachingDisabled` policy, this one honors the origin's
// `Cache-Control` headers — so an SSR response with `Cache-Control: public,
// max-age=60` is actually cached at the edge for 60 seconds, while
// uncacheable responses (`no-store`, `private`) still bypass the cache.
//
// Cache key includes all query strings, all cookies and the request headers
// Next varies a response on (ssrCacheKeyHeaders). CloudFront ignores Vary,
// so a header Next varies on but the key lacks lets one variant (an RSC
// payload for "RSC: 1") be served to everyone. See C18 in REVIEW.md.
func (p *AWSProvider) ensureSSRCachePolicy(ctx context.Context, client cloudFrontCachePolicyAPI) (string, error) {
	return p.ensureCachePolicy(ctx, client, newSSRCachePolicyConfig())
}

// ssrCacheKeyHeaders are the request headers in the SSR cache key: the ones
// Next's App Router responses vary on (Vary: rsc, next-router-state-tree,
// next-router-prefetch, next-router-segment-prefetch; next-url for
// intercepting routes), plus Accept-Language and Authorization.
func ssrCacheKeyHeaders() []string {
	return []string{
		"Accept-Language", "Authorization",
		"RSC", "Next-Router-State-Tree", "Next-Router-Prefetch", "Next-Router-Segment-Prefetch", "Next-Url",
	}
}

// newSSRCachePolicyConfig describes the SSR cache policy.
func newSSRCachePolicyConfig() *cftypes.CachePolicyConfig {
	headers := ssrCacheKeyHeaders()

	return &cftypes.CachePolicyConfig{
		Name:       aws.String(cfSSRCachePolicyName),
		Comment:    aws.String("NextDeploy: respects origin Cache-Control for SSR responses"),
		MinTTL:     aws.Int64(0),
		DefaultTTL: aws.Int64(0),                // origin headers decide.
		MaxTTL:     aws.Int64(cfOneYearSeconds), // 1 year ceiling.
		ParametersInCacheKeyAndForwardedToOrigin: &cftypes.ParametersInCacheKeyAndForwardedToOrigin{
			EnableAcceptEncodingGzip:   aws.Bool(true),
			EnableAcceptEncodingBrotli: aws.Bool(true),
			HeadersConfig: &cftypes.CachePolicyHeadersConfig{
				HeaderBehavior: cftypes.CachePolicyHeaderBehaviorWhitelist,
				Headers: &cftypes.Headers{
					Quantity: aws.Int32(int32Len(len(headers))),
					Items:    headers,
				},
			},
			CookiesConfig: &cftypes.CachePolicyCookiesConfig{
				CookieBehavior: cftypes.CachePolicyCookieBehaviorAll,
			},
			QueryStringsConfig: &cftypes.CachePolicyQueryStringsConfig{
				QueryStringBehavior: cftypes.CachePolicyQueryStringBehaviorAll,
			},
		},
	}
}

// ensureImageCachePolicy returns the ID of a custom cache policy that keys
// cached responses on the query strings Next.js uses for the image loader
// (`url`, `w`, `q`). Without this, all sizes of the same source image collide
// on a single cached response (see C7 in REVIEW.md).
func (p *AWSProvider) ensureImageCachePolicy(ctx context.Context, client cloudFrontCachePolicyAPI) (string, error) {
	return p.ensureCachePolicy(ctx, client, newImageCachePolicyConfig())
}

// newImageCachePolicyConfig describes the /_next/image cache policy.
func newImageCachePolicyConfig() *cftypes.CachePolicyConfig {
	queryStrings := []string{"url", "w", "q"}

	return &cftypes.CachePolicyConfig{
		Name:       aws.String(cfImageCachePolicyName),
		Comment:    aws.String("NextDeploy: cache key includes Next.js image loader query strings (url, w, q)"),
		MinTTL:     aws.Int64(0),
		DefaultTTL: aws.Int64(cfOneDaySeconds),  // 1 day.
		MaxTTL:     aws.Int64(cfOneYearSeconds), // 1 year.
		ParametersInCacheKeyAndForwardedToOrigin: &cftypes.ParametersInCacheKeyAndForwardedToOrigin{
			EnableAcceptEncodingGzip:   aws.Bool(true),
			EnableAcceptEncodingBrotli: aws.Bool(true),
			HeadersConfig: &cftypes.CachePolicyHeadersConfig{
				HeaderBehavior: cftypes.CachePolicyHeaderBehaviorNone,
			},
			CookiesConfig: &cftypes.CachePolicyCookiesConfig{
				CookieBehavior: cftypes.CachePolicyCookieBehaviorNone,
			},
			QueryStringsConfig: &cftypes.CachePolicyQueryStringsConfig{
				QueryStringBehavior: cftypes.CachePolicyQueryStringBehaviorWhitelist,
				QueryStrings: &cftypes.QueryStringNames{
					Quantity: aws.Int32(int32Len(len(queryStrings))),
					Items:    queryStrings,
				},
			},
		},
	}
}

func (p *AWSProvider) ensureSecurityResponseHeadersPolicy(
	ctx context.Context, client cloudFrontResponseHeadersPolicyAPI, config *cftypes.ResponseHeadersPolicyConfig,
) (string, error) {
	name := aws.ToString(config.Name)

	p.log.Info("Ensuring CloudFront Response Headers Policy exists: %s", name)

	// 1. Check if it exists. A failed lookup falls through to creating it.
	res, err := client.ListResponseHeadersPolicies(ctx, &cloudfront.ListResponseHeadersPoliciesInput{})
	if err == nil && res.ResponseHeadersPolicyList != nil {
		policyID := responseHeadersPolicyIDWithName(res.ResponseHeadersPolicyList, name)
		if policyID != "" {
			return policyID, nil
		}
	}

	// 2. Create it.
	p.log.Info("Creating new Response Headers Policy %s...", name)

	createRes, err := client.CreateResponseHeadersPolicy(ctx, &cloudfront.CreateResponseHeadersPolicyInput{
		ResponseHeadersPolicyConfig: config,
	})
	if err != nil {
		return "", fmt.Errorf("failed to create response headers policy: %w", err)
	}

	return aws.ToString(createRes.ResponseHeadersPolicy.Id), nil
}

// responseHeadersPolicyIDWithName returns the ID of the policy called name.
func responseHeadersPolicyIDWithName(list *cftypes.ResponseHeadersPolicyList, name string) string {
	for i := range list.Items {
		policy := list.Items[i].ResponseHeadersPolicy
		if policy != nil && policy.ResponseHeadersPolicyConfig != nil &&
			aws.ToString(policy.ResponseHeadersPolicyConfig.Name) == name {
			return aws.ToString(policy.Id)
		}
	}

	return ""
}

// securityHeadersPolicyFor picks the security headers policy for a deploy:
// without CSP and framing when the app sets its own CSP.
func securityHeadersPolicyFor(opts *distributionOptions) *cftypes.ResponseHeadersPolicyConfig {
	if opts != nil && opts.userCSP {
		return newAppCSPSecurityHeadersPolicyConfig()
	}

	return newSecurityHeadersPolicyConfig()
}

// newSecurityHeadersPolicyConfig describes the security headers CloudFront
// adds when the app's response lacks them. Override is false throughout: a
// header the app sets (its own CSP, framing, HSTS) always wins.
func newSecurityHeadersPolicyConfig() *cftypes.ResponseHeadersPolicyConfig {
	config := newAppCSPSecurityHeadersPolicyConfig()
	config.Name = aws.String(cfSecurityHeadersPolicyName)
	config.Comment = aws.String("NextDeploy security headers (app headers win)")
	config.SecurityHeadersConfig.ContentSecurityPolicy = &cftypes.ResponseHeadersPolicyContentSecurityPolicy{
		ContentSecurityPolicy: aws.String(cfStrictContentSecurityPolicy),
		Override:              aws.Bool(false),
	}
	config.SecurityHeadersConfig.FrameOptions = &cftypes.ResponseHeadersPolicyFrameOptions{
		FrameOption: cftypes.FrameOptionsListDeny,
		Override:    aws.Bool(false),
	}

	return config
}

// newAppCSPSecurityHeadersPolicyConfig is the policy for an app that sets
// its own Content-Security-Policy: neither CSP nor X-Frame-Options, since the
// app's policy may allow framing (frame-ancestors) that DENY would block.
func newAppCSPSecurityHeadersPolicyConfig() *cftypes.ResponseHeadersPolicyConfig {
	return &cftypes.ResponseHeadersPolicyConfig{
		Name:    aws.String(cfSecurityHeadersNoCSPPolicyName),
		Comment: aws.String("NextDeploy security headers (the app sets its own CSP)"),
		SecurityHeadersConfig: &cftypes.ResponseHeadersPolicySecurityHeadersConfig{
			ContentTypeOptions: &cftypes.ResponseHeadersPolicyContentTypeOptions{
				Override: aws.Bool(false),
			},
			ReferrerPolicy: &cftypes.ResponseHeadersPolicyReferrerPolicy{
				ReferrerPolicy: "strict-origin-when-cross-origin",
				Override:       aws.Bool(false),
			},
			StrictTransportSecurity: &cftypes.ResponseHeadersPolicyStrictTransportSecurity{
				AccessControlMaxAgeSec: aws.Int32(cfHSTSMaxAgeSeconds),
				IncludeSubdomains:      aws.Bool(true),
				Preload:                aws.Bool(true),
				Override:               aws.Bool(false),
			},
			XSSProtection: &cftypes.ResponseHeadersPolicyXSSProtection{
				Protection: aws.Bool(true),
				ModeBlock:  aws.Bool(true),
				Override:   aws.Bool(false),
				ReportUri:  nil,
			},
			ContentSecurityPolicy: nil,
			FrameOptions:          nil,
		},
		CorsConfig:                nil,
		CustomHeadersConfig:       nil,
		RemoveHeadersConfig:       nil,
		ServerTimingHeadersConfig: nil,
	}
}

// int32Len safely narrows a slice length to the int32 the AWS SDK Quantity
// fields expect. Domain/origin/behavior counts can't realistically exceed
// int32, but the explicit bound makes the conversion overflow-safe (gosec G115).
func int32Len(n int) int32 {
	if n < 0 || n > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(n)
}
