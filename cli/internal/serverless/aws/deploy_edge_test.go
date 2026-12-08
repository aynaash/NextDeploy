package aws

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	testDeployBucket   = "nextdeploy-shop-prod-deploys-123456789012"
	testStatefulDistID = "E2ABCDEFGHIJ"
	testStatefulDist   = cloudFrontAPIPrefix + "/" + testStatefulDistID
)

// fakeEdgeState is the mutable AWS state a full deploy reads back: the
// distribution config (whatever the last UpdateDistribution sent) and the
// Function URL auth type.
type fakeEdgeState struct {
	mu         sync.Mutex
	distConfig string
	urlAuth    string
}

func (s *fakeEdgeState) get(field *string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return *field
}

func (s *fakeEdgeState) set(field *string, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	*field = value
}

// routeFullDeploy answers every call of a redeploy of shop-prod whose
// distribution and Function URL predate the origin secret: the URL has
// AWS_IAM auth and the distribution sends no secret header.
func routeFullDeploy(endpoint *fakeAWSEndpoint) *fakeEdgeState {
	state := &fakeEdgeState{mu: sync.Mutex{}, distConfig: distributionConfigXML("true"), urlAuth: "AWS_IAM"}

	endpoint.sequence("GetRole", iamRoleResponse("GetRole"))
	endpoint.sequence("AttachRolePolicy", iamEmptyResponse("AttachRolePolicy"))
	endpoint.sequence("PutRolePolicy", iamEmptyResponse("PutRolePolicy"))
	endpoint.sequence("HEAD /"+testDeployBucket, fakeAWSResponse{Status: http.StatusOK, Headers: nil, Body: ""})
	endpoint.handlePrefix("PUT /"+testDeployBucket+"/deployments/", func(fakeAWSRequest) fakeAWSResponse {
		return fakeAWSResponse{Status: http.StatusOK, Headers: map[string]string{"ETag": `"e"`}, Body: ""}
	})
	endpoint.sequence("CreateLogGroup", jsonOK())
	endpoint.sequence("PutRetentionPolicy", jsonOK())
	endpoint.sequence("PutMetricAlarm", cborOK())
	endpoint.sequence("GET "+testFnPath, lambdaFunctionJSON("Successful"))
	endpoint.handle("GET "+testFnURLPath, func(fakeAWSRequest) fakeAWSResponse {
		return jsonResponse(`{"FunctionUrl":"https://fn.lambda-url.aws/","AuthType":"` + state.get(&state.urlAuth) + `"}`)
	})
	endpoint.handle("PUT "+testFnURLPath, func(req fakeAWSRequest) fakeAWSResponse {
		if strings.Contains(req.Body, `"AuthType":"NONE"`) {
			state.set(&state.urlAuth, "NONE")
		}

		return jsonResponse(`{"FunctionUrl":"https://fn.lambda-url.aws/","AuthType":"NONE"}`)
	})
	endpoint.sequence("GET "+testFnPath+"/policy", jsonResponse(
		`{"Policy":"{\"Statement\":[{\"Sid\":\"AllowCloudFrontOACAccess\"}]}","RevisionId":"r"}`))
	endpoint.sequence("DELETE "+testFnPath+"/policy/"+lambdaStatementCloudFrontOAC, jsonResponse(`{}`))
	endpoint.sequence("POST "+testFnPath+"/policy", jsonResponse(`{}`))
	endpoint.sequence("PUT "+testFnPath+"/code", jsonResponse(`{}`))
	endpoint.sequence("PUT "+testFnPath+"/configuration", jsonResponse(`{}`))
	endpoint.sequence("POST "+testFnPath+"/versions", jsonResponse(`{"Version":"3"}`))
	routeStatefulDistribution(endpoint, state)
	endpoint.sequence("PUT /"+testProviderBucket, fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""})

	return state
}

