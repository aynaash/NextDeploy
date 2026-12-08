package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

// Reserved concurrency for the ISR revalidation Lambda. Capped to prevent a
// revalidation burst from starving the main request Lambda for account-wide
// concurrency. See C10 in REVIEW.md.
const revalReservedConcurrency int32 = 5

// Maximum redeliveries before SQS pushes a message to the DLQ. Three is the
// AWS-recommended floor for FIFO queues.
const sqsMaxReceiveCount = 3

const (
	// sqsAttributeTrue is how SQS spells a boolean queue attribute.
	sqsAttributeTrue = "true"

	// revalTriggerBatchSize is how many SQS messages one reval invocation gets.
	revalTriggerBatchSize int32 = 10
	// revalTriggerBatchWindowSeconds is how long SQS gathers a batch.
	revalTriggerBatchWindowSeconds int32 = 5
	// revalTriggerMaxAttempts bounds the wait for IAM propagation.
	revalTriggerMaxAttempts = 10
	// revalTriggerRetryDelay is the pause between IAM propagation retries.
	revalTriggerRetryDelay = 5 * time.Second
)

// revalidationQueueAPI is the slice of the SQS client the queue setup uses.
type revalidationQueueAPI interface {
	CreateQueue(
		ctx context.Context, params *sqs.CreateQueueInput, optFns ...func(*sqs.Options),
	) (*sqs.CreateQueueOutput, error)
	GetQueueUrl(
		ctx context.Context, params *sqs.GetQueueUrlInput, optFns ...func(*sqs.Options),
	) (*sqs.GetQueueUrlOutput, error)
	SetQueueAttributes(
		ctx context.Context, params *sqs.SetQueueAttributesInput, optFns ...func(*sqs.Options),
	) (*sqs.SetQueueAttributesOutput, error)
	GetQueueAttributes(
		ctx context.Context, params *sqs.GetQueueAttributesInput, optFns ...func(*sqs.Options),
	) (*sqs.GetQueueAttributesOutput, error)
}

// revalidationTriggerAPI is the slice of the Lambda client the SQS trigger
// setup uses.
type revalidationTriggerAPI interface {
	PutFunctionConcurrency(
		ctx context.Context, params *lambda.PutFunctionConcurrencyInput, optFns ...func(*lambda.Options),
	) (*lambda.PutFunctionConcurrencyOutput, error)
	ListEventSourceMappings(
		ctx context.Context, params *lambda.ListEventSourceMappingsInput, optFns ...func(*lambda.Options),
	) (*lambda.ListEventSourceMappingsOutput, error)
	CreateEventSourceMapping(
		ctx context.Context, params *lambda.CreateEventSourceMappingInput, optFns ...func(*lambda.Options),
	) (*lambda.CreateEventSourceMappingOutput, error)
	DeleteEventSourceMapping(
		ctx context.Context, params *lambda.DeleteEventSourceMappingInput, optFns ...func(*lambda.Options),
	) (*lambda.DeleteEventSourceMappingOutput, error)
}

// sqsRedrivePolicy is the JSON document SQS expects in the RedrivePolicy
// attribute. Field order matches the keys SQS documents.
type sqsRedrivePolicy struct {
	DeadLetterTargetArn string `json:"deadLetterTargetArn"`
	MaxReceiveCount     int    `json:"maxReceiveCount"`
}

// ensureRevalidationQueueExists creates (idempotently) the main FIFO queue
// for ISR revalidation messages plus a sibling DLQ. Returns the main queue's
// URL and ARN. The DLQ is wired via RedrivePolicy so poison messages don't
// loop forever (see C9 in REVIEW.md).
func (p *AWSProvider) ensureRevalidationQueueExists(
	ctx context.Context, appName, environment string,
) (queueURL, queueArn string, err error) {
	return p.ensureRevalidationQueuesWith(ctx, sqs.NewFromConfig(p.cfg), appName, environment)
}

// revalidationQueueName is the ISR queue of one app and environment. Before
// the environment was part of it, every environment of an app shared
// nextdeploy-<app>-revalidation.fifo, so staging revalidated production.
func revalidationQueueName(appName, environment string) string {
	return fmt.Sprintf("nextdeploy-%s-%s-revalidation.fifo", appName, environment)
}

// revalidationDLQName is the dead-letter queue of revalidationQueueName.
func revalidationDLQName(appName, environment string) string {
	return fmt.Sprintf("nextdeploy-%s-%s-revalidation-dlq.fifo", appName, environment)
}

