package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/internal/packaging"
	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	testFn            = "shop-prod"
	testFnPath        = lambdaFunctionsPrefix + testFn
	testFnURLPath     = "/2021-10-31/functions/" + testFn + "/url"
	testLayerDenied   = "User is not authorized to perform: lambda:GetLayerVersion on resource"
	testUserRoleARN   = "arn:aws:iam::123456789012:role/custom"
	testFastRetryWait = time.Millisecond
)

var errTestPlain = errors.New("plain failure")

func fastRetry(attempts int) lambdaRetryPolicy {
	return lambdaRetryPolicy{attempts: attempts, delay: testFastRetryWait}
}

func lambdaFunctionJSON(status string) fakeAWSResponse {
	return jsonResponse(`{"Configuration":{"FunctionName":"` + testFn + `","FunctionArn":"arn:fn",` +
		`"LastUpdateStatus":"` + status + `","LastUpdateStatusReason":"boom"}}`)
}

func lambdaNotFound() fakeAWSResponse {
	return restJSONError(http.StatusNotFound, "ResourceNotFoundException", "Function not found")
}

func lambdaConflict() fakeAWSResponse {
	return restJSONError(http.StatusConflict, "ResourceConflictException", "update InProgress")
}

func lambdaLayerDenied() fakeAWSResponse {
	return restJSONError(http.StatusForbidden, "AccessDeniedException", testLayerDenied)
}

func lambdaRoleNotReady() fakeAWSResponse {
	return restJSONError(http.StatusBadRequest, "InvalidParameterValueException",
		"The role defined for the function cannot be assumed by Lambda.")
}

func lambdaDenied() fakeAWSResponse {
	return restJSONError(http.StatusForbidden, "AccessDeniedException", "denied")
}

func noContent() fakeAWSResponse {
	return fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""}
}

func lambdaClient(prov *AWSProvider) *lambda.Client {
	return lambda.NewFromConfig(prov.cfg)
}

func newTestServerlessConfig() *cfgtypes.ServerlessConfig {
	return new(cfgtypes.ServerlessConfig)
}

