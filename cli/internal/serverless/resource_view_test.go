package serverless

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/dns"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
)

// emptyResMap returns a ServerlessResourceMap with every field explicitly
// zeroed, so tests can set only what they exercise.
func emptyResMap() ServerlessResourceMap {
	return ServerlessResourceMap{
		Provider:             "",
		AppName:              "",
		Environment:          "",
		Region:               "",
		WorkerName:           "",
		WorkerURL:            "",
		ActiveVersion:        "",
		Status:               "",
		BundleSizeKB:         0,
		BundleGzipKB:         0,
		PlacementMode:        "",
		Bindings:             nil,
		ProvisionedResources: nil,
		LambdaARN:            "",
		FunctionURL:          "",
		S3BucketName:         "",
		CloudFrontID:         "",
		CloudFrontDomain:     "",
		CustomDomain:         "",
		CertificateARN:       "",
		CertificateStatus:    "",
		ValidationRecords:    nil,
		DeploymentTime:       time.Time{},
		DNSProvider:          "",
	}
}

func validationRecord(name, value string) dns.ValidationRecord {
	return dns.ValidationRecord{Name: name, Value: value, Domain: ""}
}

// awsResMap is a typical AWS resource map with outstanding ACM validation.
func awsResMap() ServerlessResourceMap {
	resMap := emptyResMap()
	resMap.Provider = providerAWS
	resMap.AppName = "shop"
	resMap.Region = "us-east-1"
	resMap.LambdaARN = "arn:aws:lambda:us-east-1:1:function:shop"
	resMap.FunctionURL = "https://fn.lambda-url.aws"
	resMap.S3BucketName = "shop-assets"
	resMap.CloudFrontID = "E123"
	resMap.CloudFrontDomain = "d111.cloudfront.net"
	resMap.CertificateARN = "arn:aws:acm:cert"
	resMap.CertificateStatus = certStatusPending
	resMap.DNSProvider = "namecheap"
	resMap.DeploymentTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	resMap.ValidationRecords = []dns.ValidationRecord{
		validationRecord("_abc.example.com.", "_v1.acm-validations.aws."),
		validationRecord("_def.www.example.com.", "_v2.acm-validations.aws."),
	}

	return resMap
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	return string(raw)
}

// The report templates are HTML data: their long lines are split with + only
// to satisfy lll. Pin the bytes so a split can never alter the markup.
func TestReportTemplateSourcesUnchanged(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		source string
		size   int
		sha256 string
	}{
		{"aws", awsReportHTML, 17815, "37d4aae03e59db407063b2fdea9698ac81f306ba26241a735343ee1ad9090db5"},
		{"cloudflare", cloudflareReportHTML, 4522, "2d60161ea85cc0a1087009115584d68e52bec1ed1daa16b18017d177eb0f6cb5"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			sum := sha256.Sum256([]byte(testCase.source))
			if got := hex.EncodeToString(sum[:]); got != testCase.sha256 || len(testCase.source) != testCase.size {
				t.Errorf("template bytes changed: len=%d sha=%s", len(testCase.source), got)
			}
		})
	}
}

func TestGenerateResourceView_CloudflareNativeReport(t *testing.T) {
	t.Chdir(t.TempDir())

	resMap := emptyResMap()
	resMap.Provider = providerCloudflare
	resMap.AppName = "demo-app"
	resMap.Environment = "production"
	resMap.WorkerName = "demo-app-production"
	resMap.WorkerURL = "https://demo-app-production.acme.workers.dev"
	resMap.CustomDomain = "demo.example.com"
	resMap.S3BucketName = "nextdeploy-demo-app-production-assets"
	resMap.ActiveVersion = "ver-123"
	resMap.Status = "Online"
	resMap.BundleSizeKB = 2400
	resMap.BundleGzipKB = 610
	resMap.PlacementMode = "smart"
	resMap.DeploymentTime = time.Now()
	resMap.Bindings = []core.BindingSummary{
		{Name: "DB", Type: "d1", Target: "demo-db"},
		{Name: "AI", Type: "ai", Target: "workers-ai"},
	}
	resMap.ProvisionedResources = []core.ResourceSummary{
		{Kind: "d1", Name: "demo-db", ID: "d1-uuid-1"},
	}

	reportPath, err := GenerateResourceView(&resMap)
	if err != nil {
		t.Fatalf("GenerateResourceView: %v", err)
	}

	html := readFile(t, reportPath)
	for _, want := range []string{
		"Cloudflare Workers Report",
		"demo-app-production",
		"nextdeploy-demo-app-production-assets",
		"2400 KB raw (610 KB gzip)",
		"smart",
		"demo-db",
		"d1-uuid-1",
		"https://demo.example.com",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("Cloudflare report missing %q", want)
		}
	}

	for _, forbidden := range []string{"CloudFront", "ACM Certificate", "Lambda"} {
		if strings.Contains(html, forbidden) {
			t.Errorf("Cloudflare report should not contain AWS section %q", forbidden)
		}
	}

	latest := filepath.Join(".nextdeploy", "reports", "demo-app-latest.html")
	if readFile(t, latest) != html {
		t.Error("latest copy should match the timestamped report")
	}
}

