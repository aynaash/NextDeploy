package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAlarmTopicARN(t *testing.T) {
	t.Parallel()

	for _, valid := range []string{
		"",
		"arn:aws:sns:us-east-1:123456789012:alerts",
		"arn:aws:sns:ap-southeast-2:123456789012:prod_lambda-errors",
		"arn:aws-cn:sns:cn-north-1:123456789012:alerts",
		"arn:aws-us-gov:sns:us-gov-west-1:123456789012:alerts",
	} {
		err := ValidateAlarmTopicARN(valid)
		if err != nil {
			t.Errorf("ValidateAlarmTopicARN(%q) = %v, want nil", valid, err)
		}
	}

	for _, bad := range []string{
		"alerts",
		"arn:aws:sqs:us-east-1:123456789012:alerts",
		"arn:aws:sns:us-east-1:12345:alerts",
		"arn:aws:sns:us-east-1:123456789012:",
		"arn:aws:sns:us-east-1:123456789012:alerts:3f1c-subscription",
		"arn:aws:sns:us-east-1:123456789012:alerts.fifo",
		"arn:aws:sns::123456789012:alerts",
		"arn:azure:sns:us-east-1:123456789012:alerts",
		"arn:aws:sns:cn-north-1:123456789012:alerts",
		"arn:aws-cn:sns:us-east-1:123456789012:alerts",
		"arn:aws:sns:us-gov-west-1:123456789012:alerts",
		" arn:aws:sns:us-east-1:123456789012:alerts",
	} {
		err := ValidateAlarmTopicARN(bad)
		if !errors.Is(err, ErrInvalidAlarmTopicARN) {
			t.Fatalf("ValidateAlarmTopicARN(%q) = %v, want ErrInvalidAlarmTopicARN", bad, err)
		}

		if !strings.Contains(err.Error(), "serverless.alarm_sns_topic_arn") {
			t.Errorf("error %q does not name the key", err)
		}
	}

	if ValidateServerlessConfig(nil) != nil {
		t.Error("nil serverless config is valid")
	}
}

func TestLoadReadsAlarmTopicARN(t *testing.T) {
	t.Parallel()

	const arn = "arn:aws:sns:us-east-1:123456789012:alerts"

	dir := t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\nserverless:\n  provider: aws\n  alarm_sns_topic_arn: "+arn+"\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Serverless.AlarmSNSTopicARN != arn {
		t.Errorf("alarm_sns_topic_arn = %q", cfg.Serverless.AlarmSNSTopicARN)
	}

	dir = t.TempDir()
	writeConfigFile(t, dir, "app:\n  name: demo-app\nserverless:\n  provider: aws\n  alarm_sns_topic_arn: alerts\n")

	_, err = LoadFromPath(filepath.Join(dir, ConfigFile))
	if !errors.Is(err, ErrInvalidAlarmTopicARN) {
		t.Fatalf("load with a bad ARN = %v, want ErrInvalidAlarmTopicARN", err)
	}
}
