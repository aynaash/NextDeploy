package server

import (
	_ "embed" // vpsReportTemplate is embedded from resource_view.html.
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
)

const (
	reportsDirPerm  = 0o750
	reportFilePerm  = 0o600
	reportTimeStamp = "20060102-150405"
	reportTimeHuman = "Mon Jan 2 15:04:05 MST 2006"
)

// vpsReportTemplate is the fmt template for the HTML deployment report. It
// lives in its own file so the HTML can be read and edited as HTML; the
// placeholders are filled, in order, by vpsReportArgs.
//
//go:embed resource_view.html
var vpsReportTemplate string

// VPSResourceMap holds the metadata for the visual report.
type VPSResourceMap struct {
	AppName        string
	Environment    string
	ServerIP       string
	CustomDomain   string
	Port           int
	DeploymentTime time.Time
	DNSProvider    string // "namecheap", "cloudflare", "godaddy", "route53", "other".
}

// GenerateVPSResourceView creates a premium HTML report of the provisioned
// resources under .nextdeploy/reports and returns the timestamped report path.
//
//nolint:gocritic // hugeParam: exported signature is used by cli/cmd/ship.go; a pointer would change the API.
func GenerateVPSResourceView(_ *config.AppConfig, resMap VPSResourceMap) (string, error) {
	// Save inside gitignored .nextdeploy/reports so deploys never pollute git status.
	return writeVPSReport(filepath.Join(".nextdeploy", "reports"), &resMap, renderVPSReport(&resMap))
}

// renderVPSReport fills the HTML report template from resMap.
func renderVPSReport(resMap *VPSResourceMap) string {
	return fmt.Sprintf(vpsReportTemplate, vpsReportArgs(resMap)...)
}

// vpsReportArgs returns the template arguments in placeholder order. Keep this
// list in step with the %s/%d verbs in resource_view.html.
func vpsReportArgs(resMap *VPSResourceMap) []any {
	return []any{
		resMap.AppName,      // <title>.
		resMap.AppName,      // <h1>.
		resMap.CustomDomain, // Live URL href.
		resMap.CustomDomain, // Live URL text.
		resMap.ServerIP,     // diagram: Target Server.
		resMap.AppName,      // diagram: app node name.
		resMap.Port,         // diagram: app node port (%d).
		resMap.ServerIP,     // Server Info: Public IP Address.
		resMap.Environment,  // Server Info: Environment.
		resMap.Port,         // Application: Internal Port (%d).
		resMap.CustomDomain, // Application: Public Domain href.
		resMap.CustomDomain, // Application: Public Domain text.
		shared.Version,      // footer: version.
		resMap.DeploymentTime.Format(reportTimeHuman), // footer: time.
	}
}

// writeVPSReport writes the report into reportsDir as a timestamped file plus
// a "-vps-latest.html" copy, and returns the timestamped path. The latest copy
// is best-effort: failing to write it is logged, not returned.
func writeVPSReport(reportsDir string, resMap *VPSResourceMap, htmlContent string) (string, error) {
	err := os.MkdirAll(reportsDir, reportsDirPerm)
	if err != nil {
		return "", fmt.Errorf("failed to create reports directory: %w", err)
	}

	timestamp := resMap.DeploymentTime.Format(reportTimeStamp)
	reportPath := filepath.Join(reportsDir, fmt.Sprintf("%s-vps-%s-report.html", resMap.AppName, timestamp))

	err = os.WriteFile(reportPath, []byte(htmlContent), reportFilePerm)
	if err != nil {
		return "", fmt.Errorf("failed to write report %s: %w", reportPath, err)
	}

	// Latest copy alongside timestamped report.
	latestPath := filepath.Join(reportsDir, resMap.AppName+"-vps-latest.html")

	err = os.WriteFile(latestPath, []byte(htmlContent), reportFilePerm)
	if err != nil {
		serverlogger.Warn("failed to write latest report copy %s: %v", latestPath, err)
	}

	return reportPath, nil
}
