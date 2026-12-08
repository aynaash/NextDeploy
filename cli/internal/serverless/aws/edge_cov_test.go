package aws

import (
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	testImgOptFn      = testFn + "-imgopt"
	testImgOptFnPath  = lambdaFunctionsPrefix + testImgOptFn
	testImgOptURLPath = "/2021-10-31/functions/" + testImgOptFn + "/url"
	testImgOptURL     = "https://img.lambda-url.aws/"
	testMainFnURL     = "https://fn.lambda-url.aws/"
)

// routeOpenFunctionURL answers what openFunctionURL calls for a function
// whose URL already has auth type NONE: the URL config and the two public
// permissions (there is no policy to purge).
func routeOpenFunctionURL(endpoint *fakeAWSEndpoint, fnPath, urlPath, functionURL string) {
	endpoint.sequence("GET "+urlPath, jsonResponse(`{"FunctionUrl":"`+functionURL+`","AuthType":"NONE"}`))
	endpoint.sequence("POST "+fnPath+"/policy", jsonResponse(`{}`))
}

// pendingImgOptEdge is an edge deployment whose image optimizer has not got
// the origin secret yet.
func pendingImgOptEdge() *edgeDeployment {
	return &edgeDeployment{
		queueURL: "", queueARN: "", distributionID: "E1", cloudFrontDomain: "", originSecret: "the-secret",
		imgOptURL: testImgOptURL, secretPending: true, keepLambdaOAC: false,
	}
}

func TestImageOptimizerEnv(t *testing.T) {
	t.Parallel()

	prov := NewAWSProvider(false)
	appCfg := newTestAppConfig()
	appCfg.Serverless.CloudFrontID = "E9"

	env, err := prov.imageOptimizerEnv(appCfg, new(nextcore.NextCorePayload), testMainFnURL, "")
	if err != nil {
		t.Fatal(err)
	}

	if env["APP_ORIGIN"] != "https://fn.lambda-url.aws" {
		t.Errorf("APP_ORIGIN = %q, want the Function URL without the trailing slash", env["APP_ORIGIN"])
	}

	if env[lambdaEnvDistributionID] != "E9" || env["SOURCE_BUCKET"] != prov.getS3BucketName(appCfg) ||
		!strings.Contains(env["IMAGE_CONFIG_JSON"], `"formats"`) {
		t.Errorf("env = %v", env)
	}

	if _, ok := env[lambdaEnvOriginGuard]; ok {
		t.Errorf("a pending secret must leave %s unset: %v", lambdaEnvOriginGuard, env)
	}

	env, err = prov.imageOptimizerEnv(appCfg, new(nextcore.NextCorePayload), testMainFnURL, "s3cret")
	if err != nil {
		t.Fatal(err)
	}

	if env[lambdaEnvOriginGuard] != "s3cret" {
		t.Errorf("%s = %q, want the origin secret", lambdaEnvOriginGuard, env[lambdaEnvOriginGuard])
	}
}

// Once CloudFront sends the origin secret, imgopt gets it (with the main
// Function URL as its app origin) and both Function URLs are opened.
func TestFinishOriginAccessGivesImageOptimizerTheSecret(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	routeOpenFunctionURL(endpoint, testFnPath, testFnURLPath, testMainFnURL)
	routeOpenFunctionURL(endpoint, testImgOptFnPath, testImgOptURLPath, testImgOptURL)
	endpoint.sequence("PUT "+testImgOptFnPath+"/configuration", jsonResponse(`{}`))
	endpoint.sequence("GET "+testImgOptFnPath, lambdaFunctionJSON("Successful"))

	prov := endpoint.provider()

	err := prov.finishOriginAccess(t.Context(), lambdaClient(prov), newTestAppConfig(),
		new(nextcore.NextCorePayload), pendingImgOptEdge())
	if err != nil {
		t.Fatalf("finishOriginAccess: %v", err)
	}

	updates := endpoint.calls("PUT " + testImgOptFnPath + "/configuration")
	if len(updates) != 1 {
		t.Fatalf("imgopt configuration updates = %d, want 1; keys = %v", len(updates), endpoint.keys())
	}

	for _, want := range []string{
		`"` + lambdaEnvOriginGuard + `":"the-secret"`, `"APP_ORIGIN":"https://fn.lambda-url.aws"`,
	} {
		if !strings.Contains(updates[0].Body, want) {
			t.Errorf("imgopt configuration missing %s: %s", want, updates[0].Body)
		}
	}

	if len(endpoint.calls("POST "+testImgOptFnPath+"/policy")) != 2 {
		t.Errorf("imgopt Function URL not opened; keys = %v", endpoint.keys())
	}
}

