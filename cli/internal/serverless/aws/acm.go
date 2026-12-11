package aws

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	acmtypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"golang.org/x/net/publicsuffix"

	"github.com/aynaash/nextdeploy/v2/cli/internal/dns"
)

const (
	// acmCertificateRegion is the only region CloudFront reads certificates from.
	acmCertificateRegion = "us-east-1"
	// acmValidationPollInterval is the pause between checks for DNS records.
	acmValidationPollInterval = 5 * time.Second
	// acmValidationPollAttempts bounds the wait for ACM to publish DNS records.
	acmValidationPollAttempts = 6
)

// acmCertificateDescriber is the slice of the ACM client that reads one
// certificate.
type acmCertificateDescriber interface {
	DescribeCertificate(
		ctx context.Context, params *acm.DescribeCertificateInput, optFns ...func(*acm.Options),
	) (*acm.DescribeCertificateOutput, error)
}

// acmCertificateAPI is the slice of the ACM client used to find or request a
// certificate.
type acmCertificateAPI interface {
	acm.ListCertificatesAPIClient
	acmCertificateDescriber
	RequestCertificate(
		ctx context.Context, params *acm.RequestCertificateInput, optFns ...func(*acm.Options),
	) (*acm.RequestCertificateOutput, error)
}

// acmConfig is the provider's AWS config (its profile, static credentials
// and endpoint) pinned to the region CloudFront reads certificates from.
// Loading a fresh default config here instead dropped the configured
// profile and credentials, so ACM calls ran as some other identity.
func (p *AWSProvider) acmConfig() aws.Config {
	acmCfg := p.cfg.Copy()
	acmCfg.Region = acmCertificateRegion

	return acmCfg
}

func (p *AWSProvider) ensureACMCertificateExists(ctx context.Context, domain string) (string, error) {
	return p.ensureACMCertificateWith(ctx, acm.NewFromConfig(p.acmConfig()), domain, acmValidationPollInterval)
}

// ensureACMCertificateWith finds an issued or pending certificate for domain,
// or requests a new DNS-validated one and waits briefly for ACM to publish
// the validation records.
func (p *AWSProvider) ensureACMCertificateWith(
	ctx context.Context, client acmCertificateAPI, rawDomain string, pollInterval time.Duration,
) (string, error) {
	domain := normalizeACMDomain(rawDomain)

	certARN, err := findACMCertificateForDomain(ctx, client, domain)
	if err != nil {
		return "", err
	}

	if certARN != "" {
		p.log.Info("Existing ACM certificate found for %s: %s", domain, certARN)
		p.printDNSValidationRecords(ctx, client, certARN, domain)

		return certARN, nil
	}

	certARN, err = p.requestACMCertificate(ctx, client, domain)
	if err != nil {
		return "", err
	}

	p.waitForACMValidationRecords(ctx, client, certARN, pollInterval)
	p.printDNSValidationRecords(ctx, client, certARN, domain)

	return certARN, nil
}

// normalizeACMDomain strips a scheme and trailing slash and lowercases the
// host, since ACM compares domain names literally.
func normalizeACMDomain(domain string) string {
	domain = strings.TrimPrefix(domain, "https://")
	domain = strings.TrimPrefix(domain, "http://")
	domain = strings.TrimSuffix(domain, "/")

	return strings.ToLower(domain)
}

// acmSubjectAlternativeNames returns the extra names to put on a new
// certificate: www.<domain> for a zone apex (the DNS guide points www at
// CloudFront too). A subdomain or wildcard gets none: www.app.example.com
// is a name nobody serves, and ACM would hold the certificate PENDING until
// it was validated too.
func acmSubjectAlternativeNames(domain string) []string {
	sans := []string{}
	if !strings.HasPrefix(domain, "*.") && isZoneApexDomain(domain) {
		sans = append(sans, "www."+domain)
	}

	return sans
}

// requestACMCertificate asks ACM for a DNS-validated certificate.
func (p *AWSProvider) requestACMCertificate(
	ctx context.Context, client acmCertificateAPI, domain string,
) (string, error) {
	p.log.Info("Requesting new ACM certificate for %s...", domain)

	reqOutput, err := client.RequestCertificate(ctx, &acm.RequestCertificateInput{
		DomainName:              aws.String(domain),
		SubjectAlternativeNames: acmSubjectAlternativeNames(domain),
		ValidationMethod:        acmtypes.ValidationMethodDns,
	})
	if err != nil {
		return "", fmt.Errorf("failed to request ACM certificate: %w", err)
	}

	certARN := aws.ToString(reqOutput.CertificateArn)
	p.log.Info("ACM certificate requested: %s", certARN)

	return certARN, nil
}

