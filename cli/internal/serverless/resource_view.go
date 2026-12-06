package serverless

import (
	"bytes"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aynaash/nextdeploy/v2/cli/internal/dns"
	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/v2/shared"
)

const (
	dnsHostRoot = "@"
	dnsHostWWW  = "www"

	dnsProviderOther = "other"

	certStatusPending = "PENDING_VALIDATION"
	certStatusIssued  = "ISSUED"
	certStatusFailed  = "FAILED"

	// defaultEnvironment is assumed when a resource map carries no environment.
	defaultEnvironment = "production"
	// defaultWorkerStatus is shown when the provider reported no status.
	defaultWorkerStatus = "Online"

	reportsDirPerm os.FileMode = 0o750
	reportFilePerm os.FileMode = 0o600

	// reportTimeLayout is the human-readable deployment time in the report footer.
	reportTimeLayout = "Mon Jan 2 15:04:05 MST 2006"
	// reportStampLayout is the timestamp embedded in report file names.
	reportStampLayout = "20060102-150405"
)

// ProviderRules holds DNS provider-specific display instructions.
type ProviderRules struct {
	Name         string
	Icon         string
	RootFormat   string
	WwwFormat    string
	SSLFormat    func(record dns.ValidationRecord) string
	Warning      string
	ProTip       string
	ProxyWarning string
}

// trimTrailingDot formats an ACM validation record name without the FQDN dot.
func trimTrailingDot(record dns.ValidationRecord) string {
	return strings.TrimSuffix(record.Name, ".")
}

// namecheapHost formats a validation record for Namecheap's Host field, which
// must not contain the domain: only the hash label (plus ".www" for www).
func namecheapHost(record dns.ValidationRecord) string {
	if strings.Contains(record.Name, ".www") {
		return record.Name
	}

	return strings.Split(record.Name, ".")[0]
}

// verbatimHost returns the record name unchanged (Route 53 accepts FQDNs).
func verbatimHost(record dns.ValidationRecord) string {
	return record.Name
}

// dnsProviderRules maps provider names to their specific instructions.
func dnsProviderRules() map[string]ProviderRules {
	return map[string]ProviderRules{
		"namecheap": {
			Name:         "Namecheap",
			Icon:         "🧢",
			RootFormat:   dnsHostRoot,
			WwwFormat:    dnsHostWWW,
			SSLFormat:    namecheapHost,
			Warning:      "⚠️ CRITICAL: NEVER include your domain name in the Host field! Use only the hash or '@'.",
			ProTip:       "For www SSL records, the Host must include '.www' (e.g., '_5ab8c33b39a.www')",
			ProxyWarning: "",
		},
		providerCloudflare: {
			Name:         "Cloudflare",
			Icon:         "☁️",
			RootFormat:   dnsHostRoot,
			WwwFormat:    dnsHostWWW,
			SSLFormat:    trimTrailingDot,
			Warning:      "⚠️ IMPORTANT: Set proxy status to DNS only (gray cloud) for SSL validation records!",
			ProTip:       "After SSL is issued, you can enable the orange cloud (proxied) for better performance.",
			ProxyWarning: "🔴 SSL validation WILL FAIL if the cloud is orange! Keep it gray until certificate is issued.",
		},
		"godaddy": {
			Name:         "GoDaddy",
			Icon:         "🇬",
			RootFormat:   dnsHostRoot,
			WwwFormat:    dnsHostWWW,
			SSLFormat:    trimTrailingDot,
			Warning:      "⚠️ Do not include trailing dots in the 'Points to' field.",
			ProTip:       "Use '@' for root domain, leave TTL as 1 hour.",
			ProxyWarning: "",
		},
		"route53": {
			Name:         "Route 53",
			Icon:         "📡",
			RootFormat:   dnsHostRoot,
			WwwFormat:    dnsHostWWW,
			SSLFormat:    verbatimHost,
			Warning:      "✅ Use Alias records (A type) for better performance!",
			ProTip:       "Route 53 handles validation automatically if domain is hosted here.",
			ProxyWarning: "",
		},
		dnsProviderOther: {
			Name:         "Other Provider",
			Icon:         "🌐",
			RootFormat:   dnsHostRoot,
			WwwFormat:    dnsHostWWW,
			SSLFormat:    trimTrailingDot,
			Warning:      "⚠️ Check your provider's documentation for exact field names.",
			ProTip:       "Common field names: Host, Name, Alias, Points to.",
			ProxyWarning: "",
		},
	}
}

