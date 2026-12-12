package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"

	"github.com/aynaash/nextdeploy/v2/cli/internal/dns"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
)

var errStubACMFailure = errors.New("stub acm failure")

// fakeACMClient is an in-memory acmCertificateAPI. ListCertificates serves
// pages in order; DescribeCertificate serves describeOutputs in order and
// repeats the last one.
type fakeACMClient struct {
	pages           [][]acmtypes.CertificateSummary
	listErr         error
	describeOutputs []*acm.DescribeCertificateOutput
	describeErr     error
	requestErr      error
	requestedInput  *acm.RequestCertificateInput
	describeCalls   int
}

func newFakeACMClient() *fakeACMClient {
	return &fakeACMClient{
		pages:           nil,
		listErr:         nil,
		describeOutputs: nil,
		describeErr:     nil,
		requestErr:      nil,
		requestedInput:  nil,
		describeCalls:   0,
	}
}

func (f *fakeACMClient) ListCertificates(
	_ context.Context, params *acm.ListCertificatesInput, _ ...func(*acm.Options),
) (*acm.ListCertificatesOutput, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}

	index := 0

	if params.NextToken != nil {
		parsed, err := strconv.Atoi(*params.NextToken)
		if err != nil {
			return nil, fmt.Errorf("fake acm: bad next token: %w", err)
		}

		index = parsed
	}

	out := &acm.ListCertificatesOutput{}
	if index < len(f.pages) {
		out.CertificateSummaryList = f.pages[index]
	}

	if index+1 < len(f.pages) {
		out.NextToken = aws.String(strconv.Itoa(index + 1))
	}

	return out, nil
}

func (f *fakeACMClient) DescribeCertificate(
	_ context.Context, _ *acm.DescribeCertificateInput, _ ...func(*acm.Options),
) (*acm.DescribeCertificateOutput, error) {
	f.describeCalls++

	if f.describeErr != nil {
		return nil, f.describeErr
	}

	if len(f.describeOutputs) == 0 {
		return &acm.DescribeCertificateOutput{}, nil
	}

	index := min(f.describeCalls-1, len(f.describeOutputs)-1)

	return f.describeOutputs[index], nil
}

func (f *fakeACMClient) RequestCertificate(
	_ context.Context, params *acm.RequestCertificateInput, _ ...func(*acm.Options),
) (*acm.RequestCertificateOutput, error) {
	f.requestedInput = params
	if f.requestErr != nil {
		return nil, f.requestErr
	}

	return &acm.RequestCertificateOutput{CertificateArn: aws.String("arn:new")}, nil
}

// acmDescribeWithStatus returns a certificate whose single validation
// option already carries its DNS record.
func acmDescribeWithStatus(status acmtypes.CertificateStatus) *acm.DescribeCertificateOutput {
	return acmDescribe(status, &acmtypes.ResourceRecord{
		Name:  aws.String("_abc.example.com."),
		Type:  acmtypes.RecordTypeCname,
		Value: aws.String("_xyz.acm-validations.aws."),
	})
}

// acmDescribeWithoutRecord returns a certificate whose validation option has
// no DNS record yet.
func acmDescribeWithoutRecord(status acmtypes.CertificateStatus) *acm.DescribeCertificateOutput {
	return acmDescribe(status, nil)
}

func acmDescribe(status acmtypes.CertificateStatus, record *acmtypes.ResourceRecord) *acm.DescribeCertificateOutput {
	return &acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{
		Status: status,
		DomainValidationOptions: []acmtypes.DomainValidation{
			{DomainName: aws.String("example.com"), ResourceRecord: record},
		},
	}}
}

func readDNSGuide(t *testing.T, dir string) string {
	t.Helper()

	content, err := readFileUnderRoot(dir, dns.GuidePath)
	if err != nil {
		t.Fatalf("read dns guide: %v", err)
	}

	return content
}

// readFileUnderRoot reads name inside dir through os.Root, so the path
// cannot escape the test's temp directory.
func readFileUnderRoot(dir, name string) (content string, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", dir, err)
	}

	defer func() {
		err = errors.Join(err, root.Close())
	}()

	data, err := root.ReadFile(name)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", name, err)
	}

	return string(data), nil
}

