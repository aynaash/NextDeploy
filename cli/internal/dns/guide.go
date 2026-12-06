// Package dns writes the DNS setup guide (.nextdeploy/dns.md) for a deploy.
package dns

import (
	"bytes"
	"embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"
)

const (
	// GuidePath is where generated DNS setup guides are written (inside
	// gitignored .nextdeploy/ so deploys never dirty the project root).
	GuidePath = ".nextdeploy/dns.md"

	docsURL = "https://nextdeploy.org/docs"

	guideDirMode  os.FileMode = 0o750
	guideFileMode os.FileMode = 0o600

	vpsTemplate        = "vps.md.tmpl"
	serverlessTemplate = "serverless.md.tmpl"

	// routingRecordCount is the apex record plus the www record.
	routingRecordCount = 2

	ttlAutomatic = "Automatic"
	typeCNAME    = "CNAME"
	hostApex     = "@"
	hostWWW      = "www"
)

// templateFS holds the guide's Markdown. The compiler fills it from the
// templates/ directory, so the CLI never reads templates from disk.
//
//go:embed templates/*.md.tmpl
var templateFS embed.FS

// ValidationRecord represents an SSL validation CNAME record.
type ValidationRecord struct {
	Name   string // The record name, as ACM returns it (e.g., "_5f2eb7.www.example.com.").
	Value  string // The target validation URL.
	Domain string // The full domain this record is for.
}

// recordRow is one DNS record as the user types it into their provider's panel.
type recordRow struct {
	Type  string
	Host  string
	Value string
	TTL   string
}

// validationRow is an ACM validation record, ready to display and to check with dig.
type validationRow struct {
	Number  int    // 1-based, for the heading.
	Purpose string // What the record proves, e.g. "Validates www.example.com".
	Lookup  string // The full name to pass to dig.
	Row     recordRow
}

// guideData is everything the templates read. Generated is an input (not
// time.Now() inside the template) so tests can render a fixed output.
type guideData struct {
	Generated        time.Time
	Domain           string
	DeploymentType   string
	ServerIP         string
	CloudFrontDomain string
	DocsURL          string
	Apex             recordRow
	WWW              recordRow
	Validations      []validationRow
	RecordCount      int
}

// GenerateServerlessGuide creates a comprehensive .nextdeploy/dns.md file for AWS Serverless deployments.
func GenerateServerlessGuide(domain, cfDomain string, records []ValidationRecord) error {
	return generate(serverlessTemplate, serverlessData(domain, cfDomain, records, time.Now()))
}

// GenerateVPSGuide creates a .nextdeploy/dns.md file for VPS deployments.
func GenerateVPSGuide(domain, serverIP string) error {
	return generate(vpsTemplate, vpsData(domain, serverIP, time.Now()))
}

// generate renders the whole guide into memory, then writes it in one call.
// A template error therefore never leaves a half-written dns.md behind.
func generate(name string, data *guideData) error {
	var buf bytes.Buffer

	err := renderGuide(&buf, name, data)
	if err != nil {
		return err
	}

	err = os.MkdirAll(filepath.Dir(GuidePath), guideDirMode)
	if err != nil {
		return fmt.Errorf("create DNS guide directory: %w", err)
	}

	// WriteFile's error covers the write and the close.
	err = os.WriteFile(GuidePath, buf.Bytes(), guideFileMode)
	if err != nil {
		return fmt.Errorf("write DNS guide: %w", err)
	}

	return nil
}

// renderGuide executes one guide template. It does no file I/O.
func renderGuide(out io.Writer, name string, data *guideData) error {
	tmpl, err := template.New("").Option("missingkey=error").ParseFS(templateFS, "templates/*.md.tmpl")
	if err != nil {
		return fmt.Errorf("parse DNS guide templates: %w", err)
	}

	err = tmpl.ExecuteTemplate(out, name, data)
	if err != nil {
		return fmt.Errorf("render DNS guide %s: %w", name, err)
	}

	return nil
}

func vpsData(domain, serverIP string, generated time.Time) *guideData {
	return &guideData{
		Generated:        generated,
		Domain:           domain,
		DeploymentType:   "VPS (Direct Server)",
		ServerIP:         serverIP,
		CloudFrontDomain: "",
		DocsURL:          docsURL,
		Apex:             recordRow{Type: "A", Host: hostApex, Value: serverIP, TTL: ttlAutomatic},
		WWW:              recordRow{Type: typeCNAME, Host: hostWWW, Value: domain, TTL: ttlAutomatic},
		Validations:      nil,
		RecordCount:      routingRecordCount,
	}
}

func serverlessData(domain, cfDomain string, records []ValidationRecord, generated time.Time) *guideData {
	validations := validationRows(domain, records)

	recordCount := len(validations)
	if cfDomain != "" {
		recordCount += routingRecordCount
	}

	return &guideData{
		Generated:        generated,
		Domain:           domain,
		DeploymentType:   "Serverless (AWS Lambda + CloudFront)",
		ServerIP:         "",
		CloudFrontDomain: cfDomain,
		DocsURL:          docsURL,
		// A CNAME can't sit at the zone apex (RFC 1034 §3.6.2), so the apex
		// needs the provider's ALIAS/ANAME, or Cloudflare's flattened CNAME.
		Apex:        recordRow{Type: "ALIAS / ANAME", Host: hostApex, Value: cfDomain, TTL: ttlAutomatic},
		WWW:         recordRow{Type: typeCNAME, Host: hostWWW, Value: cfDomain, TTL: ttlAutomatic},
		Validations: validations,
		RecordCount: recordCount,
	}
}

func validationRows(domain string, records []ValidationRecord) []validationRow {
	rows := make([]validationRow, 0, len(records))

	for i, rec := range records {
		host, lookup := splitRecordName(rec.Name, domain)
		_, validated, _ := strings.Cut(lookup, ".")

		rows = append(rows, validationRow{
			Number:  i + 1,
			Purpose: "Validates " + validated,
			Lookup:  lookup,
			Row: recordRow{
				Type:  typeCNAME,
				Host:  host,
				Value: strings.TrimSuffix(rec.Value, "."),
				TTL:   ttlAutomatic,
			},
		})
	}

	return rows
}

// splitRecordName turns an ACM record name into the Host field a DNS panel
// wants (no domain, no trailing dot) and the full name dig needs.
// "_abc.www.example.com." with domain "example.com" gives
// ("_abc.www", "_abc.www.example.com").
func splitRecordName(name, domain string) (host, lookup string) {
	name = strings.TrimSuffix(name, ".")
	suffix := "." + domain

	host, found := strings.CutSuffix(name, suffix)
	if found {
		return host, name
	}

	return name, name + suffix
}