// templateData is the struct passed into the HTML template — all fields are named, no %s juggling.
type templateData struct {
	AppName           string
	Region            string
	DisplayDomain     string
	CloudFrontID      string
	CloudFrontDomain  string
	FunctionURL       string
	S3BucketName      string
	CertificateARN    string
	CertificateStatus string

	// Derived display fields.
	CertStatusClass string // "success" | "pending" | "danger".
	CertStatusText  string
	RoutingStatus   string
	IsPending       bool
	IsIssued        bool

	// DNS provider.
	ProviderIcon    string
	ProviderName    string
	ProviderWarning string
	ProviderProTip  string

	// SSL validation records (pre-formatted for display).
	ValidationRows []validationRow
	DNSNotice      template.HTML // safe HTML for the notice banner.

	// Verify commands.
	VerifyCmd1 string
	VerifyCmd2 string

	// Footer.
	Version        string
	DeploymentTime string
}

type validationRow struct {
	Host    string
	Value   string
	Purpose string
}

// certDisplay is how a certificate status is rendered in the report.
type certDisplay struct {
	class   string
	text    string
	routing string
}

// certStatusDisplay maps an ACM certificate status to its report badge.
// Anything that is not pending or failed is shown as issued.
func certStatusDisplay(status string) certDisplay {
	switch status {
	case certStatusPending:
		return certDisplay{class: "pending", text: "⏳ PENDING VALIDATION", routing: "⏳ Waiting for SSL"}
	case certStatusFailed:
		return certDisplay{class: "danger", text: "❌ FAILED", routing: "❌ Check DNS"}
	default:
		return certDisplay{class: "success", text: "✅ ISSUED", routing: "✅ Live"}
	}
}

// awsDisplayDomain is the custom domain, or the CloudFront domain without one.
func awsDisplayDomain(resMap *ServerlessResourceMap) string {
	if resMap.CustomDomain != "" {
		return resMap.CustomDomain
	}

	return resMap.CloudFrontDomain
}

// dnsNoticeHTML builds the banner at the top of the AWS report: a "DNS setup
// required" notice while validation records are outstanding, otherwise a
// "site is live" notice linking to the (HTML-escaped) domain.
func dnsNoticeHTML(resMap *ServerlessResourceMap) template.HTML {
	if len(resMap.ValidationRecords) > 0 {
		//nolint:gosec // G203: the only interpolated value is an integer count; no user text reaches the markup.
		return template.HTML(fmt.Sprintf(`
<div class="notice-pending">
    <div class="notice-icon">⚠️</div>
    <div class="notice-body">
        <strong>DNS Setup Required — Your app is NOT live yet</strong>
        <p>Add the %d DNS record(s) below, then re-run <code>nextdeploy ship</code>.</p>
    </div>
</div>`, len(resMap.ValidationRecords)))
	}

	// Escape the domain before embedding it as raw HTML — it derives from
	// user/provider config and must not be able to inject markup.
	safeDomain := template.HTMLEscapeString(awsDisplayDomain(resMap))

	//nolint:gosec // G203: the only interpolated value is passed through template.HTMLEscapeString above.
	return template.HTML(fmt.Sprintf(`
<div class="notice-issued">
    <div class="notice-icon">✅</div>
    <div class="notice-body">
        <strong>SSL Certificate Issued — Your site is live!</strong>
        <p>Visit: <a href="https://%s" target="_blank" style="color:#6ee7b7;">https://%s</a></p>
    </div>
</div>`, safeDomain, safeDomain))
}

// buildValidationRows formats ACM validation records for the provider's DNS UI.
func buildValidationRows(records []dns.ValidationRecord, hostFormat func(dns.ValidationRecord) string) []validationRow {
	rows := make([]validationRow, 0, len(records))

	for _, rec := range records {
		purpose := "Root Domain Validation"
		if strings.Contains(rec.Name, ".www") {
			purpose = "WWW Subdomain Validation"
		}

		rows = append(rows, validationRow{
			Host:    hostFormat(rec),
			Value:   rec.Value,
			Purpose: purpose,
		})
	}

	return rows
}

// digCommand is the shell command that checks one validation CNAME.
func digCommand(record dns.ValidationRecord) string {
	return fmt.Sprintf("dig @8.8.8.8 %s CNAME +short", trimTrailingDot(record))
}

