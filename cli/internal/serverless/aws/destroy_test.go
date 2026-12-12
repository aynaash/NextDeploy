package aws

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"
)

const (
	testEventSourceMappingsPath = "/2015-03-31/event-source-mappings"
	testQueueURL                = "https://sqs.us-east-1.amazonaws.com/123456789012/q"
)

// sqsJSON answers the SQS awsJson1_0 protocol.
func sqsJSON(body string) fakeAWSResponse {
	return fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "application/x-amz-json-1.0"},
		Body:    body,
	}
}

// verboseLoggedProvider is loggedProvider with verbose logging on, so the
// verboseLog branches show up in the captured output.
func verboseLoggedProvider(endpoint *fakeAWSEndpoint) (*AWSProvider, *bytes.Buffer) {
	prov, logs := loggedProvider(endpoint)
	prov.verbose = true

	return prov, logs
}

func TestDestroyAuxiliaryResourcesDeletesEverything(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.handlePrefix("GET "+testEventSourceMappingsPath, func(fakeAWSRequest) fakeAWSResponse {
		return jsonResponse(`{"EventSourceMappings":[{"UUID":"uuid-1"},{"UUID":"uuid-2"}]}`)
	})
	endpoint.handlePrefix("DELETE "+testEventSourceMappingsPath+"/", func(req fakeAWSRequest) fakeAWSResponse {
		uuid := req.Path[strings.LastIndex(req.Path, "/")+1:]
		if uuid == "uuid-2" {
			return restJSONError(http.StatusForbidden, "AccessDeniedException", "denied")
		}

		return fakeAWSResponse{
			Status: http.StatusAccepted, Headers: map[string]string{"Content-Type": "application/json"},
			Body: `{"UUID":"` + uuid + `"}`,
		}
	})
	endpoint.handlePrefix("DELETE "+lambdaFunctionsPrefix, func(fakeAWSRequest) fakeAWSResponse { return noContent() })
	endpoint.handle("GetQueueUrl", func(fakeAWSRequest) fakeAWSResponse {
		return sqsJSON(`{"QueueUrl":"` + testQueueURL + `"}`)
	})
	endpoint.handle("DeleteQueue", func(fakeAWSRequest) fakeAWSResponse { return sqsJSON(`{}`) })
	endpoint.handle("DeleteLogGroup", func(fakeAWSRequest) fakeAWSResponse { return jsonOK() })
	endpoint.handle("DeleteAlarms", func(fakeAWSRequest) fakeAWSResponse { return unusedAWSResponse() })

	prov, logs := loggedProvider(endpoint)
	prov.destroyAuxiliaryResources(t.Context(), testFn, testProviderAppName, testProviderEnv)

	// The revalidator's mappings are listed by its name, and each is deleted.
	lists := endpoint.calls("GET " + testEventSourceMappingsPath)
	if len(lists) != 1 || lists[0].Query.Get("FunctionName") != revalidatorName(testFn) {
		t.Fatalf("ListEventSourceMappings calls = %+v, want one for %s", lists, revalidatorName(testFn))
	}

	deleted := len(endpoint.calls("DELETE "+testEventSourceMappingsPath+"/uuid-1")) +
		len(endpoint.calls("DELETE "+testEventSourceMappingsPath+"/uuid-2"))
	if deleted != 2 {
		t.Errorf("DeleteEventSourceMapping calls = %d, want 2 (a failure must not stop the next)", deleted)
	}

	if !strings.Contains(logs.String(), "Failed to delete the SQS trigger uuid-2") {
		t.Errorf("logs do not warn about the failed trigger delete:\n%s", logs)
	}

	for _, name := range []string{imageOptimizerName(testFn), revalidatorName(testFn)} {
		if got := len(endpoint.calls("DELETE " + lambdaFunctionsPrefix + name)); got != 1 {
			t.Errorf("DeleteFunction %s calls = %d, want 1", name, got)
		}
	}

	queues := endpoint.calls("GetQueueUrl")
	if len(queues) != 2 ||
		!strings.Contains(queues[0].Body, revalidationQueueName(testProviderAppName, testProviderEnv)) ||
		!strings.Contains(queues[1].Body, revalidationDLQName(testProviderAppName, testProviderEnv)) {
		t.Errorf("GetQueueUrl calls = %+v, want the queue then its DLQ", queues)
	}

	if got := len(endpoint.calls("DeleteQueue")); got != 2 {
		t.Errorf("DeleteQueue calls = %d, want 2", got)
	}

	logGroups := endpoint.calls("DeleteLogGroup")
	if len(logGroups) != 3 {
		t.Fatalf("DeleteLogGroup calls = %d, want 3", len(logGroups))
	}

	for i, name := range []string{testFn, imageOptimizerName(testFn), revalidatorName(testFn)} {
		if !strings.Contains(logGroups[i].Body, lambdaLogGroupName(name)) {
			t.Errorf("DeleteLogGroup call %d = %s, want %s", i, logGroups[i].Body, lambdaLogGroupName(name))
		}
	}

	if got := len(endpoint.calls("DeleteAlarms")); got != 1 {
		t.Errorf("DeleteAlarms calls = %d, want 1", got)
	}

	if !strings.Contains(logs.String(), "Failed to delete CloudWatch alarm "+errorAlarmName(testFn)) {
		t.Errorf("logs do not warn about the failed alarm delete:\n%s", logs)
	}
}

