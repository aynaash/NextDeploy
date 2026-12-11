package aws

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared"
	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/credstore"
)

const (
	testProviderAppName = "shop"
	testProviderEnv     = "prod"
	// testProviderBucket is getS3BucketName for shop/prod and the fake account.
	testProviderBucket = "nextdeploy-shop-prod-assets-123456789012"
	// testProviderCallerRef is the CloudFront comment NextDeploy writes.
	testProviderCallerRef = "nextdeploy-" + testProviderBucket
	testProviderFunction  = "shop-prod"
	cloudFrontAPIPrefix   = "/2020-05-31/distribution"
	lambdaFunctionsPrefix = "/2015-03-31/functions/"
)

// newTestAppConfig builds a config without composite literals so new fields
// in NextDeployConfig never break these tests.
func newTestAppConfig() *cfgtypes.NextDeployConfig {
	appCfg := new(cfgtypes.NextDeployConfig)
	appCfg.App.Name = testProviderAppName
	appCfg.App.Environment = testProviderEnv
	appCfg.Serverless = new(cfgtypes.ServerlessConfig)

	return appCfg
}

func quietLogger() *shared.Logger {
	logger := shared.PackageLogger("aws_test", "TEST")
	logger.SetOutput(io.Discard)

	return logger
}

func xmlResponse(body string) fakeAWSResponse {
	return fakeAWSResponse{Status: http.StatusOK, Headers: map[string]string{"Content-Type": "text/xml"}, Body: body}
}

func jsonResponse(body string) fakeAWSResponse {
	return fakeAWSResponse{Status: http.StatusOK, Headers: map[string]string{"Content-Type": "application/json"}, Body: body}
}

// distributionListXML renders a ListDistributions page.
func distributionListXML(quantity int, nextMarker string, summaries ...string) string {
	marker := ""
	if nextMarker != "" {
		marker = "<NextMarker>" + nextMarker + "</NextMarker>"
	}

	return `<DistributionList><Marker></Marker>` + marker + `<MaxItems>100</MaxItems><IsTruncated>false</IsTruncated>` +
		`<Quantity>` + strconv.Itoa(quantity) + `</Quantity><Items>` + strings.Join(summaries, "") + `</Items></DistributionList>`
}

func distributionSummaryXML(distID, comment, alias string) string {
	aliases := `<Aliases><Quantity>0</Quantity></Aliases>`
	if alias != "" {
		aliases = `<Aliases><Quantity>1</Quantity><Items><CNAME>` + alias + `</CNAME></Items></Aliases>`
	}

	return `<DistributionSummary><Id>` + distID + `</Id><Comment>` + comment + `</Comment>` + aliases +
		`</DistributionSummary>`
}

func TestOriginReadTimeout(t *testing.T) {
	t.Parallel()

	cases := []struct {
		configured int32
		want       int32
	}{
		{0, 30},
		{-5, 30},
		{15, 15},
		{60, 60},
		{900, 60},
	}

	for _, testCase := range cases {
		prov := NewAWSProvider(false)
		prov.lambdaTimeout = testCase.configured

		if got := prov.originReadTimeout(); got != testCase.want {
			t.Errorf("originReadTimeout(%d) = %d, want %d", testCase.configured, got, testCase.want)
		}
	}
}

func TestSecretName(t *testing.T) {
	t.Parallel()

	prov := NewAWSProvider(false)
	if got := prov.secretName("shop"); got != "nextdeploy/apps/shop/production" {
		t.Errorf("default env secret name = %q", got)
	}

	prov.environment = "staging"
	if got := prov.secretName("shop"); got != "nextdeploy/apps/shop/staging" {
		t.Errorf("staging secret name = %q", got)
	}
}

func TestVerboseLogOnlyWhenVerbose(t *testing.T) {
	t.Parallel()

	for _, verbose := range []bool{false, true} {
		var buf bytes.Buffer

		prov := NewAWSProvider(verbose)
		prov.log.SetOutput(&buf)
		prov.verboseLog("detail %s", "x")

		if got := strings.Contains(buf.String(), "detail x"); got != verbose {
			t.Errorf("verbose=%v: logged=%v (%q)", verbose, got, buf.String())
		}
	}
}