// routeStatefulDistribution serves testStatefulDistID, whose config is what
// the last UpdateDistribution sent.
func routeStatefulDistribution(endpoint *fakeAWSEndpoint, state *fakeEdgeState) {
	endpoint.sequence("GET /2020-05-31/origin-access-control", xmlResponse(
		`<OriginAccessControlList><Quantity>2</Quantity><Items>`+
			`<OriginAccessControlSummary><Id>oac-s3</Id><Name>`+cfS3OACName+`</Name></OriginAccessControlSummary>`+
			`<OriginAccessControlSummary><Id>oac-fn</Id><Name>`+cfLambdaOACName+`</Name></OriginAccessControlSummary>`+
			`</Items></OriginAccessControlList>`))
	endpoint.sequence("GET /2020-05-31/origin-request-policy", xmlResponse(
		`<OriginRequestPolicyList><Quantity>1</Quantity><Items><OriginRequestPolicySummary><Type>managed</Type>`+
			`<OriginRequestPolicy><Id>orp-1</Id><OriginRequestPolicyConfig><Name>`+cfAllViewerPolicyName+
			`</Name></OriginRequestPolicyConfig></OriginRequestPolicy></OriginRequestPolicySummary></Items>`+
			`</OriginRequestPolicyList>`))
	endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(
		distributionListXML(1, "", distributionSummaryXML(testStatefulDistID, testProviderCallerRef, ""))))
	endpoint.handle("GET "+testStatefulDist+"/config", func(fakeAWSRequest) fakeAWSResponse {
		return withETag(xmlResponse(state.get(&state.distConfig)), "etag")
	})
	endpoint.handle("PUT "+testStatefulDist+"/config", func(req fakeAWSRequest) fakeAWSResponse {
		state.set(&state.distConfig, req.Body)

		return withETag(xmlResponse(`<Distribution><Id>`+testStatefulDistID+`</Id></Distribution>`), "etag")
	})
	endpoint.sequence("GET "+testStatefulDist, xmlResponse(`<Distribution><Id>`+testStatefulDistID+
		`</Id><Status>Deployed</Status><DomainName>d9.cloudfront.net</DomainName></Distribution>`))
	endpoint.sequence("POST "+testStatefulDist+"/invalidation", xmlResponse(
		`<Invalidation><Id>I1</Id><Status>InProgress</Status></Invalidation>`))
}

// indexOf is the position of the first key with prefix at or after from, or
// -1.
func indexOf(keys []string, from int, prefix string) int {
	for i := max(from, 0); i < len(keys); i++ {
		if strings.HasPrefix(keys[i], prefix) {
			return i
		}
	}

	return -1
}

// Regression (items 5, 12, 17): the Function URLs used AWS_IAM behind a
// CloudFront OAC, which replaced the viewer's Authorization header and could
// not sign POST bodies; the invalidation ran before the new code was live.
// A redeploy now migrates in an order that never leaves a window: the
// distribution sends the origin secret (and is Deployed) before the bridge
// requires it, the URL opens to NONE only after that, the Lambda OAC is
// dropped last, and the cache is invalidated after the new version.
func TestDeployComputeMigratesToOriginSecret(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	state := routeFullDeploy(endpoint)

	err := endpoint.provider().DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(),
		new(nextcore.NextCorePayload))
	if err != nil {
		t.Fatalf("DeployCompute: %v", err)
	}

	keys := endpoint.keys()
	firstDistUpdate := indexOf(keys, 0, "PUT "+testStatefulDist+"/config")
	waited := indexOf(keys, firstDistUpdate, "GET "+testStatefulDist)
	configured := indexOf(keys, 0, "PUT "+testFnPath+"/configuration")
	opened := indexOf(keys, 0, "PUT "+testFnURLPath)
	secondDistUpdate := indexOf(keys, firstDistUpdate+1, "PUT "+testStatefulDist+"/config")
	published := indexOf(keys, 0, "POST "+testFnPath+"/versions")
	invalidated := indexOf(keys, 0, "POST "+testStatefulDist+"/invalidation")

	order := []int{firstDistUpdate, waited, configured, opened, secondDistUpdate, published, invalidated}
	if slices.Contains(order, -1) || !slices.IsSorted(order) {
		t.Fatalf("order = %v\nkeys = %v", order, keys)
	}

	config := endpoint.calls("PUT " + testFnPath + "/configuration")[0].Body
	secret := originSecretFromXML(t, state.get(&state.distConfig))

	for _, want := range []string{
		`"ND_ORIGIN_SECRET":"` + secret + `"`, `"ND_CF_DOMAIN":"d9.cloudfront.net"`,
		`"Role":"` + testIAMRoleARN + `"`,
	} {
		if !strings.Contains(config, want) {
			t.Errorf("configuration missing %s: %s", want, config)
		}
	}

	if strings.Contains(config, "ND_CACHE_BUCKET") {
		t.Errorf("dead ND_CACHE_BUCKET still set: %s", config)
	}

	final := state.get(&state.distConfig)
	if strings.Contains(final, "oac-fn") || !strings.Contains(final, "oac-s3") {
		t.Errorf("final distribution must drop the Lambda OAC and keep the S3 one:\n%s", final)
	}

	if state.get(&state.urlAuth) != "NONE" {
		t.Errorf("Function URL auth = %s", state.get(&state.urlAuth))
	}

	assertPublicPermissions(t, endpoint)

	code := endpoint.calls("PUT " + testFnPath + "/code")
	if len(code) != 1 || !strings.Contains(code[0].Body, testDeployBucket) {
		t.Errorf("code must come from the deploys bucket: %v", code)
	}
}

