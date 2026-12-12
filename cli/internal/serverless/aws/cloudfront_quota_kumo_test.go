//go:build kumo

// CloudFront quota check against kumo. Run with: mage testKumo, or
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
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
)

// kumoCreateDistributions creates count minimal distributions.
func kumoCreateDistributions(t *testing.T, client *cloudfront.Client, count int) {
	t.Helper()

	run := strconv.FormatInt(time.Now().UnixNano(), 36)

	for idx := range count {
		_, err := client.CreateDistribution(t.Context(), &cloudfront.CreateDistributionInput{
			DistributionConfig: &cftypes.DistributionConfig{
				CallerReference: aws.String("nd-quota-" + run + "-" + strconv.Itoa(idx)),
				Comment:         aws.String("nextdeploy quota kumo test"),
				Enabled:         aws.Bool(true),
				Origins: &cftypes.Origins{Quantity: aws.Int32(1), Items: []cftypes.Origin{{
					Id:         aws.String("origin"),
					DomainName: aws.String("example.com"),
					CustomOriginConfig: &cftypes.CustomOriginConfig{
						HTTPPort:             aws.Int32(80),
						HTTPSPort:            aws.Int32(443),
						OriginProtocolPolicy: cftypes.OriginProtocolPolicyHttpsOnly,
					},
				}}},
				DefaultCacheBehavior: &cftypes.DefaultCacheBehavior{
					TargetOriginId:       aws.String("origin"),
					ViewerProtocolPolicy: cftypes.ViewerProtocolPolicyRedirectToHttps,
				},
			},
		})
		if err != nil {
			t.Fatalf("create distribution %d: %v", idx, err)
		}
	}
}

// TestKumoCloudFrontQuotaCountsEveryPage creates 150 distributions (two
// ListDistributions pages) and checks they are all counted, then fills the
// account to the default limit and checks the guard trips. The first-page
// count it replaces saw at most 100 and never tripped.
func TestKumoCloudFrontQuotaCountsEveryPage(t *testing.T) {
	prov := kumoProvider(t)
	client := cloudfront.NewFromConfig(prov.cfg)

	before, err := countCloudFrontDistributions(t.Context(), client)
	if err != nil {
		t.Fatalf("count before: %v", err)
	}

	kumoCreateDistributions(t, client, 150)

	got, err := countCloudFrontDistributions(t.Context(), client)
	if err != nil || got != before+150 {
		t.Fatalf("count = %d, %v; want %d", got, err, before+150)
	}

	// kumo's Service Quotas does not model CloudFront, so the limit falls
	// back to the documented default.
	if limit := prov.cloudFrontDistributionLimit(t.Context(), prov.serviceQuotasClient()); limit != awsCloudFrontDistributionQuota {
		t.Fatalf("limit = %d, want fallback %d", limit, awsCloudFrontDistributionQuota)
	}

	if missing := int(awsCloudFrontDistributionQuota) - int(got); missing > 0 {
		kumoCreateDistributions(t, client, missing)
	}

	err = prov.CheckServiceQuotas(t.Context())
	if !errors.Is(err, errAWSCloudFrontQuotaReached) {
		t.Fatalf("CheckServiceQuotas at the limit = %v, want errAWSCloudFrontQuotaReached", err)
	}
}