func TestNormalizeACMDomain(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"https://Example.com/": "example.com",
		"http://www.Foo.io":    "www.foo.io",
		"bar.dev":              "bar.dev",
		"*.Wild.dev":           "*.wild.dev",
	}

	for input, want := range tests {
		t.Run(input, func(t *testing.T) {
			t.Parallel()

			if got := normalizeACMDomain(input); got != want {
				t.Fatalf("normalizeACMDomain(%q) = %q, want %q", input, got, want)
			}
		})
	}
}

func TestACMSubjectAlternativeNames(t *testing.T) {
	t.Parallel()

	if got := acmSubjectAlternativeNames("example.com"); !slices.Equal(got, []string{"www.example.com"}) {
		t.Errorf("apex SANs = %v", got)
	}

	if got := acmSubjectAlternativeNames("example.co.uk"); !slices.Equal(got, []string{"www.example.co.uk"}) {
		t.Errorf("apex under a multi-label suffix SANs = %v", got)
	}

	// A subdomain must not get www.<subdomain>: nobody serves it, and ACM
	// keeps the certificate PENDING until that name is validated too.
	for _, domain := range []string{"app.example.com", "www.example.com", "shop.example.co.uk"} {
		if got := acmSubjectAlternativeNames(domain); got == nil || len(got) != 0 {
			t.Errorf("subdomain %s SANs = %#v, want empty non-nil slice", domain, got)
		}
	}

	got := acmSubjectAlternativeNames("*.example.com")
	if got == nil || len(got) != 0 {
		t.Errorf("wildcard SANs = %#v, want empty non-nil slice", got)
	}
}