// ensureRevalidationQueuesWith does the work of ensureRevalidationQueueExists
// against any client that implements revalidationQueueAPI.
func (p *AWSProvider) ensureRevalidationQueuesWith(
	ctx context.Context, client revalidationQueueAPI, appName, environment string,
) (queueURL, queueArn string, err error) {
	// 1. DLQ first — we need its ARN to set the RedrivePolicy on the main queue.
	dlqName := revalidationDLQName(appName, environment)

	dlqURL, dlqArn, err := p.ensureFifoQueue(ctx, client, dlqName, nil)
	if err != nil {
		return "", "", fmt.Errorf("ensure DLQ %s: %w", dlqName, err)
	}

	p.verboseLog("  Revalidation DLQ ready: %s", dlqURL)

	// 2. Main queue with RedrivePolicy pointing at the DLQ.
	queueName := revalidationQueueName(appName, environment)

	redrive, err := json.Marshal(sqsRedrivePolicy{
		DeadLetterTargetArn: dlqArn,
		MaxReceiveCount:     sqsMaxReceiveCount,
	})
	if err != nil {
		return "", "", fmt.Errorf("encode redrive policy for %s: %w", queueName, err)
	}

	mainAttrs := map[string]string{
		"RedrivePolicy": string(redrive),
	}

	queueURL, queueArn, err = p.ensureFifoQueue(ctx, client, queueName, mainAttrs)
	if err != nil {
		return "", "", fmt.Errorf("ensure main queue %s: %w", queueName, err)
	}

	p.log.Info("Revalidation queue ready: %s (DLQ: %s)", queueName, dlqName)

	return queueURL, queueArn, nil
}

// ensureFifoQueue creates a FIFO queue with content-based dedup and applies
// any extra attributes. If the queue already exists, looks it up by name and
// patches attributes via SetQueueAttributes (CreateQueue is idempotent only
// when attributes match exactly).
func (p *AWSProvider) ensureFifoQueue(
	ctx context.Context,
	client revalidationQueueAPI,
	queueName string,
	extraAttrs map[string]string,
) (queueURL, queueArn string, err error) {
	attrs := map[string]string{
		"FifoQueue":                 sqsAttributeTrue,
		"ContentBasedDeduplication": sqsAttributeTrue,
	}
	maps.Copy(attrs, extraAttrs)

	createOut, err := client.CreateQueue(ctx, &sqs.CreateQueueInput{
		QueueName:  aws.String(queueName),
		Attributes: attrs,
	})

	switch {
	case err == nil:
		queueURL = aws.ToString(createOut.QueueUrl)
	case isSqsAlreadyExistsErr(err):
		queueURL, err = p.adoptExistingFifoQueue(ctx, client, queueName, extraAttrs)
		if err != nil {
			return "", "", err
		}
	default:
		return "", "", fmt.Errorf("create queue: %w", err)
	}

	arnOut, err := client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(queueURL),
		AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameQueueArn},
	})
	if err != nil {
		return queueURL, "", fmt.Errorf("fetch queue ARN: %w", err)
	}

	return queueURL, arnOut.Attributes[string(sqstypes.QueueAttributeNameQueueArn)], nil
}

// adoptExistingFifoQueue looks up a queue that already exists and patches
// attributes that may have drifted (e.g. RedrivePolicy added later). A failed
// patch is logged, not returned: the queue is still usable.
func (p *AWSProvider) adoptExistingFifoQueue(
	ctx context.Context,
	client revalidationQueueAPI,
	queueName string,
	extraAttrs map[string]string,
) (string, error) {
	getOut, err := client.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{
		QueueName: aws.String(queueName),
	})
	if err != nil {
		return "", fmt.Errorf("get existing queue url: %w", err)
	}

	queueURL := aws.ToString(getOut.QueueUrl)
	if len(extraAttrs) == 0 {
		return queueURL, nil
	}

	_, err = client.SetQueueAttributes(ctx, &sqs.SetQueueAttributesInput{
		QueueUrl:   aws.String(queueURL),
		Attributes: extraAttrs,
	})
	if err != nil {
		p.log.Warn("Failed to patch attributes on %s (non-fatal): %v", queueName, err)
	}

	return queueURL, nil
}

// isSqsAlreadyExistsErr matches both QueueNameExists (same attrs) and
// QueueAlreadyExists (different attrs) — both mean "use the existing queue".
func isSqsAlreadyExistsErr(err error) bool {
	if _, ok := errors.AsType[*sqstypes.QueueNameExists](err); ok {
		return true
	}
	// AWS sometimes returns this as a generic error string for FIFO queues
	// with mismatched attrs. There is no typed error for it.
	return strings.Contains(err.Error(), "QueueAlreadyExists")
}

