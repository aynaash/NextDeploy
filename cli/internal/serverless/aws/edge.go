package aws

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// originSecretBytes is the size of a generated origin secret, before hex.
const originSecretBytes = 32

// errNoAppRole means a function was about to be created before
// prepareAppRole ran.
var errNoAppRole = errors.New("no execution role for this app: prepareAppRole must run first")

// edgeDeployment is what deployEdge set up for the rest of DeployCompute.
type edgeDeployment struct {
	queueURL         string
	queueARN         string
	distributionID   string
	cloudFrontDomain string
	originSecret     string
	imgOptURL        string
	// secretPending: the distribution existed without the origin secret, so
	// imgopt gets it only after CloudFront deployed the header.
	secretPending bool
	// keepLambdaOAC: a Function URL still had AWS_IAM auth, so the Lambda
	// OAC stays until finishOriginAccess switched it to NONE.
	keepLambdaOAC bool
}

// optionalString is nil for "", so an unset value leaves the field alone.
func optionalString(value string) *string {
	if value == "" {
		return nil
	}

	return aws.String(value)
}

// newOriginSecret returns a random origin secret.
func newOriginSecret() (string, error) {
	buf := make([]byte, originSecretBytes)

	_, err := rand.Read(buf)
	if err != nil {
		return "", fmt.Errorf("generate origin secret: %w", err)
	}

	return hex.EncodeToString(buf), nil
}

// managedDistributionID is the app's distribution: the configured one, or
// the one NextDeploy manages for its bucket, or "".
func (p *AWSProvider) managedDistributionID(ctx context.Context, appCfg *cfgtypes.NextDeployConfig) string {
	distID := configuredDistributionID(appCfg)
	if distID != "" {
		return distID
	}

	callerRef := "nextdeploy-" + strings.ToLower(p.getS3BucketName(appCfg))

	return p.findDistributionIDByComment(ctx, cloudfront.NewFromConfig(p.cfg), callerRef)
}

// originSecretFor returns the app's origin secret: the one its distribution
// already sends to the Lambda origin (stable across deploys), or a new one.
// pending is true when an existing distribution does not send it yet, so it
// must deploy the header before anything starts requiring it.
func (p *AWSProvider) originSecretFor(
	ctx context.Context, appCfg *cfgtypes.NextDeployConfig,
) (secret string, pending bool, err error) {
	distID := p.managedDistributionID(ctx, appCfg)
	if distID != "" {
		out, getErr := cloudfront.NewFromConfig(p.cfg).GetDistributionConfig(ctx,
			&cloudfront.GetDistributionConfigInput{Id: aws.String(distID)})
		if getErr == nil {
			secret = originSecretOf(out.DistributionConfig)
		}

		if secret != "" {
			return secret, false, nil
		}
	}

	secret, err = newOriginSecret()

	return secret, distID != "", err
}

// deployEdge sets up what the Lambda serves behind, before its new code goes
// live: the revalidation queue, the image optimizer and the distribution with
// the origin secret header. When an existing distribution is gaining the
// header it waits until CloudFront deployed it, since the new bridge refuses
// requests without it.
func (p *AWSProvider) deployEdge(
	ctx context.Context,
	client *lambda.Client,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	functionName, mainURL string,
) (*edgeDeployment, error) {
	p.log.Info("Ensuring Auxiliary Lambdas exist (ISR: %v, ImgOpt: %v)...",
		appCfg.Serverless.IsrRevalidation, appCfg.Serverless.ImageOptimization)

	edge := &edgeDeployment{
		queueURL: "", queueARN: "", distributionID: "", cloudFrontDomain: "", originSecret: "", imgOptURL: "",
		secretPending: false, keepLambdaOAC: false,
	}
	edge.queueURL, edge.queueARN = p.ensureRevalidationQueueFor(ctx, appCfg)

	secret, pending, err := p.originSecretFor(ctx, appCfg)
	if err != nil {
		return nil, err
	}

	edge.originSecret, edge.secretPending = secret, pending

	imgOptSecret := secret
	if pending {
		imgOptSecret = ""
	}

	edge.imgOptURL = p.deployImageOptimizer(ctx, client, appCfg, meta, functionName, mainURL, imgOptSecret)
	edge.keepLambdaOAC = p.functionURLUsesIAM(ctx, client, functionName) ||
		(edge.imgOptURL != "" && p.functionURLUsesIAM(ctx, client, imageOptimizerName(functionName)))

	opts := &distributionOptions{
		originSecret: secret, keepLambdaOAC: edge.keepLambdaOAC, staticOnly: false, userCSP: userDefinedCSP(meta),
	}

	edge.distributionID, err = p.deployCloudFrontForLambda(ctx, appCfg, meta, opts, mainURL, edge.imgOptURL)
	if err != nil {
		return nil, err
	}

	if pending {
		p.log.Info("Waiting for CloudFront to send the origin secret before the new code requires it...")

		err = p.waitForCloudFrontDeployed(ctx, cloudfront.NewFromConfig(p.cfg), edge.distributionID)
		if err != nil {
			return nil, fmt.Errorf("CloudFront did not deploy the origin secret header: %w", err)
		}
	}

	edge.cloudFrontDomain = p.logDistributionDomain(ctx, edge.distributionID)

	return edge, nil
}