func TestAWSRegionAndProfile(t *testing.T) {
	t.Parallel()

	withServerless := func(region, profile string) *cfgtypes.NextDeployConfig {
		appCfg := newTestAppConfig()
		appCfg.Serverless.Region = region
		appCfg.Serverless.Profile = profile

		return appCfg
	}
	withCloud := func(appCfg *cfgtypes.NextDeployConfig, region, profile string) *cfgtypes.NextDeployConfig {
		appCfg.CloudProvider = new(cfgtypes.CloudProviderStruct)
		appCfg.CloudProvider.Region = region
		appCfg.CloudProvider.Profile = profile

		return appCfg
	}
	noServerless := newTestAppConfig()
	noServerless.Serverless = nil

	cases := []struct {
		name        string
		appCfg      *cfgtypes.NextDeployConfig
		wantRegion  string
		wantProfile string
	}{
		{"serverless only", withServerless("eu-west-1", "dev"), "eu-west-1", "dev"},
		{"serverless wins", withCloud(withServerless("eu-west-1", "dev"), "us-east-2", "ops"), "eu-west-1", "dev"},
		{"cloud fallback", withCloud(withServerless("", ""), "us-east-2", "ops"), "us-east-2", "ops"},
		{"nil serverless", withCloud(noServerless, "ap-south-1", "p"), "ap-south-1", "p"},
		{"nothing", withServerless("", ""), "", ""},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			region, profile := awsRegionAndProfile(testCase.appCfg)
			if region != testCase.wantRegion || profile != testCase.wantProfile {
				t.Errorf("got (%q, %q), want (%q, %q)", region, profile, testCase.wantRegion, testCase.wantProfile)
			}
		})
	}
}

func TestApplyServerlessSettings(t *testing.T) {
	t.Parallel()

	appCfg := newTestAppConfig()
	appCfg.Serverless.Timeout = 45
	appCfg.Serverless.KMSKeyID = "alias/k"

	prov := NewAWSProvider(false)
	prov.applyServerlessSettings(appCfg)

	if prov.environment != testProviderEnv || prov.lambdaTimeout != 45 || prov.secretsKmsKeyID != "alias/k" {
		t.Errorf("settings not applied: env=%q timeout=%d kms=%q", prov.environment, prov.lambdaTimeout, prov.secretsKmsKeyID)
	}

	appCfg.Serverless = nil
	appCfg.App.Environment = "other"
	prov.applyServerlessSettings(appCfg)

	if prov.environment != "other" || prov.lambdaTimeout != 45 {
		t.Error("nil serverless must only update the environment")
	}
}

func TestAWSStaticCredsFromStore(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		stored map[string]string
		wantOK bool
	}{
		{"complete", map[string]string{"access_key_id": "AK", "secret_access_key": "SK", "session_token": "ST"}, true},
		{"missing secret", map[string]string{"access_key_id": "AK"}, false},
		{"missing access key", map[string]string{"secret_access_key": "SK"}, false},
		{"nil", nil, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			creds, accepted := awsStaticCredsFromStore(testCase.stored)
			if accepted != testCase.wantOK {
				t.Fatalf("accepted = %v, want %v", accepted, testCase.wantOK)
			}

			if accepted && (creds.accessKey != "AK" || creds.secretKey != "SK" || creds.sessionToken != "ST" ||
				creds.source != "credstore") {
				t.Errorf("unexpected creds %+v", creds)
			}

			if !accepted && creds.accessKey != "" {
				t.Errorf("rejected creds must be empty, got %+v", creds)
			}
		})
	}
}

func TestAWSStaticCredsFromConfig(t *testing.T) {
	t.Parallel()

	appCfg := newTestAppConfig()
	if creds := awsStaticCredsFromConfig(appCfg, quietLogger()); creds.accessKey != "" {
		t.Errorf("no cloud provider: got %+v", creds)
	}

	appCfg.CloudProvider = new(cfgtypes.CloudProviderStruct)
	appCfg.CloudProvider.AccessKey = "AK"

	if creds := awsStaticCredsFromConfig(appCfg, quietLogger()); creds.accessKey != "" {
		t.Errorf("missing secret: got %+v", creds)
	}

	appCfg.CloudProvider.SecretKey = "SK"

	creds := awsStaticCredsFromConfig(appCfg, quietLogger())
	if creds.accessKey != "AK" || creds.secretKey != "SK" || creds.source != "nextdeploy.yml" {
		t.Errorf("got %+v", creds)
	}
}

// TestLoadAWSStaticCredsPrefersCredstore touches HOME, so it is not parallel.
func TestLoadAWSStaticCredsPrefersCredstore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	appCfg := newTestAppConfig()
	appCfg.CloudProvider = new(cfgtypes.CloudProviderStruct)
	appCfg.CloudProvider.AccessKey = "YML_AK"
	appCfg.CloudProvider.SecretKey = "YML_SK"

	if creds := loadAWSStaticCreds(appCfg, quietLogger()); creds.source != "nextdeploy.yml" {
		t.Fatalf("empty credstore: source = %q, want nextdeploy.yml", creds.source)
	}

	err := credstore.Save("aws", map[string]string{"access_key_id": "STORE_AK", "secret_access_key": "STORE_SK"})
	if err != nil {
		t.Fatalf("credstore.Save: %v", err)
	}

	creds := loadAWSStaticCreds(appCfg, quietLogger())
	if creds.source != "credstore" || creds.accessKey != "STORE_AK" {
		t.Errorf("got %+v, want credstore creds", creds)
	}
}

