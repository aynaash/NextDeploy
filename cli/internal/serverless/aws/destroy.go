package aws

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwltypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"
)

// destroyAuxiliaryResources removes what a deploy creates besides the main
// function, buckets, distribution and secret: the image optimizer and
// revalidator functions (and the revalidator's SQS trigger), the
// revalidation queue and its DLQ, the functions' log groups and the error
// alarm. Each step is best-effort, like the rest of Destroy. The env-less
// queue every environment once shared is left alone: other environments
// may still use it.
func (p *AWSProvider) destroyAuxiliaryResources(ctx context.Context, functionName, appName, environment string) {
	lambdaClient := lambda.NewFromConfig(p.cfg)
	revalName := revalidatorName(functionName)

	p.destroyEventSourceMappings(ctx, lambdaClient, revalName)
	p.destroyLambdaFunction(ctx, imageOptimizerName(functionName))
	p.destroyLambdaFunction(ctx, revalName)

	sqsClient := sqs.NewFromConfig(p.cfg)
	p.destroyQueue(ctx, sqsClient, revalidationQueueName(appName, environment))
	p.destroyQueue(ctx, sqsClient, revalidationDLQName(appName, environment))

	logsClient := cloudwatchlogs.NewFromConfig(p.cfg)
	for _, name := range []string{functionName, imageOptimizerName(functionName), revalName} {
		p.destroyLogGroup(ctx, logsClient, lambdaLogGroupName(name))
	}

	p.destroyErrorAlarm(ctx, cloudwatch.NewFromConfig(p.cfg), errorAlarmName(functionName))
}

// destroyEventSourceMappings deletes the function's event source mappings:
// DeleteFunction leaves them behind.
func (p *AWSProvider) destroyEventSourceMappings(ctx context.Context, client *lambda.Client, functionName string) {
	out, err := client.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{
		FunctionName: aws.String(functionName),
	})
	if err != nil {
		p.verboseLog("  Could not list the event source mappings of %s: %v", functionName, err)

		return
	}

	for i := range out.EventSourceMappings {
		uuid := out.EventSourceMappings[i].UUID
		p.log.Info("Deleting the SQS trigger %s of %s...", aws.ToString(uuid), functionName)

		_, delErr := client.DeleteEventSourceMapping(ctx, &lambda.DeleteEventSourceMappingInput{UUID: uuid})
		if delErr != nil {
			p.log.Warn("Failed to delete the SQS trigger %s: %v", aws.ToString(uuid), delErr)
		}
	}
}

// destroyQueue deletes an SQS queue by name.
func (p *AWSProvider) destroyQueue(ctx context.Context, client *sqs.Client, queueName string) {
	urlOut, err := client.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(queueName)})
	if err != nil {
		if isSQSQueueMissing(err) {
			p.verboseLog("  SQS queue %s not found.", queueName)
		} else {
			p.log.Warn("Failed to look up SQS queue %s: %v", queueName, err)
		}

		return
	}

	p.log.Info("Deleting SQS queue: %s...", queueName)

	_, err = client.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: urlOut.QueueUrl})
	if err != nil {
		p.log.Warn("Failed to delete SQS queue %s: %v", queueName, err)
	}
}

// destroyLogGroup deletes a CloudWatch log group.
func (p *AWSProvider) destroyLogGroup(ctx context.Context, client *cloudwatchlogs.Client, logGroupName string) {
	_, err := client.DeleteLogGroup(ctx, &cloudwatchlogs.DeleteLogGroupInput{LogGroupName: aws.String(logGroupName)})
	if err == nil {
		p.log.Info("Deleted log group %s.", logGroupName)

		return
	}

	if _, ok := errors.AsType[*cwltypes.ResourceNotFoundException](err); ok {
		p.verboseLog("  Log group %s not found.", logGroupName)

		return
	}

	p.log.Warn("Failed to delete log group %s: %v", logGroupName, err)
}

// destroyErrorAlarm deletes the function's CloudWatch alarm. DeleteAlarms
// succeeds for a name that does not exist.
func (p *AWSProvider) destroyErrorAlarm(ctx context.Context, client *cloudwatch.Client, alarmName string) {
	_, err := client.DeleteAlarms(ctx, &cloudwatch.DeleteAlarmsInput{AlarmNames: []string{alarmName}})
	if err != nil {
		p.log.Warn("Failed to delete CloudWatch alarm %s: %v", alarmName, err)
	}
}

// isSQSQueueMissing reports whether err says the queue does not exist: the
// typed error, or the query-compatible code SQS also sends.
func isSQSQueueMissing(err error) bool {
	if _, ok := errors.AsType[*sqstypes.QueueDoesNotExist](err); ok {
		return true
	}

	apiErr, ok := errors.AsType[smithy.APIError](err)

	return ok && (apiErr.ErrorCode() == "AWS.SimpleQueueService.NonExistentQueue" ||
		apiErr.ErrorCode() == "QueueDoesNotExist")
}
