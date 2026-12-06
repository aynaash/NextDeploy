package aws

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

const (
	// testSleepDeadline bounds a retry sleep so a context deadline, not the
	// hour-long retry delay, ends it. The fake endpoint answers in well under
	// this, so the deadline always fires inside sleepWithContext.
	testSleepDeadline = 500 * time.Millisecond
	testRealDistID    = "E2ABCDEFGHIJKL"
	testRealDistPath  = cloudFrontAPIPrefix + "/" + testRealDistID
)

// hourRetry is a three-attempt retry policy whose delay can only end
// through the context.
func hourRetry() lambdaRetryPolicy {
	return lambdaRetryPolicy{attempts: 3, delay: time.Hour}
}

func deadlineContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), testSleepDeadline)
	t.Cleanup(cancel)

	return ctx
}

func loggedProvider(endpoint *fakeAWSEndpoint) (*AWSProvider, *bytes.Buffer) {
	var logs bytes.Buffer

	prov := endpoint.provider()
	prov.log.SetOutput(&logs)

	return prov, &logs
}

func TestRetryLoopsStopWhenSleepIsInterrupted(t *testing.T) {
	t.Parallel()

	createKey := "POST " + strings.TrimSuffix(lambdaFunctionsPrefix, "/")

	cases := []struct {
		name string
		run  func(ctx context.Context, endpoint *fakeAWSEndpoint) error
	}{
		{
			name: "main lambda create",
			run: func(ctx context.Context, endpoint *fakeAWSEndpoint) error {
				endpoint.sequence(createKey, lambdaRoleNotReady())
				prov := endpoint.provider()

				return prov.createMainLambda(ctx, lambdaClient(prov), createInputForTest(prov),
					newTestServerlessConfig(), hourRetry())
			},
		},
		{
			name: "auxiliary lambda create",
			run: func(ctx context.Context, endpoint *fakeAWSEndpoint) error {
				endpoint.sequence(createKey, lambdaRoleNotReady())
				prov := endpoint.provider()

				return prov.createAuxiliaryLambda(ctx, lambdaClient(prov), createInputForTest(prov), hourRetry())
			},
		},
		{
			name: "stability poll",
			run: func(ctx context.Context, endpoint *fakeAWSEndpoint) error {
				endpoint.sequence("GET "+testFnPath, lambdaFunctionJSON("InProgress"))
				prov := endpoint.provider()

				return prov.waitForLambdaStableWithPolicy(ctx, lambdaClient(prov), testFn, hourRetry())
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			err := testCase.run(deadlineContext(t), newFakeAWSEndpoint(t))
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want context.DeadlineExceeded", err)
			}

			if !strings.Contains(err.Error(), "retry wait interrupted") {
				t.Errorf("err = %v, want the sleepWithContext wrapper", err)
			}
		})
	}
}

func TestAddCloudFrontInvokePermissionStopsWhenSleepIsInterrupted(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("POST "+testFnPath+"/policy", lambdaConflict())

	prov, logs := loggedProvider(endpoint)
	prov.addCloudFrontInvokePermission(deadlineContext(t), lambdaClient(prov), testFn, "123", "Sid",
		lambdaActionInvokeFunction, hourRetry())

	if got := len(endpoint.calls("POST " + testFnPath + "/policy")); got != 1 {
		t.Errorf("AddPermission calls = %d, want 1 (the sleep must end the loop)", got)
	}

	if !strings.Contains(logs.String(), "retry wait interrupted") {
		t.Errorf("logs missing the interrupted wait:\n%s", logs.String())
	}
}

func TestLambdaStabilityTimeoutsAreWarnings(t *testing.T) {
	t.Parallel()

	t.Run("update main code", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("PUT "+testFnPath+"/code", jsonResponse(`{}`))
		endpoint.sequence("GET "+testFnPath, lambdaDenied())

		prov, logs := loggedProvider(endpoint)

		err := prov.updateMainLambdaCode(t.Context(), lambdaClient(prov), testFn, "bucket", "key.zip")
		if err != nil {
			t.Fatalf("a stability timeout must not fail the update: %v", err)
		}

		if !strings.Contains(logs.String(), "Timed out waiting for Lambda stability") {
			t.Errorf("logs = %s", logs.String())
		}
	})

	t.Run("publish deploy version", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		endpoint.sequence("GET "+testFnPath, lambdaDenied())
		endpoint.sequence("POST "+testFnPath+"/versions", jsonResponse(`{"Version":"9"}`))

		prov, logs := loggedProvider(endpoint)
		prov.publishDeployVersion(t.Context(), lambdaClient(prov), testFn)

		if !strings.Contains(logs.String(), "after config update") {
			t.Errorf("logs missing stability warning:\n%s", logs.String())
		}

		if len(endpoint.calls("POST "+testFnPath+"/versions")) != 1 {
			t.Error("the version must still be published after a stability timeout")
		}
	})
}