func TestFinishOriginAccessFailures(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		route func(endpoint *fakeAWSEndpoint)
		edge  func() *edgeDeployment
		want  string
	}{
		{
			name: "imgopt secret update fails",
			route: func(endpoint *fakeAWSEndpoint) {
				routeOpenFunctionURL(endpoint, testFnPath, testFnURLPath, testMainFnURL)
				endpoint.sequence("PUT "+testImgOptFnPath+"/configuration", lambdaDenied())
			},
			edge: pendingImgOptEdge,
			want: "give the image optimizer its origin secret",
		},
		{
			name: "main Function URL cannot be opened",
			route: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("GET "+testFnURLPath, jsonResponse(`{"AuthType":"AWS_IAM"}`))
				endpoint.sequence("PUT "+testFnURLPath, lambdaDenied())
			},
			edge: func() *edgeDeployment { return testEdge("") },
			want: "switch the Function URL of " + testFn,
		},
		{
			name: "imgopt Function URL cannot be opened",
			route: func(endpoint *fakeAWSEndpoint) {
				routeOpenFunctionURL(endpoint, testFnPath, testFnURLPath, testMainFnURL)
				endpoint.sequence("GET "+testImgOptURLPath, jsonResponse(`{"AuthType":"AWS_IAM"}`))
				endpoint.sequence("PUT "+testImgOptURLPath, lambdaDenied())
			},
			edge: func() *edgeDeployment {
				edge := testEdge("")
				edge.imgOptURL = testImgOptURL

				return edge
			},
			want: "switch the Function URL of " + testImgOptFn,
		},
		{
			name: "the Lambda OAC cannot be dropped",
			route: func(endpoint *fakeAWSEndpoint) {
				routeOpenFunctionURL(endpoint, testFnPath, testFnURLPath, testMainFnURL)
				endpoint.sequence("GET /2020-05-31/origin-access-control",
					queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
				endpoint.sequence("GET "+cloudFrontAPIPrefix,
					queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
			},
			edge: func() *edgeDeployment {
				edge := testEdge("")
				edge.keepLambdaOAC = true

				return edge
			},
			want: "drop the Lambda OAC from CloudFront",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			testCase.route(endpoint)

			prov := endpoint.provider()

			err := prov.finishOriginAccess(t.Context(), lambdaClient(prov), newTestAppConfig(),
				new(nextcore.NextCorePayload), testCase.edge())
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("err = %v, want %q", err, testCase.want)
			}
		})
	}
}

// An unreadable main Function URL leaves APP_ORIGIN empty (local images off)
// instead of failing, and a slow imgopt update is only a warning.
func TestSetImageOptimizerSecretWithoutMainURL(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+testFnURLPath, lambdaDenied())
	endpoint.sequence("PUT "+testImgOptFnPath+"/configuration", jsonResponse(`{}`))
	endpoint.sequence("GET "+testImgOptFnPath, lambdaFunctionJSON("Failed"))

	prov, logs := loggedProvider(endpoint)

	err := prov.setImageOptimizerSecret(t.Context(), lambdaClient(prov), newTestAppConfig(),
		new(nextcore.NextCorePayload), testFn, pendingImgOptEdge())
	if err != nil {
		t.Fatal(err)
	}

	updates := endpoint.calls("PUT " + testImgOptFnPath + "/configuration")
	if len(updates) != 1 || !strings.Contains(updates[0].Body, `"APP_ORIGIN":""`) {
		t.Errorf("updates = %v", updates)
	}

	if !strings.Contains(logs.String(), "did not stabilize") {
		t.Errorf("logs missing the stability warning:\n%s", logs.String())
	}
}