func TestAWSLoadOptions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	bare := newTestAppConfig()

	full := newTestAppConfig()
	full.Serverless.Region = "eu-west-1"
	full.Serverless.Profile = "dev"
	full.CloudProvider = new(cfgtypes.CloudProviderStruct)
	full.CloudProvider.AccessKey = "AK"
	full.CloudProvider.SecretKey = "SK"

	prov := NewAWSProvider(false)
	prov.log.SetOutput(io.Discard)

	if got := len(prov.awsLoadOptions(bare)); got != 0 {
		t.Errorf("bare config options = %d, want 0", got)
	}

	if got := len(prov.awsLoadOptions(full)); got != 3 {
		t.Errorf("full config options = %d, want 3 (region, profile, credentials)", got)
	}
}

func TestZipLambdaBootstrap(t *testing.T) {
	t.Parallel()

	payload := []byte("#!/bin/true\n")

	zipped, err := zipLambdaBootstrap(payload)
	if err != nil {
		t.Fatalf("zipLambdaBootstrap: %v", err)
	}

	reader, err := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}

	if len(reader.File) != 1 || reader.File[0].Name != "bootstrap" {
		t.Fatalf("unexpected entries: %v", reader.File)
	}

	entry := reader.File[0]
	if entry.Mode().Perm() != awsLambdaBootstrapFileMode {
		t.Errorf("mode = %v, want %o", entry.Mode().Perm(), awsLambdaBootstrapFileMode)
	}

	file, err := entry.Open()
	if err != nil {
		t.Fatalf("open entry: %v", err)
	}

	got, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read entry: %v", err)
	}

	err = file.Close()
	if err != nil {
		t.Fatalf("close entry: %v", err)
	}

	if !bytes.Equal(got, payload) {
		t.Errorf("content = %q, want %q", got, payload)
	}
}

func TestGetEmbeddedLambdaZipMissing(t *testing.T) {
	t.Parallel()

	_, err := getEmbeddedLambdaZip(filepath.Base("does-not-exist"))
	if err == nil || !strings.Contains(err.Error(), "failed to read embedded lambda does-not-exist") {
		t.Fatalf("err = %v, want read error", err)
	}
}

func TestParseLambdaLastModified(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		value  string
		want   time.Time
		wantOK bool
	}{
		{"lambda layout", "2024-01-02T03:04:05.000+0000", time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), true},
		{"rfc3339", "2024-01-02T03:04:05Z", time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), true},
		{"empty", "", time.Time{}, false},
		{"garbage", "yesterday", time.Time{}, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, ok := parseLambdaLastModified(testCase.value)
			if ok != testCase.wantOK || !got.Equal(testCase.want) {
				t.Errorf("got (%v, %v), want (%v, %v)", got, ok, testCase.want, testCase.wantOK)
			}
		})
	}
}

func TestResourceMapDNSProvider(t *testing.T) {
	t.Parallel()

	appCfg := newTestAppConfig()
	if got := resourceMapDNSProvider(appCfg); got != "" {
		t.Errorf("no ssl = %q", got)
	}

	appCfg.SSL = new(cfgtypes.SSL)
	appCfg.SSL.DNSProvider = "namecheap"

	if got := resourceMapDNSProvider(appCfg); got != "namecheap" {
		t.Errorf("legacy ssl = %q", got)
	}

	appCfg.SSLConfig = new(cfgtypes.SSLConfig)
	appCfg.SSLConfig.DNSProvider = "cloudflare"

	if got := resourceMapDNSProvider(appCfg); got != "cloudflare" {
		t.Errorf("ssl_config must win, got %q", got)
	}
}

func TestMatchManagedDistributions(t *testing.T) {
	t.Parallel()

	items := []cftypes.DistributionSummary{
		{Id: aws.String("E1"), Comment: aws.String("nextdeploy-a")},
		{Id: aws.String("E2"), Comment: aws.String("other"), Aliases: &cftypes.Aliases{Items: []string{"shop.example"}}},
		{Id: aws.String("E3"), Comment: nil, Aliases: nil},
		{Id: aws.String("E4"), Comment: aws.String("nextdeploy-a"), Aliases: &cftypes.Aliases{Items: []string{"shop.example"}}},
	}

	prov := NewAWSProvider(false)
	prov.log.SetOutput(io.Discard)

	cases := []struct {
		name   string
		domain string
		want   string
	}{
		{"comment and alias", "shop.example", "E1,E2,E4"},
		{"comment only", "", "E1,E4"},
		{"unknown domain", "nope.example", "E1,E4"},
	}

	for _, testCase := range cases {
		got := strings.Join(prov.matchManagedDistributions(items, "nextdeploy-a", testCase.domain), ",")
		if got != testCase.want {
			t.Errorf("%s: got %s, want %s", testCase.name, got, testCase.want)
		}
	}
}

