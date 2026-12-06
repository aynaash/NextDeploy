package aws

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
)

var errStubCloudFrontFailure = errors.New("stub cloudfront failure")

// fakeCloudFrontClient is an in-memory implementation of every CloudFront
// consumer interface in cloudfront.go. Paged listings use the page index as
// the marker.
type fakeCloudFrontClient struct {
	cachePolicyPages     [][]cftypes.CachePolicySummary
	listCachePoliciesErr error
	createCachePolicyErr error
	createdCachePolicies []*cftypes.CachePolicyConfig

	originRequestPolicyPages [][]cftypes.OriginRequestPolicySummary
	listOriginRequestErr     error

	responseHeadersPolicies []cftypes.ResponseHeadersPolicySummary
	listResponseHeadersErr  error
	createResponseHeaderErr error
	createdResponseHeaders  int

	oacs         []cftypes.OriginAccessControlSummary
	listOACErr   error
	createOACErr error
	createdOACs  []string

	distributionPages [][]cftypes.DistributionSummary
	listDistErr       error

	distConfig    *cftypes.DistributionConfig
	getConfigErr  error
	updateErr     error
	updated       *cloudfront.UpdateDistributionInput
	createDistErr error
	created       *cloudfront.CreateDistributionInput

	distStatuses []string
	nilDistOnce  bool
	getDistErr   error
	getDistCalls int
	distDomain   string

	invalidationErr error
	invalidated     *cloudfront.CreateInvalidationInput
}

func newFakeCloudFrontClient() *fakeCloudFrontClient {
	return &fakeCloudFrontClient{
		cachePolicyPages:         nil,
		listCachePoliciesErr:     nil,
		createCachePolicyErr:     nil,
		createdCachePolicies:     nil,
		originRequestPolicyPages: nil,
		listOriginRequestErr:     nil,
		responseHeadersPolicies:  nil,
		listResponseHeadersErr:   nil,
		createResponseHeaderErr:  nil,
		createdResponseHeaders:   0,
		oacs:                     nil,
		listOACErr:               nil,
		createOACErr:             nil,
		createdOACs:              nil,
		distributionPages:        nil,
		listDistErr:              nil,
		distConfig:               nil,
		getConfigErr:             nil,
		updateErr:                nil,
		updated:                  nil,
		createDistErr:            nil,
		created:                  nil,
		distStatuses:             nil,
		nilDistOnce:              false,
		getDistErr:               nil,
		getDistCalls:             0,
		distDomain:               "",
		invalidationErr:          nil,
		invalidated:              nil,
	}
}

// fakePageIndex turns a marker into a page index and the next marker.
func fakePageIndex(marker *string, pages int) (index int, next *string, err error) {
	if marker != nil {
		index, err = strconv.Atoi(*marker)
		if err != nil {
			return 0, nil, fmt.Errorf("fake cloudfront: bad marker: %w", err)
		}
	}

	if index+1 < pages {
		next = aws.String(strconv.Itoa(index + 1))
	}

	return index, next, nil
}

func namedCachePolicy(policyID, name string) cftypes.CachePolicySummary {
	return cftypes.CachePolicySummary{
		Type: cftypes.CachePolicyTypeManaged,
		CachePolicy: &cftypes.CachePolicy{
			Id:                aws.String(policyID),
			CachePolicyConfig: &cftypes.CachePolicyConfig{Name: aws.String(name)},
		},
	}
}

func namedOriginRequestPolicy(policyID, name string) cftypes.OriginRequestPolicySummary {
	return cftypes.OriginRequestPolicySummary{
		Type: cftypes.OriginRequestPolicyTypeManaged,
		OriginRequestPolicy: &cftypes.OriginRequestPolicy{
			Id:                        aws.String(policyID),
			OriginRequestPolicyConfig: &cftypes.OriginRequestPolicyConfig{Name: aws.String(name)},
		},
	}
}

func namedResponseHeadersPolicy(policyID, name string) cftypes.ResponseHeadersPolicySummary {
	return cftypes.ResponseHeadersPolicySummary{
		Type: cftypes.ResponseHeadersPolicyTypeCustom,
		ResponseHeadersPolicy: &cftypes.ResponseHeadersPolicy{
			Id:                          aws.String(policyID),
			ResponseHeadersPolicyConfig: &cftypes.ResponseHeadersPolicyConfig{Name: aws.String(name)},
		},
	}
}