func TestGenerateResourceView_CloudflareDefaults(t *testing.T) {
	t.Chdir(t.TempDir())

	resMap := emptyResMap()
	resMap.AppName = "bare"
	resMap.WorkerName = "bare-worker"
	resMap.WorkerURL = "https://bare.workers.dev"

	reportPath, err := GenerateResourceView(&resMap)
	if err != nil {
		t.Fatalf("GenerateResourceView: %v", err)
	}

	html := readFile(t, reportPath)
	for _, want := range []string{"<strong>production</strong>", "<strong>Online</strong>", "https://bare.workers.dev"} {
		if !strings.Contains(html, want) {
			t.Errorf("report missing default %q", want)
		}
	}
}

func TestGenerateResourceView_AWSReport(t *testing.T) {
	t.Chdir(t.TempDir())

	resMap := awsResMap()

	reportPath, err := GenerateResourceView(&resMap)
	if err != nil {
		t.Fatalf("GenerateResourceView: %v", err)
	}

	wantPath := filepath.Join(".nextdeploy", "reports", "shop-20260102-030405-report.html")
	if reportPath != wantPath {
		t.Errorf("report path = %q, want %q", reportPath, wantPath)
	}

	html := readFile(t, reportPath)
	for _, want := range []string{
		"Deployment Report: shop",
		"DNS Setup Required",
		"Add the 2 DNS record(s)",
		"dig @8.8.8.8 _abc.example.com CNAME &#43;short",
		"dig @8.8.8.8 _def.www.example.com CNAME &#43;short",
		"WWW Subdomain Validation",
		"Namecheap",
		"d111.cloudfront.net",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("AWS report missing %q", want)
		}
	}
}

func TestGenerateResourceView_AWSIssuedEscapesDomain(t *testing.T) {
	t.Chdir(t.TempDir())

	resMap := awsResMap()
	resMap.CertificateStatus = certStatusIssued
	resMap.ValidationRecords = nil
	resMap.CustomDomain = `evil"><script>.com`

	reportPath, err := GenerateResourceView(&resMap)
	if err != nil {
		t.Fatalf("GenerateResourceView: %v", err)
	}

	html := readFile(t, reportPath)
	if strings.Contains(html, "<script>.com") {
		t.Error("custom domain must be HTML-escaped in the notice banner")
	}

	if !strings.Contains(html, "SSL Certificate Issued") {
		t.Error("issued report should show the live notice")
	}
}

func TestGenerateResourceView_ReportsDirError(t *testing.T) {
	t.Chdir(t.TempDir())

	// A regular file where the reports directory should go makes MkdirAll fail.
	err := os.WriteFile(".nextdeploy", []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	for _, resMap := range []ServerlessResourceMap{awsResMap(), func() ServerlessResourceMap {
		cf := emptyResMap()
		cf.Provider = providerCloudflare

		return cf
	}()} {
		_, err = GenerateResourceView(&resMap)
		if err == nil || !strings.Contains(err.Error(), "failed to create reports directory") {
			t.Errorf("provider %q: want reports dir error, got %v", resMap.Provider, err)
		}
	}
}

func TestWriteReportFiles(t *testing.T) {
	deployedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

	t.Run("latest copy failure is not fatal", func(t *testing.T) {
		t.Chdir(t.TempDir())

		// A directory named like the latest copy makes that write fail.
		err := os.MkdirAll(filepath.Join(".nextdeploy", "reports", "app-latest.html"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		path, err := writeReportFiles("app", deployedAt, []byte("<html>"))
		if err != nil {
			t.Fatalf("writeReportFiles: %v", err)
		}

		if got := readFile(t, path); got != "<html>" {
			t.Errorf("report content = %q", got)
		}
	})

	t.Run("report write failure is fatal", func(t *testing.T) {
		t.Chdir(t.TempDir())

		err := os.MkdirAll(filepath.Join(".nextdeploy", "reports", "app-20260304-050607-report.html"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		_, err = writeReportFiles("app", deployedAt, []byte("<html>"))
		if err == nil || !strings.Contains(err.Error(), "failed to write report") {
			t.Errorf("want write error, got %v", err)
		}
	})
}

func TestRenderReport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		source  string
		data    any
		want    string
		wantErr string
	}{
		{"ok", "<p>{{.}}</p>", "<b>", "<p>&lt;b&gt;</p>", ""},
		{"parse error", "{{.Broken", nil, "", "parse x template"},
		{"execute error", "{{.Missing}}", struct{}{}, "", "execute x template"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := renderReport("x", testCase.source, testCase.data)
			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("want error containing %q, got %v", testCase.wantErr, err)
				}

				return
			}

			if err != nil || string(got) != testCase.want {
				t.Errorf("renderReport = %q, %v; want %q", got, err, testCase.want)
			}
		})
	}
}

