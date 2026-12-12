package aws

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"
)

const (
	// awsCloudFrontServiceCode is CloudFront's code in Service Quotas.
	awsCloudFrontServiceCode = "cloudfront"
	// awsCloudFrontDistributionQuotaCode is the Service Quotas code of
	// "Web distributions per AWS account".
	awsCloudFrontDistributionQuotaCode = "L-24B04930"
	// awsCloudFrontQuotaRegion is where Service Quotas keeps CloudFront's
	// quotas: CloudFront is global and is managed from us-east-1.
	awsCloudFrontQuotaRegion = "us-east-1"
)

// serviceQuotaReader is the part of the Service Quotas client the
// CloudFront quota check uses.
type serviceQuotaReader interface {
	GetServiceQuota(
		ctx context.Context, params *servicequotas.GetServiceQuotaInput, optFns ...func(*servicequotas.Options),
	) (*servicequotas.GetServiceQuotaOutput, error)
	GetAWSDefaultServiceQuota(
		ctx context.Context, params *servicequotas.GetAWSDefaultServiceQuotaInput,
		optFns ...func(*servicequotas.Options),
	) (*servicequotas.GetAWSDefaultServiceQuotaOutput, error)
}

// countCloudFrontDistributions counts every distribution in the account,
// across all ListDistributions pages (one page holds at most 100).
func countCloudFrontDistributions(ctx context.Context, client cloudfront.ListDistributionsAPIClient) (int32, error) {
	pager := cloudfront.NewListDistributionsPaginator(client, &cloudfront.ListDistributionsInput{},
		func(o *cloudfront.ListDistributionsPaginatorOptions) { o.StopOnDuplicateToken = true })

	var count int32

	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return 0, fmt.Errorf("list distributions: %w", err)
		}

		if page.DistributionList != nil {
			count += aws.ToInt32(page.DistributionList.Quantity)
		}
	}

	return count, nil
}

// cloudFrontDistributionLimit is the account's distribution limit: the
// applied quota (which includes any increase), else the AWS default, else
// the documented default when Service Quotas can't be read (no
// servicequotas:GetServiceQuota permission, say).
func (p *AWSProvider) cloudFrontDistributionLimit(ctx context.Context, client serviceQuotaReader) int32 {
	applied, appliedErr := client.GetServiceQuota(ctx, &servicequotas.GetServiceQuotaInput{
		ServiceCode: aws.String(awsCloudFrontServiceCode),
		QuotaCode:   aws.String(awsCloudFrontDistributionQuotaCode),
		ContextId:   nil,
	})
	if appliedErr == nil {
		limit, ok := quotaLimit(applied.Quota)
		if ok {
			return limit
		}
	}

	def, defErr := client.GetAWSDefaultServiceQuota(ctx, &servicequotas.GetAWSDefaultServiceQuotaInput{
		ServiceCode: aws.String(awsCloudFrontServiceCode),
		QuotaCode:   aws.String(awsCloudFrontDistributionQuotaCode),
	})
	if defErr == nil {
		limit, ok := quotaLimit(def.Quota)
		if ok {
			return limit
		}
	}

	p.log.Debug("Could not read the CloudFront distribution quota from Service Quotas (%v); assuming %d",
		errors.Join(appliedErr, defErr), awsCloudFrontDistributionQuota)

	return awsCloudFrontDistributionQuota
}

// quotaLimit is a Service Quotas value as a distribution count. A missing
// or non-positive value is not a usable limit.
func quotaLimit(quota *sqtypes.ServiceQuota) (int32, bool) {
	if quota == nil || quota.Value == nil || *quota.Value < 1 {
		return 0, false
	}

	return int32(min(*quota.Value, math.MaxInt32)), true
}

// serviceQuotasClient is a Service Quotas client for CloudFront's region.
func (p *AWSProvider) serviceQuotasClient() *servicequotas.Client {
	return servicequotas.NewFromConfig(p.cfg, func(o *servicequotas.Options) { o.Region = awsCloudFrontQuotaRegion })
}
