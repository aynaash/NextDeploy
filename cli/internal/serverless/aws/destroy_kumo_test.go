//go:build kumo

// Destroy against kumo. Run with: mage testKumo, or
//
//	KUMO_ENDPOINT=http://localhost:4566 go test -tags=kumo ./cli/internal/serverless/aws/ -run Kumo
//
// No AWS account or credentials are involved.

package aws

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"

	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
)

// kumoCreateFunction creates a bare function from the kumo code object.
func kumoCreateFunction(t *testing.T, client *lambda.Client, name string) {
	t.Helper()

	_, err := client.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name),
		Role:         aws.String(kumoRole),
		Runtime:      lambdatypes.Runtime(cfgtypes.LatestLambdaNodeRuntime),
		Handler:      aws.String("index.handler"),
		Code:         &lambdatypes.FunctionCode{S3Bucket: aws.String(kumoBucket), S3Key: aws.String(kumoKey)},
	})
	if err != nil {
		t.Fatalf("create function %s: %v", name, err)
	}
}

// kumoFunctionExists reports whether the function is still there.
func kumoFunctionExists(t *testing.T, client *lambda.Client, name string) bool {
	t.Helper()

	_, err := client.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(name)})
	if err == nil {
		return true
	}

	if _, ok := errors.AsType[*lambdatypes.ResourceNotFoundException](err); ok {
		return false
	}

	t.Fatalf("get function %s: %v", name, err)

	return false
}

// Destroy used to remove only the main function, distributions, buckets and
// secret. The imgopt and reval functions (with the reval SQS trigger), both
// revalidation queues, the log groups and the error alarm stayed behind,
// still billed, and the trigger kept consuming the queue.
func TestKumoDestroyRemovesAuxiliaryResources(t *testing.T) {
	prov := kumoProvider(t)
	kumoUploadCode(t, prov)

	appCfg := new(cfgtypes.NextDeployConfig)
	appCfg.App.Name = "kd" + strconv.FormatInt(time.Now().UnixNano(), 36)
	appCfg.App.Environment = "production"
	appCfg.Serverless = newTestServerlessConfig()

	functionName := prov.getLambdaFunctionName(appCfg)
	names := []string{functionName, imageOptimizerName(functionName), revalidatorName(functionName)}
	lambdaClient := lambda.NewFromConfig(prov.cfg)

	for _, name := range names {
		kumoCreateFunction(t, lambdaClient, name)
	}

	queueURL, queueARN, err := prov.ensureRevalidationQueueExists(t.Context(), appCfg.App.Name, appCfg.App.Environment)
	if err != nil || queueURL == "" {
		t.Fatalf("ensure queues: %q, %v", queueURL, err)
	}

	err = prov.createSQSEventSourceMapping(t.Context(), lambdaClient, revalidatorName(functionName), queueARN, 0)
	if err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	err = prov.ensureLogGroupExists(t.Context(), functionName)
	if err != nil {
		t.Fatalf("log group: %v", err)
	}

	// kumo rejects metric-math alarms (it requires MetricName), so the alarm
	// is created here with a plain metric under the same name.
	_, err = cloudwatch.NewFromConfig(prov.cfg).PutMetricAlarm(t.Context(), &cloudwatch.PutMetricAlarmInput{
		AlarmName:          aws.String(errorAlarmName(functionName)),
		MetricName:         aws.String("Errors"),
		Namespace:          aws.String("AWS/Lambda"),
		Statistic:          cwtypes.StatisticSum,
		Period:             aws.Int32(lambdaErrorAlarmPeriodSeconds),
		EvaluationPeriods:  aws.Int32(1),
		Threshold:          aws.Float64(1),
		ComparisonOperator: cwtypes.ComparisonOperatorGreaterThanThreshold,
	})
	if err != nil {
		t.Fatalf("alarm: %v", err)
	}

	err = prov.Destroy(t.Context(), appCfg)
	if err != nil {
		t.Fatalf("destroy: %v", err)
	}

	for _, name := range names {
		if kumoFunctionExists(t, lambdaClient, name) {
			t.Errorf("function %s survived destroy", name)
		}
	}

	mappings, err := lambdaClient.ListEventSourceMappings(t.Context(), &lambda.ListEventSourceMappingsInput{
		EventSourceArn: aws.String(queueARN),
	})
	if err != nil {
		t.Fatalf("list mappings: %v", err)
	}

	if len(mappings.EventSourceMappings) != 0 {
		t.Errorf("SQS trigger survived destroy: %+v", mappings.EventSourceMappings)
	}

	sqsClient := sqs.NewFromConfig(prov.cfg)

	for _, queue := range []string{
		revalidationQueueName(appCfg.App.Name, appCfg.App.Environment),
		revalidationDLQName(appCfg.App.Name, appCfg.App.Environment),
	} {
		_, getErr := sqsClient.GetQueueUrl(t.Context(), &sqs.GetQueueUrlInput{QueueName: aws.String(queue)})
		if !isSQSQueueMissing(getErr) {
			t.Errorf("queue %s survived destroy (err = %v)", queue, getErr)
		}
	}

	groups, err := cloudwatchlogs.NewFromConfig(prov.cfg).DescribeLogGroups(t.Context(),
		&cloudwatchlogs.DescribeLogGroupsInput{LogGroupNamePrefix: aws.String(lambdaLogGroupName(functionName))})
	if err != nil {
		t.Fatalf("describe log groups: %v", err)
	}

	if len(groups.LogGroups) != 0 {
		t.Errorf("log groups survived destroy: %d", len(groups.LogGroups))
	}

	alarms, err := cloudwatch.NewFromConfig(prov.cfg).DescribeAlarms(t.Context(),
		&cloudwatch.DescribeAlarmsInput{AlarmNames: []string{errorAlarmName(functionName)}})
	if err != nil {
		t.Fatalf("describe alarms: %v", err)
	}

	if len(alarms.MetricAlarms) != 0 {
		t.Error("alarm survived destroy")
	}
}