func TestCertStatusDisplay(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		certStatusPending: "pending",
		certStatusFailed:  "danger",
		certStatusIssued:  "success",
		"":                "success",
	}
	for status, wantClass := range tests {
		if got := certStatusDisplay(status); got.class != wantClass || got.text == "" || got.routing == "" {
			t.Errorf("certStatusDisplay(%q) = %+v, want class %q", status, got, wantClass)
		}
	}
}

func TestGetProviderRules(t *testing.T) {
	t.Parallel()

	rootRec := validationRecord("_hash.example.com.", "v")
	wwwRec := validationRecord("_hash.www.example.com.", "v")

	tests := []struct {
		provider string
		wantName string
		record   dns.ValidationRecord
		wantHost string
	}{
		{"namecheap", "Namecheap", rootRec, "_hash"},
		{"namecheap", "Namecheap", wwwRec, "_hash.www.example.com."},
		{providerCloudflare, "Cloudflare", rootRec, "_hash.example.com"},
		{"godaddy", "GoDaddy", rootRec, "_hash.example.com"},
		{"route53", "Route 53", rootRec, "_hash.example.com."},
		{"", "Other Provider", rootRec, "_hash.example.com"},
		{"unknown-dns", "Other Provider", wwwRec, "_hash.www.example.com"},
	}
	for _, testCase := range tests {
		t.Run(testCase.provider+"/"+testCase.record.Name, func(t *testing.T) {
			t.Parallel()

			rules := getProviderRules(testCase.provider)
			if rules.Name != testCase.wantName {
				t.Errorf("Name = %q, want %q", rules.Name, testCase.wantName)
			}

			if rules.RootFormat != dnsHostRoot || rules.WwwFormat != dnsHostWWW {
				t.Errorf("unexpected host formats %q/%q", rules.RootFormat, rules.WwwFormat)
			}

			if got := rules.SSLFormat(testCase.record); got != testCase.wantHost {
				t.Errorf("SSLFormat = %q, want %q", got, testCase.wantHost)
			}
		})
	}

	if getProviderRules(providerCloudflare).ProxyWarning == "" {
		t.Error("Cloudflare rules must carry the orange-cloud proxy warning")
	}
}

func TestVerifyCommands(t *testing.T) {
	t.Parallel()

	one := []dns.ValidationRecord{validationRecord("_a.x.com.", "v")}
	two := []dns.ValidationRecord{one[0], validationRecord("_b.www.x.com.", "v")}

	tests := []struct {
		name          string
		records       []dns.ValidationRecord
		first, second string
	}{
		{"none", nil, "", ""},
		{"one", one, "dig @8.8.8.8 _a.x.com CNAME +short", ""},
		{"two", two, "dig @8.8.8.8 _a.x.com CNAME +short", "dig @8.8.8.8 _b.www.x.com CNAME +short"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			first, second := verifyCommands(testCase.records)
			if first != testCase.first || second != testCase.second {
				t.Errorf("verifyCommands = %q, %q; want %q, %q", first, second, testCase.first, testCase.second)
			}
		})
	}
}

func TestBuildValidationRows(t *testing.T) {
	t.Parallel()

	rows := buildValidationRows(awsResMap().ValidationRecords, getProviderRules("namecheap").SSLFormat)
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}

	if rows[0].Host != "_abc" || rows[0].Purpose != "Root Domain Validation" {
		t.Errorf("root row = %+v", rows[0])
	}

	if rows[1].Purpose != "WWW Subdomain Validation" || rows[1].Value != "_v2.acm-validations.aws." {
		t.Errorf("www row = %+v", rows[1])
	}

	if len(buildValidationRows(nil, trimTrailingDot)) != 0 {
		t.Error("no records should yield no rows")
	}
}