// finishOriginAccess runs once the main function requires the origin
// secret: imgopt gets the secret (if it was pending), both Function URLs move
// to auth type NONE with public invoke, and the Lambda OAC is dropped from
// the distribution.
func (p *AWSProvider) finishOriginAccess(
	ctx context.Context,
	client *lambda.Client,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	edge *edgeDeployment,
) error {
	functionName := p.getLambdaFunctionName(appCfg)
	imgOptName := imageOptimizerName(functionName)

	if edge.imgOptURL != "" && edge.secretPending {
		err := p.setImageOptimizerSecret(ctx, client, appCfg, meta, functionName, edge)
		if err != nil {
			return err
		}
	}

	err := p.openFunctionURL(ctx, client, functionName)
	if err != nil {
		return err
	}

	if edge.imgOptURL != "" {
		err = p.openFunctionURL(ctx, client, imgOptName)
		if err != nil {
			return err
		}
	}

	if !edge.keepLambdaOAC {
		return nil
	}

	p.log.Info("Removing CloudFront's Lambda OAC (the Function URLs now check the origin secret)...")

	opts := &distributionOptions{
		originSecret: edge.originSecret, keepLambdaOAC: false, staticOnly: false, userCSP: userDefinedCSP(meta),
	}

	_, err = p.ensureCloudFrontDistributionExists(ctx, opts, p.getS3BucketName(appCfg),
		p.functionURLOf(ctx, client, functionName), edge.imgOptURL, deploymentDomain(appCfg, meta))
	if err != nil {
		return fmt.Errorf("drop the Lambda OAC from CloudFront: %w", err)
	}

	return nil
}

// setImageOptimizerSecret gives imgopt the origin secret once CloudFront
// sends it.
func (p *AWSProvider) setImageOptimizerSecret(
	ctx context.Context,
	client *lambda.Client,
	appCfg *cfgtypes.NextDeployConfig,
	meta *nextcore.NextCorePayload,
	functionName string,
	edge *edgeDeployment,
) error {
	envVars, err := p.imageOptimizerEnv(appCfg, meta, p.functionURLOf(ctx, client, functionName), edge.originSecret)
	if err != nil {
		return err
	}

	_, err = client.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(imageOptimizerName(functionName)),
		Environment:  &lambdatypes.Environment{Variables: envVars},
	})
	if err != nil {
		return fmt.Errorf("give the image optimizer its origin secret: %w", err)
	}

	waitErr := p.waitForLambdaStable(ctx, client, imageOptimizerName(functionName))
	if waitErr != nil {
		p.log.Warn("Image optimizer did not stabilize after its env update: %v", waitErr)
	}

	return nil
}

// functionURLOf is the function's URL, or "" if it cannot be read.
func (p *AWSProvider) functionURLOf(ctx context.Context, client *lambda.Client, functionName string) string {
	out, err := client.GetFunctionUrlConfig(ctx, &lambda.GetFunctionUrlConfigInput{
		FunctionName: aws.String(functionName),
	})
	if err != nil {
		p.verboseLog("  Could not read the Function URL of %s: %v", functionName, err)

		return ""
	}

	return aws.ToString(out.FunctionUrl)
}

// appRoleScopeFor is the scope of the app's execution role as far as it is
// known before CloudFront: the distribution ID is the configured one, if any.
func (p *AWSProvider) appRoleScopeFor(appCfg *cfgtypes.NextDeployConfig, functionName string) *appRoleScope {
	scope := &appRoleScope{
		functionName:   functionName,
		region:         p.cfg.Region,
		accountID:      p.accountID,
		configStore:    p.secretName(appCfg.App.Name),
		assetsBucket:   p.getS3BucketName(appCfg),
		queueName:      "",
		distributionID: configuredDistributionID(appCfg),
	}

	if appCfg.Serverless != nil && appCfg.Serverless.IsrRevalidation {
		scope.queueName = revalidationQueueName(appCfg.App.Name, appCfg.App.Environment)
	}

	return scope
}

// prepareAppRole ensures the app's own execution role and remembers its
// ARN for every function this deploy creates or updates. A user-supplied
// role (serverless.iam_role) still runs the main function; the auxiliary
// functions use the app role.
func (p *AWSProvider) prepareAppRole(
	ctx context.Context, appCfg *cfgtypes.NextDeployConfig, functionName string,
) error {
	p.appRole = p.appRoleScopeFor(appCfg, functionName)

	roleARN, err := p.ensureExecutionRoleExists(ctx, p.appRole)
	if err != nil {
		return fmt.Errorf("execution role for %s: %w", functionName, err)
	}

	p.appRoleARN = roleARN

	if !usesManagedExecutionRole(appCfg.Serverless) {
		p.mainRoleOverride = true
	}

	return nil
}

// refreshAppRoleScope rewrites the role policy once the distribution ID is
// known (first deploy), so invalidation is scoped to it. Best-effort.
func (p *AWSProvider) refreshAppRoleScope(ctx context.Context, distributionID string) {
	if p.appRole == nil || p.appRole.distributionID == distributionID {
		return
	}

	p.appRole.distributionID = distributionID

	_, err := p.ensureExecutionRoleExists(ctx, p.appRole)
	if err != nil {
		p.log.Warn("Could not scope the execution role to distribution %s: %v", distributionID, err)
	}
}