func TestRollbackWarnsButCompletes(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET /"+testProviderBucket+"/deployments/shop-prod/history.json", jsonResponse(
		`{"schema_version":2,"entries":[{"s3_key":"a.zip","git_commit":"aaaaaaa1"},{"s3_key":"b.zip"}]}`))
	endpoint.sequence("PUT "+testFnPath+"/code", jsonResponse(`{}`))
	endpoint.sequence("GET "+testFnPath, lambdaDenied())
	endpoint.sequence("POST "+testFnPath+"/versions", jsonResponse(`{"Version":"4"}`))
	endpoint.sequence("POST "+testRealDistPath+"/invalidation",
		queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

	appCfg := newTestAppConfig()
	appCfg.Serverless.CloudFrontID = testRealDistID

	prov, logs := loggedProvider(endpoint)

	err := prov.Rollback(t.Context(), appCfg, core.RollbackOptions{Steps: 1, ToCommit: ""})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	for _, want := range []string{
		"Timed out waiting for Lambda stability after rollback",
		"Cache invalidation after rollback failed",
		"Rollback complete",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs missing %q:\n%s", want, logs.String())
		}
	}

	if len(endpoint.calls("POST "+testRealDistPath+"/invalidation")) != 1 {
		t.Error("expected one invalidation attempt for the configured distribution")
	}
}

func TestDeployComputeWarnsWhenFunctionURLFails(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	routeDeployComputeHappyPath(endpoint)
	endpoint.sequence("GET "+testFnURLPath, lambdaDenied())

	appCfg := newTestAppConfig()
	appCfg.Serverless.IAMRole = testUserRoleARN
	appCfg.Serverless.Region = "us-east-1"

	prov, logs := loggedProvider(endpoint)

	err := prov.DeployCompute(t.Context(), writeTestLambdaZip(t), appCfg, new(nextcore.NextCorePayload))
	if err != nil {
		t.Fatalf("DeployCompute: %v", err)
	}

	if !strings.Contains(logs.String(), "Failed to ensure Lambda Function URL") {
		t.Errorf("logs missing function URL warning:\n%s", logs.String())
	}
}

// routeManagedDistributionUpdate answers every CloudFront call needed to
// find and update the managed distribution testRealDistID.
func routeManagedDistributionUpdate(endpoint *fakeAWSEndpoint) {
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
	endpoint.sequence("GET "+cloudFrontAPIPrefix,
		xmlResponse(distributionListXML(1, "", distributionSummaryXML(testRealDistID, testProviderCallerRef, ""))))
	endpoint.sequence("GET "+testRealDistPath+"/config", withETag(xmlResponse(distributionConfigXML("true")), "etag-1"))
	endpoint.sequence("PUT "+testRealDistPath+"/config",
		withETag(xmlResponse(`<Distribution><Id>`+testRealDistID+`</Id></Distribution>`), "etag-2"))
	endpoint.sequence("GET "+testRealDistPath, xmlResponse(
		`<Distribution><Id>`+testRealDistID+`</Id><DomainName>d9.cloudfront.net</DomainName></Distribution>`))
}