// ensureLambdaSQSTrigger wires the reval Lambda to the revalidation queue
// with batching, a small batching window, and reserved concurrency caps.
// The DLQ is enforced upstream on the queue itself (RedrivePolicy), so we
// rely on SQS for poison-message handling rather than Lambda's OnFailure.
func (p *AWSProvider) ensureLambdaSQSTrigger(
	ctx context.Context, client *lambda.Client, functionName, queueArn string,
) error {
	return p.ensureLambdaSQSTriggerWith(ctx, client, functionName, queueArn, revalTriggerRetryDelay)
}

// ensureLambdaSQSTriggerWith does the work of ensureLambdaSQSTrigger with an
// injectable client and retry delay.
func (p *AWSProvider) ensureLambdaSQSTriggerWith(
	ctx context.Context,
	client revalidationTriggerAPI,
	functionName, queueArn string,
	retryDelay time.Duration,
) error {
	p.log.Info("Ensuring SQS trigger for %s...", functionName)

	err := p.applyReservedConcurrency(ctx, client, functionName, revalReservedConcurrency)
	if err != nil {
		p.log.Warn("Failed to set reserved concurrency on %s (non-fatal): %v", functionName, err)
	}

	listOutput, err := client.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{
		FunctionName: aws.String(functionName),
	})
	if err != nil {
		return fmt.Errorf("failed to list event source mappings: %w", err)
	}

	found := false

	for i := range listOutput.EventSourceMappings {
		mapping := &listOutput.EventSourceMappings[i]
		if aws.ToString(mapping.EventSourceArn) == queueArn {
			found = true

			continue
		}

		// The env-less queue every environment shared: this function must not
		// consume another environment's revalidations any more.
		p.log.Info("Removing the old SQS trigger %s from %s...", aws.ToString(mapping.EventSourceArn), functionName)

		_, delErr := client.DeleteEventSourceMapping(ctx, &lambda.DeleteEventSourceMappingInput{UUID: mapping.UUID})
		if delErr != nil {
			p.log.Warn("Could not remove the old SQS trigger %s: %v", aws.ToString(mapping.UUID), delErr)
		}
	}

	if found {
		p.verboseLog("  SQS trigger already exists.")

		return nil
	}

	return p.createSQSEventSourceMapping(ctx, client, functionName, queueArn, retryDelay)
}

// createSQSEventSourceMapping creates the SQS→Lambda mapping, retrying while
// the error looks like IAM permissions that have not propagated yet.
func (p *AWSProvider) createSQSEventSourceMapping(
	ctx context.Context,
	client revalidationTriggerAPI,
	functionName, queueArn string,
	retryDelay time.Duration,
) error {
	var createErr error

	for attempt := 1; attempt <= revalTriggerMaxAttempts; attempt++ {
		_, createErr = client.CreateEventSourceMapping(ctx, &lambda.CreateEventSourceMappingInput{
			FunctionName:                   aws.String(functionName),
			EventSourceArn:                 aws.String(queueArn),
			BatchSize:                      aws.Int32(revalTriggerBatchSize),
			MaximumBatchingWindowInSeconds: aws.Int32(revalTriggerBatchWindowSeconds),
			Enabled:                        aws.Bool(true),
		})
		if createErr == nil {
			p.log.Info("SQS trigger created successfully for %s.", functionName)

			return nil
		}

		if !strings.Contains(createErr.Error(), "InvalidParameterValueException") {
			break // non-IAM-propagation error.
		}

		p.verboseLog("Waiting for IAM permissions to propagate for SQS trigger (attempt %d/%d)...",
			attempt, revalTriggerMaxAttempts)
		time.Sleep(retryDelay)
	}

	return fmt.Errorf("failed to create event source mapping after retries: %w", createErr)
}

// applyReservedConcurrency caps the function's concurrent executions so a
// revalidation burst can't starve the main request Lambda for account-wide
// concurrency.
func (p *AWSProvider) applyReservedConcurrency(
	ctx context.Context, client revalidationTriggerAPI, functionName string, value int32,
) error {
	_, err := client.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{
		FunctionName:                 aws.String(functionName),
		ReservedConcurrentExecutions: aws.Int32(value),
	})
	if err != nil {
		if _, ok := errors.AsType[*lambdatypes.ResourceNotFoundException](err); ok {
			return nil // function not yet created — DeployCompute will retry.
		}

		return fmt.Errorf("put reserved concurrency on %s: %w", functionName, err)
	}

	p.verboseLog("  Reserved concurrency on %s set to %d", functionName, value)

	return nil
}
