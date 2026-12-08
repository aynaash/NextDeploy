package aws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

const (
	// Before NextDeploy gave each app and environment its own role, every
	// app shared nextdeploy-serverless-role. Deploys move their functions off
	// it; it is left in place (other apps may still use it).
	// iamRoleNamePrefix starts every per-app role name.
	iamRoleNamePrefix = "nextdeploy-"
	// iamMaxRoleNameLength is IAM's limit on role names.
	iamMaxRoleNameLength = 64
	// iamRoleNameHashLength is how many hex digits of a hash replace the end
	// of a role name that would be too long.
	iamRoleNameHashLength = 8
	// iamScopedPolicyName is the inline policy attached to that role.
	iamScopedPolicyName = "nextdeploy-scoped-access"
	// iamPolicyLanguageVersion is the IAM policy grammar version.
	iamPolicyLanguageVersion = "2012-10-17"
	// iamEffectAllow is the only effect our policies use.
	iamEffectAllow = "Allow"
	// iamLambdaBasicExecutionPolicyARN grants CloudWatch Logs access.
	iamLambdaBasicExecutionPolicyARN = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
	// iamActionS3GetObject is the only S3 action the functions need.
	iamActionS3GetObject = "s3:GetObject"
	// isrTagMapKey is the revalidator's tag map in the assets bucket.
	isrTagMapKey = "isr-tag-map.json"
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

// appRoleScope is everything the per-app execution role may touch: one
// app and environment's secret, assets bucket, revalidation queue and
// distribution. Empty queueName / distributionID leave those statements out.
type appRoleScope struct {
	functionName string
	region       string
	accountID    string
	// configStore is the app's Secrets Manager secret name.
	configStore    string
	assetsBucket   string
	queueName      string
	distributionID string
}

// appRoleName is the execution role for one app and environment:
// nextdeploy-<app>-<env>, shortened with a hash past IAM's 64 characters.
func appRoleName(functionName string) string {
	name := iamRoleNamePrefix + functionName
	if len(name) <= iamMaxRoleNameLength {
		return name
	}

	sum := sha256.Sum256([]byte(name))
	keep := iamMaxRoleNameLength - iamRoleNameHashLength - 1

	return name[:keep] + "-" + hex.EncodeToString(sum[:])[:iamRoleNameHashLength]
}

// ensureExecutionRoleExists creates or updates the execution role for one
// app and environment and returns its ARN. Every call rewrites the inline
// policy, so a scope that grew (the distribution ID after the first deploy)
// is applied.
func (p *AWSProvider) ensureExecutionRoleExists(ctx context.Context, scope *appRoleScope) (string, error) {
	client := iam.NewFromConfig(p.cfg)
	roleName := appRoleName(scope.functionName)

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

	inlinePolicyJSON, err := iamScopedAccessPolicyJSON(scope)
	if err != nil {
		return "", err
	}

	_, err = client.PutRolePolicy(ctx, &iam.PutRolePolicyInput{
		RoleName:       aws.String(roleName),
		PolicyName:     aws.String(iamScopedPolicyName),
		PolicyDocument: aws.String(inlinePolicyJSON),
	})
	if err != nil {
		return "", fmt.Errorf("attach the scoped inline policy to %s: %w", roleName, err)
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
		Description:              aws.String("Managed by NextDeploy: Lambda execution role for " + roleName),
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

// iamScopedAccessPolicyJSON builds the inline policy for one app and
// environment's role. It replaces the old account-wide grant (every
// nextdeploy/* secret, every nextdeploy-* bucket including the deploy zips,
// every queue, invalidation on every distribution) with exactly:
//   - s3:GetObject on the assets bucket's /_next/static/* (imgopt) and
//     isr-tag-map.json (revalidator); no ListBucket, no deploy zips;
//   - the app's own secret (Secrets Manager appends a 6-character suffix);
//   - its own revalidation queue;
//   - CreateInvalidation on its own distribution.
func iamScopedAccessPolicyJSON(scope *appRoleScope) (string, error) {
	region := scope.region
	if region == "" {
		region = "*"
	}

	statements := []iamPolicyStatement{
		{
			Effect:    iamEffectAllow,
			Principal: nil,
			Action:    []string{iamActionS3GetObject},
			Resource: []string{
				fmt.Sprintf("arn:aws:s3:::%s/_next/static/*", scope.assetsBucket),
				fmt.Sprintf("arn:aws:s3:::%s/%s", scope.assetsBucket, isrTagMapKey),
			},
		},
		{
			Effect:    iamEffectAllow,
			Principal: nil,
			Action:    []string{"secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"},
			// AWS appends a 6-character random suffix to every secret ARN;
			// "??????" prevents env prefixes like "prod" from matching "prod-preview".
			Resource: fmt.Sprintf(
				"arn:aws:secretsmanager:%s:%s:secret:%s-??????", region, scope.accountID, scope.configStore,
			),
		},
	}

	if scope.queueName != "" {
		statements = append(statements, iamPolicyStatement{
			Effect:    iamEffectAllow,
			Principal: nil,
			Action: []string{
				"sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:SendMessage",
			},
			Resource: fmt.Sprintf("arn:aws:sqs:%s:%s:%s", region, scope.accountID, scope.queueName),
		})
	}

	if scope.distributionID != "" {
		statements = append(statements, iamPolicyStatement{
			Effect:    iamEffectAllow,
			Principal: nil,
			Action:    []string{"cloudfront:CreateInvalidation"},
			Resource:  fmt.Sprintf("arn:aws:cloudfront::%s:distribution/%s", scope.accountID, scope.distributionID),
		})
	}

	return marshalIAMPolicy(iamPolicyDocument{Version: iamPolicyLanguageVersion, Statement: statements})
}

func marshalIAMPolicy(doc iamPolicyDocument) (string, error) {
	encoded, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("encode IAM policy: %w", err)
	}

	return string(encoded), nil
}