// waitForACMValidationRecords polls until ACM populates
// DomainValidationOptions (usually 2-10s), giving up after a few attempts.
func (p *AWSProvider) waitForACMValidationRecords(
	ctx context.Context, client acmCertificateDescriber, certARN string, pollInterval time.Duration,
) {
	for attempt := range acmValidationPollAttempts {
		if !pauseUnlessContextDone(ctx, pollInterval) {
			return
		}

		if acmValidationRecordsReady(ctx, client, certARN) {
			return
		}

		p.log.Info("Waiting for ACM to populate DNS validation records (%d/%d)...",
			attempt+1, acmValidationPollAttempts)
	}
}

// acmValidationRecordsReady reports whether the first domain validation
// option already carries its DNS resource record.
func acmValidationRecordsReady(ctx context.Context, client acmCertificateDescriber, certARN string) bool {
	desc, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{
		CertificateArn: aws.String(certARN),
	})
	if err != nil || desc.Certificate == nil || len(desc.Certificate.DomainValidationOptions) == 0 {
		return false
	}

	return desc.Certificate.DomainValidationOptions[0].ResourceRecord != nil
}

// pauseUnlessContextDone waits for delay and reports true, or reports false
// as soon as ctx is canceled.
func pauseUnlessContextDone(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (*AWSProvider) findExistingCertificate(ctx context.Context, client *acm.Client, domain string) (string, error) {
	return findACMCertificateForDomain(ctx, client, domain)
}

// findACMCertificateForDomain returns the ARN of an issued or pending
// certificate whose primary name or SANs include domain, or "" if none does.
func findACMCertificateForDomain(
	ctx context.Context, client acm.ListCertificatesAPIClient, domain string,
) (string, error) {
	paginator := acm.NewListCertificatesPaginator(client, &acm.ListCertificatesInput{
		CertificateStatuses: []acmtypes.CertificateStatus{
			acmtypes.CertificateStatusIssued,
			acmtypes.CertificateStatusPendingValidation,
		},
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("failed to list ACM certificates: %w", err)
		}

		for i := range page.CertificateSummaryList {
			summary := &page.CertificateSummaryList[i]
			if acmSummaryCoversDomain(summary, domain) {
				return aws.ToString(summary.CertificateArn), nil
			}
		}
	}

	return "", nil
}

// acmSummaryCoversDomain reports whether a certificate summary names domain
// as its primary name or as a subject alternative name.
func acmSummaryCoversDomain(summary *acmtypes.CertificateSummary, domain string) bool {
	if summary.DomainName != nil && *summary.DomainName == domain {
		return true
	}

	return slices.Contains(summary.SubjectAlternativeNameSummaries, domain)
}

func (p *AWSProvider) printDNSValidationRecords(
	ctx context.Context, client acmCertificateDescriber, certARN, domain string,
) {
	p.printDNSValidationRecordsWithCF(ctx, client, certARN, domain, "")
}

func (p *AWSProvider) printDNSValidationRecordsWithCF(
	ctx context.Context, client acmCertificateDescriber, certARN, domain, cfDomain string,
) {
	descOutput, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{
		CertificateArn: aws.String(certARN),
	})
	if err != nil {
		p.log.Warn("Could not fetch DNS validation records: %v", err)

		return
	}

	cert := descOutput.Certificate
	if cert == nil {
		p.log.Warn("Could not fetch DNS validation records: ACM returned no certificate for %s", certARN)

		return
	}

	if cert.Status == acmtypes.CertificateStatusIssued && cfDomain != "" {
		// Cert is valid — just show the CloudFront CNAME.
		p.writeDNSFileCloudFrontOnly(domain, cfDomain)

		return
	}

	if cert.Status == acmtypes.CertificateStatusIssued {
		p.log.Info("ACM certificate is already validated and issued!")

		return
	}

	genErr := dns.GenerateServerlessGuide(domain, cfDomain, acmValidationRecords(cert))
	if genErr != nil {
		p.log.Warn("Could not generate %s: %v", dns.GuidePath, genErr)
	}

	p.printDNSActionRequiredBanner()
}

// acmValidationRecords collects the DNS records ACM wants created to prove
// control of each domain on the certificate.
func acmValidationRecords(cert *acmtypes.CertificateDetail) []dns.ValidationRecord {
	var records []dns.ValidationRecord

	for i := range cert.DomainValidationOptions {
		dvo := &cert.DomainValidationOptions[i]
		if dvo.ResourceRecord == nil {
			continue
		}

		records = append(records, dns.ValidationRecord{
			Name:   aws.ToString(dvo.ResourceRecord.Name),
			Value:  aws.ToString(dvo.ResourceRecord.Value),
			Domain: aws.ToString(dvo.DomainName),
		})
	}

	return records
}