func TestIsMissingGetLayerVersion(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain", errTestPlain, false},
		{"other code", &smithy.GenericAPIError{Code: "Throttling", Message: "lambda:GetLayerVersion"}, false},
		{"access denied elsewhere", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "s3:GetObject"}, false},
		{"layer denied", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: testLayerDenied}, true},
	}

	for _, testCase := range cases {
		if got := isMissingGetLayerVersion(testCase.err); got != testCase.want {
			t.Errorf("%s: got %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestLambdaErrorClassifiers(t *testing.T) {
	t.Parallel()

	conflict := &lambdatypes.ResourceConflictException{Message: new("busy")}
	roleErr := &lambdatypes.InvalidParameterValueException{Message: new("The role defined for the function")}
	otherParam := &lambdatypes.InvalidParameterValueException{Message: new("bad memory size")}

	if !isLambdaResourceConflict(conflict) || isLambdaResourceConflict(errTestPlain) {
		t.Error("isLambdaResourceConflict misclassified")
	}

	if !isIAMRolePropagationError(roleErr) || isIAMRolePropagationError(otherParam) ||
		isIAMRolePropagationError(errTestPlain) {
		t.Error("isIAMRolePropagationError misclassified")
	}
}

func TestSleepWithContext(t *testing.T) {
	t.Parallel()

	err := sleepWithContext(t.Context(), time.Millisecond)
	if err != nil {
		t.Fatalf("sleep: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = sleepWithContext(ctx, time.Hour)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestSecretsExtensionLayerARN(t *testing.T) {
	t.Parallel()

	prov := NewAWSProvider(false)

	want := "arn:aws:lambda:eu-west-1:177933130628:layer:AWS-Parameters-and-Secrets-Lambda-Extension:11"
	if got := prov.secretsExtensionLayerARN("eu-west-1"); got != want {
		t.Errorf("default ARN = %q", got)
	}

	prov.secretsLayerVersion = "17"
	if got := prov.secretsExtensionLayerARN("eu-west-1"); !strings.HasSuffix(got, ":17") {
		t.Errorf("cached ARN = %q", got)
	}
}

func TestMustAtoi64(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   string
		want *int64
	}{
		{"0", new(int64(0))},
		{"11", new(int64(11))},
		{"", new(int64(0))},
		{"1a", nil},
		{"-1", nil},
	}

	for _, testCase := range cases {
		got := mustAtoi64(testCase.in)
		if (got == nil) != (testCase.want == nil) || (got != nil && *got != *testCase.want) {
			t.Errorf("mustAtoi64(%q) = %v, want %v", testCase.in, got, testCase.want)
		}
	}
}

func TestLambdaImageOptConfigJSON(t *testing.T) {
	t.Parallel()

	meta := new(nextcore.NextCorePayload)

	raw, err := lambdaImageOptConfigJSON(meta)
	if err != nil {
		t.Fatalf("lambdaImageOptConfigJSON: %v", err)
	}

	if !strings.Contains(raw, `"allowed_domains":[]`) || !strings.Contains(raw, `"formats":["image/webp"]`) {
		t.Errorf("default config = %s", raw)
	}

	meta.DetectedFeatures = new(nextcore.DetectedFeatures)
	meta.DetectedFeatures.HasExternalImages = []string{"cdn.example"}

	raw, err = lambdaImageOptConfigJSON(meta)
	if err != nil {
		t.Fatalf("lambdaImageOptConfigJSON: %v", err)
	}

	var decoded ImageOptConfig

	err = json.Unmarshal([]byte(raw), &decoded)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	if len(decoded.AllowedDomains) != 1 || decoded.AllowedDomains[0] != "cdn.example" || len(decoded.DeviceSizes) != 8 {
		t.Errorf("decoded = %+v", decoded)
	}
}

func TestSmallLambdaHelpers(t *testing.T) {
	t.Parallel()

	appCfg := newTestAppConfig()
	appCfg.App.Name = "Shop"
	appCfg.App.Environment = "PROD"

	if got := NewAWSProvider(false).getLambdaFunctionName(appCfg); got != "shop-prod" {
		t.Errorf("function name = %q", got)
	}

	meta := new(nextcore.NextCorePayload)
	appCfg.App.Domain.Name = "cfg.example"

	if got := deploymentDomain(appCfg, meta); got != "cfg.example" {
		t.Errorf("config domain = %q", got)
	}

	meta.Domain = "meta.example"
	if got := deploymentDomain(appCfg, meta); got != "meta.example" {
		t.Errorf("meta domain = %q", got)
	}

	if got := rollbackVersionDescription("", time.Unix(0, 0).UTC()); got != "nextdeploy rollback at 1970-01-01T00:00:00Z" {
		t.Errorf("description = %q", got)
	}

	if got := rollbackVersionDescription("abcdef1234567890", time.Unix(0, 0).UTC()); !strings.HasPrefix(got,
		"nextdeploy rollback to abcdef1") {
		t.Errorf("description = %q", got)
	}

	sids := staleFunctionURLStatementIDs()
	if len(sids) != staleFunctionURLFixedStatements+lambdaStalePublicURLStatements ||
		sids[0] != "AllowPublicFunctionUrl" || sids[len(sids)-1] != "AllowPublicFunctionUrl-19" {
		t.Errorf("sids = %v", sids)
	}
}

func TestUsesManagedExecutionRole(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		role   string
		nilCfg bool
		want   bool
	}{
		{"nil config", "", true, true},
		{"empty role", "", false, true},
		{"placeholder", "arn:aws:iam::ACCOUNT_ID:role/role-name", false, true},
		{"real role", testUserRoleARN, false, false},
	}

	for _, testCase := range cases {
		var sCfg *cfgtypes.ServerlessConfig
		if !testCase.nilCfg {
			sCfg = newTestServerlessConfig()
			sCfg.IAMRole = testCase.role
		}

		if got := usesManagedExecutionRole(sCfg); got != testCase.want {
			t.Errorf("%s: got %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

func TestDropSecretsLayer(t *testing.T) {
	t.Parallel()

	input := &lambda.CreateFunctionInput{
		Layers:      []string{"layer"},
		Environment: &lambdatypes.Environment{Variables: map[string]string{}},
	}
	dropSecretsLayer(input)

	if input.Layers != nil || input.Environment.Variables["ND_SECRETS_MODE"] != "env" {
		t.Errorf("layer not dropped: %+v", input)
	}

	bare := &lambda.CreateFunctionInput{Layers: []string{"layer"}}
	dropSecretsLayer(bare)

	if bare.Layers != nil {
		t.Error("layer not dropped without environment")
	}
}

func TestMainLambdaCreateInput(t *testing.T) {
	t.Parallel()

	prov := NewAWSProvider(false)
	prov.cfg.Region = "eu-west-1"

	sCfg := newTestServerlessConfig()

	createIn := prov.mainLambdaCreateInput("fn", "shop", "role", sCfg, "bucket", "key")
	if aws.ToString(createIn.Handler) != "bridge.handler" || createIn.Runtime != lambdatypes.RuntimeNodejs26x ||
		aws.ToInt32(createIn.MemorySize) != 1024 || aws.ToInt32(createIn.Timeout) != 30 {
		t.Errorf("defaults wrong: %+v", createIn)
	}

	if createIn.Environment.Variables["ND_SECRET_NAME"] != "nextdeploy/apps/shop/production" ||
		createIn.Environment.Variables["NODE_ENV"] != "production" || len(createIn.Layers) != 1 ||
		aws.ToString(createIn.Code.S3Key) != "key" {
		t.Errorf("input wrong: %+v", createIn)
	}

	sCfg.Handler = "server.handler"
	sCfg.Runtime = "nodejs22.x"
	sCfg.MemorySize = 2048
	sCfg.Timeout = 60

	createIn = prov.mainLambdaCreateInput("fn", "shop", "role", sCfg, "bucket", "key")
	if aws.ToString(createIn.Handler) != "server.handler" || createIn.Runtime != "nodejs22.x" ||
		aws.ToInt32(createIn.MemorySize) != 2048 || aws.ToInt32(createIn.Timeout) != 60 {
		t.Errorf("overrides wrong: %+v", createIn)
	}
}

func TestMainLambdaConfigFor(t *testing.T) {
	t.Parallel()

	prov := NewAWSProvider(false)
	prov.accountID = "123"

	appCfg := newTestAppConfig()

	cfg := prov.mainLambdaConfigFor(appCfg, testFn, "")
	if cfg.handler != "bridge.handler" || cfg.envVars["ND_CACHE_BUCKET"] != "nextdeploy-shop-prod-assets-123" {
		t.Errorf("cfg = %+v", cfg)
	}

	if _, ok := cfg.envVars["ND_REVALIDATION_QUEUE"]; ok {
		t.Error("queue env var must be absent without a queue")
	}

	if _, ok := cfg.envVars["ND_CUSTOM_DOMAIN"]; ok {
		t.Error("custom domain env var must be absent without a domain")
	}

	appCfg.App.Domain.Name = "shop.example.com"

	cfg = prov.mainLambdaConfigFor(appCfg, testFn, "")
	if cfg.envVars["ND_CUSTOM_DOMAIN"] != "shop.example.com" {
		t.Errorf("ND_CUSTOM_DOMAIN = %q, want the configured domain", cfg.envVars["ND_CUSTOM_DOMAIN"])
	}

	appCfg.Serverless.Handler = "custom.handler"
	appCfg.Serverless.AllowSecretsInEnv = true

	cfg = prov.mainLambdaConfigFor(appCfg, testFn, "https://sqs/q")
	if cfg.handler != "custom.handler" || cfg.envVars["ND_REVALIDATION_QUEUE"] != "https://sqs/q" || !cfg.allowSecretsInEnv {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestResolveSecretsExtensionLayerVersion(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		resp fakeAWSResponse
		want string
	}{
		{"latest", jsonResponse(`{"LayerVersions":[{"Version":42}]}`), "42"},
		{"none", jsonResponse(`{"LayerVersions":[]}`), ""},
		{"error", lambdaDenied(), ""},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.handlePrefix("GET /2018-10-31/layers/", func(fakeAWSRequest) fakeAWSResponse { return testCase.resp })

			prov := endpoint.provider()
			if got := prov.resolveSecretsExtensionLayerVersion(t.Context(), lambdaClient(prov), "us-east-1"); got != testCase.want {
				t.Errorf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestProbeSecretsExtensionLayer(t *testing.T) {
	t.Parallel()

	t.Run("skips without serverless config or region", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		prov := endpoint.provider()

		noServerless := newTestAppConfig()
		noServerless.Serverless = nil

		if prov.probeSecretsExtensionLayer(t.Context(), nil) != nil ||
			prov.probeSecretsExtensionLayer(t.Context(), noServerless) != nil {
			t.Error("expected nil")
		}

		prov.cfg.Region = ""
		if prov.probeSecretsExtensionLayer(t.Context(), newTestAppConfig()) != nil {
			t.Error("expected nil without region")
		}

		if len(endpoint.keys()) != 0 {
			t.Errorf("unexpected calls %v", endpoint.keys())
		}
	})

	cases := []struct {
		name      string
		getLayer  fakeAWSResponse
		allowEnv  bool
		wantBlock bool
	}{
		{"layer readable", jsonResponse(`{"Version":11}`), false, false},
		{"denied without opt-in", lambdaLayerDenied(), false, true},
		{"denied with opt-in", lambdaLayerDenied(), true, false},
		{"other error", lambdaConflict(), false, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.handlePrefix("GET /2018-10-31/layers/", func(req fakeAWSRequest) fakeAWSResponse {
				if strings.HasSuffix(req.Path, "/versions") {
					return lambdaDenied() // list unavailable, so the pinned default is probed.
				}

				return testCase.getLayer
			})

			appCfg := newTestAppConfig()
			appCfg.Serverless.AllowSecretsInEnv = testCase.allowEnv

			err := endpoint.provider().probeSecretsExtensionLayer(t.Context(), appCfg)
			if errors.Is(err, errMissingLayerBlocked) != testCase.wantBlock {
				t.Fatalf("err = %v, wantBlock %v", err, testCase.wantBlock)
			}

			if !testCase.wantBlock && err != nil {
				t.Fatalf("unexpected err %v", err)
			}
		})
	}
}

func TestResolveLambdaRoleARN(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetRole", iamRoleResponse("GetRole"))
	endpoint.sequence("AttachRolePolicy", iamEmptyResponse("AttachRolePolicy"))
	endpoint.sequence("PutRolePolicy", iamEmptyResponse("PutRolePolicy"))

	prov := endpoint.provider()
	sCfg := newTestServerlessConfig()
	sCfg.IAMRole = "arn:aws:iam::ACCOUNT_ID:role/custom"

	got, err := prov.resolveLambdaRoleARN(t.Context(), sCfg)
	if err != nil || got != testUserRoleARN {
		t.Fatalf("user role = %q, %v", got, err)
	}

	sCfg.IAMRole = ""

	got, err = prov.resolveLambdaRoleARN(t.Context(), sCfg)
	if err != nil || got != testIAMRoleARN {
		t.Fatalf("managed role = %q, %v", got, err)
	}

	failing := newFakeAWSEndpoint(t)
	failing.sequence("GetRole", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	_, err = failing.provider().resolveLambdaRoleARN(t.Context(), sCfg)
	if err == nil || !strings.Contains(err.Error(), "failed to ensure IAM execution role exists") {
		t.Fatalf("err = %v", err)
	}
}

func createInputForTest(prov *AWSProvider) *lambda.CreateFunctionInput {
	return prov.mainLambdaCreateInput(testFn, "shop", testUserRoleARN, newTestServerlessConfig(), "bucket", "key")
}

func TestCreateMainLambda(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		responses []fakeAWSResponse
		allowEnv  bool
		attempts  int
		wantErr   string
		wantBlock bool
		wantCalls int
	}{
		{"created", []fakeAWSResponse{jsonResponse(`{}`)}, false, 3, "", false, 1},
		{"role propagates", []fakeAWSResponse{lambdaRoleNotReady(), jsonResponse(`{}`)}, false, 3, "", false, 2},
		{"role never propagates", []fakeAWSResponse{lambdaRoleNotReady()}, false, 3, "failed to create Lambda function:", false, 3},
		{"layer blocked", []fakeAWSResponse{lambdaLayerDenied()}, false, 3, "underlying", true, 1},
		{"layer fallback", []fakeAWSResponse{lambdaLayerDenied(), jsonResponse(`{}`)}, true, 1, "", false, 2},
		{"other error", []fakeAWSResponse{lambdaDenied()}, false, 3, "failed to create Lambda function:", false, 1},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("POST "+strings.TrimSuffix(lambdaFunctionsPrefix, "/"), testCase.responses...)

			prov := endpoint.provider()
			sCfg := newTestServerlessConfig()
			sCfg.AllowSecretsInEnv = testCase.allowEnv

			err := prov.createMainLambda(t.Context(), lambdaClient(prov), createInputForTest(prov), sCfg,
				fastRetry(testCase.attempts))

			calls := endpoint.calls("POST " + strings.TrimSuffix(lambdaFunctionsPrefix, "/"))
			if len(calls) != testCase.wantCalls {
				t.Errorf("CreateFunction calls = %d, want %d", len(calls), testCase.wantCalls)
			}

			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("createMainLambda: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
			}

			if errors.Is(err, errMissingLayerBlocked) != testCase.wantBlock {
				t.Errorf("blocked = %v, want %v", !testCase.wantBlock, testCase.wantBlock)
			}

			if testCase.allowEnv {
				last := calls[len(calls)-1].Body
				// A nil Layers slice is omitted from the request (unchanged behavior).
				if strings.Contains(last, `"Layers"`) || !strings.Contains(last, `"ND_SECRETS_MODE":"env"`) {
					t.Errorf("fallback request still has the layer: %s", last)
				}
			}
		})
	}
}

func TestCreateMainLambdaStopsWhenContextCanceled(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("POST "+strings.TrimSuffix(lambdaFunctionsPrefix, "/"), lambdaRoleNotReady())

	prov := endpoint.provider()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	endpoint.handle("POST "+strings.TrimSuffix(lambdaFunctionsPrefix, "/"), func(fakeAWSRequest) fakeAWSResponse {
		cancel()

		return lambdaRoleNotReady()
	})

	err := prov.createMainLambda(ctx, lambdaClient(prov), createInputForTest(prov), newTestServerlessConfig(),
		lambdaRetryPolicy{attempts: 3, delay: time.Hour})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestEnsureLambdaFunctionExists(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		get         fakeAWSResponse
		create      fakeAWSResponse
		wantCreated bool
		wantErr     string
	}{
		{"exists", lambdaFunctionJSON("Successful"), unusedAWSResponse(), false, ""},
		{"check fails", lambdaDenied(), unusedAWSResponse(), false, "failed to check Lambda function status"},
		{"created", lambdaNotFound(), jsonResponse(`{}`), true, ""},
		{"create fails", lambdaNotFound(), lambdaDenied(), false, "failed to create Lambda function"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GET "+testFnPath, testCase.get)
			endpoint.sequence("POST "+strings.TrimSuffix(lambdaFunctionsPrefix, "/"), testCase.create)

			prov := endpoint.provider()
			sCfg := newTestServerlessConfig()
			sCfg.IAMRole = testUserRoleARN

			created, err := prov.ensureLambdaFunctionExists(t.Context(), lambdaClient(prov), testFn, "shop", sCfg, "b", "k")
			if created != testCase.wantCreated {
				t.Errorf("created = %v, want %v", created, testCase.wantCreated)
			}

			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected err %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}
		})
	}
}

func TestEnsureLambdaFunctionExistsRoleFailure(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+testFnPath, lambdaNotFound())
	endpoint.sequence("GetRole", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	prov := endpoint.provider()

	_, err := prov.ensureLambdaFunctionExists(t.Context(), lambdaClient(prov), testFn, "shop", newTestServerlessConfig(), "b", "k")
	if err == nil || !strings.Contains(err.Error(), "IAM execution role") {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitForLambdaStable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		responses []fakeAWSResponse
		wantIs    error
		wantErr   bool
	}{
		{"successful", []fakeAWSResponse{lambdaFunctionJSON("Successful")}, nil, false},
		{"in progress then ok", []fakeAWSResponse{lambdaFunctionJSON("InProgress"), lambdaFunctionJSON("Successful")}, nil, false},
		{"failed", []fakeAWSResponse{lambdaFunctionJSON("Failed")}, errLambdaUpdateFailed, true},
		{"never settles", []fakeAWSResponse{lambdaFunctionJSON("InProgress")}, errLambdaStabilityTimeout, true},
		{"get fails", []fakeAWSResponse{lambdaDenied()}, nil, true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GET "+testFnPath, testCase.responses...)

			prov := endpoint.provider()

			err := prov.waitForLambdaStableWithPolicy(t.Context(), lambdaClient(prov), testFn, fastRetry(3))
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}

			if testCase.wantIs != nil && !errors.Is(err, testCase.wantIs) {
				t.Errorf("err = %v, want %v", err, testCase.wantIs)
			}
		})
	}
}

func TestFindOrCreateFunctionURL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		get       fakeAWSResponse
		update    fakeAWSResponse
		create    fakeAWSResponse
		wantURL   string
		wantErr   string
		wantCalls string
	}{
		{
			"found with IAM auth", jsonResponse(`{"FunctionUrl":"https://u","AuthType":"AWS_IAM"}`),
			unusedAWSResponse(), unusedAWSResponse(), "https://u", "", "GET",
		},
		{
			"found public auth is hardened", jsonResponse(`{"FunctionUrl":"https://u","AuthType":"NONE"}`),
			jsonResponse(`{}`), unusedAWSResponse(), "https://u", "", "GET,PUT",
		},
		{
			"hardening fails", jsonResponse(`{"FunctionUrl":"https://u","AuthType":"NONE"}`),
			lambdaDenied(), unusedAWSResponse(), "", "AuthType to AWS_IAM", "GET,PUT",
		},
		{
			"created", lambdaNotFound(), unusedAWSResponse(), jsonResponse(`{"FunctionUrl":"https://new"}`),
			"https://new", "", "GET,POST",
		},
		{"create fails", lambdaNotFound(), unusedAWSResponse(), lambdaDenied(), "", "failed to create Function URL", "GET,POST"},
		{"check fails", lambdaDenied(), unusedAWSResponse(), unusedAWSResponse(), "", "failed to check for Function URL", "GET"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GET "+testFnURLPath, testCase.get)
			endpoint.sequence("PUT "+testFnURLPath, testCase.update)
			endpoint.sequence("POST "+testFnURLPath, testCase.create)

			prov := endpoint.provider()

			got, err := prov.findOrCreateFunctionURL(t.Context(), lambdaClient(prov), testFn)
			if got != testCase.wantURL {
				t.Errorf("url = %q, want %q", got, testCase.wantURL)
			}

			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected err %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}

			methods := make([]string, 0, len(endpoint.keys()))
			for _, key := range endpoint.keys() {
				methods = append(methods, strings.Fields(key)[0])
			}

			if strings.Join(methods, ",") != testCase.wantCalls {
				t.Errorf("calls = %v, want %s", endpoint.keys(), testCase.wantCalls)
			}
		})
	}
}

