package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

var (
	errStubSQSFailure     = errors.New("stub sqs failure")
	errStubLambdaFailure  = errors.New("stub lambda failure")
	errStubIAMPropagation = errors.New("InvalidParameterValueException: role cannot be assumed yet")
)

// fakeRevalidationQueueClient is an in-memory revalidationQueueAPI.
type fakeRevalidationQueueClient struct {
	createErrByName map[string]error
	getURLErr       error
	setAttrsErr     error
	getAttrsErr     error
	created         []*sqs.CreateQueueInput
	setCalls        []*sqs.SetQueueAttributesInput
}

func newFakeRevalidationQueueClient() *fakeRevalidationQueueClient {
	return &fakeRevalidationQueueClient{
		createErrByName: map[string]error{},
		getURLErr:       nil,
		setAttrsErr:     nil,
		getAttrsErr:     nil,
		created:         nil,
		setCalls:        nil,
	}
}

func (f *fakeRevalidationQueueClient) CreateQueue(
	_ context.Context, params *sqs.CreateQueueInput, _ ...func(*sqs.Options),
) (*sqs.CreateQueueOutput, error) {
	f.created = append(f.created, params)

	err := f.createErrByName[aws.ToString(params.QueueName)]
	if err != nil {
		return nil, err
	}

	return &sqs.CreateQueueOutput{QueueUrl: aws.String("https://sqs/" + aws.ToString(params.QueueName))}, nil
}

//nolint:revive,staticcheck // name must match sqs.Client.GetQueueUrl to satisfy revalidationQueueAPI.
func (f *fakeRevalidationQueueClient) GetQueueUrl(
	_ context.Context, params *sqs.GetQueueUrlInput, _ ...func(*sqs.Options),
) (*sqs.GetQueueUrlOutput, error) {
	if f.getURLErr != nil {
		return nil, f.getURLErr
	}

	return &sqs.GetQueueUrlOutput{QueueUrl: aws.String("https://sqs/existing/" + aws.ToString(params.QueueName))}, nil
}

func (f *fakeRevalidationQueueClient) SetQueueAttributes(
	_ context.Context, params *sqs.SetQueueAttributesInput, _ ...func(*sqs.Options),
) (*sqs.SetQueueAttributesOutput, error) {
	f.setCalls = append(f.setCalls, params)

	if f.setAttrsErr != nil {
		return nil, f.setAttrsErr
	}

	return &sqs.SetQueueAttributesOutput{}, nil
}

func (f *fakeRevalidationQueueClient) GetQueueAttributes(
	_ context.Context, params *sqs.GetQueueAttributesInput, _ ...func(*sqs.Options),
) (*sqs.GetQueueAttributesOutput, error) {
	if f.getAttrsErr != nil {
		return nil, f.getAttrsErr
	}

	return &sqs.GetQueueAttributesOutput{Attributes: map[string]string{
		string(sqstypes.QueueAttributeNameQueueArn): "arn:" + aws.ToString(params.QueueUrl),
	}}, nil
}

