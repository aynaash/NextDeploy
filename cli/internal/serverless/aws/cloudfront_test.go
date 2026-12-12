package aws

import (
	"context"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
)

// testMigratingOptions is a deploy whose Function URLs still use AWS_IAM, so
// the Lambda OAC is kept.
func testMigratingOptions() *distributionOptions {
	return &distributionOptions{originSecret: "s3cr3t", keepLambdaOAC: true, staticOnly: false, userCSP: false}
}

func newTestDistributionSettings(functionURL, imgOptURL string) *cloudFrontDistributionSettings {
	return &cloudFrontDistributionSettings{
		callerRef:         "nextdeploy-assets",
		domain:            "",
		certARN:           "",
		certIssued:        false,
		aliases:           nil,
		bucketName:        "assets",
		region:            "eu-west-1",
		functionURL:       functionURL,
		imgOptURL:         imgOptURL,
		originReadTimeout: 30,
		s3OacID:           "s3-oac",
		lambdaOacID:       "lambda-oac",
		policies: cloudFrontPolicyIDs{
			cachingOptimized: "optimized",
			ssrCache:         "ssr",
			imageCache:       "image",
			allViewer:        "all-viewer",
			securityHeaders:  "security",
		},
		originSecret: "",
		staticOnly:   false,
	}
}

// fakeCloudFrontWithAllPolicies has every policy and OAC discovery can find.
func fakeCloudFrontWithAllPolicies() *fakeCloudFrontClient {
	client := newFakeCloudFrontClient()
	client.cachePolicyPages = [][]cftypes.CachePolicySummary{
		{namedCachePolicy("optimized-id", cfCachingOptimizedPolicyName)},
		{
			namedCachePolicy("disabled-id", cfCachingDisabledPolicyName),
			namedCachePolicy("ssr-id", cfSSRCachePolicyName),
			namedCachePolicy("image-id", cfImageCachePolicyName),
		},
	}
	client.originRequestPolicyPages = [][]cftypes.OriginRequestPolicySummary{
		{namedOriginRequestPolicy("other-id", "Other")},
		{namedOriginRequestPolicy("all-viewer-id", cfAllViewerPolicyName)},
	}
	client.responseHeadersPolicies = []cftypes.ResponseHeadersPolicySummary{
		namedResponseHeadersPolicy("security-id", cfSecurityHeadersPolicyName),
	}
	client.oacs = []cftypes.OriginAccessControlSummary{{Id: aws.String("s3-oac-id"), Name: aws.String(cfS3OACName)}}

	return client
}

func TestIsPlaceholderDistributionID(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"E1234567890ABC": true,
		"":               true,
		"not-an-id":      true,
		"e2abcdefghij":   true,
		"E2ABCDEFGHIJ":   false,
		"E2ABCDEFGHIJKL": false,
	}

	for id, want := range tests {
		if got := isPlaceholderDistributionID(id); got != want {
			t.Errorf("isPlaceholderDistributionID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestPrepareDistributionSettings(t *testing.T) {
	t.Parallel()

	client := fakeCloudFrontWithAllPolicies()
	provider := NewAWSProvider(false)
	provider.cfg.Region = "eu-west-1"
	provider.lambdaTimeout = 15

	settings, err := provider.prepareDistributionSettings(
		context.Background(), client, testMigratingOptions(), "Assets", "https://fn.lambda-url.aws/", "", "")
	if err != nil {
		t.Fatalf("prepareDistributionSettings: %v", err)
	}

	want := cloudFrontDistributionSettings{
		callerRef:         "nextdeploy-assets",
		domain:            "",
		certARN:           "",
		certIssued:        false,
		aliases:           nil,
		bucketName:        "Assets",
		region:            "eu-west-1",
		functionURL:       "https://fn.lambda-url.aws/",
		imgOptURL:         "",
		originReadTimeout: 15,
		s3OacID:           "s3-oac-id",
		lambdaOacID:       "created-" + cfLambdaOACName,
		policies: cloudFrontPolicyIDs{
			cachingOptimized: "optimized-id",
			ssrCache:         "ssr-id",
			imageCache:       "image-id",
			allViewer:        "all-viewer-id",
			securityHeaders:  "security-id",
		},
		originSecret: "s3cr3t",
		staticOnly:   false,
	}
	if !reflect.DeepEqual(*settings, want) {
		t.Fatalf("settings = %+v\nwant      %+v", *settings, want)
	}
}

func TestPrepareDistributionSettingsErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		functionURL string
		setup       func(*fakeCloudFrontClient)
		wantMsg     string
	}{
		{
			name:        "s3 oac fails",
			functionURL: "",
			setup:       func(f *fakeCloudFrontClient) { f.listOACErr = errStubCloudFrontFailure },
			wantMsg:     "failed to ensure S3 OAC exists",
		},
		{
			name:        "lambda oac fails",
			functionURL: "https://fn",
			setup:       func(f *fakeCloudFrontClient) { f.createOACErr = errStubCloudFrontFailure },
			wantMsg:     "failed to ensure Lambda OAC exists",
		},
		{
			name:        "origin request policy missing",
			functionURL: "",
			setup:       func(f *fakeCloudFrontClient) { f.listOriginRequestErr = errStubCloudFrontFailure },
			wantMsg:     "failed to discover Managed-AllViewerExceptHostHeader",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := fakeCloudFrontWithAllPolicies()
			testCase.setup(client)

			_, err := NewAWSProvider(false).prepareDistributionSettings(
				context.Background(), client, testMigratingOptions(), "b", testCase.functionURL, "", "")
			if !errors.Is(err, errStubCloudFrontFailure) || !strings.Contains(err.Error(), testCase.wantMsg) {
				t.Fatalf("err = %v, want %q", err, testCase.wantMsg)
			}
		})
	}
}

func TestResolveCloudFrontPoliciesFallbacks(t *testing.T) {
	t.Parallel()

	client := fakeCloudFrontWithAllPolicies()
	client.listCachePoliciesErr = errStubCloudFrontFailure
	client.listResponseHeadersErr = errStubCloudFrontFailure
	client.createResponseHeaderErr = errStubCloudFrontFailure

	policies, err := NewAWSProvider(false).resolveCloudFrontPolicies(context.Background(), client, newSecurityHeadersPolicyConfig())
	if err != nil {
		t.Fatalf("resolveCloudFrontPolicies: %v", err)
	}

	want := cloudFrontPolicyIDs{
		cachingOptimized: cfCachingOptimizedFallbackID,
		ssrCache:         cfCachingDisabledFallbackID,
		imageCache:       cfCachingOptimizedFallbackID,
		allViewer:        "all-viewer-id",
		securityHeaders:  "",
	}
	if policies != want {
		t.Fatalf("policies = %+v, want %+v", policies, want)
	}
}