// A configured distribution whose config cannot be read gets a new secret,
// marked pending: the existing distribution must deploy it first.
func TestOriginSecretForConfiguredDistribution(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+testRealDistPath+"/config",
		queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	appCfg := newTestAppConfig()
	appCfg.Serverless.CloudFrontID = testRealDistID

	secret, pending, err := endpoint.provider().originSecretFor(t.Context(), appCfg)
	if err != nil || !pending || len(secret) != 2*originSecretBytes {
		t.Fatalf("secret %q pending %v err %v", secret, pending, err)
	}

	if len(endpoint.calls("GET "+cloudFrontAPIPrefix)) != 0 {
		t.Error("a configured distribution ID must not be looked up by comment")
	}
}

func TestAppRoleScopeForISR(t *testing.T) {
	t.Parallel()

	appCfg := newTestAppConfig()
	appCfg.Serverless.IsrRevalidation = true

	scope := NewAWSProvider(false).appRoleScopeFor(appCfg, testFn)
	if want := revalidationQueueName(appCfg.App.Name, appCfg.App.Environment); scope.queueName != want {
		t.Errorf("queueName = %q, want %q", scope.queueName, want)
	}
}

func TestRefreshAppRoleScopeFailureIsAWarning(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetRole", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	prov, logs := loggedProvider(endpoint)
	prov.appRole = prov.appRoleScopeFor(newTestAppConfig(), testFn)

	prov.refreshAppRoleScope(t.Context(), testRealDistID)

	if prov.appRole.distributionID != testRealDistID {
		t.Errorf("distributionID = %q", prov.appRole.distributionID)
	}

	if !strings.Contains(logs.String(), "Could not scope the execution role") {
		t.Errorf("logs missing the warning:\n%s", logs.String())
	}
}

// Each step of a redeploy that can fail stops the deploy with its error;
// a failed invalidation after the new code is live is only a warning.
func TestDeployComputeStepFailures(t *testing.T) {
	t.Parallel()

	denied := func(fakeAWSRequest) fakeAWSResponse {
		return queryAWSError(http.StatusForbidden, "AccessDenied", "denied")
	}

	cases := []struct {
		name    string
		breakIt func(endpoint *fakeAWSEndpoint)
		want    string
	}{
		{
			name:    "execution role",
			breakIt: func(endpoint *fakeAWSEndpoint) { endpoint.handle("GetRole", denied) },
			want:    "execution role for " + testFn,
		},
		{
			name:    "CloudFront distribution",
			breakIt: func(endpoint *fakeAWSEndpoint) { endpoint.handle("GET "+cloudFrontAPIPrefix, denied) },
			want:    "CloudFront distribution",
		},
		{
			name:    "origin secret never deployed",
			breakIt: func(endpoint *fakeAWSEndpoint) { endpoint.handle("GET "+testStatefulDist, denied) },
			want:    "CloudFront did not deploy the origin secret header",
		},
		{
			name: "Function URL stays AWS_IAM",
			breakIt: func(endpoint *fakeAWSEndpoint) {
				endpoint.handle("PUT "+testFnURLPath, func(fakeAWSRequest) fakeAWSResponse { return lambdaDenied() })
			},
			want: "switch the Function URL of " + testFn,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			routeFullDeploy(endpoint)
			testCase.breakIt(endpoint)

			err := endpoint.provider().DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(),
				new(nextcore.NextCorePayload))
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("err = %v, want %q", err, testCase.want)
			}

			if len(endpoint.calls("POST "+testFnPath+"/versions")) != 0 {
				t.Error("a failed deploy published a version")
			}
		})
	}
}

func TestDeployComputeInvalidationFailureIsAWarning(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	routeFullDeploy(endpoint)
	endpoint.handle("POST "+testStatefulDist+"/invalidation", func(fakeAWSRequest) fakeAWSResponse {
		return queryAWSError(http.StatusForbidden, "AccessDenied", "denied")
	})

	prov, logs := loggedProvider(endpoint)

	err := prov.DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(), new(nextcore.NextCorePayload))
	if err != nil {
		t.Fatalf("DeployCompute: %v", err)
	}

	if !strings.Contains(logs.String(), "Cache invalidation failed (non-fatal)") {
		t.Errorf("logs missing the invalidation warning:\n%s", logs.String())
	}
}