func TestDNSNoticeHTML(t *testing.T) {
	t.Parallel()

	resMap := awsResMap()
	if got := string(dnsNoticeHTML(&resMap)); !strings.Contains(got, "Add the 2 DNS record(s)") {
		t.Errorf("pending notice = %q", got)
	}

	resMap.ValidationRecords = nil
	resMap.CustomDomain = ""

	if got := string(dnsNoticeHTML(&resMap)); !strings.Contains(got, "https://d111.cloudfront.net") {
		t.Errorf("issued notice should fall back to CloudFront domain: %q", got)
	}

	resMap.CustomDomain = "a&b.com"
	if got := string(dnsNoticeHTML(&resMap)); !strings.Contains(got, "https://a&amp;b.com") {
		t.Errorf("issued notice should escape the domain: %q", got)
	}
}

func TestBuildAWSTemplateData(t *testing.T) {
	t.Parallel()

	resMap := awsResMap()
	resMap.CustomDomain = "shop.example.com"

	data := buildAWSTemplateData(&resMap)
	if data.DisplayDomain != "shop.example.com" || !data.IsPending || data.IsIssued {
		t.Errorf("unexpected derived fields: %+v", data)
	}

	if data.DeploymentTime != "Fri Jan 2 03:04:05 UTC 2026" {
		t.Errorf("DeploymentTime = %q", data.DeploymentTime)
	}

	if data.CertificateStatus != "" {
		t.Error("CertificateStatus is not rendered and should stay empty")
	}
}

func TestGenerateQuickReference(t *testing.T) {
	t.Parallel()

	resMap := awsResMap()
	resMap.CustomDomain = "example.com"

	got := GenerateQuickReference(&resMap)
	want := "# NextDeploy DNS Quick Reference\n\n" +
		"Domain: **example.com**\n" +
		"CloudFront: **d111.cloudfront.net**\n\n" +
		"## Routing Records\n```\n" +
		"@ → d111.cloudfront.net\n" +
		"www → d111.cloudfront.net\n" +
		"```\n\n" +
		"## SSL Validation Records\n```\n" +
		"_abc.example.com. → _v1.acm-validations.aws.\n" +
		"_def.www.example.com. → _v2.acm-validations.aws.\n" +
		"```\n"

	if got != want {
		t.Errorf("GenerateQuickReference =\n%s\nwant\n%s", got, want)
	}

	resMap.ValidationRecords = nil
	if strings.Contains(GenerateQuickReference(&resMap), "SSL Validation") {
		t.Error("no validation section expected without records")
	}
}

func TestIsCloudflareResourceMap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*ServerlessResourceMap)
		want   bool
	}{
		{"explicit provider", func(m *ServerlessResourceMap) { m.Provider = "Cloudflare" }, true},
		{"worker only", func(m *ServerlessResourceMap) { m.WorkerName = "w" }, true},
		{"worker plus cloudfront", func(m *ServerlessResourceMap) { m.WorkerName = "w"; m.CloudFrontID = "E" }, false},
		{"worker plus lambda", func(m *ServerlessResourceMap) { m.WorkerName = "w"; m.LambdaARN = "arn" }, false},
		{"empty", func(*ServerlessResourceMap) {}, false},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			resMap := emptyResMap()
			testCase.mutate(&resMap)

			if got := isCloudflareResourceMap(&resMap); got != testCase.want {
				t.Errorf("isCloudflareResourceMap = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestCloudflareURLHelpers(t *testing.T) {
	t.Parallel()

	tests := []struct{ in, want string }{
		{"example.com", "https://example.com"},
		{"http://example.com", "https://example.com"},
		{"https://example.com", "https://example.com"},
	}
	for _, testCase := range tests {
		if got := httpsURL(testCase.in); got != testCase.want {
			t.Errorf("httpsURL(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}

	resMap := emptyResMap()
	resMap.WorkerURL = "https://w.workers.dev"

	if got := cloudflarePrimaryURL(&resMap); got != resMap.WorkerURL {
		t.Errorf("primary URL without domain = %q", got)
	}

	resMap.CustomDomain = "http://app.example.com"
	if got := cloudflarePrimaryURL(&resMap); got != "https://app.example.com" {
		t.Errorf("primary URL with domain = %q", got)
	}

	if orDefault("", "d") != "d" || orDefault("v", "d") != "v" {
		t.Error("orDefault")
	}
}