func (f *fakeCloudFrontClient) ListCachePolicies(
	_ context.Context, params *cloudfront.ListCachePoliciesInput, _ ...func(*cloudfront.Options),
) (*cloudfront.ListCachePoliciesOutput, error) {
	if f.listCachePoliciesErr != nil {
		return nil, f.listCachePoliciesErr
	}

	if f.cachePolicyPages == nil {
		return &cloudfront.ListCachePoliciesOutput{}, nil
	}

	index, next, err := fakePageIndex(params.Marker, len(f.cachePolicyPages))
	if err != nil {
		return nil, err
	}

	return &cloudfront.ListCachePoliciesOutput{CachePolicyList: &cftypes.CachePolicyList{
		Items:      f.cachePolicyPages[index],
		NextMarker: next,
	}}, nil
}

func (f *fakeCloudFrontClient) CreateCachePolicy(
	_ context.Context, params *cloudfront.CreateCachePolicyInput, _ ...func(*cloudfront.Options),
) (*cloudfront.CreateCachePolicyOutput, error) {
	f.createdCachePolicies = append(f.createdCachePolicies, params.CachePolicyConfig)
	if f.createCachePolicyErr != nil {
		return nil, f.createCachePolicyErr
	}

	return &cloudfront.CreateCachePolicyOutput{CachePolicy: &cftypes.CachePolicy{
		Id: aws.String("created-" + aws.ToString(params.CachePolicyConfig.Name)),
	}}, nil
}

func (f *fakeCloudFrontClient) ListOriginRequestPolicies(
	_ context.Context, params *cloudfront.ListOriginRequestPoliciesInput, _ ...func(*cloudfront.Options),
) (*cloudfront.ListOriginRequestPoliciesOutput, error) {
	if f.listOriginRequestErr != nil {
		return nil, f.listOriginRequestErr
	}

	if f.originRequestPolicyPages == nil {
		return &cloudfront.ListOriginRequestPoliciesOutput{}, nil
	}

	index, next, err := fakePageIndex(params.Marker, len(f.originRequestPolicyPages))
	if err != nil {
		return nil, err
	}

	return &cloudfront.ListOriginRequestPoliciesOutput{OriginRequestPolicyList: &cftypes.OriginRequestPolicyList{
		Items:      f.originRequestPolicyPages[index],
		NextMarker: next,
	}}, nil
}

func (f *fakeCloudFrontClient) ListResponseHeadersPolicies(
	_ context.Context, _ *cloudfront.ListResponseHeadersPoliciesInput, _ ...func(*cloudfront.Options),
) (*cloudfront.ListResponseHeadersPoliciesOutput, error) {
	if f.listResponseHeadersErr != nil {
		return nil, f.listResponseHeadersErr
	}

	return &cloudfront.ListResponseHeadersPoliciesOutput{ResponseHeadersPolicyList: &cftypes.ResponseHeadersPolicyList{
		Items: f.responseHeadersPolicies,
	}}, nil
}

func (f *fakeCloudFrontClient) CreateResponseHeadersPolicy(
	_ context.Context, params *cloudfront.CreateResponseHeadersPolicyInput, _ ...func(*cloudfront.Options),
) (*cloudfront.CreateResponseHeadersPolicyOutput, error) {
	f.createdResponseHeaders++
	if f.createResponseHeaderErr != nil {
		return nil, f.createResponseHeaderErr
	}

	return &cloudfront.CreateResponseHeadersPolicyOutput{ResponseHeadersPolicy: &cftypes.ResponseHeadersPolicy{
		Id: aws.String("created-" + aws.ToString(params.ResponseHeadersPolicyConfig.Name)),
	}}, nil
}

func (f *fakeCloudFrontClient) ListOriginAccessControls(
	_ context.Context, _ *cloudfront.ListOriginAccessControlsInput, _ ...func(*cloudfront.Options),
) (*cloudfront.ListOriginAccessControlsOutput, error) {
	if f.listOACErr != nil {
		return nil, f.listOACErr
	}

	return &cloudfront.ListOriginAccessControlsOutput{OriginAccessControlList: &cftypes.OriginAccessControlList{
		Items: f.oacs,
	}}, nil
}

