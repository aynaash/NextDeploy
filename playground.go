// Package dns provides DNS record generation and provider-specific setup
// guides for NextDeploy deployments.
package dns

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// GuidePath is where generated DNS setup guides are written (inside
	// gitignored .nextdeploy/ so deploys never dirty the project root).
	GuidePath = ".nextdeploy/dns.md"

	mdTableHeader = "| Type | Host (Name) | Target (Value) |\n"
	mdTableSep    = "| :--- | :--- | :--- |\n"
	docsURL       = "https://nextdeploy.org/docs"

	dirPerm  = 0o750
	filePerm = 0o600
	splitN   = 2
)

// ValidationRecord represents an SSL validation CNAME record.
type ValidationRecord struct {
	Name   string // The host/subdomain part (e.g., "_5f2eb7..." or "_5ab8c33.www").
	Value  string // The target validation URL.
	Domain string // The full domain this record is for.
}

// RoutingRecord represents a traffic routing record.
type RoutingRecord struct {
	Host  string // "@", "www", or subdomain.
	Value string // Target (CloudFront domain or IP).
	Type  string // "CNAME" or "A".
}

// ProviderRules describes how a given DNS provider expects record fields.
type ProviderRules struct {
	Name             string
	HostFormat       func(host string) string // How to format the host field.
	NeedsTrailingDot bool                     // Whether values need trailing dots.
	Notes            []string
}

// NamecheapRules holds Namecheap-specific record formatting rules.
//
//nolint:gochecknoglobals // Provider rule sets are immutable singletons.
var NamecheapRules = ProviderRules{
	Name: "Namecheap",
	HostFormat: func(host string) string {
		// Remove any trailing dots and the domain part.
		host = strings.TrimSuffix(host, ".")
		if strings.Contains(host, ".") {
			// Keep subdomain structure but remove domain.
			parts := strings.SplitN(host, ".", splitN)

			return parts[0]
		}

		return host
	},
	NeedsTrailingDot: false,
	Notes: []string{
		"NEVER include your domain name in the Host field",
		"For www SSL records: include '.www' in Host (e.g., '_hash.www')",
		"Root domain uses '@' or leave blank",
		"TTL can be left as 'Automatic'",
	},
}

// CloudflareRules holds Cloudflare-specific record formatting rules.
//
//nolint:gochecknoglobals // Provider rule sets are immutable singletons.
var CloudflareRules = ProviderRules{
	Name: "Cloudflare",
	HostFormat: func(host string) string {
		return strings.TrimSuffix(host, ".")
	},
	NeedsTrailingDot: false,
	Notes: []string{
		"Set proxy status to DNS only (gray cloud) for SSL validation records",
		"Orange cloud (proxied) can be used for root/www AFTER SSL is issued",
	},
}

// GoDaddyRules holds GoDaddy-specific record formatting rules.
//
//nolint:gochecknoglobals // Provider rule sets are immutable singletons.
var GoDaddyRules = ProviderRules{
	Name: "GoDaddy",
	HostFormat: func(host string) string {
		return strings.TrimSuffix(host, ".")
	},
	NeedsTrailingDot: false,
	Notes: []string{
		"Points to field should NOT have trailing dot",
		"Use '@' for root domain",
	},
}

// writeGuideFile renders the guide into a buffer and writes it to GuidePath
// in a single call. Writing once (instead of line-by-line to *os.File)
// eliminates per-call error handling noise.
func writeGuideFile(render func(*strings.Builder)) error {
	if err := os.MkdirAll(filepath.Dir(GuidePath), dirPerm); err != nil {
		return fmt.Errorf("failed to create DNS guide directory: %w", err)
	}

	var builder strings.Builder

	render(&builder)

	if err := os.WriteFile(GuidePath, []byte(builder.String()), filePerm); err != nil {
		return fmt.Errorf("failed to write DNS guide: %w", err)
	}

	return nil
}