func TestEnsureRevalidationQueuesWithCreatesDLQThenMainQueue(t *testing.T) {
	t.Parallel()

	client := newFakeRevalidationQueueClient()
	provider := NewAWSProvider(false)

	queueURL, queueArn, err := provider.ensureRevalidationQueuesWith(context.Background(), client, "shop", "prod")
	if err != nil {
		t.Fatalf("ensureRevalidationQueuesWith: %v", err)
	}

	if queueURL != "https://sqs/nextdeploy-shop-prod-revalidation.fifo" {
		t.Errorf("queueURL = %q", queueURL)
	}

	if queueArn != "arn:https://sqs/nextdeploy-shop-prod-revalidation.fifo" {
		t.Errorf("queueArn = %q", queueArn)
	}

	if len(client.created) != 2 {
		t.Fatalf("expected 2 CreateQueue calls, got %d", len(client.created))
	}

	dlq, main := client.created[0], client.created[1]
	if aws.ToString(dlq.QueueName) != "nextdeploy-shop-prod-revalidation-dlq.fifo" {
		t.Errorf("first queue = %q, want the DLQ", aws.ToString(dlq.QueueName))
	}

	if _, ok := dlq.Attributes["RedrivePolicy"]; ok {
		t.Error("DLQ must not carry a RedrivePolicy")
	}

	for _, input := range client.created {
		if input.Attributes["FifoQueue"] != "true" || input.Attributes["ContentBasedDeduplication"] != "true" {
			t.Errorf("queue %s missing FIFO attributes: %v", aws.ToString(input.QueueName), input.Attributes)
		}
	}

	wantRedrive := `{"deadLetterTargetArn":"arn:https://sqs/nextdeploy-shop-prod-revalidation-dlq.fifo","maxReceiveCount":3}`
	if got := main.Attributes["RedrivePolicy"]; got != wantRedrive {
		t.Errorf("RedrivePolicy = %s, want %s", got, wantRedrive)
	}
}

// The redrive policy used to be marshaled from a map[string]any; the typed
// struct must produce byte-identical JSON so existing queues are not patched
// needlessly.
func TestSQSRedrivePolicyMatchesLegacyMapEncoding(t *testing.T) {
	t.Parallel()

	legacy, err := json.Marshal(map[string]any{
		"deadLetterTargetArn": "arn:aws:sqs:us-east-1:1:dlq.fifo",
		"maxReceiveCount":     sqsMaxReceiveCount,
	})
	if err != nil {
		t.Fatalf("marshal legacy: %v", err)
	}

	typed, err := json.Marshal(sqsRedrivePolicy{
		DeadLetterTargetArn: "arn:aws:sqs:us-east-1:1:dlq.fifo",
		MaxReceiveCount:     sqsMaxReceiveCount,
	})
	if err != nil {
		t.Fatalf("marshal typed: %v", err)
	}

	if !bytes.Equal(legacy, typed) {
		t.Fatalf("typed redrive policy %s differs from legacy %s", typed, legacy)
	}
}

func TestEnsureRevalidationQueuesWithErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		setup   func(*fakeRevalidationQueueClient)
		wantMsg string
	}{
		{
			name: "dlq create fails",
			setup: func(f *fakeRevalidationQueueClient) {
				f.createErrByName["nextdeploy-shop-prod-revalidation-dlq.fifo"] = errStubSQSFailure
			},
			wantMsg: "ensure DLQ nextdeploy-shop-prod-revalidation-dlq.fifo",
		},
		{
			name: "main create fails",
			setup: func(f *fakeRevalidationQueueClient) {
				f.createErrByName["nextdeploy-shop-prod-revalidation.fifo"] = errStubSQSFailure
			},
			wantMsg: "ensure main queue nextdeploy-shop-prod-revalidation.fifo",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeRevalidationQueueClient()
			testCase.setup(client)

			_, _, err := NewAWSProvider(false).ensureRevalidationQueuesWith(context.Background(), client, "shop", "prod")
			if !errors.Is(err, errStubSQSFailure) {
				t.Fatalf("expected wrapped stub error, got %v", err)
			}

			if !strings.Contains(err.Error(), testCase.wantMsg) {
				t.Fatalf("error %q does not mention %q", err, testCase.wantMsg)
			}
		})
	}
}