// A static export points the managed distribution at the bucket, opens the
// bucket to it and invalidates; policy and invalidation failures are
// warnings.
func TestDeployComputeExportModeUpdatesTheDistribution(t *testing.T) {
	t.Parallel()

	for _, failing := range []bool{false, true} {
		endpoint := newFakeAWSEndpoint(t)
		routeManagedDistributionUpdate(endpoint)

		if failing {
			endpoint.sequence("PUT /"+testProviderBucket, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
			endpoint.sequence("POST "+testRealDistPath+"/invalidation",
				queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
		} else {
			endpoint.sequence("PUT /"+testProviderBucket, noContent())
			endpoint.sequence("POST "+testRealDistPath+"/invalidation", xmlResponse(
				`<Invalidation><Id>I1</Id><Status>InProgress</Status></Invalidation>`))
		}

		meta := new(nextcore.NextCorePayload)
		meta.OutputMode = nextcore.OutputModeExport

		prov, logs := loggedProvider(endpoint)

		err := prov.DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(), meta)
		if err != nil {
			t.Fatalf("failing=%v: %v", failing, err)
		}

		config := endpoint.calls("PUT " + testRealDistPath + "/config")
		if len(config) != 1 || !strings.Contains(config[0].Body, "<DefaultRootObject>"+cfDefaultRootObject) {
			t.Errorf("failing=%v: distribution update = %v", failing, config)
		}

		if len(endpoint.calls("POST "+testRealDistPath+"/invalidation")) != 1 {
			t.Errorf("failing=%v: keys = %v", failing, endpoint.keys())
		}

		warned := strings.Contains(logs.String(), "Failed to update S3 Bucket Policy for OAC") &&
			strings.Contains(logs.String(), "Cache invalidation failed (non-fatal)")
		if warned != failing {
			t.Errorf("failing=%v: logs:\n%s", failing, logs.String())
		}
	}
}

func TestFunctionURLUsesIAMUnreadable(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+testFnURLPath, lambdaDenied())

	prov := endpoint.provider()
	if prov.functionURLUsesIAM(t.Context(), lambdaClient(prov), testFn) {
		t.Error("an unreadable Function URL must not count as AWS_IAM")
	}
}

// A Lambda origin that does not send the origin secret yet gets the expected
// headers; a missing config sends no secret.
func TestReconcileOriginAddsTheSecretHeader(t *testing.T) {
	t.Parallel()

	if got := originSecretOf(nil); got != "" {
		t.Errorf("originSecretOf(nil) = %q", got)
	}

	headers := &cftypes.CustomHeaders{
		Quantity: aws.Int32(1),
		Items:    []cftypes.OriginCustomHeader{{HeaderName: aws.String(cfOriginSecretHeader), HeaderValue: aws.String("s")}},
	}
	custom := &cftypes.CustomOriginConfig{
		HTTPPort: aws.Int32(80), HTTPSPort: aws.Int32(443), OriginProtocolPolicy: cftypes.OriginProtocolPolicyHttpsOnly,
		OriginSslProtocols: nil, OriginKeepaliveTimeout: nil, OriginReadTimeout: nil, IpAddressType: "",
		OriginMtlsConfig: nil,
	}

	origin := cftypes.Origin{Id: aws.String(cfLambdaOriginID), DomainName: aws.String("fn.lambda-url.aws")}
	want := cftypes.Origin{
		Id: aws.String(cfLambdaOriginID), DomainName: aws.String("fn.lambda-url.aws"),
		CustomHeaders: headers, CustomOriginConfig: custom,
	}

	if !reconcileOrigin(&origin, []cftypes.Origin{want}) {
		t.Fatal("reconcileOrigin reported no change")
	}

	if originHeaderSecret(&origin) != "s" || origin.CustomOriginConfig != custom {
		t.Errorf("origin = %+v", origin)
	}
}
