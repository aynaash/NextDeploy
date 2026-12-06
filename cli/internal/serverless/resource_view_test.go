package serverless

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/core"
	"github.com/aynaash/nextdeploy/shared/config"
)

func TestGenerateResourceView_CloudflareNativeReport(t *testing.T) {
	origWD, _ := os.Getwd()

	tmp := t.TempDir()
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	resMap := ServerlessResourceMap{
		Provider:       "cloudflare",
		AppName:        "demo-app",
		Environment:    "production",
		WorkerName:     "demo-app-production",
		WorkerURL:      "https://demo-app-production.acme.workers.dev",
		CustomDomain:   "demo.example.com",
		S3BucketName:   "nextdeploy-demo-app-production-assets",
		ActiveVersion:  "ver-123",
		Status:         "Online",
		BundleSizeKB:   2400,
		BundleGzipKB:   610,
		PlacementMode:  "smart",
		DeploymentTime: time.Now(),
		Bindings: []core.BindingSummary{
			{Name: "DB", Type: "d1", Target: "demo-db"},
			{Name: "AI", Type: "ai", Target: "workers-ai"},
		},
		ProvisionedResources: []core.ResourceSummary{
			{Kind: "d1", Name: "demo-db", ID: "d1-uuid-1"},
		},
	}

	reportPath, err := GenerateResourceView(&config.AppConfig{Name: "demo-app"}, resMap)
	if err != nil {
		t.Fatalf("GenerateResourceView: %v", err)
	}

	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}

	html := string(raw)
	for _, want := range []string{
		"Cloudflare Workers Report",
		"demo-app-production",
		"nextdeploy-demo-app-production-assets",
		"2400 KB raw (610 KB gzip)",
		"smart",
		"demo-db",
		"d1-uuid-1",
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
}