func TestEnsureFifoQueueAdoptsExistingQueue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		createErr    error
		extraAttrs   map[string]string
		setAttrsErr  error
		wantSetCalls int
	}{
		{
			name:         "typed QueueNameExists without extra attrs",
			createErr:    &sqstypes.QueueNameExists{Message: aws.String("exists")},
			extraAttrs:   nil,
			setAttrsErr:  nil,
			wantSetCalls: 0,
		},
		{
			name:         "QueueAlreadyExists string patches attributes",
			createErr:    fmt.Errorf("api error QueueAlreadyExists: %w", errStubSQSFailure),
			extraAttrs:   map[string]string{"RedrivePolicy": "{}"},
			setAttrsErr:  nil,
			wantSetCalls: 1,
		},
		{
			name:         "failed attribute patch is non-fatal",
			createErr:    &sqstypes.QueueNameExists{Message: aws.String("exists")},
			extraAttrs:   map[string]string{"RedrivePolicy": "{}"},
			setAttrsErr:  errStubSQSFailure,
			wantSetCalls: 1,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeRevalidationQueueClient()
			client.createErrByName["q.fifo"] = testCase.createErr
			client.setAttrsErr = testCase.setAttrsErr

			queueURL, queueArn, err := NewAWSProvider(false).ensureFifoQueue(
				context.Background(), client, "q.fifo", testCase.extraAttrs)
			if err != nil {
				t.Fatalf("ensureFifoQueue: %v", err)
			}

			if queueURL != "https://sqs/existing/q.fifo" || queueArn != "arn:https://sqs/existing/q.fifo" {
				t.Fatalf("got url=%q arn=%q", queueURL, queueArn)
			}

			if len(client.setCalls) != testCase.wantSetCalls {
				t.Fatalf("SetQueueAttributes calls = %d, want %d", len(client.setCalls), testCase.wantSetCalls)
			}
		})
	}
}

func TestEnsureFifoQueueErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		setup     func(*fakeRevalidationQueueClient)
		wantMsg   string
		wantQueue string
	}{
		{
			name: "create fails with other error",
			setup: func(f *fakeRevalidationQueueClient) {
				f.createErrByName["q.fifo"] = errStubSQSFailure
			},
			wantMsg:   "create queue",
			wantQueue: "",
		},
		{
			name: "existing queue url lookup fails",
			setup: func(f *fakeRevalidationQueueClient) {
				f.createErrByName["q.fifo"] = &sqstypes.QueueNameExists{Message: aws.String("exists")}
				f.getURLErr = errStubSQSFailure
			},
			wantMsg:   "get existing queue url",
			wantQueue: "",
		},
		{
			name: "arn lookup fails but url is returned",
			setup: func(f *fakeRevalidationQueueClient) {
				f.getAttrsErr = errStubSQSFailure
			},
			wantMsg:   "fetch queue ARN",
			wantQueue: "https://sqs/q.fifo",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeRevalidationQueueClient()
			testCase.setup(client)

			queueURL, _, err := NewAWSProvider(false).ensureFifoQueue(context.Background(), client, "q.fifo", nil)
			if !errors.Is(err, errStubSQSFailure) || !strings.Contains(err.Error(), testCase.wantMsg) {
				t.Fatalf("err = %v, want %q wrapping the stub error", err, testCase.wantMsg)
			}

			if queueURL != testCase.wantQueue {
				t.Fatalf("queueURL = %q, want %q", queueURL, testCase.wantQueue)
			}
		})
	}
}

func TestIsSqsAlreadyExistsErr(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "typed", err: &sqstypes.QueueNameExists{Message: aws.String("x")}, want: true},
		{name: "wrapped typed", err: fmt.Errorf("op: %w", &sqstypes.QueueNameExists{}), want: true},
		{name: "string match", err: fmt.Errorf("QueueAlreadyExists: %w", errStubSQSFailure), want: true},
		{name: "other", err: errStubSQSFailure, want: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if got := isSqsAlreadyExistsErr(testCase.err); got != testCase.want {
				t.Fatalf("isSqsAlreadyExistsErr(%v) = %v, want %v", testCase.err, got, testCase.want)
			}
		})
	}
}

// fakeRevalidationTriggerClient is an in-memory revalidationTriggerAPI.
type fakeRevalidationTriggerClient struct {
	concurrencyErr  error
	listErr         error
	existing        []lambdatypes.EventSourceMappingConfiguration
	createErrs      []error
	createCalls     []*lambda.CreateEventSourceMappingInput
	deleted         []string
	deleteErr       error
	concurrencyCall *lambda.PutFunctionConcurrencyInput
}