func TestPurgeStaleFunctionURLPermissions(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+testFnPath+"/policy", jsonResponse(
		`{"Policy":"{\"Statement\":[{\"Sid\":\"AllowCloudFrontOACAccessInvoke\"},{\"Sid\":\"AllowPublicFunctionUrl-3\"}]}"}`))
	endpoint.handlePrefix("DELETE "+testFnPath+"/policy/", func(req fakeAWSRequest) fakeAWSResponse {
		if strings.HasSuffix(req.Path, "-3") {
			return lambdaDenied()
		}

		return noContent()
	})

	prov := endpoint.provider()
	prov.purgeStaleFunctionURLPermissions(t.Context(), lambdaClient(prov), testFn)

	var removed []string

	for _, key := range endpoint.keys() {
		if after, ok := strings.CutPrefix(key, "DELETE "+testFnPath+"/policy/"); ok {
			removed = append(removed, after)
		}
	}

	// "AllowPublicFunctionUrl" and "AllowCloudFrontOACAccess" are substrings
	// of the statements present, so they are removed too (as before).
	want := "AllowPublicFunctionUrl,AllowCloudFrontOACAccess,AllowCloudFrontOACAccessInvoke,AllowPublicFunctionUrl-3"
	if strings.Join(removed, ",") != want {
		t.Errorf("removed = %v, want %s", removed, want)
	}

	noPolicy := newFakeAWSEndpoint(t)
	noPolicy.sequence("GET "+testFnPath+"/policy", lambdaNotFound())

	prov = noPolicy.provider()
	prov.purgeStaleFunctionURLPermissions(t.Context(), lambdaClient(prov), testFn)

	if len(noPolicy.keys()) != 1 {
		t.Errorf("expected only GetPolicy, got %v", noPolicy.keys())
	}
}

