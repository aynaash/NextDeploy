//go:build kumo

// Lambda runtime tests against kumo, a local AWS emulator
// (github.com/sivchari/kumo). Run with: mage testKumo, or
//
//	KUMO_ENDPOINT=http://localhost:4566 go test -tags=kumo ./cli/internal/serverless/aws/ -run Kumo
//
// No AWS account or credentials are involved.

package aws

import (
	"bytes"
	"io"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	cfgtypes "github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	kumoRole   = "arn:aws:iam::000000000000:role/nextdeploy-kumo"
	kumoBucket = "nextdeploy-kumo-code"
	kumoKey    = "bridge.zip"
)

func kumoProvider(t *testing.T) *AWSProvider {
	t.Helper()

	endpoint := os.Getenv("KUMO_ENDPOINT")
	if endpoint == "" {
		t.Skip("KUMO_ENDPOINT not set; start kumo and export KUMO_ENDPOINT (mage testKumo does both)")
	}

	prov := NewAWSProvider(false)
	prov.log.SetOutput(io.Discard)
	prov.cfg = aws.Config{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint: aws.String(endpoint),
	}
	prov.accountID = "000000000000"

	return prov
}

// kumoUploadCode puts a minimal bridge zip where mainLambdaCreateInput points.
func kumoUploadCode(t *testing.T, prov *AWSProvider) {
	t.Helper()

	client := s3.NewFromConfig(prov.cfg, func(o *s3.Options) { o.UsePathStyle = true })

	_, err := client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(kumoBucket)})
	if err != nil {
		t.Logf("create bucket (may already exist): %v", err)
	}

	_, err = client.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(kumoBucket),
		Key:    aws.String(kumoKey),
		Body:   bytes.NewReader(emptyZip()),
	})
	if err != nil {
		t.Fatalf("put code: %v", err)
	}
}

// emptyZip is a valid zip archive with no entries: kumo stores the code
// without running it, so the contents do not matter here.
func emptyZip() []byte {
	const endOfCentralDirectoryLen = 22

	out := make([]byte, endOfCentralDirectoryLen)
	copy(out, "PK\x05\x06")

	return out
}

func kumoRuntimeOf(t *testing.T, client *lambda.Client, name string) lambdatypes.Runtime {
	t.Helper()

	out, err := client.GetFunctionConfiguration(t.Context(), &lambda.GetFunctionConfigurationInput{
		FunctionName: aws.String(name),
	})
	if err != nil {
		t.Fatalf("get function configuration: %v", err)
	}

	return out.Runtime
}

// TestKumoRedeployMovesExistingFunctionToConfiguredRuntime is the bug from the
// field: a function created on nodejs20.x stayed there forever because only
// CreateFunction set Runtime. A redeploy through the real update path must
// move it to the default (latest) runtime.
func TestKumoRedeployMovesExistingFunctionToConfiguredRuntime(t *testing.T) {
	prov := kumoProvider(t)
	kumoUploadCode(t, prov)
	client := lambda.NewFromConfig(prov.cfg)
	name := "nextdeploy-kumo-" + strconv.FormatInt(time.Now().UnixNano(), 10)

	oldCfg := newTestServerlessConfig()
	oldCfg.Runtime = string(lambdatypes.RuntimeNodejs20x)

	createIn := prov.mainLambdaCreateInput(name, "shop", kumoRole, oldCfg, kumoBucket, kumoKey)

	err := prov.createMainLambda(t.Context(), client, createIn, oldCfg, lambdaRetryPolicy{attempts: 1, delay: 0})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if got := kumoRuntimeOf(t, client, name); got != lambdatypes.RuntimeNodejs20x {
		t.Fatalf("precondition: created on %q, want nodejs20.x", got)
	}

	// Redeploy with no runtime configured: the default must be applied.
	appCfg := new(cfgtypes.NextDeployConfig)
	appCfg.App.Name = "shop"
	appCfg.App.Environment = "production"
	appCfg.Serverless = newTestServerlessConfig()

	mainCfg := prov.mainLambdaConfigFor(appCfg, name, testEdge(""))

	err = prov.configureMainLambda(t.Context(), client, &mainCfg, lambdaRetryPolicy{attempts: 1, delay: 0})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}

	if got := kumoRuntimeOf(t, client, name); got != lambdatypes.Runtime(cfgtypes.LatestLambdaNodeRuntime) {
		t.Errorf("after redeploy runtime = %q, want %q", got, cfgtypes.LatestLambdaNodeRuntime)
	}

	// An explicit older runtime is applied as configured (deploy warns about it).
	appCfg.Serverless.Runtime = string(lambdatypes.RuntimeNodejs24x)
	mainCfg = prov.mainLambdaConfigFor(appCfg, name, testEdge(""))

	err = prov.configureMainLambda(t.Context(), client, &mainCfg, lambdaRetryPolicy{attempts: 1, delay: 0})
	if err != nil {
		t.Fatalf("configure explicit: %v", err)
	}

	if got := kumoRuntimeOf(t, client, name); got != lambdatypes.RuntimeNodejs24x {
		t.Errorf("explicit runtime = %q, want nodejs24.x", got)
	}
}