// verifyCommands returns dig commands for the first two validation records
// (root and www); missing records yield empty strings.
func verifyCommands(records []dns.ValidationRecord) (first, second string) {
	if len(records) > 0 {
		first = digCommand(records[0])
	}

	if len(records) > 1 {
		second = digCommand(records[1])
	}

	return first, second
}

// buildAWSTemplateData derives every field the AWS report template renders.
func buildAWSTemplateData(resMap *ServerlessResourceMap) templateData {
	provider := getProviderRules(resMap.DNSProvider)
	cert := certStatusDisplay(resMap.CertificateStatus)
	verifyCmd1, verifyCmd2 := verifyCommands(resMap.ValidationRecords)

	return templateData{
		AppName:           resMap.AppName,
		Region:            resMap.Region,
		DisplayDomain:     awsDisplayDomain(resMap),
		CloudFrontID:      resMap.CloudFrontID,
		CloudFrontDomain:  resMap.CloudFrontDomain,
		FunctionURL:       resMap.FunctionURL,
		S3BucketName:      resMap.S3BucketName,
		CertificateARN:    resMap.CertificateARN,
		CertificateStatus: "", // not rendered; the derived fields below are.
		CertStatusClass:   cert.class,
		CertStatusText:    cert.text,
		RoutingStatus:     cert.routing,
		IsPending:         resMap.CertificateStatus == certStatusPending,
		IsIssued:          resMap.CertificateStatus == certStatusIssued,
		ProviderIcon:      provider.Icon,
		ProviderName:      provider.Name,
		ProviderWarning:   provider.Warning,
		ProviderProTip:    provider.ProTip,
		ValidationRows:    buildValidationRows(resMap.ValidationRecords, provider.SSLFormat),
		DNSNotice:         dnsNoticeHTML(resMap),
		VerifyCmd1:        verifyCmd1,
		VerifyCmd2:        verifyCmd2,
		Version:           shared.Version,
		DeploymentTime:    resMap.DeploymentTime.Format(reportTimeLayout),
	}
}

// GenerateResourceView creates a premium HTML report of the provisioned
// resources under .nextdeploy/reports and returns its path.
func GenerateResourceView(resMap *ServerlessResourceMap) (string, error) {
	if isCloudflareResourceMap(resMap) {
		return generateCloudflareResourceView(resMap)
	}

	htmlContent, err := renderReport("report", awsReportHTML, buildAWSTemplateData(resMap))
	if err != nil {
		return "", fmt.Errorf("failed to render report template: %w", err)
	}

	return writeReportFiles(resMap.AppName, resMap.DeploymentTime, htmlContent)
}

// renderReport parses an HTML template source and executes it with data.
func renderReport(name, source string, data any) ([]byte, error) {
	tmpl, err := template.New(name).Parse(source)
	if err != nil {
		return nil, fmt.Errorf("parse %s template: %w", name, err)
	}

	var buf bytes.Buffer

	err = tmpl.Execute(&buf, data)
	if err != nil {
		return nil, fmt.Errorf("execute %s template: %w", name, err)
	}

	return buf.Bytes(), nil
}

// writeReportFiles writes the report inside the gitignored .nextdeploy/reports
// directory as <app>-<timestamp>-report.html, plus a best-effort
// <app>-latest.html copy. A failed "latest" copy is logged, not returned: the
// timestamped report is the one callers link to.
func writeReportFiles(appName string, deployedAt time.Time, content []byte) (string, error) {
	reportsDir := filepath.Join(".nextdeploy", "reports")

	err := os.MkdirAll(reportsDir, reportsDirPerm)
	if err != nil {
		return "", fmt.Errorf("failed to create reports directory: %w", err)
	}

	timestamp := deployedAt.Format(reportStampLayout)
	reportPath := filepath.Join(reportsDir, fmt.Sprintf("%s-%s-report.html", appName, timestamp))

	err = os.WriteFile(reportPath, content, reportFilePerm)
	if err != nil {
		return "", fmt.Errorf("failed to write report: %w", err)
	}

	latestPath := filepath.Join(reportsDir, appName+"-latest.html")

	err = os.WriteFile(latestPath, content, reportFilePerm)
	if err != nil {
		shared.PackageLogger("serverless", "☁️  SERVERLESS").
			Warn("Could not update latest report copy %s: %v", latestPath, err)
	}

	return reportPath, nil
}