// assertPublicPermissions checks the two public grants a NONE URL needs and
// that the OAC grant was removed.
func assertPublicPermissions(t *testing.T, endpoint *fakeAWSEndpoint) {
	t.Helper()

	adds := endpoint.calls("POST " + testFnPath + "/policy")
	if len(adds) != 2 ||
		!strings.Contains(adds[0].Body, `"FunctionUrlAuthType":"NONE"`) ||
		!strings.Contains(adds[1].Body, `"InvokedViaFunctionUrl":true`) {
		t.Errorf("permissions = %v", adds)
	}

	for i := range adds {
		if strings.Contains(adds[i].Body, "SourceArn") || !strings.Contains(adds[i].Body, `"Principal":"*"`) {
			t.Errorf("permission %s", adds[i].Body)
		}
	}

	if len(endpoint.calls("DELETE "+testFnPath+"/policy/"+lambdaStatementCloudFrontOAC)) != 1 {
		t.Error("the CloudFront OAC grant was not removed")
	}
}

// originSecretFromXML is the origin secret header value in a distribution
// config document.
func originSecretFromXML(t *testing.T, doc string) string {
	t.Helper()

	const open = "<HeaderName>" + cfOriginSecretHeader + "</HeaderName><HeaderValue>"

	_, rest, found := strings.Cut(doc, open)
	if !found {
		t.Fatalf("no origin secret header in:\n%s", doc)
	}

	value, _, _ := strings.Cut(rest, "<")

	return value
}

// A second deploy reuses the secret and does not wait or rewrite the URL.
func TestDeployComputeKeepsOriginSecret(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	state := routeFullDeploy(endpoint)

	prov := endpoint.provider()

	err := prov.DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(), new(nextcore.NextCorePayload))
	if err != nil {
		t.Fatalf("first deploy: %v", err)
	}

	first := originSecretFromXML(t, state.get(&state.distConfig))
	urlUpdates := len(endpoint.calls("PUT " + testFnURLPath))

	err = endpoint.provider().DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(),
		new(nextcore.NextCorePayload))
	if err != nil {
		t.Fatalf("second deploy: %v", err)
	}

	if got := originSecretFromXML(t, state.get(&state.distConfig)); got != first || len(first) != 64 {
		t.Errorf("secret changed: %q -> %q", first, got)
	}

	if len(endpoint.calls("PUT "+testFnURLPath)) != urlUpdates {
		t.Error("an already NONE Function URL was updated again")
	}
}

// Item 7: a failed Function URL used to be a warning, after which CloudFront
// was reconciled with no Lambda origin, serving the bucket as the site.
func TestDeployComputeFunctionURLFailureIsFatal(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	routeFullDeploy(endpoint)
	endpoint.handle("GET "+testFnURLPath, func(fakeAWSRequest) fakeAWSResponse { return lambdaDenied() })

	err := endpoint.provider().DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(),
		new(nextcore.NextCorePayload))
	if err == nil || !strings.Contains(err.Error(), "lambda function URL") {
		t.Fatalf("err = %v", err)
	}

	if len(endpoint.calls("PUT "+testStatefulDist+"/config")) != 0 {
		t.Error("CloudFront was reconciled without a Lambda origin")
	}
}

func TestEnsureCloudFrontRefusesSSRWithoutLambdaOrigin(t *testing.T) {
	t.Parallel()

	_, err := NewAWSProvider(false).ensureCloudFrontDistributionExists(t.Context(), nil, "b", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "refusing to point it at S3 only") {
		t.Fatalf("err = %v", err)
	}
}

// testEdge is an edge deployment with queueURL, origin secret "s" and
// CloudFront domain d.cloudfront.net.
func testEdge(queueURL string) *edgeDeployment {
	return &edgeDeployment{
		queueURL: queueURL, queueARN: "", distributionID: "E1", cloudFrontDomain: "d.cloudfront.net",
		originSecret: "s", imgOptURL: "", secretPending: false, keepLambdaOAC: false,
	}
}