func (f *fakeCloudFrontClient) CreateOriginAccessControl(
	_ context.Context, params *cloudfront.CreateOriginAccessControlInput, _ ...func(*cloudfront.Options),
) (*cloudfront.CreateOriginAccessControlOutput, error) {
	name := aws.ToString(params.OriginAccessControlConfig.Name)
	f.createdOACs = append(f.createdOACs, name)

	if f.createOACErr != nil {
		return nil, f.createOACErr
	}

	return &cloudfront.CreateOriginAccessControlOutput{OriginAccessControl: &cftypes.OriginAccessControl{
		Id: aws.String("created-" + name),
	}}, nil
}

func (f *fakeCloudFrontClient) ListDistributions(
	_ context.Context, params *cloudfront.ListDistributionsInput, _ ...func(*cloudfront.Options),
) (*cloudfront.ListDistributionsOutput, error) {
	if f.listDistErr != nil {
		return nil, f.listDistErr
	}

	if f.distributionPages == nil {
		return &cloudfront.ListDistributionsOutput{}, nil
	}

	index, next, err := fakePageIndex(params.Marker, len(f.distributionPages))
	if err != nil {
		return nil, err
	}

	return &cloudfront.ListDistributionsOutput{DistributionList: &cftypes.DistributionList{
		Items:      f.distributionPages[index],
		NextMarker: next,
	}}, nil
}

func (f *fakeCloudFrontClient) GetDistributionConfig(
	_ context.Context, _ *cloudfront.GetDistributionConfigInput, _ ...func(*cloudfront.Options),
) (*cloudfront.GetDistributionConfigOutput, error) {
	if f.getConfigErr != nil {
		return nil, f.getConfigErr
	}

	return &cloudfront.GetDistributionConfigOutput{DistributionConfig: f.distConfig, ETag: aws.String("etag-1")}, nil
}

func (f *fakeCloudFrontClient) UpdateDistribution(
	_ context.Context, params *cloudfront.UpdateDistributionInput, _ ...func(*cloudfront.Options),
) (*cloudfront.UpdateDistributionOutput, error) {
	f.updated = params
	if f.updateErr != nil {
		return nil, f.updateErr
	}

	return &cloudfront.UpdateDistributionOutput{}, nil
}

func (f *fakeCloudFrontClient) CreateDistribution(
	_ context.Context, params *cloudfront.CreateDistributionInput, _ ...func(*cloudfront.Options),
) (*cloudfront.CreateDistributionOutput, error) {
	f.created = params
	if f.createDistErr != nil {
		return nil, f.createDistErr
	}

	return &cloudfront.CreateDistributionOutput{Distribution: &cftypes.Distribution{
		Id:         aws.String("ENEWDIST12345"),
		DomainName: aws.String("dnew.cloudfront.net"),
	}}, nil
}

func (f *fakeCloudFrontClient) GetDistribution(
	_ context.Context, _ *cloudfront.GetDistributionInput, _ ...func(*cloudfront.Options),
) (*cloudfront.GetDistributionOutput, error) {
	f.getDistCalls++

	if f.getDistErr != nil {
		return nil, f.getDistErr
	}

	if f.nilDistOnce {
		f.nilDistOnce = false

		return &cloudfront.GetDistributionOutput{}, nil
	}

	dist := &cftypes.Distribution{DomainName: aws.String(f.distDomain)}
	if f.distDomain == "" {
		dist.DomainName = nil
	}

	if len(f.distStatuses) > 0 {
		dist.Status = aws.String(f.distStatuses[0])
		f.distStatuses = f.distStatuses[1:]
	}

	return &cloudfront.GetDistributionOutput{Distribution: dist}, nil
}

func (f *fakeCloudFrontClient) CreateInvalidation(
	_ context.Context, params *cloudfront.CreateInvalidationInput, _ ...func(*cloudfront.Options),
) (*cloudfront.CreateInvalidationOutput, error) {
	f.invalidated = params
	if f.invalidationErr != nil {
		return nil, f.invalidationErr
	}

	return &cloudfront.CreateInvalidationOutput{Invalidation: &cftypes.Invalidation{Id: aws.String("I1")}}, nil
}