func TestFindManagedDistributionsPaginates(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.handle("GET "+cloudFrontAPIPrefix, func(req fakeAWSRequest) fakeAWSResponse {
		if req.Query.Get("Marker") == "page2" {
			return xmlResponse(distributionListXML(1, "", distributionSummaryXML("E2", "x", "shop.example")))
		}

		return xmlResponse(distributionListXML(1, "page2", distributionSummaryXML("E1", "ref", "")))
	})

	prov := endpoint.provider()

	got, err := prov.findManagedDistributions(t.Context(), cloudfrontClient(prov), "ref", "shop.example")
	if err != nil {
		t.Fatalf("findManagedDistributions: %v", err)
	}

	if strings.Join(got, ",") != "E1,E2" {
		t.Errorf("got %v, want [E1 E2]", got)
	}

	if len(endpoint.calls("GET "+cloudFrontAPIPrefix)) != 2 {
		t.Errorf("expected 2 list calls, got %v", endpoint.keys())
	}
}

func TestFindManagedDistributionsError(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	prov := endpoint.provider()

	got, err := prov.findManagedDistributions(t.Context(), cloudfrontClient(prov), "ref", "")
	if err == nil || got != nil {
		t.Fatalf("got (%v, %v), want error", got, err)
	}
}

func TestCheckServiceQuotas(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		resp     fakeAWSResponse
		wantErr  string
		wantSent bool
	}{
		{"below quota", xmlResponse(distributionListXML(3, "")), "", false},
		{
			"at quota",
			xmlResponse(`<DistributionList><Quantity>200</Quantity></DistributionList>`),
			"CloudFront distribution limit reached (200/200)",
			true,
		},
		{"list fails", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"), "quota check", false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GET "+cloudFrontAPIPrefix, testCase.resp)

			err := endpoint.provider().CheckServiceQuotas(t.Context())
			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckServiceQuotas: %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
			}

			if errors.Is(err, errAWSCloudFrontQuotaReached) != testCase.wantSent {
				t.Errorf("errors.Is(quota) = %v, want %v", !testCase.wantSent, testCase.wantSent)
			}
		})
	}
}

func TestLoadCallerIdentity(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetCallerIdentity", xmlResponse(stsIdentityXML()))

	prov := endpoint.provider()
	prov.accountID = ""
	prov.loadCallerIdentity(t.Context())

	if prov.accountID != "123456789012" || prov.callerArn != "arn:aws:iam::123456789012:user/dev" {
		t.Errorf("identity not recorded: %q %q", prov.accountID, prov.callerArn)
	}

	failing := newFakeAWSEndpoint(t)
	failing.sequence("GetCallerIdentity", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	prov = failing.provider()
	prov.accountID = "keep"
	prov.loadCallerIdentity(t.Context())

	if prov.accountID != "keep" {
		t.Errorf("failed lookup must not change accountID, got %q", prov.accountID)
	}
}

func stsIdentityXML() string {
	return `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult>` +
		`<Arn>arn:aws:iam::123456789012:user/dev</Arn><UserId>AID</UserId><Account>123456789012</Account>` +
		`</GetCallerIdentityResult></GetCallerIdentityResponse>`
}

func TestGetResourceMap(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+lambdaFunctionsPrefix+testProviderFunction, jsonResponse(
		`{"Configuration":{"FunctionArn":"arn:fn","LastModified":"2024-01-02T03:04:05.000+0000"}}`))
	endpoint.sequence("GET /2021-10-31/functions/"+testProviderFunction+"/url",
		jsonResponse(`{"FunctionUrl":"https://fn.lambda-url"}`))
	endpoint.sequence("GET "+cloudFrontAPIPrefix,
		xmlResponse(distributionListXML(1, "", distributionSummaryXML("E1", testProviderCallerRef, ""))))
	endpoint.sequence("GET "+cloudFrontAPIPrefix+"/E1",
		xmlResponse(`<Distribution><Id>E1</Id><DomainName>d1.cloudfront.net</DomainName></Distribution>`))

	appCfg := newTestAppConfig()
	appCfg.SSL = new(cfgtypes.SSL)
	appCfg.SSL.DNSProvider = "route53"

	res, err := endpoint.provider().GetResourceMap(t.Context(), appCfg)
	if err != nil {
		t.Fatalf("GetResourceMap: %v", err)
	}

	want := map[string]string{
		"AppName":          testProviderAppName,
		"Environment":      "production",
		"Region":           "us-east-1",
		"WorkerName":       testProviderFunction,
		"S3BucketName":     testProviderBucket,
		"Status":           "Online",
		"LambdaARN":        "arn:fn",
		"FunctionURL":      "https://fn.lambda-url",
		"CloudFrontID":     "E1",
		"CloudFrontDomain": "d1.cloudfront.net",
		"DNSProvider":      "route53",
		"CustomDomain":     "",
	}
	got := map[string]string{
		"AppName": res.AppName, "Environment": res.Environment, "Region": res.Region,
		"WorkerName": res.WorkerName, "S3BucketName": res.S3BucketName, "Status": res.Status,
		"LambdaARN": res.LambdaARN, "FunctionURL": res.FunctionURL, "CloudFrontID": res.CloudFrontID,
		"CloudFrontDomain": res.CloudFrontDomain, "DNSProvider": res.DNSProvider, "CustomDomain": res.CustomDomain,
	}

	for key, wantValue := range want {
		if got[key] != wantValue {
			t.Errorf("%s = %q, want %q", key, got[key], wantValue)
		}
	}

	if !res.DeploymentTime.Equal(time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("DeploymentTime = %v", res.DeploymentTime)
	}
}

