package aws

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"
)

var errFakeQuota = errors.New("fake quota failure")

// pagedDistributions serves sizes[i] distributions on page i, chained by
// NextMarker the way CloudFront pages (at most 100 per page).
type pagedDistributions struct {
	sizes []int32
	calls int
}

func (f *pagedDistributions) ListDistributions(
	_ context.Context, params *cloudfront.ListDistributionsInput, _ ...func(*cloudfront.Options),
) (*cloudfront.ListDistributionsOutput, error) {
	f.calls++

	index := 0

	if marker := aws.ToString(params.Marker); marker != "" {
		parsed, err := strconv.Atoi(marker)
		if err != nil {
			return nil, fmt.Errorf("fake marker %q: %w", marker, err)
		}

		index = parsed
	}

	list := &cftypes.DistributionList{Quantity: aws.Int32(f.sizes[index]), IsTruncated: aws.Bool(false)}
	if index+1 < len(f.sizes) {
		list.IsTruncated = aws.Bool(true)
		list.NextMarker = aws.String(strconv.Itoa(index + 1))
	}

	return &cloudfront.ListDistributionsOutput{DistributionList: list}, nil
}

// fakeQuotas answers Service Quotas reads; a nil value is an error.
type fakeQuotas struct {
	applied, awsDefault *float64
	calls               []string
}

func (f *fakeQuotas) GetServiceQuota(
	_ context.Context, params *servicequotas.GetServiceQuotaInput, _ ...func(*servicequotas.Options),
) (*servicequotas.GetServiceQuotaOutput, error) {
	f.calls = append(f.calls, aws.ToString(params.ServiceCode)+"/"+aws.ToString(params.QuotaCode))
	if f.applied == nil {
		return nil, errFakeQuota
	}

	return &servicequotas.GetServiceQuotaOutput{Quota: &sqtypes.ServiceQuota{Value: f.applied}}, nil
}

func (f *fakeQuotas) GetAWSDefaultServiceQuota(
	_ context.Context, _ *servicequotas.GetAWSDefaultServiceQuotaInput, _ ...func(*servicequotas.Options),
) (*servicequotas.GetAWSDefaultServiceQuotaOutput, error) {
	f.calls = append(f.calls, "default")
	if f.awsDefault == nil {
		return nil, errFakeQuota
	}

	return &servicequotas.GetAWSDefaultServiceQuotaOutput{Quota: &sqtypes.ServiceQuota{Value: f.awsDefault}}, nil
}

func TestCountCloudFrontDistributionsAllPages(t *testing.T) {
	t.Parallel()

	lister := &pagedDistributions{sizes: []int32{100, 50}, calls: 0}

	got, err := countCloudFrontDistributions(t.Context(), lister)
	if err != nil || got != 150 || lister.calls != 2 {
		t.Fatalf("count = %d, %v after %d calls; want 150 over 2 pages", got, err, lister.calls)
	}
}

func TestCloudFrontDistributionLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		quotas   *fakeQuotas
		want     int32
		wantCall int
	}{
		{"applied quota wins", &fakeQuotas{applied: aws.Float64(500), awsDefault: aws.Float64(200), calls: nil}, 500, 1},
		{"default when no applied value", &fakeQuotas{applied: nil, awsDefault: aws.Float64(250), calls: nil}, 250, 2},
		{"zero applied value is ignored", &fakeQuotas{applied: aws.Float64(0), awsDefault: aws.Float64(210), calls: nil}, 210, 2},
		{"constant when unreadable", &fakeQuotas{applied: nil, awsDefault: nil, calls: nil}, awsCloudFrontDistributionQuota, 2},
		{"huge value is clamped", &fakeQuotas{applied: aws.Float64(1e12), awsDefault: nil, calls: nil}, math.MaxInt32, 1},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			prov := newFakeAWSEndpoint(t).provider()

			got := prov.cloudFrontDistributionLimit(t.Context(), testCase.quotas)
			if got != testCase.want || len(testCase.quotas.calls) != testCase.wantCall {
				t.Fatalf("limit = %d after %v, want %d after %d calls", got, testCase.quotas.calls, testCase.want, testCase.wantCall)
			}

			if testCase.quotas.calls[0] != "cloudfront/L-24B04930" {
				t.Fatalf("asked for %q", testCase.quotas.calls[0])
			}
		})
	}
}

func TestCheckCloudFrontQuota(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		sizes   []int32
		quota   *float64
		reached bool
	}{
		// 150 on two pages is under the default 200; the old first-page
		// count saw 100.
		{"150 over two pages, default quota", []int32{100, 50}, nil, false},
		// 250 over three pages reaches the default 200; the old check saw
		// only 100 and passed.
		{"250 over three pages, default quota", []int32{100, 100, 50}, nil, true},
		// A raised quota of 500 means 250 is fine; the old hardcoded 200
		// would have warned.
		{"250 under a raised quota", []int32{100, 100, 50}, aws.Float64(500), false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			prov := newFakeAWSEndpoint(t).provider()

			err := prov.checkCloudFrontQuota(t.Context(), &pagedDistributions{sizes: testCase.sizes, calls: 0},
				&fakeQuotas{applied: testCase.quota, awsDefault: nil, calls: nil})
			if errors.Is(err, errAWSCloudFrontQuotaReached) != testCase.reached {
				t.Fatalf("err = %v, want reached=%v", err, testCase.reached)
			}
		})
	}
}

func TestCheckServiceQuotasReadsServiceQuotas(t *testing.T) {
	t.Parallel()

	endpoint := newFakeAWSEndpoint(t)
	endpoint.sequence("GET "+cloudFrontAPIPrefix, xmlResponse(distributionListXML(250, "")))
	endpoint.sequence("GetServiceQuota", jsonResponse(`{"Quota":{"QuotaCode":"L-24B04930","Value":300}}`))

	err := endpoint.provider().CheckServiceQuotas(t.Context())
	if err != nil {
		t.Fatalf("250 under an applied quota of 300 must pass: %v", err)
	}

	calls := endpoint.calls("GetServiceQuota")
	if len(calls) != 1 || !strings.Contains(calls[0].Body, `"QuotaCode":"L-24B04930"`) {
		t.Fatalf("GetServiceQuota calls = %+v", calls)
	}
}

func TestServiceQuotasClientRegion(t *testing.T) {
	t.Parallel()

	prov := newFakeAWSEndpoint(t).provider()
	prov.cfg.Region = "eu-west-1"

	if got := prov.serviceQuotasClient().Options().Region; got != awsCloudFrontQuotaRegion {
		t.Fatalf("region = %q, want %q", got, awsCloudFrontQuotaRegion)
	}
}
