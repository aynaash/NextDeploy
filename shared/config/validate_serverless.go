package config

import (
	"regexp"
	"strings"
)

// snsTopicARN matches arn:<partition>:sns:<region>:<12-digit account>:<topic>.
// Topic names are 1-256 letters, digits, hyphens and underscores; FIFO topics
// end in .fifo, but CloudWatch alarms cannot notify them, so they are refused.
var snsTopicARN = regexp.MustCompile(
	`^arn:(aws|aws-cn|aws-us-gov):sns:([a-z]{2}(?:-[a-z]+)+-[0-9]+):[0-9]{12}:[A-Za-z0-9_-]{1,256}$`)

// ValidateServerlessConfig checks the serverless keys that are plain values
// rather than a Cloudflare block. A nil config is valid.
func ValidateServerlessConfig(serverless *ServerlessConfig) error {
	if serverless == nil {
		return nil
	}

	return ValidateAlarmTopicARN(serverless.AlarmSNSTopicARN)
}

// ValidateAlarmTopicARN accepts an empty value or an SNS topic ARN whose
// partition matches its region: aws-cn for cn-* regions, aws-us-gov for
// us-gov-* regions, aws for the rest.
func ValidateAlarmTopicARN(arn string) error {
	if arn == "" {
		return nil
	}

	match := snsTopicARN.FindStringSubmatch(arn)
	if match == nil {
		return newConfigError(ErrInvalidAlarmTopicARN,
			"%s serverless.alarm_sns_topic_arn %q is not an SNS topic ARN: "+
				"use arn:aws:sns:<region>:<account id>:<topic name>, as `aws sns list-topics` prints it",
			EmojiWarning, arn)
	}

	partition, region := match[1], match[2]
	if partition != regionPartition(region) {
		return newConfigError(ErrInvalidAlarmTopicARN,
			"%s serverless.alarm_sns_topic_arn %q names region %s, which is in partition %s, not %s",
			EmojiWarning, arn, region, regionPartition(region), partition)
	}

	return nil
}

// regionPartition is the AWS partition a region belongs to.
func regionPartition(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "aws-cn"
	case strings.HasPrefix(region, "us-gov-"):
		return "aws-us-gov"
	default:
		return "aws"
	}
}