func TestGetResourceMapNothingDeployed(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+lambdaFunctionsPrefix+testProviderFunction,
		restJSONError(http.StatusNotFound, "ResourceNotFoundException", "missing"))
	endpoint.sequence("GET "+cloudFrontAPIPrefix, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	res, err := endpoint.provider().GetResourceMap(t.Context(), newTestAppConfig())
	if err != nil {
		t.Fatalf("GetResourceMap: %v", err)
	}

	if res.Status != "Not Deployed" || res.LambdaARN != "" || res.CloudFrontID != "" || res.FunctionURL != "" {
		t.Errorf("unexpected map %+v", res)
	}
}

func TestFillCloudFrontResourceInfoDescribeFails(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix,
		xmlResponse(distributionListXML(1, "", distributionSummaryXML("E1", "ref", ""))))
	endpoint.sequence("GET "+cloudFrontAPIPrefix+"/E1", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	prov := endpoint.provider()

	var res core.ServerlessResourceMap

	prov.fillCloudFrontResourceInfo(t.Context(), cloudfrontClient(prov), "ref", &res)

	if res.CloudFrontID != "E1" || res.CloudFrontDomain != "" {
		t.Errorf("got id=%q domain=%q", res.CloudFrontID, res.CloudFrontDomain)
	}
}

func acmListResponse(domain, arn string) fakeAWSResponse {
	return fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "application/x-amz-json-1.1"},
		Body:    `{"CertificateSummaryList":[{"DomainName":"` + domain + `","CertificateArn":"` + arn + `"}]}`,
	}
}

func TestDescribeCertificateInto(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("ListCertificates", acmListResponse("shop.example", "arn:cert"))
	endpoint.sequence("DescribeCertificate", fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "application/x-amz-json-1.1"},
		Body: `{"Certificate":{"CertificateArn":"arn:cert","Status":"PENDING_VALIDATION","DomainValidationOptions":[` +
			`{"DomainName":"shop.example","ResourceRecord":{"Name":"_a.shop.example.","Type":"CNAME","Value":"_b.acm."}},` +
			`{"DomainName":"www.shop.example"}]}}`,
	})

	prov := endpoint.provider()

	var res core.ServerlessResourceMap

	res.CustomDomain = "shop.example"
	prov.describeCertificateInto(t.Context(), acmClient(prov), &res)

	if res.CertificateARN != "arn:cert" || res.CertificateStatus != "PENDING_VALIDATION" {
		t.Errorf("certificate = %q %q", res.CertificateARN, res.CertificateStatus)
	}

	if len(res.ValidationRecords) != 1 || res.ValidationRecords[0].Name != "_a.shop.example." ||
		res.ValidationRecords[0].Value != "_b.acm." {
		t.Errorf("validation records = %+v", res.ValidationRecords)
	}
}

func TestDescribeCertificateIntoNoCertificate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		list     fakeAWSResponse
		describe fakeAWSResponse
		wantARN  string
	}{
		{"list fails", jsonAWSError("AccessDeniedException", "denied"), jsonOK(), ""},
		{"no match", acmListResponse("other.example", "arn:other"), jsonOK(), ""},
		{
			"describe fails",
			acmListResponse("shop.example", "arn:cert"),
			jsonAWSError("AccessDeniedException", "denied"),
			"arn:cert",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("ListCertificates", testCase.list)
			endpoint.sequence("DescribeCertificate", testCase.describe)

			prov := endpoint.provider()

			var res core.ServerlessResourceMap

			res.CustomDomain = "shop.example"
			prov.describeCertificateInto(t.Context(), acmClient(prov), &res)

			if res.CertificateARN != testCase.wantARN || res.CertificateStatus != "" {
				t.Errorf("got arn=%q status=%q", res.CertificateARN, res.CertificateStatus)
			}
		})
	}
}