// GenerateServerlessGuide creates a comprehensive .nextdeploy/dns.md file for AWS Serverless deployments.
func GenerateServerlessGuide(domain, cfDomain string, records []ValidationRecord) error {
	return writeGuideFile(func(builder *strings.Builder) {
		writeHeader(builder, domain, "Serverless (AWS Lambda + CloudFront)")
		writeImportantNotice(builder)
		writePropagationInfo(builder)

		// Step 1: CloudFront routing records.
		writeRoutingSection(builder, cfDomain)

		// Step 2: SSL validation records.
		writeSSLValidationSection(builder, domain, records)

		// Provider-specific guidance.
		writeProviderGuidance(builder, domain)

		// Common pitfalls.
		writePitfallsSection(builder)

		// Verification instructions.
		writeVerificationSection(builder)

		// Final steps.
		writeFinalSteps(builder)
	})
}

// GenerateVPSGuide creates a .nextdeploy/dns.md file for VPS deployments.
func GenerateVPSGuide(domain, serverIP string) error {
	return writeGuideFile(func(builder *strings.Builder) {
		writeHeader(builder, domain, "VPS (Direct Server)")
		fmt.Fprintf(builder, "Server IP: **%s**\n\n", serverIP)
		writeImportantNotice(builder)
		writePropagationInfo(builder)

		// Step 1: Root A record.
		builder.WriteString("## 📍 Step 1: Root Domain A Record\n\n")
		builder.WriteString("Points your main domain directly to your server.\n\n")
		writeARecordInstructions(builder, "@", serverIP)
		builder.WriteString("\n")

		// Step 2: WWW CNAME record.
		builder.WriteString("## 🔄 Step 2: WWW Subdomain\n\n")
		fmt.Fprintf(builder, "Ensures `www.%s` works properly.\n\n", domain)
		writeCNAMERecordInstructions(builder, "www", domain, "CNAME")
		builder.WriteString("\n")

		writeProviderGuidance(builder, domain)
		writePitfallsSection(builder)
		writeVerificationSection(builder)

		// VPS-specific final steps.
		builder.WriteString("## 🚀 Final Steps\n\n")
		builder.WriteString("1. ✅ Save both records in your DNS panel\n")
		builder.WriteString("2. ⏱️ Wait 5-10 minutes for propagation\n")
		builder.WriteString("3. 🔒 SSL will be automatically provisioned by Caddy on first visit\n")
		fmt.Fprintf(builder, "4. 🌐 Visit https://%s to test\n\n", domain)
	})
}

func writeHeader(builder *strings.Builder, domain, deploymentType string) {
	builder.WriteString("# 🌐 NextDeploy DNS Setup Guide\n\n")
	fmt.Fprintf(builder, "Target Domain: **%s**\n", domain)
	fmt.Fprintf(builder, "Deployment Type: **%s**\n", deploymentType)
	fmt.Fprintf(builder, "Generated: `%s`\n\n", time.Now().Format("2006-01-02 15:04:05 MST"))
}

func writeImportantNotice(builder *strings.Builder) {
	builder.WriteString("> [!IMPORTANT]\n")
	builder.WriteString("> This guide contains **exact** values for your domain. Copy them precisely.\n")
	builder.WriteString("> DNS changes can take 5-60 minutes to propagate worldwide.\n")
	fmt.Fprintf(builder, "> 📚 [Full Documentation](%s)\n\n", docsURL)
}

func writePropagationInfo(builder *strings.Builder) {
	builder.WriteString("### ⏱️ DNS Propagation Timeline\n\n")
	builder.WriteString("| DNS Server | Typical Time |\n")
	builder.WriteString("| :--- | :--- |\n")
	builder.WriteString("| Namecheap/Provider | ⚡ Instant (once saved) |\n")
	builder.WriteString("| Google (8.8.8.8) | 5-30 minutes |\n")
	builder.WriteString("| Cloudflare (1.1.1.1) | 5-30 minutes |\n")
	builder.WriteString("| Worldwide | 24-48 hours max |\n\n")
}

func writeRoutingSection(builder *strings.Builder, cfDomain string) {
	builder.WriteString("## 🎯 Step 1: Point Domain to CloudFront\n\n")

	if cfDomain == "" {
		builder.WriteString("> [!WARNING]\n")
		builder.WriteString("> CloudFront domain not yet available. ")
		builder.WriteString("Run `nextdeploy ship` after SSL validation.\n\n")

		return
	}

	builder.WriteString("These records connect your domain to AWS's global edge network.\n\n")

	// Root record.
	builder.WriteString("### 📍 Root Domain Record\n\n")
	writeCNAMERecordInstructions(builder, "@", cfDomain, "CNAME")

	// WWW record.
	builder.WriteString("### 🔄 WWW Subdomain Record\n\n")
	writeCNAMERecordInstructions(builder, "www", cfDomain, "CNAME")
}