func TestFindACMCertificateForDomain(t *testing.T) {
	t.Parallel()

	pages := [][]acmtypes.CertificateSummary{
		{{CertificateArn: aws.String("arn:other"), DomainName: aws.String("other.com")}},
		{
			{CertificateArn: aws.String("arn:nil-domain")},
			{
				CertificateArn:                  aws.String("arn:san"),
				DomainName:                      aws.String("main.com"),
				SubjectAlternativeNameSummaries: []string{"main.com", "www.example.com"},
			},
			{CertificateArn: aws.String("arn:primary"), DomainName: aws.String("example.com")},
		},
	}

	tests := []struct {
		domain string
		want   string
	}{
		{domain: "other.com", want: "arn:other"},
		{domain: "www.example.com", want: "arn:san"},
		{domain: "example.com", want: "arn:primary"},
		{domain: "missing.com", want: ""},
	}

	for _, testCase := range tests {
		t.Run(testCase.domain, func(t *testing.T) {
			t.Parallel()

			client := newFakeACMClient()
			client.pages = pages

			got, err := findACMCertificateForDomain(context.Background(), client, testCase.domain)
			if err != nil {
				t.Fatalf("findACMCertificateForDomain: %v", err)
			}

			if got != testCase.want {
				t.Fatalf("got %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestFindACMCertificateForDomainListError(t *testing.T) {
	t.Parallel()

	client := newFakeACMClient()
	client.listErr = errStubACMFailure

	_, err := findACMCertificateForDomain(context.Background(), client, "example.com")
	if !errors.Is(err, errStubACMFailure) || !strings.Contains(err.Error(), "failed to list ACM certificates") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureACMCertificateWithExistingCertificate(t *testing.T) {
	t.Parallel()

	client := newFakeACMClient()
	client.pages = [][]acmtypes.CertificateSummary{
		{{CertificateArn: aws.String("arn:existing"), DomainName: aws.String("example.com")}},
	}
	client.describeOutputs = []*acm.DescribeCertificateOutput{
		acmDescribeWithStatus(acmtypes.CertificateStatusIssued),
	}

	got, err := NewAWSProvider(false).ensureACMCertificateWith(
		context.Background(), client, "https://Example.com/", time.Millisecond)
	if err != nil {
		t.Fatalf("ensureACMCertificateWith: %v", err)
	}

	if got != "arn:existing" {
		t.Fatalf("got %q", got)
	}

	if client.requestedInput != nil {
		t.Fatal("must not request a new certificate when one exists")
	}
}

func TestEnsureACMCertificateWithRequestsAndWaitsForRecords(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	client := newFakeACMClient()
	client.describeOutputs = []*acm.DescribeCertificateOutput{
		acmDescribeWithoutRecord(acmtypes.CertificateStatusPendingValidation),
		acmDescribeWithStatus(acmtypes.CertificateStatusPendingValidation),
	}

	got, err := NewAWSProvider(false).ensureACMCertificateWith(
		context.Background(), client, "example.com", time.Millisecond)
	if err != nil {
		t.Fatalf("ensureACMCertificateWith: %v", err)
	}

	if got != "arn:new" {
		t.Fatalf("got %q, want arn:new", got)
	}

	if aws.ToString(client.requestedInput.DomainName) != "example.com" ||
		!slices.Equal(client.requestedInput.SubjectAlternativeNames, []string{"www.example.com"}) ||
		client.requestedInput.ValidationMethod != acmtypes.ValidationMethodDns {
		t.Fatalf("unexpected request: %+v", client.requestedInput)
	}

	// Two polls (records missing, then present) plus the final print.
	if client.describeCalls != 3 {
		t.Fatalf("DescribeCertificate calls = %d, want 3", client.describeCalls)
	}

	if guide := readDNSGuide(t, dir); !strings.Contains(guide, "_xyz.acm-validations.aws") {
		t.Fatalf("dns guide does not contain the validation record:\n%s", guide)
	}
}

func TestEnsureACMCertificateWithErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		setup   func(*fakeACMClient)
		wantMsg string
	}{
		{
			name:    "list fails",
			setup:   func(f *fakeACMClient) { f.listErr = errStubACMFailure },
			wantMsg: "failed to list ACM certificates",
		},
		{
			name:    "request fails",
			setup:   func(f *fakeACMClient) { f.requestErr = errStubACMFailure },
			wantMsg: "failed to request ACM certificate",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeACMClient()
			testCase.setup(client)

			_, err := NewAWSProvider(false).ensureACMCertificateWith(
				context.Background(), client, "example.com", time.Millisecond)
			if !errors.Is(err, errStubACMFailure) || !strings.Contains(err.Error(), testCase.wantMsg) {
				t.Fatalf("err = %v, want %q", err, testCase.wantMsg)
			}
		})
	}
}

func TestWaitForACMValidationRecordsGivesUpAfterMaxAttempts(t *testing.T) {
	t.Parallel()

	client := newFakeACMClient()
	client.describeOutputs = []*acm.DescribeCertificateOutput{
		acmDescribeWithoutRecord(acmtypes.CertificateStatusPendingValidation),
	}

	NewAWSProvider(false).waitForACMValidationRecords(context.Background(), client, "arn:x", time.Millisecond)

	if client.describeCalls != acmValidationPollAttempts {
		t.Fatalf("describe calls = %d, want %d", client.describeCalls, acmValidationPollAttempts)
	}
}

func TestWaitForACMValidationRecordsStopsOnCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := newFakeACMClient()
	NewAWSProvider(false).waitForACMValidationRecords(ctx, client, "arn:x", time.Hour)

	if client.describeCalls != 0 {
		t.Fatalf("describe calls = %d, want 0 after cancel", client.describeCalls)
	}
}

func TestPauseUnlessContextDone(t *testing.T) {
	t.Parallel()

	if !pauseUnlessContextDone(context.Background(), time.Millisecond) {
		t.Error("expected true when the delay elapses")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if pauseUnlessContextDone(ctx, time.Hour) {
		t.Error("expected false when the context is already canceled")
	}
}

func TestACMValidationRecordsReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		out  *acm.DescribeCertificateOutput
		err  error
		want bool
	}{
		{name: "error", out: nil, err: errStubACMFailure, want: false},
		{name: "nil certificate", out: &acm.DescribeCertificateOutput{}, err: nil, want: false},
		{
			name: "no options",
			out:  &acm.DescribeCertificateOutput{Certificate: &acmtypes.CertificateDetail{}},
			err:  nil,
			want: false,
		},
		{
			name: "record missing",
			out:  acmDescribeWithoutRecord(acmtypes.CertificateStatusPendingValidation),
			err:  nil,
			want: false,
		},
		{
			name: "record present",
			out:  acmDescribeWithStatus(acmtypes.CertificateStatusPendingValidation),
			err:  nil,
			want: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeACMClient()
			client.describeErr = testCase.err

			if testCase.out != nil {
				client.describeOutputs = []*acm.DescribeCertificateOutput{testCase.out}
			}

			if got := acmValidationRecordsReady(context.Background(), client, "arn:x"); got != testCase.want {
				t.Fatalf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestPrintDNSValidationRecordsWithCFWithoutGuide(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		out  *acm.DescribeCertificateOutput
		err  error
	}{
		{name: "describe fails", out: nil, err: errStubACMFailure},
		{name: "nil certificate", out: &acm.DescribeCertificateOutput{}, err: nil},
		{name: "issued without cloudfront", out: acmDescribeWithStatus(acmtypes.CertificateStatusIssued), err: nil},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeACMClient()
			client.describeErr = testCase.err

			if testCase.out != nil {
				client.describeOutputs = []*acm.DescribeCertificateOutput{testCase.out}
			}

			NewAWSProvider(false).printDNSValidationRecordsWithCF(
				context.Background(), client, "arn:x", "example.com", "")

			if client.describeCalls != 1 {
				t.Fatalf("describe calls = %d, want 1", client.describeCalls)
			}
		})
	}
}

func TestPrintDNSValidationRecordsWithCFWritesGuide(t *testing.T) {
	tests := []struct {
		name     string
		status   acmtypes.CertificateStatus
		cfDomain string
		want     string
	}{
		{
			name:     "issued points at cloudfront",
			status:   acmtypes.CertificateStatusIssued,
			cfDomain: "d111.cloudfront.net",
			want:     "d111.cloudfront.net",
		},
		{
			name:     "pending lists validation records",
			status:   acmtypes.CertificateStatusPendingValidation,
			cfDomain: "d222.cloudfront.net",
			want:     "_xyz.acm-validations.aws",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			client := newFakeACMClient()
			client.describeOutputs = []*acm.DescribeCertificateOutput{acmDescribeWithStatus(testCase.status)}

			NewAWSProvider(false).printDNSValidationRecordsWithCF(
				context.Background(), client, "arn:x", "example.com", testCase.cfDomain)

			if guide := readDNSGuide(t, dir); !strings.Contains(guide, testCase.want) {
				t.Fatalf("guide missing %q:\n%s", testCase.want, guide)
			}
		})
	}
}

func TestACMValidationRecords(t *testing.T) {
	t.Parallel()

	cert := &acmtypes.CertificateDetail{DomainValidationOptions: []acmtypes.DomainValidation{
		{DomainName: aws.String("example.com")},
		{
			DomainName: aws.String("www.example.com"),
			ResourceRecord: &acmtypes.ResourceRecord{
				Name:  aws.String("_a.www.example.com."),
				Type:  acmtypes.RecordTypeCname,
				Value: aws.String("_b.acm-validations.aws."),
			},
		},
	}}

	got := acmValidationRecords(cert)
	want := []dns.ValidationRecord{{
		Name:   "_a.www.example.com.",
		Value:  "_b.acm-validations.aws.",
		Domain: "www.example.com",
	}}

	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestIsZoneApexDomain(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		"localhost":        true,
		"example.com":      true,
		"www.example.com":  false,
		"a.b.example.com":  false,
		"example.co.uk":    true,
		"Example.COM.":     true,
		"shop.example.dev": false,
		"a.example.co.uk":  false,
	}

	for domain, want := range tests {
		t.Run(domain, func(t *testing.T) {
			t.Parallel()

			if got := isZoneApexDomain(domain); got != want {
				t.Fatalf("isZoneApexDomain(%q) = %v, want %v", domain, got, want)
			}
		})
	}
}

func TestACMIssuedCertificateNames(t *testing.T) {
	t.Parallel()

	client := newFakeACMClient()
	client.describeOutputs = []*acm.DescribeCertificateOutput{{Certificate: &acmtypes.CertificateDetail{
		DomainName:              aws.String("example.com"),
		SubjectAlternativeNames: []string{"example.com", "www.example.com"},
		Status:                  acmtypes.CertificateStatusIssued,
	}}}

	got := acmIssuedCertificateNames(context.Background(), client, "arn:x")
	if !slices.Contains(got, "example.com") || !slices.Contains(got, "www.example.com") {
		t.Fatalf("names = %v", got)
	}

	pending := newFakeACMClient()
	pending.describeOutputs = []*acm.DescribeCertificateOutput{
		acmDescribeWithStatus(acmtypes.CertificateStatusPendingValidation),
	}

	if pendingNames := acmIssuedCertificateNames(context.Background(), pending, "arn:x"); pendingNames != nil {
		t.Fatalf("pending certificate names = %v, want nil", pendingNames)
	}
}

func TestWriteDNSFileCloudFrontOnly(t *testing.T) {
	for _, domain := range []string{"example.com", "app.example.com"} {
		t.Run(domain, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)

			NewAWSProvider(false).writeDNSFileCloudFrontOnly(domain, "d333.cloudfront.net")

			if guide := readDNSGuide(t, dir); !strings.Contains(guide, "d333.cloudfront.net") {
				t.Fatalf("guide missing cloudfront host:\n%s", guide)
			}
		})
	}
}