func TestAddCloudFrontInvokePermission(t *testing.T) {
	t.Parallel()

	alreadyExists := restJSONError(http.StatusConflict, "ResourceConflictException",
		"The statement id (AllowCloudFrontOACAccess) provided already exists.")

	cases := []struct {
		name      string
		action    string
		responses []fakeAWSResponse
		wantCalls int
		wantLog   string
	}{
		{"applied", lambdaActionInvokeFunctionURL, []fakeAWSResponse{jsonResponse(`{}`)}, 1, "applied successfully"},
		{"already exists", lambdaActionInvokeFunction, []fakeAWSResponse{alreadyExists}, 1, "already exists"},
		{"busy then applied", lambdaActionInvokeFunction, []fakeAWSResponse{lambdaConflict(), jsonResponse(`{}`)}, 2, "applied"},
		{"busy forever", lambdaActionInvokeFunction, []fakeAWSResponse{lambdaConflict()}, 3, "Failed to add CloudFront permission"},
		{"denied", lambdaActionInvokeFunction, []fakeAWSResponse{lambdaDenied()}, 1, "Failed to add CloudFront permission"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("POST "+testFnPath+"/policy", testCase.responses...)

			var logs bytes.Buffer

			prov := endpoint.provider()
			prov.log.SetOutput(&logs)
			prov.addCloudFrontInvokePermission(t.Context(), lambdaClient(prov), testFn, "123", "Sid", testCase.action,
				fastRetry(3))

			calls := endpoint.calls("POST " + testFnPath + "/policy")
			if len(calls) != testCase.wantCalls {
				t.Errorf("calls = %d, want %d", len(calls), testCase.wantCalls)
			}

			if !strings.Contains(logs.String(), testCase.wantLog) {
				t.Errorf("logs missing %q:\n%s", testCase.wantLog, logs.String())
			}

			hasAuthType := strings.Contains(calls[0].Body, `"FunctionUrlAuthType":"AWS_IAM"`)
			if hasAuthType != (testCase.action == lambdaActionInvokeFunctionURL) {
				t.Errorf("FunctionUrlAuthType presence wrong: %s", calls[0].Body)
			}

			if !strings.Contains(calls[0].Body, `"SourceArn":"arn:aws:cloudfront::123:distribution/*"`) {
				t.Errorf("SourceArn missing: %s", calls[0].Body)
			}
		})
	}
}

