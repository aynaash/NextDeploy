//go:build kumo

// The error alarm's SNS actions against kumo. Run with: mage testKumo, or
//
//	KUMO_ENDPOINT=http://localhost:4566 go test -tags=kumo ./cli/internal/serverless/aws/ -run Kumo
//
// No AWS account or credentials are involved.

package aws

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
)

// kumoPutAlarm puts the alarm ship would put for topic. kumo rejects
// metric-math alarms (it requires MetricName), so the error-rate expression
// is swapped for the plain Errors metric; everything else, actions included,
// is what lambdaErrorRateAlarmInput builds.
func kumoPutAlarm(t *testing.T, client *cloudwatch.Client, functionName, topic string) cwtypes.MetricAlarm {
	t.Helper()

	input := lambdaErrorRateAlarmInput(functionName, topic)
	input.Metrics = nil
	input.MetricName = aws.String("Errors")
	input.Namespace = aws.String("AWS/Lambda")
	input.Statistic = cwtypes.StatisticSum
	input.Period = aws.Int32(lambdaErrorAlarmPeriodSeconds)

	_, err := client.PutMetricAlarm(t.Context(), input)
	if err != nil {
		t.Fatalf("put alarm: %v", err)
	}

	out, err := client.DescribeAlarms(t.Context(), &cloudwatch.DescribeAlarmsInput{
		AlarmNames: []string{errorAlarmName(functionName)},
	})
	if err != nil || len(out.MetricAlarms) != 1 {
		t.Fatalf("describe alarm: %v (%d alarms)", err, len(out.MetricAlarms))
	}

	return out.MetricAlarms[0]
}

// The alarm used to have no actions, so it fired and told no one. With
// serverless.alarm_sns_topic_arn unset it still has none; set, it notifies
// the topic; a later deploy with another topic moves it there, and one
// without the key clears it.
func TestKumoErrorAlarmNotifiesTopic(t *testing.T) {
	prov := kumoProvider(t)
	client := cloudwatch.NewFromConfig(prov.cfg)
	functionName := "ka" + strconv.FormatInt(time.Now().UnixNano(), 36)

	const (
		first  = "arn:aws:sns:us-east-1:000000000000:alerts"
		second = "arn:aws:sns:us-east-1:000000000000:pager"
	)

	for _, step := range []struct {
		name, topic string
		want        []string
	}{
		{name: "unset", topic: "", want: nil},
		{name: "set", topic: first, want: []string{first}},
		{name: "changed", topic: second, want: []string{second}},
		{name: "removed", topic: "", want: nil},
	} {
		alarm := kumoPutAlarm(t, client, functionName, step.topic)

		if !slices.Equal(alarm.AlarmActions, step.want) || !slices.Equal(alarm.OKActions, step.want) {
			t.Errorf("%s: alarm actions = %v, ok actions = %v, want %v",
				step.name, alarm.AlarmActions, alarm.OKActions, step.want)
		}
	}
}