func TestDeployCloudFrontForLambda(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		mutate   func(endpoint *fakeAWSEndpoint)
		wantLogs []string
	}{
		{
			name: "updated and invalidated",
			mutate: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("PUT /"+testProviderBucket, fakeAWSResponse{Status: http.StatusNoContent, Headers: nil, Body: ""})
				endpoint.sequence("POST "+testRealDistPath+"/invalidation", xmlResponse(
					`<Invalidation><Id>I1</Id><Status>InProgress</Status></Invalidation>`))
			},
			wantLogs: []string{"https://d9.cloudfront.net"},
		},
		{
			name: "policy and invalidation failures are warnings",
			mutate: func(endpoint *fakeAWSEndpoint) {
				endpoint.sequence("PUT /"+testProviderBucket, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
				endpoint.sequence("POST "+testRealDistPath+"/invalidation",
					queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))
			},
			wantLogs: []string{"Failed to update S3 Bucket Policy for OAC", "Cache invalidation failed (non-fatal)"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			routeManagedDistributionUpdate(endpoint)
			testCase.mutate(endpoint)

			appCfg := newTestAppConfig()
			prov, logs := loggedProvider(endpoint)
			prov.deployCloudFrontForLambda(t.Context(), appCfg, new(nextcore.NextCorePayload), "https://fn.example", "")

			if appCfg.Serverless.CloudFrontID != testRealDistID {
				t.Errorf("CloudFrontID backfill = %q, want %q", appCfg.Serverless.CloudFrontID, testRealDistID)
			}

			for _, want := range testCase.wantLogs {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("logs missing %q:\n%s", want, logs.String())
				}
			}

			if len(endpoint.calls("PUT "+testRealDistPath+"/config")) != 1 {
				t.Errorf("expected one UpdateDistribution call; keys = %v", endpoint.keys())
			}
		})
	}
}

func TestEnsureRevalidationQueueForReturnsQueue(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.handle("CreateQueue", func(req fakeAWSRequest) fakeAWSResponse {
		if strings.Contains(req.Body, "revalidation-dlq.fifo") {
			return jsonResponse(`{"QueueUrl":"https://sqs/dlq"}`)
		}

		return jsonResponse(`{"QueueUrl":"https://sqs/main"}`)
	})
	endpoint.handle("GetQueueAttributes", func(req fakeAWSRequest) fakeAWSResponse {
		if strings.Contains(req.Body, "dlq") {
			return jsonResponse(`{"Attributes":{"QueueArn":"arn:dlq"}}`)
		}

		return jsonResponse(`{"Attributes":{"QueueArn":"arn:main"}}`)
	})

	appCfg := newTestAppConfig()
	appCfg.Serverless.IsrRevalidation = true

	queueURL, queueARN := endpoint.provider().ensureRevalidationQueueFor(t.Context(), appCfg)
	if queueURL != "https://sqs/main" || queueARN != "arn:main" {
		t.Fatalf("queue = %q %q, want the main queue", queueURL, queueARN)
	}

	creates := endpoint.calls("CreateQueue")
	if len(creates) != 2 || !strings.Contains(creates[1].Body, "arn:dlq") {
		t.Errorf("the main queue must carry a redrive policy to the DLQ: %v", creates)
	}
}

func TestEnsureCloudFrontDistributionExistsCreateAndListFailure(t *testing.T) {
	t.Parallel()

	t.Run("creates when none is managed", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		routeManagedDistributionUpdate(endpoint)
		endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(distributionListXML(0, "")))
		endpoint.sequence("POST "+cloudFrontAPIPrefix, fakeAWSResponse{
			Status:  http.StatusCreated,
			Headers: map[string]string{"Content-Type": "text/xml", "ETag": "e"},
			Body:    `<Distribution><Id>ENEW1234567890</Id><DomainName>new.cloudfront.net</DomainName></Distribution>`,
		})

		prov, logs := loggedProvider(endpoint)

		distID, err := prov.ensureCloudFrontDistributionExists(t.Context(), nil, testProviderBucket,
			"https://fn.example", "", "")
		if err != nil {
			t.Fatalf("ensureCloudFrontDistributionExists: %v", err)
		}

		if distID != "ENEW1234567890" {
			t.Errorf("distID = %q", distID)
		}

		if !strings.Contains(logs.String(), "new.cloudfront.net") {
			t.Errorf("logs missing created domain:\n%s", logs.String())
		}

		if len(endpoint.calls("PUT "+testRealDistPath+"/config")) != 0 {
			t.Error("create path must not update an existing distribution")
		}
	})

	t.Run("discovery failure", func(t *testing.T) {
		t.Parallel()

		endpoint := newFakeAWSEndpoint(t)
		routeManagedDistributionUpdate(endpoint)
		endpoint.sequence("GET "+cloudFrontAPIPrefix, queryAWSError(http.StatusForbidden, "AccessDenied", "denied"))

		_, err := endpoint.provider().ensureCloudFrontDistributionExists(t.Context(), nil, testProviderBucket,
			"https://fn.example", "", "")
		if err == nil || !strings.Contains(err.Error(), "failed to discover distributions") {
			t.Fatalf("err = %v, want discovery failure", err)
		}
	})
}