func TestEnsureLambdaFunctionURLExists(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+testFnURLPath, jsonResponse(`{"FunctionUrl":"https://u","AuthType":"AWS_IAM"}`))
	endpoint.sequence("GET "+testFnPath+"/policy", lambdaNotFound())
	endpoint.sequence("GetCallerIdentity", xmlResponse(stsIdentityXML()))
	endpoint.sequence("POST "+testFnPath+"/policy", jsonResponse(`{}`))

	prov := endpoint.provider()

	got, err := prov.ensureLambdaFunctionURLExists(t.Context(), lambdaClient(prov), testFn)
	if err != nil || got != "https://u" {
		t.Fatalf("got %q, %v", got, err)
	}

	perms := endpoint.calls("POST " + testFnPath + "/policy")
	if len(perms) != 2 || !strings.Contains(perms[0].Body, "lambda:InvokeFunctionUrl") ||
		!strings.Contains(perms[1].Body, `"Action":"lambda:InvokeFunction"`) {
		t.Errorf("permissions = %v", perms)
	}

	stsFail := newFakeAWSEndpoint(t)
	stsFail.sequence("GET "+testFnURLPath, jsonResponse(`{"FunctionUrl":"https://u","AuthType":"AWS_IAM"}`))
	stsFail.sequence("GET "+testFnPath+"/policy", lambdaNotFound())
	stsFail.sequence("GetCallerIdentity", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	prov = stsFail.provider()

	_, err = prov.ensureLambdaFunctionURLExists(t.Context(), lambdaClient(prov), testFn)
	if err == nil || !strings.Contains(err.Error(), "caller identity") {
		t.Fatalf("err = %v", err)
	}

	urlFail := newFakeAWSEndpoint(t)
	urlFail.sequence("GET "+testFnURLPath, lambdaDenied())

	prov = urlFail.provider()

	_, err = prov.ensureLambdaFunctionURLExists(t.Context(), lambdaClient(prov), testFn)
	if err == nil {
		t.Fatal("expected error when the URL lookup fails")
	}
}

func TestEnsureAuxiliaryLambdaExistsUpdatesExisting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		code    fakeAWSResponse
		wait    fakeAWSResponse
		config  fakeAWSResponse
		wantErr string
		wantLog string
	}{
		{"updated", jsonResponse(`{}`), lambdaFunctionJSON("Successful"), jsonResponse(`{}`), "", ""},
		{"code update fails", lambdaDenied(), unusedAWSResponse(), unusedAWSResponse(), "failed to update Auxiliary Lambda code", ""},
		{"config update fails", jsonResponse(`{}`), lambdaFunctionJSON("Successful"), lambdaDenied(), "", "Failed to update config"},
		// Regression: the wait error used to be assigned and silently dropped.
		{"wait fails", jsonResponse(`{}`), lambdaFunctionJSON("Failed"), jsonResponse(`{}`), "", "did not stabilize"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GET "+testFnPath, lambdaFunctionJSON("Successful"), testCase.wait)
			endpoint.sequence("PUT "+testFnPath+"/code", testCase.code)
			endpoint.sequence("PUT "+testFnPath+"/configuration", testCase.config)

			var logs bytes.Buffer

			prov := endpoint.provider()
			prov.log.SetOutput(&logs)

			err := prov.ensureAuxiliaryLambdaExists(t.Context(), lambdaClient(prov), testFn, []byte("zip"),
				map[string]string{"K": "V"})
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected err %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}

			if testCase.wantLog != "" && !strings.Contains(logs.String(), testCase.wantLog) {
				t.Errorf("logs missing %q:\n%s", testCase.wantLog, logs.String())
			}
		})
	}
}

func TestEnsureAuxiliaryLambdaExistsCreates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		get     fakeAWSResponse
		getRole fakeAWSResponse
		create  fakeAWSResponse
		wantErr string
	}{
		{"created", lambdaNotFound(), iamRoleResponse("GetRole"), jsonResponse(`{}`), ""},
		{"check fails", lambdaDenied(), unusedAWSResponse(), unusedAWSResponse(), "failed to check Auxiliary Lambda status"},
		{
			"role fails", lambdaNotFound(), queryAWSError(http.StatusForbidden, "AccessDenied", "denied"),
			unusedAWSResponse(), "IAM execution role for lambda",
		},
		{"create fails", lambdaNotFound(), iamRoleResponse("GetRole"), lambdaDenied(), "failed to create Auxiliary Lambda shop-prod: "},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GET "+testFnPath, testCase.get)
			endpoint.sequence("GetRole", testCase.getRole)
			endpoint.sequence("AttachRolePolicy", iamEmptyResponse("AttachRolePolicy"))
			endpoint.sequence("PutRolePolicy", iamEmptyResponse("PutRolePolicy"))
			endpoint.sequence("POST "+strings.TrimSuffix(lambdaFunctionsPrefix, "/"), testCase.create)

			prov := endpoint.provider()

			err := prov.ensureAuxiliaryLambdaExists(t.Context(), lambdaClient(prov), testFn, []byte("zip"), nil)
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected err %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}

			if testCase.wantErr == "" {
				create := endpoint.calls("POST " + strings.TrimSuffix(lambdaFunctionsPrefix, "/"))[0]
				if !strings.Contains(create.Body, `"Runtime":"provided.al2023"`) || !strings.Contains(create.Body, `"MemorySize":512`) {
					t.Errorf("create body = %s", create.Body)
				}
			}
		})
	}
}

func TestCreateAuxiliaryLambdaRetriesRolePropagation(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("POST "+strings.TrimSuffix(lambdaFunctionsPrefix, "/"), lambdaRoleNotReady(), jsonResponse(`{}`))

	prov := endpoint.provider()
	input := &lambda.CreateFunctionInput{
		FunctionName: aws.String("aux"),
		Role:         aws.String(testUserRoleARN),
		Code:         &lambdatypes.FunctionCode{ZipFile: []byte("zip")},
	}

	err := prov.createAuxiliaryLambda(t.Context(), lambdaClient(prov), input, fastRetry(3))
	if err != nil {
		t.Fatalf("createAuxiliaryLambda: %v", err)
	}

	never := newFakeAWSEndpoint(t)
	never.sequence("POST "+strings.TrimSuffix(lambdaFunctionsPrefix, "/"), lambdaRoleNotReady())

	prov = never.provider()

	err = prov.createAuxiliaryLambda(t.Context(), lambdaClient(prov), input, fastRetry(2))
	if !errors.Is(err, errAuxLambdaCreateFailed) || !strings.Contains(err.Error(), "failed to create Auxiliary Lambda aux: ") {
		t.Fatalf("err = %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = prov.createAuxiliaryLambda(ctx, lambdaClient(prov), input, fastRetry(2))
	if err == nil {
		t.Fatal("expected error with canceled context")
	}
}

func TestEnsureLogGroupExists(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		create    fakeAWSResponse
		retention fakeAWSResponse
		wantErr   string
	}{
		{"created", jsonOK(), jsonOK(), ""},
		{"already exists", jsonAWSError("ResourceAlreadyExistsException", "exists"), jsonOK(), ""},
		{"create fails", jsonAWSError("AccessDeniedException", "denied"), unusedAWSResponse(), "failed to create log group"},
		{"retention fails", jsonOK(), jsonAWSError("AccessDeniedException", "denied"), "failed to set log retention policy"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("CreateLogGroup", testCase.create)
			endpoint.sequence("PutRetentionPolicy", testCase.retention)

			err := endpoint.provider().ensureLogGroupExists(t.Context(), testFn)
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected err %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}

			if testCase.wantErr == "" {
				body := endpoint.calls("PutRetentionPolicy")[0].Body
				if !strings.Contains(body, `"retentionInDays":30`) || !strings.Contains(body, "/aws/lambda/shop-prod") {
					t.Errorf("retention body = %s", body)
				}
			}
		})
	}
}