// getProviderRules returns DNS provider rules, falling back to "other".
func getProviderRules(provider string) ProviderRules {
	rules := dnsProviderRules()
	if found, exists := rules[provider]; exists {
		return found
	}

	return rules[dnsProviderOther]
}

// GenerateQuickReference creates a markdown quick reference.
func GenerateQuickReference(resMap *ServerlessResourceMap) string {
	var builder strings.Builder

	builder.WriteString("# NextDeploy DNS Quick Reference\n\n")
	fmt.Fprintf(&builder, "Domain: **%s**\n", resMap.CustomDomain)
	fmt.Fprintf(&builder, "CloudFront: **%s**\n\n", resMap.CloudFrontDomain)

	builder.WriteString("## Routing Records\n")
	builder.WriteString("```\n")
	fmt.Fprintf(&builder, "@ → %s\n", resMap.CloudFrontDomain)
	fmt.Fprintf(&builder, "www → %s\n", resMap.CloudFrontDomain)
	builder.WriteString("```\n\n")

	if len(resMap.ValidationRecords) > 0 {
		builder.WriteString("## SSL Validation Records\n")
		builder.WriteString("```\n")

		for _, rec := range resMap.ValidationRecords {
			fmt.Fprintf(&builder, "%s → %s\n", rec.Name, rec.Value)
		}

		builder.WriteString("```\n")
	}

	return builder.String()
}

func isCloudflareResourceMap(resMap *ServerlessResourceMap) bool {
	if strings.EqualFold(resMap.Provider, providerCloudflare) {
		return true
	}

	return resMap.WorkerName != "" && resMap.CloudFrontID == "" && resMap.LambdaARN == ""
}

type cfReportData struct {
	AppName              string
	Environment          string
	WorkerName           string
	WorkerURL            string
	CustomDomain         string
	PrimaryURL           string
	ActiveVersion        string
	Status               string
	R2BucketName         string
	PlacementMode        string
	BundleSizeKB         int64
	BundleGzipKB         int64
	Bindings             []core.BindingSummary
	ProvisionedResources []core.ResourceSummary
	Version              string
	DeploymentTime       string
}

// httpsURL turns a bare or schemed domain into an https:// URL.
func httpsURL(domain string) string {
	return "https://" + strings.TrimPrefix(strings.TrimPrefix(domain, "https://"), "http://")
}

// orDefault returns value, or fallback when value is empty.
func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}

	return value
}

// cloudflarePrimaryURL prefers the custom domain (forced to https) over the
// workers.dev URL.
func cloudflarePrimaryURL(resMap *ServerlessResourceMap) string {
	if resMap.CustomDomain != "" {
		return httpsURL(resMap.CustomDomain)
	}

	return resMap.WorkerURL
}

// buildCloudflareReportData derives every field the Cloudflare report renders.
func buildCloudflareReportData(resMap *ServerlessResourceMap) cfReportData {
	return cfReportData{
		AppName:              resMap.AppName,
		Environment:          orDefault(resMap.Environment, defaultEnvironment),
		WorkerName:           resMap.WorkerName,
		WorkerURL:            resMap.WorkerURL,
		CustomDomain:         resMap.CustomDomain,
		PrimaryURL:           cloudflarePrimaryURL(resMap),
		ActiveVersion:        resMap.ActiveVersion,
		Status:               orDefault(resMap.Status, defaultWorkerStatus),
		R2BucketName:         resMap.S3BucketName,
		PlacementMode:        resMap.PlacementMode,
		BundleSizeKB:         resMap.BundleSizeKB,
		BundleGzipKB:         resMap.BundleGzipKB,
		Bindings:             resMap.Bindings,
		ProvisionedResources: resMap.ProvisionedResources,
		Version:              shared.Version,
		DeploymentTime:       resMap.DeploymentTime.Format(reportTimeLayout),
	}
}

func generateCloudflareResourceView(resMap *ServerlessResourceMap) (string, error) {
	content, err := renderReport("cf-report", cloudflareReportHTML, buildCloudflareReportData(resMap))
	if err != nil {
		return "", fmt.Errorf("failed to render cloudflare report template: %w", err)
	}

	return writeReportFiles(resMap.AppName, resMap.DeploymentTime, content)
}