func TestDestroyEventSourceMappingsListFailure(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.handlePrefix("GET "+testEventSourceMappingsPath, func(fakeAWSRequest) fakeAWSResponse {
		return lambdaDenied()
	})

	prov, logs := verboseLoggedProvider(endpoint)
	prov.destroyEventSourceMappings(t.Context(), lambdaClient(prov), testFn)

	if !strings.Contains(logs.String(), "Could not list the event source mappings of "+testFn) {
		t.Errorf("logs do not report the list failure:\n%s", logs)
	}

	for _, key := range endpoint.keys() {
		if strings.HasPrefix(key, "DELETE") {
			t.Errorf("a delete ran after the list failed: %v", endpoint.keys())
		}
	}
}

func TestDestroyQueueLookupFailures(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		resp    fakeAWSResponse
		wantLog string
	}{
		{
			name:    "missing queue",
			resp:    jsonAWSError("QueueDoesNotExist", "The specified queue does not exist."),
			wantLog: "SQS queue shop-q not found.",
		},
		{
			name:    "denied",
			resp:    jsonAWSError("AccessDeniedException", "denied"),
			wantLog: "Failed to look up SQS queue shop-q",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GetQueueUrl", testCase.resp)

			prov, logs := verboseLoggedProvider(endpoint)
			prov.destroyQueue(t.Context(), sqs.NewFromConfig(prov.cfg), "shop-q")

			if !strings.Contains(logs.String(), testCase.wantLog) {
				t.Errorf("logs = %s, want %q", logs, testCase.wantLog)
			}

			if got := len(endpoint.calls("DeleteQueue")); got != 0 {
				t.Errorf("DeleteQueue calls = %d, want 0 after a failed lookup", got)
			}
		})
	}
}

func TestDestroyQueueDeleteFailure(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GetQueueUrl", sqsJSON(`{"QueueUrl":"`+testQueueURL+`"}`))
	endpoint.sequence("DeleteQueue", jsonAWSError("AccessDeniedException", "denied"))

	prov, logs := loggedProvider(endpoint)
	prov.destroyQueue(t.Context(), sqs.NewFromConfig(prov.cfg), "shop-q")

	deletes := endpoint.calls("DeleteQueue")
	if len(deletes) != 1 || !strings.Contains(deletes[0].Body, testQueueURL) {
		t.Fatalf("DeleteQueue calls = %+v, want one for %s", deletes, testQueueURL)
	}

	if !strings.Contains(logs.String(), "Failed to delete SQS queue shop-q") {
		t.Errorf("logs do not warn about the failed delete:\n%s", logs)
	}
}

func TestDestroyLogGroupOutcomes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		resp    fakeAWSResponse
		wantLog string
	}{
		{name: "deleted", resp: jsonOK(), wantLog: "Deleted log group /aws/lambda/fn."},
		{
			name:    "missing",
			resp:    jsonAWSError("ResourceNotFoundException", "The specified log group does not exist."),
			wantLog: "Log group /aws/lambda/fn not found.",
		},
		{
			name:    "denied",
			resp:    jsonAWSError("AccessDeniedException", "denied"),
			wantLog: "Failed to delete log group /aws/lambda/fn",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("DeleteLogGroup", testCase.resp)

			prov, logs := verboseLoggedProvider(endpoint)
			prov.destroyLogGroup(t.Context(), cloudwatchlogs.NewFromConfig(prov.cfg), "/aws/lambda/fn")

			if !strings.Contains(logs.String(), testCase.wantLog) {
				t.Errorf("logs = %s, want %q", logs, testCase.wantLog)
			}

			if calls := endpoint.calls("DeleteLogGroup"); len(calls) != 1 ||
				!strings.Contains(calls[0].Body, `"logGroupName":"/aws/lambda/fn"`) {
				t.Errorf("DeleteLogGroup calls = %+v", calls)
			}
		})
	}
}

func TestIsSQSQueueMissing(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"typed", &sqstypes.QueueDoesNotExist{Message: new("gone")}, true},
		{"query code", &smithy.GenericAPIError{Code: "AWS.SimpleQueueService.NonExistentQueue"}, true},
		{"json code", &smithy.GenericAPIError{Code: "QueueDoesNotExist"}, true},
		{"other code", &smithy.GenericAPIError{Code: "AccessDenied"}, false},
		{"plain", errTestPlain, false},
		{"wrapped typed", errors.Join(errTestPlain, &sqstypes.QueueDoesNotExist{}), true},
	}

	for _, testCase := range cases {
		if got := isSQSQueueMissing(testCase.err); got != testCase.want {
			t.Errorf("%s: got %v, want %v", testCase.name, got, testCase.want)
		}
	}
}