func cborOK() fakeAWSResponse {
	return fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Smithy-Protocol": "rpc-v2-cbor", "Content-Type": "application/cbor"},
		Body:    "",
	}
}

func TestEnsureLambdaErrorAlarm(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("PutMetricAlarm", cborOK())

	err := endpoint.provider().ensureLambdaErrorAlarm(t.Context(), testFn)
	if err != nil {
		t.Fatalf("ensureLambdaErrorAlarm: %v", err)
	}

	if !strings.Contains(endpoint.calls("PutMetricAlarm")[0].Body, "shop-prod-error-rate") {
		t.Error("alarm name missing from request")
	}

	failing := newFakeAWSEndpoint(t)
	failing.sequence("PutMetricAlarm", fakeAWSResponse{
		Status:  http.StatusBadRequest,
		Headers: map[string]string{"Smithy-Protocol": "rpc-v2-cbor"},
		Body:    "",
	})

	err = failing.provider().ensureLambdaErrorAlarm(t.Context(), testFn)
	if err == nil || !strings.Contains(err.Error(), "failed to create cloudwatch alarm") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureLambdaObservabilityIsBestEffort(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)
	prov.ensureLambdaObservability(t.Context(), testFn)

	if !strings.Contains(logs.String(), "Failed to ensure Log Group") ||
		!strings.Contains(logs.String(), "Failed to ensure CloudWatch Alarm") {
		t.Errorf("logs = %s", logs.String())
	}
}

func testMainConfig(allowEnv bool) *mainLambdaConfig {
	return &mainLambdaConfig{
		functionName:      testFn,
		appName:           "shop",
		handler:           "bridge.handler",
		runtime:           lambdatypes.RuntimeNodejs26x,
		layerARN:          "arn:layer:11",
		envVars:           map[string]string{"NODE_ENV": "production"},
		allowSecretsInEnv: allowEnv,
	}
}

func TestConfigureMainLambda(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		responses []fakeAWSResponse
		allowEnv  bool
		wantErr   string
		wantBlock bool
		wantCalls int
	}{
		{"updated", []fakeAWSResponse{jsonResponse(`{}`)}, false, "", false, 1},
		{"busy then updated", []fakeAWSResponse{lambdaConflict(), jsonResponse(`{}`)}, false, "", false, 2},
		{"busy forever", []fakeAWSResponse{lambdaConflict()}, false, "failed to update Lambda configuration", false, 3},
		{"other error", []fakeAWSResponse{lambdaDenied()}, false, "failed to update Lambda configuration", false, 1},
		{"layer blocked", []fakeAWSResponse{lambdaLayerDenied()}, false, "missing lambda:GetLayerVersion", true, 1},
		{"layer fallback", []fakeAWSResponse{lambdaLayerDenied(), jsonResponse(`{}`)}, true, "", false, 2},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("PUT "+testFnPath+"/configuration", testCase.responses...)
			endpoint.sequence("GetSecretValue", secretValueResponse(t, "v1", map[string]string{"DB_URL": "postgres://x"}))

			prov := endpoint.provider()
			cfg := testMainConfig(testCase.allowEnv)

			err := prov.configureMainLambda(t.Context(), lambdaClient(prov), cfg, fastRetry(3))
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected err %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}

			if errors.Is(err, errMissingLayerBlocked) != testCase.wantBlock {
				t.Errorf("blocked mismatch: %v", err)
			}

			calls := endpoint.calls("PUT " + testFnPath + "/configuration")
			if len(calls) != testCase.wantCalls {
				t.Errorf("calls = %d, want %d", len(calls), testCase.wantCalls)
			}

			if !strings.Contains(calls[0].Body, `"Layers":["arn:layer:11"]`) {
				t.Errorf("first call must carry the layer: %s", calls[0].Body)
			}

			// Every update carries the runtime, so existing functions move to it.
			for i, call := range calls {
				if !strings.Contains(call.Body, `"Runtime":"nodejs26.x"`) {
					t.Errorf("call %d must carry the runtime: %s", i, call.Body)
				}
			}

			if testCase.allowEnv {
				last := calls[len(calls)-1].Body
				if strings.Contains(last, `"Layers"`) || !strings.Contains(last, `"DB_URL":"postgres://x"`) ||
					!strings.Contains(last, `"ND_SECRETS_MODE":"env"`) {
					t.Errorf("fallback call = %s", last)
				}
			}
		})
	}
}

func TestMergeCloudSecretsIntoEnvKeepsEnvOnError(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetSecretValue", jsonAWSError("AccessDeniedException", "denied"))

	env := map[string]string{"A": "1"}
	endpoint.provider().mergeCloudSecretsIntoEnv(t.Context(), "shop", env)

	if len(env) != 1 || env["A"] != "1" {
		t.Errorf("env = %v", env)
	}
}

func TestPublishVersions(t *testing.T) {
	t.Parallel()

	for _, resp := range []fakeAWSResponse{jsonResponse(`{"Version":"7"}`), lambdaDenied()} {
		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GET "+testFnPath, lambdaFunctionJSON("Successful"))
		endpoint.sequence("POST "+testFnPath+"/versions", resp)

		var logs bytes.Buffer

		prov := endpoint.provider()
		prov.log.SetOutput(&logs)
		prov.publishDeployVersion(t.Context(), lambdaClient(prov), testFn)
		prov.publishRollbackVersion(t.Context(), lambdaClient(prov), testFn, "abc")

		calls := endpoint.calls("POST " + testFnPath + "/versions")
		if len(calls) != 2 || !strings.Contains(calls[1].Body, "nextdeploy rollback to abc") {
			t.Errorf("publish calls = %v", calls)
		}

		wantLog := "Published Lambda version 7"
		if resp.Status != http.StatusOK {
			wantLog = "Failed to publish Lambda version for rollback"
		}

		if !strings.Contains(logs.String(), wantLog) {
			t.Errorf("logs missing %q:\n%s", wantLog, logs.String())
		}
	}
}

func TestUpdateMainLambdaCode(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("PUT "+testFnPath+"/code", jsonResponse(`{}`))
	endpoint.sequence("GET "+testFnPath, lambdaFunctionJSON("Successful"))

	prov := endpoint.provider()

	err := prov.updateMainLambdaCode(t.Context(), lambdaClient(prov), testFn, "bucket", "key.zip")
	if err != nil {
		t.Fatalf("updateMainLambdaCode: %v", err)
	}

	body := endpoint.calls("PUT " + testFnPath + "/code")[0].Body
	if !strings.Contains(body, `"S3Bucket":"bucket"`) || !strings.Contains(body, `"S3Key":"key.zip"`) {
		t.Errorf("body = %s", body)
	}

	failing := newFakeAWSEndpoint(t)
	failing.sequence("PUT "+testFnPath+"/code", lambdaDenied())

	prov = failing.provider()

	err = prov.updateMainLambdaCode(t.Context(), lambdaClient(prov), testFn, "bucket", "key.zip")
	if err == nil || !strings.Contains(err.Error(), "failed to update Lambda code") {
		t.Fatalf("err = %v", err)
	}
}