func (f *fakeRevalidationTriggerClient) DeleteEventSourceMapping(
	_ context.Context, params *lambda.DeleteEventSourceMappingInput, _ ...func(*lambda.Options),
) (*lambda.DeleteEventSourceMappingOutput, error) {
	f.deleted = append(f.deleted, aws.ToString(params.UUID))
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}

	return &lambda.DeleteEventSourceMappingOutput{}, nil
}

func newFakeRevalidationTriggerClient() *fakeRevalidationTriggerClient {
	return &fakeRevalidationTriggerClient{
		concurrencyErr:  nil,
		listErr:         nil,
		existing:        nil,
		createErrs:      nil,
		createCalls:     nil,
		deleted:         nil,
		deleteErr:       nil,
		concurrencyCall: nil,
	}
}

func (f *fakeRevalidationTriggerClient) PutFunctionConcurrency(
	_ context.Context, params *lambda.PutFunctionConcurrencyInput, _ ...func(*lambda.Options),
) (*lambda.PutFunctionConcurrencyOutput, error) {
	f.concurrencyCall = params
	if f.concurrencyErr != nil {
		return nil, f.concurrencyErr
	}

	return &lambda.PutFunctionConcurrencyOutput{}, nil
}

func (f *fakeRevalidationTriggerClient) ListEventSourceMappings(
	_ context.Context, _ *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options),
) (*lambda.ListEventSourceMappingsOutput, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}

	return &lambda.ListEventSourceMappingsOutput{EventSourceMappings: f.existing}, nil
}

func (f *fakeRevalidationTriggerClient) CreateEventSourceMapping(
	_ context.Context, params *lambda.CreateEventSourceMappingInput, _ ...func(*lambda.Options),
) (*lambda.CreateEventSourceMappingOutput, error) {
	f.createCalls = append(f.createCalls, params)

	if len(f.createErrs) > 0 {
		err := f.createErrs[0]
		f.createErrs = f.createErrs[1:]

		if err != nil {
			return nil, err
		}
	}

	return &lambda.CreateEventSourceMappingOutput{}, nil
}