func writeSSLValidationSection(builder *strings.Builder, domain string, records []ValidationRecord) {
	builder.WriteString("## 🔒 Step 2: SSL Certificate Validation\n\n")

	if len(records) == 0 {
		builder.WriteString("No validation records needed - certificate may already be issued!\n")
		builder.WriteString("Check AWS Certificate Manager console to verify.\n\n")

		return
	}

	fmt.Fprintf(
		builder,
		"AWS needs to verify you own `%s` and `www.%s` before issuing HTTPS certificates.\n\n",
		domain, domain,
	)
	builder.WriteString("Add **BOTH** of these CNAME records exactly as shown:\n\n")

	for i, record := range records {
		fmt.Fprintf(builder, "### Validation Record %d\n", i+1)
		fmt.Fprintf(builder, "**Purpose**: %s\n\n", getRecordPurpose(record, domain))
		writeCNAMERecordInstructions(builder, record.Name, record.Value, "CNAME")
	}
}

func writeCNAMERecordInstructions(builder *strings.Builder, host, value, recordType string) {
	builder.WriteString("| Field | Value |\n")
	builder.WriteString("| :--- | :--- |\n")
	fmt.Fprintf(builder, "| **Type** | `%s` |\n", recordType)
	fmt.Fprintf(builder, "| **Host/Name** | `%s` |\n", host)
	fmt.Fprintf(builder, "| **Value/Target** | `%s` |\n", value)
	builder.WriteString("| **TTL** | `Automatic` (or 5-30 minutes) |\n\n")
}

func writeARecordInstructions(builder *strings.Builder, host, ip string) {
	builder.WriteString("| Field | Value |\n")
	builder.WriteString("| :--- | :--- |\n")
	builder.WriteString("| **Type** | `A Record` |\n")
	fmt.Fprintf(builder, "| **Host/Name** | `%s` |\n", host)
	fmt.Fprintf(builder, "| **Value/IP** | `%s` |\n", ip)
	builder.WriteString("| **TTL** | `Automatic` |\n\n")
}

func writeProviderGuidance(builder *strings.Builder, domain string) {
	builder.WriteString("## 📋 Provider-Specific Instructions\n\n")

	// Namecheap.
	builder.WriteString("### Namecheap\n\n")
	builder.WriteString("| Do | Don't |\n")
	builder.WriteString("| :--- | :--- |\n")
	fmt.Fprintf(
		builder,
		"| ✅ Use `@` for root domain | ❌ Never include `.%s` in Host field |\n",
		domain,
	)
	builder.WriteString("| ✅ For www SSL: `_hash.www` in Host | ❌ Don't add trailing dots |\n")
	builder.WriteString("| ✅ Copy values exactly as shown | ❌ Don't add extra spaces |\n\n")

	// Cloudflare.
	builder.WriteString("### Cloudflare\n\n")
	builder.WriteString("⚠️ **Critical**: For SSL validation records, ")
	builder.WriteString("ensure the cloud icon is **gray** (DNS only)\n\n")
	builder.WriteString("| Record Type | Proxy Status |\n")
	builder.WriteString("| :--- | :--- |\n")
	builder.WriteString("| SSL Validation Records | ⚪ Gray cloud (DNS only) |\n")
	builder.WriteString("| Root/WWW (after SSL) | 🟠 Orange cloud (proxied) optional |\n\n")

	// GoDaddy.
	builder.WriteString("### GoDaddy\n\n")
	builder.WriteString("- Use **@** for root domain\n")
	builder.WriteString("- Points to field should NOT have trailing dot\n")
	builder.WriteString("- TTL can be left as 1 hour\n\n")
}