// printDNSActionRequiredBanner prints the high-visibility CLI banner that
// points at the generated DNS guide.
func (p *AWSProvider) printDNSActionRequiredBanner() {
	p.log.Info("════════════ ACTION REQUIRED: DNS SETUP ════════════")
	p.log.Info("SSL Validation and CloudFront setup required.")

	wd, err := os.Getwd()
	if err != nil {
		p.log.Info("Detailed Guide Generated: %s", dns.GuidePath)
	} else {
		p.log.Info("Detailed Guide Generated: %s/%s", wd, dns.GuidePath)
	}

	p.log.Info("Open this file to see exact CNAME records for your provider.")
	p.log.Info("═════════════════════════════════════════════════════")
}

// isZoneApexDomain reports whether domain is a zone root (example.com,
// example.co.uk, or a bare label) rather than a subdomain. The public suffix
// list decides; when it cannot, two labels or fewer count as an apex.
func isZoneApexDomain(domain string) bool {
	domain = strings.TrimSuffix(strings.ToLower(domain), ".")

	apex, err := publicsuffix.EffectiveTLDPlusOne(domain)
	if err == nil {
		return apex == domain
	}

	return strings.Count(domain, ".") <= 1
}

func (p *AWSProvider) writeDNSFileCloudFrontOnly(domain, cfDomain string) {
	err := dns.GenerateServerlessGuide(domain, cfDomain, nil)
	if err != nil {
		p.log.Warn("Could not generate %s: %v", dns.GuidePath, err)
	}

	p.log.Info("════ ACTION REQUIRED: POINT DOMAIN AT CLOUDFRONT ════")
	p.log.Info("SSL cert is ready. Add the following DNS records:")

	// Apex (zone root) records cannot be CNAMEs per RFC 1034 §3.6.2; most
	// authoritative DNS providers reject them. The user needs ALIAS, ANAME,
	// or a Route53 alias record at the apex. We emit instructions for both
	// the apex and the www subdomain (which IS allowed to be a CNAME).
	if isZoneApexDomain(domain) {
		p.log.Info("  ⚠ %s is an apex (zone root) — CNAMEs at the apex are NOT valid per RFC 1034.", domain)
		p.log.Info("  Use one of:")
		p.log.Info("    • Route53:  ALIAS A  @    →  %s   (free, recommended if you use Route53)", cfDomain)
		p.log.Info("    • Cloudflare: CNAME  @    →  %s   (their flattening makes this work)", cfDomain)
		p.log.Info("    • Other providers: ALIAS / ANAME @ → %s", cfDomain)
		p.log.Info("  CNAME  www  →  %s   (subdomains can use plain CNAMEs)", cfDomain)
	} else {
		p.log.Info("  CNAME  %s  →  %s", domain, cfDomain)
	}

	p.log.Info("Detailed Guide: %s", dns.GuidePath)
	p.log.Info("════════════════════════════════════════════")
}

// issuedCertificateNames returns the names an issued certificate covers, or
// nil while it is not issued.
func (p *AWSProvider) issuedCertificateNames(ctx context.Context, certARN string) []string {
	return acmIssuedCertificateNames(ctx, acm.NewFromConfig(p.acmConfig()), certARN)
}

// acmCertificateIssued reports whether ACM says the certificate is ISSUED.
// Any lookup failure counts as not issued.
func acmCertificateIssued(ctx context.Context, client acmCertificateDescriber, certARN string) bool {
	return acmIssuedCertificateNames(ctx, client, certARN) != nil
}

// acmIssuedCertificateNames returns the primary name and the subject
// alternative names of an ISSUED certificate. A certificate that is not
// issued, or any lookup failure, gives nil.
func acmIssuedCertificateNames(ctx context.Context, client acmCertificateDescriber, certARN string) []string {
	descOutput, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{
		CertificateArn: aws.String(certARN),
	})
	if err != nil || descOutput.Certificate == nil {
		return nil
	}

	cert := descOutput.Certificate
	if cert.Status != acmtypes.CertificateStatusIssued {
		return nil
	}

	names := make([]string, 0, 1+len(cert.SubjectAlternativeNames))
	names = append(names, aws.ToString(cert.DomainName))

	return append(names, cert.SubjectAlternativeNames...)
}