func TestEnsureLambdaSQSTriggerWith(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		setup           func(*fakeRevalidationTriggerClient)
		wantErr         error
		wantCreateCalls int
	}{
		{
			name: "existing mapping is left alone",
			setup: func(f *fakeRevalidationTriggerClient) {
				f.existing = []lambdatypes.EventSourceMappingConfiguration{
					{UUID: aws.String("m-1"), EventSourceArn: aws.String("arn:queue")},
				}
			},
			wantErr:         nil,
			wantCreateCalls: 0,
		},
		{
			// Item 11: every environment shared nextdeploy-<app>-revalidation.fifo.
			name: "the old env-less queue mapping is removed",
			setup: func(f *fakeRevalidationTriggerClient) {
				f.existing = []lambdatypes.EventSourceMappingConfiguration{
					{UUID: aws.String("old"), EventSourceArn: aws.String("arn:old-shared-queue")},
				}
			},
			wantErr:         nil,
			wantCreateCalls: 1,
		},
		{
			name: "an old mapping that cannot be removed is a warning",
			setup: func(f *fakeRevalidationTriggerClient) {
				f.existing = []lambdatypes.EventSourceMappingConfiguration{
					{UUID: aws.String("old"), EventSourceArn: aws.String("arn:old-shared-queue")},
				}
				f.deleteErr = errStubLambdaFailure
			},
			wantErr:         nil,
			wantCreateCalls: 1,
		},
		{
			name:            "creates mapping on first try",
			setup:           func(*fakeRevalidationTriggerClient) {},
			wantErr:         nil,
			wantCreateCalls: 1,
		},
		{
			name: "retries while IAM propagates",
			setup: func(f *fakeRevalidationTriggerClient) {
				f.createErrs = []error{errStubIAMPropagation, errStubIAMPropagation, nil}
			},
			wantErr:         nil,
			wantCreateCalls: 3,
		},
		{
			name: "stops on non-IAM error",
			setup: func(f *fakeRevalidationTriggerClient) {
				f.createErrs = []error{errStubLambdaFailure}
			},
			wantErr:         errStubLambdaFailure,
			wantCreateCalls: 1,
		},
		{
			name: "gives up after max attempts",
			setup: func(f *fakeRevalidationTriggerClient) {
				for range revalTriggerMaxAttempts {
					f.createErrs = append(f.createErrs, errStubIAMPropagation)
				}
			},
			wantErr:         errStubIAMPropagation,
			wantCreateCalls: revalTriggerMaxAttempts,
		},
		{
			name: "list failure is returned",
			setup: func(f *fakeRevalidationTriggerClient) {
				f.listErr = errStubLambdaFailure
			},
			wantErr:         errStubLambdaFailure,
			wantCreateCalls: 0,
		},
		{
			name: "concurrency failure is non-fatal",
			setup: func(f *fakeRevalidationTriggerClient) {
				f.concurrencyErr = errStubLambdaFailure
			},
			wantErr:         nil,
			wantCreateCalls: 1,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeRevalidationTriggerClient()
			testCase.setup(client)

			err := NewAWSProvider(false).ensureLambdaSQSTriggerWith(
				context.Background(), client, "app-reval", "arn:queue", time.Millisecond)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}

			if len(client.createCalls) != testCase.wantCreateCalls {
				t.Fatalf("CreateEventSourceMapping calls = %d, want %d", len(client.createCalls), testCase.wantCreateCalls)
			}

			for _, call := range client.createCalls {
				if aws.ToInt32(call.BatchSize) != 10 || aws.ToInt32(call.MaximumBatchingWindowInSeconds) != 5 ||
					!aws.ToBool(call.Enabled) {
					t.Fatalf("unexpected mapping input: %+v", call)
				}
			}

			for _, mapping := range client.existing {
				stale := aws.ToString(mapping.EventSourceArn) != "arn:queue"
				if slices.Contains(client.deleted, aws.ToString(mapping.UUID)) != stale {
					t.Errorf("mapping %s deleted = %v", aws.ToString(mapping.UUID), !stale)
				}
			}

			if got := aws.ToInt32(client.concurrencyCall.ReservedConcurrentExecutions); got != revalReservedConcurrency {
				t.Fatalf("reserved concurrency = %d, want %d", got, revalReservedConcurrency)
			}
		})
	}
}

func TestApplyReservedConcurrency(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "success", err: nil, wantErr: nil},
		{name: "missing function is ignored", err: &lambdatypes.ResourceNotFoundException{}, wantErr: nil},
		{name: "other error is wrapped", err: errStubLambdaFailure, wantErr: errStubLambdaFailure},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeRevalidationTriggerClient()
			client.concurrencyErr = testCase.err

			err := NewAWSProvider(true).applyReservedConcurrency(context.Background(), client, "fn", 3)
			if !errors.Is(err, testCase.wantErr) {
				t.Fatalf("err = %v, want %v", err, testCase.wantErr)
			}
		})
	}
}

func TestSQSWrappersUseProviderConfig(t *testing.T) {
	t.Parallel()

	provider := newProviderWithStubbedAWSHTTP(t, failEveryAWSRequest)

	_, _, err := provider.ensureRevalidationQueueExists(context.Background(), "shop", "prod")
	if err == nil || !strings.Contains(err.Error(), "ensure DLQ") {
		t.Fatalf("ensureRevalidationQueueExists err = %v, want DLQ failure", err)
	}

	err = provider.ensureLambdaSQSTrigger(context.Background(), lambda.NewFromConfig(provider.cfg), "fn", "arn:q")
	if err == nil || !strings.Contains(err.Error(), "list event source mappings") {
		t.Fatalf("ensureLambdaSQSTrigger err = %v, want list failure", err)
	}
}
