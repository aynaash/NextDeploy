package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

const (
	// iamExecutionRoleName is the shared Lambda execution role NextDeploy
	// manages for every app in the account.
	iamExecutionRoleName = "nextdeploy-serverless-role"
	// iamScopedPolicyName is the inline policy attached to that role.
	iamScopedPolicyName = "nextdeploy-scoped-access"
	// iamPolicyLanguageVersion is the IAM policy grammar version.
	iamPolicyLanguageVersion = "2012-10-17"
	// iamEffectAllow is the only effect our policies use.
	iamEffectAllow = "Allow"
	// iamLambdaBasicExecutionPolicyARN grants CloudWatch Logs access.
	iamLambdaBasicExecutionPolicyARN = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
	// iamActionS3GetObject and iamActionS3ListBucket are the read-only S3
	// actions the Lambda functions need on the asset bucket.
	iamActionS3GetObject  = "s3:GetObject"
	iamActionS3ListBucket = "s3:ListBucket"
)

// iamPolicyDocument is an IAM policy. Fields are declared in alphabetical
// order of their JSON names so the encoding matches the map-based documents
// this code used to marshal byte for byte.
type iamPolicyDocument struct {
	Statement []iamPolicyStatement `json:"Statement"`
	Version   string               `json:"Version"`
}

// iamPolicyStatement is one statement. Action and Resource hold either a
// string or a []string, as IAM allows both.
type iamPolicyStatement struct {
	Action    any                 `json:"Action"`
	Effect    string              `json:"Effect"`
	Principal *iamPolicyPrincipal `json:"Principal,omitempty"`
	Resource  any                 `json:"Resource,omitempty"`
}

// iamPolicyPrincipal names the AWS service allowed to assume a role.
type iamPolicyPrincipal struct {
	Service string `json:"Service"`
}

func (p *AWSProvider) ensureExecutionRoleExists(ctx context.Context) (string, error) {
	client := iam.NewFromConfig(p.cfg)
	roleName := iamExecutionRoleName

	p.log.Info("Checking for IAM execution role: %s...", roleName)

	roleArn, err := p.findOrCreateExecutionRole(ctx, client, roleName)
	if err != nil {
		return "", err
	}

	p.log.Info("Attaching managed policies to role %s...", roleName)

	for _, policyArn := range []string{iamLambdaBasicExecutionPolicyARN} {
		_, err = client.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
			RoleName:  aws.String(roleName),
			PolicyArn: aws.String(policyArn),
		})
		if err != nil {
			p.log.Warn("Failed to attach policy %s: %v", policyArn, err)
		}
	}

	inlinePolicyJSON, err := iamScopedAccessPolicyJSON(p.accountID)
	if err != nil {
		return "", err
	}

	_, err = client.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName:       aws.String(roleName),
		PolicyName:     aws.String(iamScopedPolicyName),
		PolicyDocument: aws.String(inlinePolicyJSON),
	})
	if err != nil {
		p.log.Warn("Failed to attach scoped inline policy: %v", err)
	}

	p.log.Info("IAM role ready: %s", roleArn)

	return roleArn, nil
}

// findOrCreateExecutionRole returns the ARN of roleName, creating the role
// with a Lambda trust policy when it does not exist yet.
func (p *AWSProvider) findOrCreateExecutionRole(
	ctx context.Context,
	client *iam.Client,
	roleName string,
) (string, error) {
	getOutput, err := client.GetRole(ctx, &iam.GetRoleInput{
		RoleName: aws.String(roleName),
	})
	if err == nil {
		roleArn := aws.ToString(getOutput.Role.Arn)
		p.log.Info("IAM execution role found: %s, verifying policies...", roleArn)

		return roleArn, nil
	}

	if _, ok := errors.AsType[*iamtypes.NoSuchEntityException](err); !ok {
		return "", fmt.Errorf("failed to check for IAM role: %w", err)
	}

	p.log.Info("IAM role %s not found, creating one...", roleName)

	policyJSON, err := iamLambdaTrustPolicyJSON()
	if err != nil {
		return "", err
	}

	createOutput, err := client.CreateRole(ctx, &iam.CreateRoleInput{
		RoleName:                 aws.String(roleName),
		AssumeRolePolicyDocument: aws.String(policyJSON),
		Description:              aws.String("Managed by NextDeploy for Serverless Lambda execution"),
	})
	if err != nil {
		return "", fmt.Errorf("failed to create IAM role: %w", err)
	}

	return aws.ToString(createOutput.Role.Arn), nil
}

// iamLambdaTrustPolicyJSON lets the Lambda service assume the role.
func iamLambdaTrustPolicyJSON() (string, error) {
	return marshalIAMPolicy(iamPolicyDocument{
		Version: iamPolicyLanguageVersion,
		Statement: []iamPolicyStatement{
			{
				Effect:    iamEffectAllow,
				Principal: &iamPolicyPrincipal{Service: "lambda.amazonaws.com"},
				Action:    "sts:AssumeRole",
				Resource:  nil,
			},
		},
	})
}

// iamScopedAccessPolicyJSON builds the inline policy for the execution role.
//
// Bucket names follow the pattern produced by getS3BucketName:
//
//	nextdeploy-{app}-{env}-assets-{accountID}
//
// so the resource ARN must wildcard the {app}-{env}-assets segment in the
// middle and pin the account ID as the suffix. The previous pattern
// (`nextdeploy-{accountID}-*`) never matched any real bucket and silently
// 403'd every S3 read from imgopt and the revalidator.
func iamScopedAccessPolicyJSON(accountID string) (string, error) {
	return marshalIAMPolicy(iamPolicyDocument{
		Version: iamPolicyLanguageVersion,
		Statement: []iamPolicyStatement{
			{
				Effect:    iamEffectAllow,
				Principal: nil,
				Action:    []string{iamActionS3GetObject, iamActionS3ListBucket},
				Resource: []string{
					"arn:aws:s3:::nextdeploy-*-" + accountID,
					fmt.Sprintf("arn:aws:s3:::nextdeploy-*-%s/*", accountID),
				},
			},
			{
				Effect:    iamEffectAllow,
				Principal: nil,
				Action: []string{
					"secretsmanager:GetSecretValue",
					"secretsmanager:DescribeSecret",
				},
				Resource: fmt.Sprintf("arn:aws:secretsmanager:*:%s:secret:nextdeploy/*", accountID),
			},
			{
				Effect:    iamEffectAllow,
				Principal: nil,
				Action: []string{
					"sqs:ReceiveMessage",
					"sqs:DeleteMessage",
					"sqs:GetQueueAttributes",
					"sqs:SendMessage",
				},
				Resource: fmt.Sprintf("arn:aws:sqs:*:%s:nextdeploy-*", accountID),
			},
			{
				Effect:    iamEffectAllow,
				Principal: nil,
				Action:    []string{"cloudfront:CreateInvalidation"},
				Resource:  "*",
			},
		},
	})
}

func marshalIAMPolicy(doc iamPolicyDocument) (string, error) {
	encoded, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("encode IAM policy: %w", err)
	}

	return string(encoded), nil
}