func TestResolveDistributionCertificateWithoutDomain(t *testing.T) {
	t.Parallel()

	certARN, names := NewAWSProvider(false).resolveDistributionCertificate(context.Background(), "")
	if certARN != "" || names != nil {
		t.Fatalf("got %q, %v", certARN, names)
	}
}

func TestResolveDistributionCertificateAndDNSGuide(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	provider := newStubACMProvider(t)

	certARN, names := provider.resolveDistributionCertificate(context.Background(), "example.com")
	if certARN != "arn:stub" || names == nil {
		t.Fatalf("got %q, %v", certARN, names)
	}

	settings := newTestDistributionSettings("", "")
	settings.domain = "example.com"
	settings.certARN = certARN

	// Pending branch: asks ACM, which says ISSUED, so the guide points at CloudFront.
	provider.emitDNSGuide(context.Background(), settings, "dpending.cloudfront.net")

	if guide := readDNSGuide(t, dir); !strings.Contains(guide, "dpending.cloudfront.net") {
		t.Fatalf("guide missing cloudfront host:\n%s", guide)
	}

	settings.certIssued = true
	provider.emitDNSGuide(context.Background(), settings, "dissued.cloudfront.net")

	if guide := readDNSGuide(t, dir); !strings.Contains(guide, "dissued.cloudfront.net") {
		t.Fatalf("guide missing cloudfront host:\n%s", guide)
	}
}

func TestEmitDNSGuideSkipsWithoutDomain(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	NewAWSProvider(false).emitDNSGuide(context.Background(), newTestDistributionSettings("", ""), "d.cloudfront.net")

	_, err := readDNSGuideIfPresent(dir)
	if err == nil {
		t.Fatal("no guide may be written when there is no domain")
	}
}

func readDNSGuideIfPresent(dir string) (string, error) {
	return readFileUnderRoot(dir, ".nextdeploy/dns.md")
}