func TestPrintDNSActionRequiredBanner(t *testing.T) {
	t.Chdir(t.TempDir())

	// Only checks that it runs without needing any AWS state.
	NewAWSProvider(false).printDNSActionRequiredBanner()
}

func TestACMCertificateIssued(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		out  *acm.DescribeCertificateOutput
		err  error
		want bool
	}{
		{name: "error", out: nil, err: errStubACMFailure, want: false},
		{name: "nil certificate", out: &acm.DescribeCertificateOutput{}, err: nil, want: false},
		{name: "pending", out: acmDescribeWithStatus(acmtypes.CertificateStatusPendingValidation), err: nil, want: false},
		{name: "issued", out: acmDescribeWithStatus(acmtypes.CertificateStatusIssued), err: nil, want: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := newFakeACMClient()
			client.describeErr = testCase.err

			if testCase.out != nil {
				client.describeOutputs = []*acm.DescribeCertificateOutput{testCase.out}
			}

			if got := acmCertificateIssued(context.Background(), client, "arn:x"); got != testCase.want {
				t.Fatalf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

// stubACMJSONHandler answers the ACM JSON protocol for ListCertificates and
// DescribeCertificate with one ISSUED certificate for example.com.
func stubACMJSONHandler(writer http.ResponseWriter, req *http.Request) {
	var body any

	switch req.Header.Get("X-Amz-Target") {
	case "CertificateManager.ListCertificates":
		body = map[string]any{"CertificateSummaryList": []map[string]string{
			{"CertificateArn": "arn:stub", "DomainName": "example.com"},
		}}
	case "CertificateManager.DescribeCertificate":
		body = map[string]any{"Certificate": map[string]string{"CertificateArn": "arn:stub", "Status": "ISSUED"}}
	default:
		writer.WriteHeader(http.StatusBadRequest)

		return
	}

	writer.Header().Set("Content-Type", "application/x-amz-json-1.1")

	err := json.NewEncoder(writer).Encode(body)
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)
	}
}

// breakDefaultAWSConfigChain makes the default AWS config chain unusable: a
// profile that does not exist and no shared files. Code that loads a fresh
// default config instead of using the provider's fails under it.
func breakDefaultAWSConfigChain(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_PROFILE", "profile-that-does-not-exist")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

// newStubACMProvider is a provider whose AWS config points at an in-process
// ACM stub.
func newStubACMProvider(t *testing.T) *AWSProvider {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(stubACMJSONHandler))
	t.Cleanup(server.Close)

	provider := NewAWSProvider(false)
	provider.cfg = aws.Config{
		Region:       "eu-west-1",
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDSTUBBED", "stubbed-secret", ""),
		BaseEndpoint: aws.String(server.URL),
	}

	return provider
}

// The ACM calls must use the provider's config (its profile, credentials
// and endpoint), pinned to us-east-1, not a fresh default config.
func TestACMWrappersUseProviderConfig(t *testing.T) {
	breakDefaultAWSConfigChain(t)
	t.Chdir(t.TempDir())

	provider := newStubACMProvider(t)

	arn, err := provider.ensureACMCertificateExists(context.Background(), "https://Example.com/")
	if err != nil || arn != "arn:stub" {
		t.Fatalf("ensureACMCertificateExists = %q, %v", arn, err)
	}

	if names := provider.issuedCertificateNames(context.Background(), "arn:stub"); names == nil {
		t.Fatal("issuedCertificateNames = nil, want the names of the issued certificate")
	}

	acmCfg := provider.acmConfig()
	if acmCfg.Region != acmCertificateRegion || aws.ToString(acmCfg.BaseEndpoint) != aws.ToString(provider.cfg.BaseEndpoint) {
		t.Fatalf("acmConfig region = %q endpoint = %q", acmCfg.Region, aws.ToString(acmCfg.BaseEndpoint))
	}

	if provider.cfg.Region != "eu-west-1" {
		t.Fatalf("acmConfig changed the provider's region to %q", provider.cfg.Region)
	}

	var res core.ServerlessResourceMap

	res.CustomDomain = "example.com"
	provider.fillCertificateResourceInfo(context.Background(), &res)

	if res.CertificateARN != "arn:stub" {
		t.Fatalf("fillCertificateResourceInfo ARN = %q, want arn:stub", res.CertificateARN)
	}
}