func TestAuxiliaryDeploysSkipWhenDisabledOrUnbuilt(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	prov := endpoint.provider()
	client := lambdaClient(prov)
	meta := new(nextcore.NextCorePayload)

	appCfg := newTestAppConfig()
	if url, arn := prov.ensureRevalidationQueueFor(t.Context(), appCfg); url != "" || arn != "" {
		t.Errorf("queue without ISR = %q %q", url, arn)
	}

	if got := prov.deployImageOptimizer(t.Context(), client, appCfg, testFn, meta); got != "" {
		t.Errorf("imgopt disabled = %q", got)
	}

	prov.deployRevalidator(t.Context(), client, appCfg, testFn, "https://q", "arn:q")

	// Enabled, but the embedded binaries are not built in this checkout, so
	// both deploys stop after a warning and touch no AWS API.
	appCfg.Serverless.ImageOptimization = true
	appCfg.Serverless.IsrRevalidation = true

	if got := prov.deployImageOptimizer(t.Context(), client, appCfg, testFn, meta); got != "" {
		t.Errorf("imgopt unbuilt = %q", got)
	}

	prov.deployRevalidator(t.Context(), client, appCfg, testFn, "", "")
	prov.deployRevalidator(t.Context(), client, appCfg, testFn, "https://q", "arn:q")

	// The queue lookup fails against the fake endpoint and is only a warning.
	if url, _ := prov.ensureRevalidationQueueFor(t.Context(), appCfg); url != "" {
		t.Errorf("queue on failure = %q", url)
	}

	for _, key := range endpoint.keys() {
		if strings.Contains(key, "functions") {
			t.Errorf("unexpected Lambda call %s", key)
		}
	}
}

func TestRefreshManagedRoleIfNeeded(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetRole", queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	sCfg := newTestServerlessConfig()
	sCfg.IAMRole = testUserRoleARN
	prov.refreshManagedRoleIfNeeded(t.Context(), sCfg)

	if len(endpoint.keys()) != 0 {
		t.Fatalf("custom role must not touch IAM: %v", endpoint.keys())
	}

	prov.refreshManagedRoleIfNeeded(t.Context(), nil)

	if !strings.Contains(logs.String(), "permissions may be stale") {
		t.Errorf("logs = %s", logs.String())
	}
}

// writeTestLambdaZip writes a fake packaged zip and returns a PackageResult.
func writeTestLambdaZip(t *testing.T) *packaging.PackageResult {
	t.Helper()

	zipPath := filepath.Join(t.TempDir(), "lambda.zip")

	err := os.WriteFile(zipPath, []byte("PK fake zip"), 0o600)
	if err != nil {
		t.Fatalf("write zip: %v", err)
	}

	pkg := new(packaging.PackageResult)
	pkg.LambdaZipPath = zipPath
	pkg.LambdaZipSize = int64(len("PK fake zip"))

	return pkg
}

// routeDeployComputeHappyPath fakes every call of a redeploy whose CloudFront
// step fails (the OAC lookup has no route), which is only a warning.
func routeDeployComputeHappyPath(endpoint *fakeAWSEndpoint) {
	endpoint.sequence("HEAD /"+testProviderBucket, fakeAWSResponse{Status: http.StatusOK, Headers: nil, Body: ""})
	endpoint.handlePrefix("PUT /"+testProviderBucket+"/deployments/", func(fakeAWSRequest) fakeAWSResponse {
		return fakeAWSResponse{Status: http.StatusOK, Headers: map[string]string{"ETag": `"e"`}, Body: ""}
	})
	endpoint.sequence("CreateLogGroup", jsonOK())
	endpoint.sequence("PutRetentionPolicy", jsonOK())
	endpoint.sequence("PutMetricAlarm", cborOK())
	endpoint.sequence("GET "+testFnPath, lambdaFunctionJSON("Successful"))
	endpoint.sequence("GET "+testFnURLPath, jsonResponse(`{"FunctionUrl":"https://u","AuthType":"AWS_IAM"}`))
	endpoint.sequence("GET "+testFnPath+"/policy", lambdaNotFound())
	endpoint.sequence("GetCallerIdentity", xmlResponse(stsIdentityXML()))
	endpoint.sequence("POST "+testFnPath+"/policy", jsonResponse(`{}`))
	endpoint.sequence("PUT "+testFnPath+"/code", jsonResponse(`{}`))
	endpoint.sequence("PUT "+testFnPath+"/configuration", jsonResponse(`{}`))
	endpoint.sequence("POST "+testFnPath+"/versions", jsonResponse(`{"Version":"3"}`))
}

func TestDeployComputeRedeploy(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	routeDeployComputeHappyPath(endpoint)

	appCfg := newTestAppConfig()
	appCfg.Serverless.IAMRole = testUserRoleARN
	appCfg.Serverless.Region = "us-east-1"

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	err := prov.DeployCompute(t.Context(), writeTestLambdaZip(t), appCfg, new(nextcore.NextCorePayload))
	if err != nil {
		t.Fatalf("DeployCompute: %v\n%s", err, logs.String())
	}

	code := endpoint.calls("PUT " + testFnPath + "/code")
	if len(code) != 1 || !strings.Contains(code[0].Body, "deployments/shop-prod/") {
		t.Errorf("UpdateFunctionCode calls = %v", code)
	}

	config := endpoint.calls("PUT " + testFnPath + "/configuration")
	if len(config) != 1 || !strings.Contains(config[0].Body, `"ND_SECRET_NAME":"nextdeploy/apps/shop/production"`) {
		t.Errorf("UpdateFunctionConfiguration calls = %v", config)
	}

	if len(endpoint.calls("POST "+testFnPath+"/versions")) != 1 {
		t.Error("expected a published version")
	}

	if !strings.Contains(logs.String(), "Failed to ensure CloudFront Distribution") {
		t.Errorf("expected CloudFront warning:\n%s", logs.String())
	}
}