func TestUpdateManagedDistribution(t *testing.T) {
	t.Parallel()

	t.Run("pushes changes with the ETag", func(t *testing.T) {
		t.Parallel()

		client := newFakeCloudFrontClient()
		client.distConfig = &cftypes.DistributionConfig{}

		distID, err := NewAWSProvider(false).updateManagedDistribution(
			context.Background(), client, "EEXISTING1234", newTestDistributionSettings("", ""))
		if err != nil || distID != "EEXISTING1234" {
			t.Fatalf("got %q, %v", distID, err)
		}

		if client.updated == nil || aws.ToString(client.updated.IfMatch) != "etag-1" {
			t.Fatalf("update = %+v", client.updated)
		}
	})

	t.Run("skips update when already in sync", func(t *testing.T) {
		t.Parallel()

		settings := newTestDistributionSettings("https://fn/", "")
		inSync := &cftypes.DistributionConfig{}
		applyDistributionConfig(inSync, settings)

		client := newFakeCloudFrontClient()
		client.distConfig = inSync

		_, err := NewAWSProvider(false).updateManagedDistribution(context.Background(), client, "E1", settings)
		if err != nil || client.updated != nil {
			t.Fatalf("err = %v, updated = %+v", err, client.updated)
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()

		getFails := newFakeCloudFrontClient()
		getFails.getConfigErr = errStubCloudFrontFailure

		_, err := NewAWSProvider(false).updateManagedDistribution(
			context.Background(), getFails, "E1", newTestDistributionSettings("", ""))
		if !errors.Is(err, errStubCloudFrontFailure) || !strings.Contains(err.Error(), "failed to get distribution config") {
			t.Fatalf("get err = %v", err)
		}

		updateFails := newFakeCloudFrontClient()
		updateFails.distConfig = &cftypes.DistributionConfig{}
		updateFails.updateErr = errStubCloudFrontFailure

		_, err = NewAWSProvider(false).updateManagedDistribution(
			context.Background(), updateFails, "E1", newTestDistributionSettings("", ""))
		if !errors.Is(err, errStubCloudFrontFailure) || !strings.Contains(err.Error(), "failed to update CloudFront") {
			t.Fatalf("update err = %v", err)
		}
	})
}

func TestCreateManagedDistribution(t *testing.T) {
	t.Parallel()

	client := newFakeCloudFrontClient()

	distID, err := NewAWSProvider(false).createManagedDistribution(
		context.Background(), client, newTestDistributionSettings("", ""))
	if err != nil || distID != "ENEWDIST12345" {
		t.Fatalf("got %q, %v", distID, err)
	}

	if aws.ToString(client.created.DistributionConfig.Comment) != "nextdeploy-assets" {
		t.Fatalf("created config = %+v", client.created.DistributionConfig)
	}

	client.createDistErr = errStubCloudFrontFailure

	_, err = NewAWSProvider(false).createManagedDistribution(
		context.Background(), client, newTestDistributionSettings("", ""))
	if !errors.Is(err, errStubCloudFrontFailure) {
		t.Fatalf("err = %v", err)
	}
}

func TestCloudFrontCreateDistributionError(t *testing.T) {
	t.Parallel()

	cnameErr := cloudFrontCreateDistributionError("example.com", &cftypes.CNAMEAlreadyExists{Message: aws.String("x")})
	if !strings.HasPrefix(cnameErr.Error(), "CNAME conflict: The domain example.com is already associated") {
		t.Errorf("cname err = %v", cnameErr)
	}

	other := cloudFrontCreateDistributionError("example.com", errStubCloudFrontFailure)
	if !errors.Is(other, errStubCloudFrontFailure) ||
		other.Error() != "failed to create CloudFront distribution: stub cloudfront failure" {
		t.Errorf("other err = %v", other)
	}
}

func TestDistributionDomainName(t *testing.T) {
	t.Parallel()

	withDomain := newFakeCloudFrontClient()
	withDomain.distDomain = "d1.cloudfront.net"

	if got := distributionDomainName(context.Background(), withDomain, "E1"); got != "d1.cloudfront.net" {
		t.Errorf("got %q", got)
	}

	noDomain := newFakeCloudFrontClient()
	if got := distributionDomainName(context.Background(), noDomain, "E1"); got != "" {
		t.Errorf("no domain got %q", got)
	}

	nilDist := newFakeCloudFrontClient()
	nilDist.nilDistOnce = true

	if got := distributionDomainName(context.Background(), nilDist, "E1"); got != "" {
		t.Errorf("nil distribution got %q", got)
	}

	failing := newFakeCloudFrontClient()
	failing.getDistErr = errStubCloudFrontFailure

	if got := distributionDomainName(context.Background(), failing, "E1"); got != "" {
		t.Errorf("error got %q", got)
	}
}

func TestApplyDistributionConfigStaticSite(t *testing.T) {
	t.Parallel()

	settings := newTestDistributionSettings("", "")
	config := &cftypes.DistributionConfig{}

	if !applyDistributionConfig(config, settings) {
		t.Fatal("a fresh config must report a change")
	}

	if aws.ToString(config.CallerReference) != "nextdeploy-assets" || !aws.ToBool(config.Enabled) {
		t.Fatalf("identity not set: %+v", config)
	}

	if !aws.ToBool(config.ViewerCertificate.CloudFrontDefaultCertificate) || config.Aliases != nil {
		t.Fatalf("static site must use the default certificate and no aliases: %+v", config.ViewerCertificate)
	}

	if len(config.Origins.Items) != 1 ||
		aws.ToString(config.Origins.Items[0].DomainName) != "assets.s3.eu-west-1.amazonaws.com" {
		t.Fatalf("origins = %+v", config.Origins.Items)
	}

	behavior := config.DefaultCacheBehavior
	if aws.ToString(behavior.TargetOriginId) != cfS3OriginID || aws.ToString(behavior.CachePolicyId) != "optimized" ||
		behavior.OriginRequestPolicyId != nil || aws.ToInt32(behavior.AllowedMethods.Quantity) != 2 {
		t.Fatalf("default behavior = %+v", behavior)
	}

	if config.CacheBehaviors != nil {
		t.Fatalf("static site must not have path behaviors: %+v", config.CacheBehaviors)
	}

	if applyDistributionConfig(config, settings) {
		t.Fatal("re-applying the same settings must be a no-op")
	}
}

func TestApplyDistributionConfigLambdaWithImageOptimizer(t *testing.T) {
	t.Parallel()

	settings := newTestDistributionSettings("https://fn.lambda-url.aws/", "https://img.lambda-url.aws/")
	settings.domain = "example.com"
	settings.certARN = "arn:cert"
	settings.certIssued = true

	config := &cftypes.DistributionConfig{}
	applyDistributionConfig(config, settings)

	if !slices.Equal(config.Aliases.Items, []string{"example.com"}) || aws.ToInt32(config.Aliases.Quantity) != 1 {
		t.Fatalf("aliases = %+v", config.Aliases)
	}

	if aws.ToString(config.ViewerCertificate.ACMCertificateArn) != "arn:cert" ||
		config.ViewerCertificate.SSLSupportMethod != cftypes.SSLSupportMethodSniOnly {
		t.Fatalf("viewer certificate = %+v", config.ViewerCertificate)
	}

	gotOrigins := make([]string, 0, len(config.Origins.Items))
	for i := range config.Origins.Items {
		gotOrigins = append(gotOrigins, aws.ToString(config.Origins.Items[i].DomainName))
	}

	wantOrigins := []string{"assets.s3.eu-west-1.amazonaws.com", "fn.lambda-url.aws", "img.lambda-url.aws"}
	if !slices.Equal(gotOrigins, wantOrigins) {
		t.Fatalf("origins = %v, want %v", gotOrigins, wantOrigins)
	}

	behavior := config.DefaultCacheBehavior
	if aws.ToString(behavior.TargetOriginId) != cfLambdaOriginID || aws.ToString(behavior.CachePolicyId) != "ssr" ||
		aws.ToString(behavior.OriginRequestPolicyId) != "all-viewer" || aws.ToInt32(behavior.AllowedMethods.Quantity) != 7 {
		t.Fatalf("default behavior = %+v", behavior)
	}

	gotPaths := make([]string, 0, len(config.CacheBehaviors.Items))
	for i := range config.CacheBehaviors.Items {
		gotPaths = append(gotPaths, aws.ToString(config.CacheBehaviors.Items[i].PathPattern))
	}

	if !slices.Equal(gotPaths, []string{"/_next/image*", "/_next/static/*"}) {
		t.Fatalf("path behaviors = %v", gotPaths)
	}

	if applyDistributionConfig(config, settings) {
		t.Fatal("re-applying the same settings must be a no-op")
	}

	// Dropping the Lambda origin clears the path behaviors again.
	staticSettings := newTestDistributionSettings("", "")
	if !applyDistributionConfig(config, staticSettings) || aws.ToInt32(config.CacheBehaviors.Quantity) != 0 {
		t.Fatalf("switching to static did not clear behaviors: %+v", config.CacheBehaviors)
	}
}

func TestApplyViewerCertificate(t *testing.T) {
	t.Parallel()

	pending := newTestDistributionSettings("", "")
	pending.domain = "example.com"
	pending.certARN = "arn:cert"

	config := &cftypes.DistributionConfig{}
	if !applyViewerCertificate(config, pending) || config.Aliases != nil {
		t.Fatalf("pending cert must install default cert without aliases: %+v", config)
	}

	if applyViewerCertificate(config, pending) {
		t.Fatal("existing default cert must be kept while the cert is pending")
	}

	issued := *pending
	issued.certIssued = true

	if !applyViewerCertificate(config, &issued) {
		t.Fatal("issued cert must replace the default cert")
	}

	if applyViewerCertificate(config, &issued) {
		t.Fatal("issued cert already attached must be a no-op")
	}
}

// An apex whose certificate covers www gets the www alias too: the DNS
// guide points www at CloudFront, which answers 403 for a host it has no
// alias for. A subdomain, or a certificate without www, gets only the domain.
func TestDistributionAliases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		domain string
		names  []string
		want   []string
	}{
		{name: "no domain", domain: "", names: nil, want: nil},
		{
			name: "apex with www on cert", domain: "example.com",
			names: []string{"example.com", "www.example.com"}, want: []string{"example.com", "www.example.com"},
		},
		{name: "apex cert without www", domain: "example.com", names: []string{"example.com"}, want: []string{"example.com"}},
		{name: "apex cert pending", domain: "example.com", names: nil, want: []string{"example.com"}},
		{
			name: "subdomain", domain: "app.example.com",
			names: []string{"app.example.com", "www.app.example.com"}, want: []string{"app.example.com"},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := distributionAliases(testCase.domain, testCase.names); !slices.Equal(got, testCase.want) {
				t.Fatalf("aliases = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestApplyViewerCertificateAddsWWWAlias(t *testing.T) {
	t.Parallel()

	settings := newTestDistributionSettings("", "")
	settings.domain = "example.com"
	settings.certARN = "arn:cert"
	settings.certIssued = true
	settings.aliases = distributionAliases("example.com", []string{"example.com", "www.example.com"})

	config := &cftypes.DistributionConfig{}
	if !applyViewerCertificate(config, settings) {
		t.Fatal("issued cert must change the distribution")
	}

	if config.Aliases == nil || !slices.Equal(config.Aliases.Items, []string{"example.com", "www.example.com"}) ||
		aws.ToInt32(config.Aliases.Quantity) != 2 {
		t.Fatalf("aliases = %+v, want example.com and www.example.com", config.Aliases)
	}

	if applyViewerCertificate(config, settings) {
		t.Fatal("aliases already present must be a no-op")
	}
}

func TestEnsureDistributionAliasAndCertificate(t *testing.T) {
	t.Parallel()

	config := &cftypes.DistributionConfig{
		Aliases: &cftypes.Aliases{Items: []string{"other.com"}, Quantity: aws.Int32(1)},
	}

	if !ensureDistributionAlias(config, "example.com") || aws.ToInt32(config.Aliases.Quantity) != 2 {
		t.Fatalf("aliases = %+v", config.Aliases)
	}

	if ensureDistributionAlias(config, "example.com") {
		t.Fatal("alias already present must be a no-op")
	}

	config.ViewerCertificate = &cftypes.ViewerCertificate{ACMCertificateArn: aws.String("arn:old")}
	if !ensureACMViewerCertificate(config, "arn:new") || aws.ToString(config.ViewerCertificate.ACMCertificateArn) != "arn:new" {
		t.Fatalf("viewer cert = %+v", config.ViewerCertificate)
	}

	if ensureACMViewerCertificate(config, "arn:new") {
		t.Fatal("same certificate must be a no-op")
	}
}

func TestOriginHostFromURL(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"":                            "",
		"https://abc.lambda-url.aws":  "abc.lambda-url.aws",
		"https://abc.lambda-url.aws/": "abc.lambda-url.aws",
		"abc.lambda-url.aws":          "abc.lambda-url.aws",
	}

	for input, want := range tests {
		if got := originHostFromURL(input); got != want {
			t.Errorf("originHostFromURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestNewLambdaURLOrigin(t *testing.T) {
	t.Parallel()

	settings := newTestDistributionSettings("", "")
	settings.lambdaOacID = "oac"
	settings.originReadTimeout = 25
	settings.originSecret = "s3cr3t"
	origin := newLambdaURLOrigin(cfLambdaOriginID, "fn.aws", settings)
	custom := origin.CustomOriginConfig

	if originHeaderSecret(&origin) != "s3cr3t" || aws.ToInt32(origin.CustomHeaders.Quantity) != 1 ||
		aws.ToString(origin.CustomHeaders.Items[0].HeaderName) != cfOriginSecretHeader {
		t.Fatalf("origin secret header = %+v", origin.CustomHeaders)
	}

	if aws.ToString(origin.Id) != cfLambdaOriginID || aws.ToString(origin.OriginAccessControlId) != "oac" ||
		aws.ToInt32(custom.HTTPPort) != 80 || aws.ToInt32(custom.HTTPSPort) != 443 ||
		custom.OriginProtocolPolicy != cftypes.OriginProtocolPolicyHttpsOnly ||
		aws.ToInt32(custom.OriginReadTimeout) != 25 || aws.ToInt32(custom.OriginKeepaliveTimeout) != 5 ||
		!slices.Equal(custom.OriginSslProtocols.Items, []cftypes.SslProtocol{cftypes.SslProtocolTLSv12}) {
		t.Fatalf("origin = %+v, custom = %+v", origin, custom)
	}
}

func TestReconcileDistributionOriginsPatchesInPlace(t *testing.T) {
	t.Parallel()

	settings := newTestDistributionSettings("https://fn/", "")
	expected := expectedDistributionOrigins(settings, "fn", "")

	stale := []cftypes.Origin{
		{Id: aws.String(cfS3OriginID), DomainName: aws.String("old.s3"), OriginAccessControlId: aws.String("old-oac")},
		{Id: aws.String(cfLambdaOriginID), DomainName: aws.String("fn"), OriginAccessControlId: aws.String("lambda-oac")},
	}
	config := &cftypes.DistributionConfig{Origins: &cftypes.Origins{Quantity: aws.Int32(2), Items: stale}}

	if !reconcileDistributionOrigins(config, expected) {
		t.Fatal("expected a change")
	}

	if aws.ToString(config.Origins.Items[0].DomainName) != "assets.s3.eu-west-1.amazonaws.com" ||
		aws.ToString(config.Origins.Items[0].OriginAccessControlId) != "s3-oac" {
		t.Fatalf("s3 origin not patched: %+v", config.Origins.Items[0])
	}

	if config.Origins.Items[1].CustomOriginConfig == nil {
		t.Fatal("lambda origin must get its custom origin config back")
	}

	if reconcileDistributionOrigins(config, expected) {
		t.Fatal("second reconcile must be a no-op")
	}
}

func TestIsLambdaOriginID(t *testing.T) {
	t.Parallel()

	if !isLambdaOriginID(cfLambdaOriginID) || !isLambdaOriginID(cfImgOptOriginID) || isLambdaOriginID(cfS3OriginID) {
		t.Fatal("isLambdaOriginID misclassified an origin")
	}
}

func TestAllowedMethodSets(t *testing.T) {
	t.Parallel()

	readOnly := readOnlyAllowedMethods()
	if aws.ToInt32(readOnly.Quantity) != int32Len(len(readOnly.Items)) || len(readOnly.Items) != 2 {
		t.Errorf("read-only = %+v", readOnly)
	}

	all := allHTTPAllowedMethods()
	if aws.ToInt32(all.Quantity) != 7 || len(all.Items) != 7 {
		t.Errorf("all = %+v", all)
	}

	cached := cachedReadMethods()
	if aws.ToInt32(cached.Quantity) != 2 || !slices.Equal(cached.Items, []cftypes.Method{cftypes.MethodGet, cftypes.MethodHead}) {
		t.Errorf("cached = %+v", cached)
	}
}

func TestReconcileDefaultCacheBehaviorPatchesFields(t *testing.T) {
	t.Parallel()

	want := newDefaultCacheBehavior(newTestDistributionSettings("https://fn/", ""), "fn")
	current := &cftypes.DefaultCacheBehavior{
		TargetOriginId:          aws.String("old"),
		CachePolicyId:           aws.String("old"),
		ResponseHeadersPolicyId: aws.String("old"),
		OriginRequestPolicyId:   nil,
		AllowedMethods:          nil,
		FieldLevelEncryptionId:  aws.String("keep-me"),
	}
	config := &cftypes.DistributionConfig{DefaultCacheBehavior: current}

	if !reconcileDefaultCacheBehavior(config, want) {
		t.Fatal("expected a change")
	}

	if config.DefaultCacheBehavior != current {
		t.Fatal("existing behavior must be patched in place, not replaced")
	}

	if aws.ToString(current.TargetOriginId) != cfLambdaOriginID || aws.ToString(current.CachePolicyId) != "ssr" ||
		aws.ToString(current.ResponseHeadersPolicyId) != "security" ||
		aws.ToString(current.OriginRequestPolicyId) != "all-viewer" ||
		aws.ToInt32(current.AllowedMethods.Quantity) != 7 || aws.ToString(current.FieldLevelEncryptionId) != "keep-me" {
		t.Fatalf("patched behavior = %+v", current)
	}

	if reconcileDefaultCacheBehavior(config, want) {
		t.Fatal("second reconcile must be a no-op")
	}
}

func TestExpectedCacheBehaviors(t *testing.T) {
	t.Parallel()

	settings := newTestDistributionSettings("https://fn/", "https://img/")

	withImage := expectedCacheBehaviors(settings, "img")
	if len(withImage) != 2 || aws.ToString(withImage[0].TargetOriginId) != cfImgOptOriginID ||
		aws.ToString(withImage[0].CachePolicyId) != "image" ||
		aws.ToString(withImage[0].OriginRequestPolicyId) != "all-viewer" {
		t.Fatalf("with image = %+v", withImage)
	}

	withoutImage := expectedCacheBehaviors(settings, "")
	if len(withoutImage) != 1 || aws.ToString(withoutImage[0].PathPattern) != "/_next/static/*" ||
		withoutImage[0].OriginRequestPolicyId != nil {
		t.Fatalf("without image = %+v", withoutImage)
	}
}

func TestCacheBehaviorsDiffer(t *testing.T) {
	t.Parallel()

	expected := expectedCacheBehaviors(newTestDistributionSettings("https://fn/", "https://img/"), "img")
	same := &cftypes.CacheBehaviors{Quantity: aws.Int32(2), Items: slices.Clone(expected)}

	changedPolicy := slices.Clone(expected)
	changedPolicy[1].CachePolicyId = aws.String("other")

	tests := []struct {
		name   string
		actual *cftypes.CacheBehaviors
		want   bool
	}{
		{name: "nil", actual: nil, want: true},
		{name: "same", actual: same, want: false},
		{name: "count differs", actual: &cftypes.CacheBehaviors{Quantity: aws.Int32(1), Items: expected[:1]}, want: true},
		{name: "quantity lies about items", actual: &cftypes.CacheBehaviors{Quantity: aws.Int32(2), Items: expected[:1]}, want: true},
		{name: "policy differs", actual: &cftypes.CacheBehaviors{Quantity: aws.Int32(2), Items: changedPolicy}, want: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := cacheBehaviorsDiffer(testCase.actual, expected); got != testCase.want {
				t.Fatalf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestReconcileAndClearCacheBehaviors(t *testing.T) {
	t.Parallel()

	expected := expectedCacheBehaviors(newTestDistributionSettings("https://fn/", "https://img/"), "img")
	config := &cftypes.DistributionConfig{}

	if !reconcileCacheBehaviors(config, expected) || aws.ToInt32(config.CacheBehaviors.Quantity) != 2 {
		t.Fatalf("behaviors = %+v", config.CacheBehaviors)
	}

	if reconcileCacheBehaviors(config, expected) {
		t.Fatal("second reconcile must be a no-op")
	}

	if !clearCacheBehaviors(config) || aws.ToInt32(config.CacheBehaviors.Quantity) != 0 {
		t.Fatalf("clear = %+v", config.CacheBehaviors)
	}

	if clearCacheBehaviors(config) || clearCacheBehaviors(&cftypes.DistributionConfig{}) {
		t.Fatal("clearing nothing must be a no-op")
	}
}

func TestWaitForCloudFrontDeployedEvery(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		setup     func(*fakeCloudFrontClient)
		wantErr   error
		wantCalls int
	}{
		{
			name:      "deployed after polling",
			setup:     func(f *fakeCloudFrontClient) { f.distStatuses = []string{"InProgress", "Deployed"} },
			wantErr:   nil,
			wantCalls: 2,
		},
		{
			// Regression: a response without a Distribution used to panic
			// while logging the status.
			name: "missing distribution is treated as not deployed",
			setup: func(f *fakeCloudFrontClient) {
				f.nilDistOnce = true
				f.distStatuses = []string{"Deployed"}
			},
			wantErr:   nil,
			wantCalls: 2,
		},
		{
			name:      "times out",
			setup:     func(f *fakeCloudFrontClient) { f.distStatuses = []string{"InProgress", "InProgress", "InProgress"} },
			wantErr:   errCloudFrontDeployWaitTimedOut,
			wantCalls: 3,
		},
		{
			name:      "get fails",
			setup:     func(f *fakeCloudFrontClient) { f.getDistErr = errStubCloudFrontFailure },
			wantErr:   errStubCloudFrontFailure,
			wantCalls: 1,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeCloudFrontClient()
			testCase.setup(client)

			err := NewAWSProvider(false).waitForCloudFrontDeployedEvery(
				context.Background(), client, "E1", time.Millisecond, 3)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if client.getDistCalls != testCase.wantCalls {
				t.Fatalf("GetDistribution calls = %d, want %d", client.getDistCalls, testCase.wantCalls)
			}
		})
	}
}

func TestWaitForCloudFrontDeployedStopsOnCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := newFakeCloudFrontClient()
	client.distStatuses = []string{"InProgress"}

	err := NewAWSProvider(false).waitForCloudFrontDeployedEvery(ctx, client, "E1", time.Hour, 3)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestConfiguredDistributionID(t *testing.T) {
	t.Parallel()

	noServerless := newS3TestAppConfig("app", "prod", "")
	noServerless.Serverless = nil

	placeholder := newS3TestAppConfig("app", "prod", "")
	placeholder.Serverless.CloudFrontID = cfPlaceholderDistributionID

	withRealID := newS3TestAppConfig("app", "prod", "")
	withRealID.Serverless.CloudFrontID = "E2ABCDEFGHIJ"

	if got := configuredDistributionID(noServerless); got != "" {
		t.Errorf("nil serverless = %q", got)
	}

	if got := configuredDistributionID(placeholder); got != "" {
		t.Errorf("placeholder = %q", got)
	}

	if got := configuredDistributionID(withRealID); got != "E2ABCDEFGHIJ" {
		t.Errorf("withRealID = %q", got)
	}
}

func TestFindDistributionIDByComment(t *testing.T) {
	t.Parallel()

	pages := [][]cftypes.DistributionSummary{
		{{Id: aws.String("EA"), Comment: aws.String("nextdeploy-other")}, {Id: aws.String("EN")}},
		{{Id: aws.String("EB"), Comment: aws.String("nextdeploy-assets")}},
	}

	tests := []struct {
		name      string
		setup     func(*fakeCloudFrontClient)
		callerRef string
		want      string
	}{
		{name: "found on second page", setup: func(f *fakeCloudFrontClient) { f.distributionPages = pages }, callerRef: "nextdeploy-assets", want: "EB"},
		{name: "not found", setup: func(f *fakeCloudFrontClient) { f.distributionPages = pages }, callerRef: "nextdeploy-x", want: ""},
		{name: "no list", setup: func(*fakeCloudFrontClient) {}, callerRef: "nextdeploy-assets", want: ""},
		{
			name:      "list fails",
			setup:     func(f *fakeCloudFrontClient) { f.listDistErr = errStubCloudFrontFailure },
			callerRef: "nextdeploy-assets",
			want:      "",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeCloudFrontClient()
			testCase.setup(client)

			got := NewAWSProvider(false).findDistributionIDByComment(context.Background(), client, testCase.callerRef)
			if got != testCase.want {
				t.Fatalf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestCreateCloudFrontInvalidation(t *testing.T) {
	t.Parallel()

	client := newFakeCloudFrontClient()

	err := NewAWSProvider(true).createCloudFrontInvalidation(context.Background(), client, "E1")
	if err != nil {
		t.Fatalf("createCloudFrontInvalidation: %v", err)
	}

	batch := client.invalidated.InvalidationBatch
	if aws.ToString(client.invalidated.DistributionId) != "E1" || !slices.Equal(batch.Paths.Items, []string{"/*"}) ||
		!strings.HasPrefix(aws.ToString(batch.CallerReference), "nextdeploy-") {
		t.Fatalf("invalidation = %+v", client.invalidated)
	}

	client.invalidationErr = errStubCloudFrontFailure

	err = NewAWSProvider(false).createCloudFrontInvalidation(context.Background(), client, "E1")
	if !errors.Is(err, errStubCloudFrontFailure) || !strings.Contains(err.Error(), "failed to create invalidation") {
		t.Fatalf("err = %v", err)
	}
}

func TestInvalidateCacheViaStubbedCloudFront(t *testing.T) {
	t.Parallel()

	provider := newProviderWithStubbedAWSHTTP(t, failEveryAWSRequest)

	configured := newS3TestAppConfig("shop", "prod", "")
	configured.Serverless.CloudFrontID = "E2ABCDEFGHIJ"

	err := provider.InvalidateCache(context.Background(), configured)
	if err == nil || !strings.Contains(err.Error(), "failed to create invalidation") {
		t.Fatalf("configured distribution err = %v", err)
	}

	// Discovery fails (listing errors), so there is nothing to invalidate.
	err = provider.InvalidateCache(context.Background(), newS3TestAppConfig("shop", "prod", ""))
	if err != nil {
		t.Fatalf("discovery err = %v", err)
	}
}

func TestCloudFrontWrappersUseProviderConfig(t *testing.T) {
	t.Parallel()

	provider := newProviderWithStubbedAWSHTTP(t, failEveryAWSRequest)

	err := provider.waitForCloudFrontDeployed(context.Background(), cloudfront.NewFromConfig(provider.cfg), "E1")
	if err == nil || !strings.Contains(err.Error(), "get CloudFront distribution E1") {
		t.Fatalf("waitForCloudFrontDeployed err = %v", err)
	}

	_, err = provider.ensureCloudFrontDistributionExists(context.Background(),
		&distributionOptions{originSecret: "", keepLambdaOAC: false, staticOnly: true, userCSP: false}, "assets", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "failed to ensure S3 OAC exists") {
		t.Fatalf("ensureCloudFrontDistributionExists err = %v", err)
	}
}

func TestFindCachePolicyIDByName(t *testing.T) {
	t.Parallel()

	client := fakeCloudFrontWithAllPolicies()

	got, err := findCachePolicyIDByName(context.Background(), client, cfImageCachePolicyName)
	if err != nil || got != "image-id" {
		t.Fatalf("second page lookup = %q, %v", got, err)
	}

	got, err = findCachePolicyIDByName(context.Background(), client, "missing")
	if err != nil || got != "" {
		t.Fatalf("missing lookup = %q, %v", got, err)
	}

	got, err = findCachePolicyIDByName(context.Background(), newFakeCloudFrontClient(), "missing")
	if err != nil || got != "" {
		t.Fatalf("nil list lookup = %q, %v", got, err)
	}
}

func TestGetManagedPolicyIDs(t *testing.T) {
	t.Parallel()

	client := fakeCloudFrontWithAllPolicies()

	_, err := getManagedCachePolicyID(context.Background(), client, "missing")
	if !errors.Is(err, errCloudFrontPolicyNotFound) || err.Error() != "managed cache policy missing not found" {
		t.Errorf("missing cache policy err = %v", err)
	}

	failing := newFakeCloudFrontClient()
	failing.listCachePoliciesErr = errStubCloudFrontFailure

	_, err = getManagedCachePolicyID(context.Background(), failing, "x")
	if !errors.Is(err, errStubCloudFrontFailure) {
		t.Errorf("list failure err = %v", err)
	}

	got, err := getManagedOriginRequestPolicyID(context.Background(), client, cfAllViewerPolicyName)
	if err != nil || got != "all-viewer-id" {
		t.Errorf("origin request policy = %q, %v", got, err)
	}

	_, err = getManagedOriginRequestPolicyID(context.Background(), client, "missing")
	if !errors.Is(err, errCloudFrontPolicyNotFound) || err.Error() != "managed origin request policy missing not found" {
		t.Errorf("missing origin request policy err = %v", err)
	}

	_, err = getManagedOriginRequestPolicyID(context.Background(), newFakeCloudFrontClient(), "missing")
	if !errors.Is(err, errCloudFrontPolicyNotFound) {
		t.Errorf("nil list err = %v", err)
	}
}

func TestEnsureOriginAccessControl(t *testing.T) {
	t.Parallel()

	client := fakeCloudFrontWithAllPolicies()

	got, err := ensureOriginAccessControl(context.Background(), client, cfS3OACName, cftypes.OriginAccessControlOriginTypesS3)
	if err != nil || got != "s3-oac-id" || len(client.createdOACs) != 0 {
		t.Fatalf("existing = %q, %v, created %v", got, err, client.createdOACs)
	}

	got, err = ensureOriginAccessControl(
		context.Background(), client, cfLambdaOACName, cftypes.OriginAccessControlOriginTypesLambda)
	if err != nil || got != "created-"+cfLambdaOACName {
		t.Fatalf("created = %q, %v", got, err)
	}

	client.createOACErr = errStubCloudFrontFailure

	_, err = ensureOriginAccessControl(context.Background(), client, "new", cftypes.OriginAccessControlOriginTypesS3)
	if !errors.Is(err, errStubCloudFrontFailure) {
		t.Fatalf("create err = %v", err)
	}
}

func TestEnsureCustomCachePolicies(t *testing.T) {
	t.Parallel()

	provider := NewAWSProvider(false)

	existing := fakeCloudFrontWithAllPolicies()

	got, err := provider.ensureSSRCachePolicy(context.Background(), existing)
	if err != nil || got != "ssr-id" || len(existing.createdCachePolicies) != 0 {
		t.Fatalf("existing SSR = %q, %v", got, err)
	}

	empty := newFakeCloudFrontClient()

	got, err = provider.ensureImageCachePolicy(context.Background(), empty)
	if err != nil || got != "created-"+cfImageCachePolicyName {
		t.Fatalf("created image = %q, %v", got, err)
	}

	listFails := newFakeCloudFrontClient()
	listFails.listCachePoliciesErr = errStubCloudFrontFailure

	_, err = provider.ensureSSRCachePolicy(context.Background(), listFails)
	if !errors.Is(err, errStubCloudFrontFailure) {
		t.Fatalf("list err = %v", err)
	}

	createFails := newFakeCloudFrontClient()
	createFails.createCachePolicyErr = errStubCloudFrontFailure

	_, err = provider.ensureImageCachePolicy(context.Background(), createFails)
	if !errors.Is(err, errStubCloudFrontFailure) || !strings.Contains(err.Error(), "create cache policy") {
		t.Fatalf("create err = %v", err)
	}
}

// Regression (item 4): Next varies App Router responses on the RSC headers,
// but CloudFront ignores Vary, so with only Accept-Language and Authorization
// in the key an RSC payload cached for a client navigation was served to the
// next full page load (and the reverse). Every header Next varies on is now in
// the key, within CloudFront's limit of 10.
func TestSSRCacheKeyHasRSCHeaders(t *testing.T) {
	t.Parallel()

	headers := ssrCacheKeyHeaders()
	for _, want := range []string{
		"RSC", "Next-Router-State-Tree", "Next-Router-Prefetch", "Next-Router-Segment-Prefetch", "Next-Url",
	} {
		if !slices.Contains(headers, want) {
			t.Errorf("cache key lacks %s: %v", want, headers)
		}
	}

	if len(headers) > cfMaxCacheKeyHeaders {
		t.Errorf("%d headers, CloudFront allows %d", len(headers), cfMaxCacheKeyHeaders)
	}

	if cfSSRCachePolicyName == "NextDeploy-SSR-RespectOriginCC-v1" {
		t.Error("the policy is found by name and never updated: a changed key needs a new name")
	}
}

// Regression (items 8, 13): the security policy overrode the app's own
// headers (CSP, framing), and S3 served /_next/* and /assets/* (shadowing
// app routes and skipping middleware).
func TestSecurityHeadersRespectApp(t *testing.T) {
	t.Parallel()

	for _, userCSP := range []bool{false, true} {
		config := securityHeadersPolicyFor(
			&distributionOptions{originSecret: "", keepLambdaOAC: false, staticOnly: false, userCSP: userCSP})
		headers := config.SecurityHeadersConfig

		overrides := []*bool{
			headers.ContentTypeOptions.Override, headers.ReferrerPolicy.Override,
			headers.StrictTransportSecurity.Override, headers.XSSProtection.Override,
		}
		if !userCSP {
			overrides = append(overrides, headers.ContentSecurityPolicy.Override, headers.FrameOptions.Override)
		}

		for _, override := range overrides {
			if aws.ToBool(override) {
				t.Errorf("userCSP=%v: a header overrides the app's", userCSP)
			}
		}

		if userCSP && (headers.ContentSecurityPolicy != nil || headers.FrameOptions != nil ||
			aws.ToString(config.Name) != cfSecurityHeadersNoCSPPolicyName) {
			t.Errorf("app CSP: CloudFront must set neither CSP nor X-Frame-Options: %+v", headers)
		}
	}

	behaviors := expectedCacheBehaviors(newTestDistributionSettings("https://fn/", ""), "")

	paths := make([]string, 0, len(behaviors))
	for i := range behaviors {
		paths = append(paths, aws.ToString(behaviors[i].PathPattern))
	}

	if !slices.Equal(paths, []string{"/_next/static/*"}) {
		t.Errorf("S3 behaviors = %v", paths)
	}
}

func TestCachePolicyConfigs(t *testing.T) {
	t.Parallel()

	ssr := newSSRCachePolicyConfig()
	ssrParams := ssr.ParametersInCacheKeyAndForwardedToOrigin

	if aws.ToString(ssr.Name) != cfSSRCachePolicyName || aws.ToInt64(ssr.DefaultTTL) != 0 ||
		aws.ToInt64(ssr.MaxTTL) != 31536000 ||
		!slices.Equal(ssrParams.HeadersConfig.Headers.Items, ssrCacheKeyHeaders()) ||
		aws.ToInt32(ssrParams.HeadersConfig.Headers.Quantity) != int32Len(len(ssrCacheKeyHeaders())) ||
		ssrParams.CookiesConfig.CookieBehavior != cftypes.CachePolicyCookieBehaviorAll {
		t.Errorf("ssr = %+v", ssr)
	}

	image := newImageCachePolicyConfig()
	imageQuery := image.ParametersInCacheKeyAndForwardedToOrigin.QueryStringsConfig

	if aws.ToString(image.Name) != cfImageCachePolicyName || aws.ToInt64(image.DefaultTTL) != 86400 ||
		!slices.Equal(imageQuery.QueryStrings.Items, []string{"url", "w", "q"}) ||
		aws.ToInt32(imageQuery.QueryStrings.Quantity) != 3 {
		t.Errorf("image = %+v", image)
	}
}

func TestEnsureSecurityResponseHeadersPolicy(t *testing.T) {
	t.Parallel()

	provider := NewAWSProvider(false)

	existing := fakeCloudFrontWithAllPolicies()

	got, err := provider.ensureSecurityResponseHeadersPolicy(context.Background(), existing, newSecurityHeadersPolicyConfig())
	if err != nil || got != "security-id" || existing.createdResponseHeaders != 0 {
		t.Fatalf("existing = %q, %v", got, err)
	}

	listFails := newFakeCloudFrontClient()
	listFails.listResponseHeadersErr = errStubCloudFrontFailure

	got, err = provider.ensureSecurityResponseHeadersPolicy(context.Background(), listFails, newSecurityHeadersPolicyConfig())
	if err != nil || got != "created-"+cfSecurityHeadersPolicyName {
		t.Fatalf("created after list failure = %q, %v", got, err)
	}

	createFails := newFakeCloudFrontClient()
	createFails.createResponseHeaderErr = errStubCloudFrontFailure

	_, err = provider.ensureSecurityResponseHeadersPolicy(context.Background(), createFails, newSecurityHeadersPolicyConfig())
	if !errors.Is(err, errStubCloudFrontFailure) {
		t.Fatalf("create err = %v", err)
	}
}

// The CSP header value is data sent to browsers; splitting the Go literal
// across lines must not change a single byte.
func TestCloudFrontStrictContentSecurityPolicyBytes(t *testing.T) {
	t.Parallel()

	const original = "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; font-src 'self'; connect-src 'self' https:;"

	if cfStrictContentSecurityPolicy != original {
		t.Fatalf("CSP changed:\n got %q\nwant %q", cfStrictContentSecurityPolicy, original)
	}

	config := newSecurityHeadersPolicyConfig()
	headers := config.SecurityHeadersConfig

	if aws.ToString(headers.ContentSecurityPolicy.ContentSecurityPolicy) != original ||
		aws.ToInt32(headers.StrictTransportSecurity.AccessControlMaxAgeSec) != 31536000 ||
		headers.FrameOptions.FrameOption != cftypes.FrameOptionsListDeny ||
		aws.ToString(config.Name) != cfSecurityHeadersPolicyName {
		t.Fatalf("security headers config = %+v", headers)
	}
}

func TestInt32Len(t *testing.T) {
	t.Parallel()

	tests := map[int]int32{
		0:                 0,
		7:                 7,
		-1:                math.MaxInt32,
		math.MaxInt32:     math.MaxInt32,
		math.MaxInt32 + 1: math.MaxInt32,
	}

	for input, want := range tests {
		if got := int32Len(input); got != want {
			t.Errorf("int32Len(%d) = %d, want %d", input, got, want)
		}
	}
}

// A security headers policy that could not be created is skipped ("continuing
// without it"): the behaviors must then omit the field, not send an empty ID.
func TestBehaviorsOmitMissingResponseHeadersPolicy(t *testing.T) {
	t.Parallel()

	settings := newTestDistributionSettings("https://fn.lambda-url.aws/", "https://img.lambda-url.aws/")
	settings.policies.securityHeaders = ""

	if got := newDefaultCacheBehavior(settings, "fn.lambda-url.aws").ResponseHeadersPolicyId; got != nil {
		t.Fatalf("default behavior ResponseHeadersPolicyId = %q, want nil", *got)
	}

	for _, behavior := range expectedCacheBehaviors(settings, "img.lambda-url.aws") {
		if behavior.ResponseHeadersPolicyId != nil {
			t.Fatalf("%s ResponseHeadersPolicyId = %q, want nil",
				aws.ToString(behavior.PathPattern), *behavior.ResponseHeadersPolicyId)
		}
	}

	settings.policies.securityHeaders = "security"
	if got := newDefaultCacheBehavior(settings, "").ResponseHeadersPolicyId; aws.ToString(got) != "security" {
		t.Fatalf("ResponseHeadersPolicyId = %v, want security", got)
	}
}

// A certificate that cannot be ensured leaves the distribution without one
// (served on its *.cloudfront.net name) instead of failing the deploy.
func TestResolveDistributionCertificateACMFailure(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("ListCertificates", jsonAWSError("AccessDeniedException", "acm denied"))

	prov, logs := loggedProvider(endpoint)

	certARN, names := prov.resolveDistributionCertificate(t.Context(), "example.com")
	if certARN != "" || names != nil {
		t.Fatalf("got %q, %v; want no certificate", certARN, names)
	}

	if !strings.Contains(logs.String(), "Failed to ensure ACM certificate for domain example.com") ||
		!strings.Contains(logs.String(), "acm denied") {
		t.Errorf("logs do not warn about the ACM failure:\n%s", logs.String())
	}

	if got := len(endpoint.calls("DescribeCertificate")); got != 0 {
		t.Errorf("DescribeCertificate calls = %d, want 0 without a certificate", got)
	}
}