func writePitfallsSection(builder *strings.Builder) {
	builder.WriteString("## ⚠️ Common Pitfalls to Avoid\n\n")

	pitfalls := []struct {
		Bad  string
		Good string
		Why  string
	}{
		{
			Bad:  "_5f2eb7...nextdeploy.org",
			Good: "_5f2eb7...",
			Why:  "Host field should NOT include your domain name",
		},
		{
			Bad:  "_hash.www.nextdeploy.org",
			Good: "_hash.www",
			Why:  "For www SSL records, stop at '.www'",
		},
		{
			Bad:  "value.acm-validations.aws.",
			Good: "value.acm-validations.aws",
			Why:  "Most providers don't want trailing dots in the Value field",
		},
		{
			Bad:  "Waiting 2 minutes and giving up",
			Good: "Waiting 30+ minutes for propagation",
			Why:  "DNS propagation takes time - be patient!",
		},
	}

	builder.WriteString("| ❌ Wrong | ✅ Correct | Why |\n")
	builder.WriteString("| :--- | :--- | :--- |\n")

	for _, p := range pitfalls {
		fmt.Fprintf(builder, "| `%s` | `%s` | %s |\n", p.Bad, p.Good, p.Why)
	}

	builder.WriteString("\n")
}

func writeVerificationSection(builder *strings.Builder) {
	builder.WriteString("## 🔍 How to Verify Records\n\n")
	builder.WriteString("After adding records, verify they're working:\n\n")
	builder.WriteString("```bash\n")
	builder.WriteString("# Check root domain\n")
	builder.WriteString("dig nextdeploy.org CNAME +short\n\n")
	builder.WriteString("# Check SSL validation records\n")
	builder.WriteString("dig _5f2eb7...nextdeploy.org CNAME +short\n")
	builder.WriteString("dig @8.8.8.8 _hash.www.nextdeploy.org CNAME +short  # Use Google DNS\n\n")
	builder.WriteString("# Watch for propagation\n")
	builder.WriteString("watch -n 60 'dig @8.8.8.8 _hash.www.nextdeploy.org CNAME +short'\n")
	builder.WriteString("```\n\n")
	builder.WriteString("**Expected output**: You should see the target value ")
	builder.WriteString("(CloudFront domain or validation string)\n\n")
}

func writeFinalSteps(builder *strings.Builder) {
	builder.WriteString("## Final Checklist\n\n")
	builder.WriteString("- [ ] All 4 records added (2 routing + 2 SSL validation)\n")
	builder.WriteString("- [ ] Host fields don't include domain name\n")
	builder.WriteString("- [ ] No trailing dots in any fields\n")
	builder.WriteString("- [ ] Waited 10+ minutes for propagation\n")
	builder.WriteString("- [ ] Verified with `dig @8.8.8.8`\n")
	builder.WriteString("- [ ] Run `nextdeploy ship` to complete\n\n")
	builder.WriteString("---\n")
	fmt.Fprintf(
		builder,
		"*Need help? Visit [nextdeploy.org/docs](%s) or run `nextdeploy support`*\n",
		docsURL,
	)
}

// getRecordPurpose determines the human-readable purpose of a validation record.
func getRecordPurpose(record ValidationRecord, domain string) string {
	if strings.Contains(record.Name, ".www") {
		return "Validates www." + domain
	}

	return fmt.Sprintf("Validates %s (root domain)", domain)
}

// FormatHostForProvider formats a host value according to provider rules.
func FormatHostForProvider(provider ProviderRules, host string) string {
	return provider.HostFormat(host)
}

// GenerateQuickReference generates a quick reference table for all records.
func GenerateQuickReference(_, cfDomain string, records []ValidationRecord) string {
	var builder strings.Builder

	builder.WriteString("# Quick DNS Reference\n\n")
	builder.WriteString(mdTableHeader)
	builder.WriteString(mdTableSep)

	// Routing records.
	fmt.Fprintf(&builder, "| CNAME | `@` | `%s` |\n", cfDomain)
	fmt.Fprintf(&builder, "| CNAME | `www` | `%s` |\n", cfDomain)

	// Validation records.
	for _, record := range records {
		fmt.Fprintf(&builder, "| CNAME | `%s` | `%s` |\n", record.Name, record.Value)
	}

	return builder.String()
}