// isolateAWSEnv points the SDK's default config chain at the fake endpoint
// and away from the developer's real profile, credentials and HOME.
func isolateAWSEnv(t *testing.T, endpoint *fakeAWSEndpoint) {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(home, "aws-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(home, "aws-credentials"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SECRETENV")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", endpoint.server.URL)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
}

func TestGetResourceMapLooksUpCertificate(t *testing.T) {
	endpoint := newFakeAWSEndpoint(t)
	isolateAWSEnv(t, endpoint)

	endpoint.sequence("GET "+lambdaFunctionsPrefix+testProviderFunction,
		restJSONError(http.StatusNotFound, "ResourceNotFoundException", "missing"))
	endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(distributionListXML(0, "")))
	endpoint.sequence("ListCertificates", acmListResponse("shop.example", "arn:cert"))
	endpoint.sequence("DescribeCertificate", fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "application/x-amz-json-1.1"},
		Body:    `{"Certificate":{"CertificateArn":"arn:cert","Status":"ISSUED"}}`,
	})

	appCfg := newTestAppConfig()
	appCfg.App.Domain.Name = "shop.example"

	res, err := endpoint.provider().GetResourceMap(t.Context(), appCfg)
	if err != nil {
		t.Fatalf("GetResourceMap: %v", err)
	}

	if res.CertificateARN != "arn:cert" || res.CertificateStatus != "ISSUED" || res.CustomDomain != "shop.example" {
		t.Errorf("certificate info = %q %q %q", res.CertificateARN, res.CertificateStatus, res.CustomDomain)
	}
}

func TestInitialize(t *testing.T) {
	endpoint := newFakeAWSEndpoint(t)
	isolateAWSEnv(t, endpoint)

	endpoint.sequence("GetCallerIdentity", xmlResponse(stsIdentityXML()))
	endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(distributionListXML(200, "")))
	endpoint.sequence("GET /2018-10-31/layers/"+secretsLayerARNForTest()+"/versions",
		jsonResponse(`{"LayerVersions":[{"Version":42}]}`))
	endpoint.sequence("GET /2018-10-31/layers/"+secretsLayerARNForTest()+":42/versions/42",
		jsonResponse(`{"Version":42}`))

	appCfg := newTestAppConfig()
	appCfg.Serverless.Region = "eu-west-1"
	appCfg.Serverless.Timeout = 20
	appCfg.Serverless.KMSKeyID = "alias/k"

	prov := NewAWSProvider(false)
	prov.log.SetOutput(io.Discard)

	err := prov.Initialize(t.Context(), appCfg)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	if prov.accountID != "123456789012" || prov.cfg.Region != "eu-west-1" || prov.lambdaTimeout != 20 ||
		prov.secretsKmsKeyID != "alias/k" || prov.environment != testProviderEnv {
		t.Errorf("provider not initialized: %+v", prov)
	}

	if prov.secretsLayerVersion != "42" {
		t.Errorf("secretsLayerVersion = %q, want 42 (keys: %v)", prov.secretsLayerVersion, endpoint.keys())
	}
}

// TestInitializeNilServerless is a regression test: Initialize used to
// dereference appCfg.Serverless for the region and profile and panicked when
// the serverless block was absent.
func TestInitializeNilServerless(t *testing.T) {
	endpoint := newFakeAWSEndpoint(t)
	isolateAWSEnv(t, endpoint)

	endpoint.sequence("GetCallerIdentity", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
	endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(distributionListXML(0, "")))

	appCfg := newTestAppConfig()
	appCfg.Serverless = nil
	appCfg.CloudProvider = new(cfgtypes.CloudProviderStruct)
	appCfg.CloudProvider.Region = "us-west-2"

	prov := NewAWSProvider(false)
	prov.log.SetOutput(io.Discard)

	err := prov.Initialize(t.Context(), appCfg)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	if prov.cfg.Region != "us-west-2" {
		t.Errorf("region = %q, want us-west-2", prov.cfg.Region)
	}
}

func secretsLayerARNForTest() string {
	return "arn:aws:lambda:eu-west-1:" + secretsExtensionLayerAccount + ":layer:" + secretsExtensionLayerName
}

func distributionConfigXML(enabledState string) string {
	return `<DistributionConfig><CallerReference>ref</CallerReference><Comment>c</Comment><Enabled>` + enabledState +
		`</Enabled>` +
		`<Origins><Quantity>1</Quantity><Items><Origin><Id>o</Id><DomainName>d.example</DomainName></Origin></Items></Origins>` +
		`<DefaultCacheBehavior><TargetOriginId>o</TargetOriginId><ViewerProtocolPolicy>allow-all</ViewerProtocolPolicy>` +
		`</DefaultCacheBehavior></DistributionConfig>`
}