func TestDeployComputeFailures(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		mutate  func(endpoint *fakeAWSEndpoint)
		wantErr string
	}{
		{
			"bucket cannot be created",
			func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("HEAD /"+testProviderBucket, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
				endpoint.sequence("PUT /"+testProviderBucket, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
			},
			"failed to ensure deploy bucket exists",
		},
		{
			"zip upload fails",
			func(endpoint *fakeAWSEndpoint) {
				endpoint.handlePrefix("PUT /"+testProviderBucket+"/deployments/", func(fakeAWSRequest) fakeAWSResponse {
					return queryAWSError(http.StatusForbidden, "AccessDenied", "denied")
				})
			},
			"failed to stage lambda zip in S3",
		},
		{
			"function check fails",
			func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("GET "+testFnPath, lambdaDenied())
			},
			"failed to check Lambda function status",
		},
		{
			"code update fails",
			func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("PUT "+testFnPath+"/code", lambdaDenied())
			},
			"failed to update Lambda code",
		},
		{
			"configuration fails",
			func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("PUT "+testFnPath+"/configuration", lambdaDenied())
			},
			"failed to update Lambda configuration",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			routeDeployComputeHappyPath(endpoint)
			testCase.mutate(endpoint)

			appCfg := newTestAppConfig()
			appCfg.Serverless.IAMRole = testUserRoleARN
			appCfg.Serverless.Region = "us-east-1"

			err := endpoint.provider().DeployCompute(t.Context(), writeTestLambdaZip(t), appCfg, new(nextcore.NextCorePayload))
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("err = %v, want %q", err, testCase.wantErr)
			}
		})
	}
}

func TestDeployComputeExportModeOnlyTouchesCloudFront(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)

	meta := new(nextcore.NextCorePayload)
	meta.OutputMode = nextcore.OutputModeExport

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	err := prov.DeployCompute(t.Context(), writeTestLambdaZip(t), newTestAppConfig(), meta)
	if err != nil {
		t.Fatalf("DeployCompute: %v", err)
	}

	if !strings.Contains(logs.String(), "Export Mode detected") ||
		!strings.Contains(logs.String(), "Failed to ensure CloudFront Distribution for static site") {
		t.Errorf("logs = %s", logs.String())
	}

	for _, key := range endpoint.keys() {
		if strings.Contains(key, "functions") {
			t.Errorf("export mode must not call Lambda: %s", key)
		}
	}
}

func TestRollback(t *testing.T) {
	t.Parallel()

	manifest := `{"schema_version":2,"entries":[{"s3_key":"deployments/shop-prod/a.zip","git_commit":"aaaaaaa1111"},` +
		`{"s3_key":"deployments/shop-prod/b.zip","git_commit":"bbbbbbb2222"}]}`

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET /"+testProviderBucket+"/deployments/shop-prod/history.json", fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "application/json"},
		Body:    manifest,
	})
	endpoint.sequence("PUT "+testFnPath+"/code", jsonResponse(`{}`))
	endpoint.sequence("GET "+testFnPath, lambdaFunctionJSON("Successful"))
	endpoint.sequence("POST "+testFnPath+"/versions", jsonResponse(`{"Version":"4"}`))

	appCfg := newTestAppConfig()
	appCfg.Serverless.CloudFrontID = "E1"

	prov := endpoint.provider()

	err := prov.Rollback(t.Context(), appCfg, core.RollbackOptions{Steps: 1, ToCommit: ""})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	code := endpoint.calls("PUT " + testFnPath + "/code")
	if len(code) != 1 || !strings.Contains(code[0].Body, "deployments/shop-prod/a.zip") {
		t.Errorf("UpdateFunctionCode = %v", code)
	}

	versions := endpoint.calls("POST " + testFnPath + "/versions")
	if len(versions) != 1 || !strings.Contains(versions[0].Body, "rollback to aaaaaaa") {
		t.Errorf("PublishVersion = %v", versions)
	}
}

func TestRollbackFailures(t *testing.T) {
	t.Parallel()

	t.Run("no history", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)

		err := endpoint.provider().Rollback(t.Context(), newTestAppConfig(), core.RollbackOptions{Steps: 1, ToCommit: ""})
		if err == nil || !strings.Contains(err.Error(), "rollback failed") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("code restore fails", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GET /"+testProviderBucket+"/deployments/shop-prod/history.json", jsonResponse(
			`{"schema_version":2,"entries":[{"s3_key":"a.zip","git_dirty":true},{"s3_key":"b.zip"}]}`))
		endpoint.sequence("PUT "+testFnPath+"/code", lambdaDenied())

		err := endpoint.provider().Rollback(t.Context(), newTestAppConfig(), core.RollbackOptions{Steps: 1, ToCommit: ""})
		if err == nil || !strings.Contains(err.Error(), "failed to restore Lambda code from S3") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("unknown commit", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GET /"+testProviderBucket+"/deployments/shop-prod/history.json", jsonResponse(
			`{"schema_version":2,"entries":[{"s3_key":"a.zip"},{"s3_key":"b.zip"}]}`))

		err := endpoint.provider().Rollback(t.Context(), newTestAppConfig(), core.RollbackOptions{Steps: 0, ToCommit: "zzz"})
		if err == nil {
			t.Fatal("expected an error for an unknown commit")
		}
	})
}

func TestLogDistributionDomain(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix+"/E1",
		xmlResponse(`<Distribution><Id>E1</Id><DomainName>d1.cloudfront.net</DomainName></Distribution>`),
		queryAWSError(http.StatusForbidden, "AccessDenied", "denied"),
	)

	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)
	prov.logDistributionDomain(t.Context(), "E1")

	if !strings.Contains(logs.String(), "https://d1.cloudfront.net") {
		t.Errorf("logs missing domain:\n%s", logs.String())
	}

	logs.Reset()
	prov.logDistributionDomain(t.Context(), "E1")

	if strings.Contains(logs.String(), "accessible at") {
		t.Errorf("failed lookup must not print a URL:\n%s", logs.String())
	}
}

func TestMainLambdaRuntime(t *testing.T) {
	t.Parallel()

	if got := mainLambdaRuntime(nil); got != lambdatypes.RuntimeNodejs26x {
		t.Errorf("nil config = %q, want nodejs26.x", got)
	}

	sCfg := newTestServerlessConfig()
	if got := mainLambdaRuntime(sCfg); got != lambdatypes.RuntimeNodejs26x {
		t.Errorf("unset runtime = %q, want nodejs26.x", got)
	}

	sCfg.Runtime = "nodejs24.x"
	if got := mainLambdaRuntime(sCfg); got != lambdatypes.RuntimeNodejs24x {
		t.Errorf("configured runtime = %q, want nodejs24.x", got)
	}
}

func TestWarnOutdatedRuntime(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		runtime string
		want    string
	}{
		{"latest is quiet", "nodejs26.x", ""},
		{"default is quiet", "", ""},
		{"old warns", "nodejs24.x", "OUTDATED"},
		{"deprecated warns louder", "nodejs20.x", "DEPRECATED"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer

			prov := NewAWSProvider(false)
			prov.log.SetOutput(&logs)

			sCfg := newTestServerlessConfig()
			sCfg.Runtime = testCase.runtime
			prov.warnOutdatedRuntime(sCfg)
			prov.warnOutdatedRuntime(nil)

			if testCase.want == "" && logs.Len() != 0 {
				t.Errorf("expected no warning, got %s", logs.String())
			}

			if testCase.want != "" && !strings.Contains(logs.String(), testCase.want) {
				t.Errorf("warning %q missing %q", logs.String(), testCase.want)
			}
		})
	}
}