func withETag(resp fakeAWSResponse, etag string) fakeAWSResponse {
	resp.Headers = map[string]string{"Content-Type": "text/xml", "ETag": etag}

	return resp
}

func TestDestroy(t *testing.T) {
	t.Parallel()

	distPath := cloudFrontAPIPrefix + "/E1"

	cases := []struct {
		name      string
		configure func(endpoint *fakeAWSEndpoint)
		wantCalls []string
	}{
		{
			name: "enabled distribution is disabled then deleted",
			configure: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("GET "+distPath+"/config", withETag(xmlResponse(distributionConfigXML("true")), "etag-1"))
				endpoint.sequence("PUT "+distPath+"/config", withETag(xmlResponse(`<Distribution><Id>E1</Id></Distribution>`), "etag-2"))
				endpoint.sequence("GET "+distPath, xmlResponse(`<Distribution><Id>E1</Id><Status>Deployed</Status></Distribution>`))
				endpoint.sequence("DELETE "+distPath, fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""})
			},
			wantCalls: []string{
				"GET " + cloudFrontAPIPrefix, "GET " + distPath + "/config", "PUT " + distPath + "/config",
				"GET " + distPath, "DELETE " + distPath,
			},
		},
		{
			name: "disabled distribution deleted directly",
			configure: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("GET "+distPath+"/config", withETag(xmlResponse(distributionConfigXML("false")), "etag-1"))
				endpoint.sequence("DELETE "+distPath, queryAWSError(http.StatusConflict, "DistributionNotDisabled", "busy"))
			},
			wantCalls: []string{"GET " + cloudFrontAPIPrefix, "GET " + distPath + "/config", "DELETE " + distPath},
		},
		{
			name: "config fetch failure skips deletion",
			configure: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("GET "+distPath+"/config", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
			},
			wantCalls: []string{"GET " + cloudFrontAPIPrefix, "GET " + distPath + "/config"},
		},
		{
			name: "disable failure skips deletion",
			configure: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("GET "+distPath+"/config", withETag(xmlResponse(distributionConfigXML("true")), "etag-1"))
				endpoint.sequence("PUT "+distPath+"/config", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
			},
			wantCalls: []string{"GET " + cloudFrontAPIPrefix, "GET " + distPath + "/config", "PUT " + distPath + "/config"},
		},
		{
			name: "wait failure skips deletion",
			configure: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("GET "+distPath+"/config", withETag(xmlResponse(distributionConfigXML("true")), "etag-1"))
				endpoint.sequence("PUT "+distPath+"/config", withETag(xmlResponse(`<Distribution><Id>E1</Id></Distribution>`), "etag-2"))
				endpoint.sequence("GET "+distPath, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
			},
			wantCalls: []string{
				"GET " + cloudFrontAPIPrefix, "GET " + distPath + "/config", "PUT " + distPath + "/config", "GET " + distPath,
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GET "+cloudFrontAPIPrefix,
				xmlResponse(distributionListXML(1, "", distributionSummaryXML("E1", testProviderCallerRef, ""))))
			endpoint.sequence("DELETE "+lambdaFunctionsPrefix+testProviderFunction,
				fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""})
			endpoint.sequence("GET /"+testProviderBucket,
				xmlResponse(`<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`))
			endpoint.sequence("DELETE /"+testProviderBucket, fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""})
			endpoint.sequence("GET /"+testDeployBucket,
				xmlResponse(`<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`))
			endpoint.sequence("DELETE /"+testDeployBucket, fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""})
			endpoint.sequence("DeleteSecret", jsonOK())
			testCase.configure(endpoint)

			err := endpoint.provider().Destroy(t.Context(), newTestAppConfig())
			if err != nil {
				t.Fatalf("Destroy: %v", err)
			}

			want := append(append([]string{}, testCase.wantCalls...),
				"DELETE "+lambdaFunctionsPrefix+testProviderFunction,
				// The auxiliary resources: reval trigger, imgopt and reval
				// functions, both queues, three log groups, the alarm.
				"GET /2015-03-31/event-source-mappings",
				"DELETE "+lambdaFunctionsPrefix+testProviderFunction+"-imgopt",
				"DELETE "+lambdaFunctionsPrefix+testProviderFunction+"-reval",
				"GetQueueUrl", "GetQueueUrl", "DeleteLogGroup", "DeleteLogGroup", "DeleteLogGroup", "DeleteAlarms",
				"GET /"+testProviderBucket, "GET /"+testProviderBucket, "DELETE /"+testProviderBucket,
				"GET /"+testDeployBucket, "GET /"+testDeployBucket, "DELETE /"+testDeployBucket, "DeleteSecret")
			if got := endpoint.keys(); strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("calls:\n got %v\nwant %v", got, want)
			}

			if deletes := endpoint.calls("DELETE " + distPath); len(deletes) > 0 {
				wantETag := "etag-1"
				if strings.HasPrefix(testCase.name, "enabled") {
					wantETag = "etag-2"
				}

				if got := deletes[0].Header.Get("If-Match"); got != wantETag {
					t.Errorf("If-Match = %q, want %q", got, wantETag)
				}
			}
		})
	}
}

func TestDestroyToleratesMissingResources(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
	endpoint.sequence("DELETE "+lambdaFunctionsPrefix+testProviderFunction,
		restJSONError(http.StatusNotFound, "ResourceNotFoundException", "missing"))
	endpoint.sequence("GET /"+testProviderBucket,
		xmlResponse(`<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`))
	endpoint.sequence("DELETE /"+testProviderBucket, fakeAWSResponse{
		Status:  http.StatusNotFound,
		Headers: map[string]string{"Content-Type": "application/xml"},
		Body:    `<Error><Code>NoSuchBucket</Code><Message>missing</Message></Error>`,
	})
	endpoint.sequence("DeleteSecret", jsonAWSError("ResourceNotFoundException", "missing"))

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	err := prov.Destroy(t.Context(), newTestAppConfig())
	if err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	for _, want := range []string{
		"Lambda function shop-prod not found",
		"S3 bucket " + testProviderBucket + " not found",
		"Secret nextdeploy/apps/shop/production not found",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs missing %q:\n%s", want, logs.String())
		}
	}
}

// A bucket deleted out of band is gone before the listing too. S3 answers
// ListObjectVersions with a generic NoSuchBucket error, which must count as
// already empty instead of "Failed to empty S3 bucket".
func TestDestroyBucketGoneBeforeListing(t *testing.T) {
	t.Parallel()

	noSuchBucket := fakeAWSResponse{
		Status:  http.StatusNotFound,
		Headers: map[string]string{"Content-Type": "application/xml"},
		Body:    `<Error><Code>NoSuchBucket</Code><Message>missing</Message></Error>`,
	}

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
	endpoint.sequence("DELETE "+lambdaFunctionsPrefix+testProviderFunction,
		restJSONError(http.StatusNotFound, "ResourceNotFoundException", "missing"))
	endpoint.sequence("GET /"+testProviderBucket, noSuchBucket)
	endpoint.sequence("DELETE /"+testProviderBucket, noSuchBucket)
	endpoint.sequence("GET /"+testDeployBucket, noSuchBucket)
	endpoint.sequence("DELETE /"+testDeployBucket, noSuchBucket)
	endpoint.sequence("DeleteSecret", jsonAWSError("ResourceNotFoundException", "missing"))

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	err := prov.Destroy(t.Context(), newTestAppConfig())
	if err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if !strings.Contains(logs.String(), "S3 bucket "+testProviderBucket+" not found") {
		t.Errorf("logs missing the bucket not-found line:\n%s", logs.String())
	}

	if strings.Contains(logs.String(), "Failed to empty S3 bucket") || strings.Contains(logs.String(), "Failed to delete S3 bucket") {
		t.Errorf("a missing bucket was logged as a failure:\n%s", logs.String())
	}
}

func TestDestroyLogsOtherFailures(t *testing.T) {
	t.Parallel()

	denied := queryAWSError(http.StatusForbidden, "AccessDenied", "denied")

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(distributionListXML(0, "")))
	endpoint.sequence("DELETE "+lambdaFunctionsPrefix+testProviderFunction,
		restJSONError(http.StatusForbidden, "AccessDeniedException", "denied"))
	endpoint.sequence("GET /"+testProviderBucket, denied)
	endpoint.sequence("DeleteSecret", jsonAWSError("AccessDeniedException", "denied"))

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	err := prov.Destroy(t.Context(), newTestAppConfig())
	if err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	for _, want := range []string{"Failed to delete Lambda function", "Failed to empty S3 bucket", "Failed to delete secret"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs missing %q", want)
		}
	}

	if len(endpoint.calls("DELETE /"+testProviderBucket)) != 0 {
		t.Error("bucket must not be deleted when emptying fails")
	}
}

func TestDestroyBucketDeleteFailure(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(distributionListXML(0, "")))
	endpoint.sequence("DELETE "+lambdaFunctionsPrefix+testProviderFunction,
		fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""})
	endpoint.sequence("GET /"+testProviderBucket,
		xmlResponse(`<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`))
	endpoint.sequence("DELETE /"+testProviderBucket, queryAWSError(http.StatusConflict, "BucketNotEmpty", "busy"))
	endpoint.sequence("DeleteSecret", jsonOK())

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	err := prov.Destroy(t.Context(), newTestAppConfig())
	if err != nil {
		t.Fatalf("Destroy: %v", err)
	}

	if !strings.Contains(logs.String(), "Failed to delete S3 bucket") {
		t.Errorf("logs missing bucket failure:\n%s", logs.String())
	}
}
