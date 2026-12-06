package dns

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readGuide(t *testing.T) string {
	t.Helper()

	data, err := os.ReadFile(GuidePath)
	if err != nil {
		t.Fatalf("read guide: %v", err)
	}

	return string(data)
}

func TestWriteCNAMERecordInstructions_ExactBytes(t *testing.T) {
	var builder strings.Builder

	writeCNAMERecordInstructions(&builder, "www", "example.com")

	want := "| Field | Value |\n" +
		"| :--- | :--- |\n" +
		"| **Type** | `CNAME` |\n" +
		"| **Host/Name** | `www` |\n" +
		"| **Value/Target** | `example.com` |\n" +
		"| **TTL** | `Automatic` (or 5-30 minutes) |\n\n"
	if builder.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", builder.String(), want)
	}
}

func TestGenerateVPSGuide(t *testing.T) {
	t.Chdir(t.TempDir())

	err := GenerateVPSGuide("example.com", "203.0.113.7")
	if err != nil {
		t.Fatalf("GenerateVPSGuide: %v", err)
	}

	guide := readGuide(t)
	for _, want := range []string{
		"Deployment Type: **VPS (Direct Server)**",
		"Server IP: **203.0.113.7**",
		"| **Value/IP** | `203.0.113.7` |",
		"| **Type** | `CNAME` |",
		"Ensures `www.example.com` works properly.",
		"Visit https://example.com to test",
		"### Namecheap",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("VPS guide missing %q", want)
		}
	}

	info, err := os.Stat(GuidePath)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != filePerm {
		t.Errorf("guide perm = %v, want %v", info.Mode().Perm(), os.FileMode(filePerm))
	}
}

func TestGenerateServerlessGuide(t *testing.T) {
	t.Chdir(t.TempDir())

	records := []ValidationRecord{
		{Name: "_abc", Value: "_v1.acm-validations.aws", Domain: "example.com"},
		{Name: "_def.www", Value: "_v2.acm-validations.aws", Domain: "www.example.com"},
	}

	err := GenerateServerlessGuide("example.com", "d111.cloudfront.net", records)
	if err != nil {
		t.Fatalf("GenerateServerlessGuide: %v", err)
	}

	guide := readGuide(t)
	for _, want := range []string{
		"Serverless (AWS Lambda + CloudFront)",
		"| **Value/Target** | `d111.cloudfront.net` |",
		"### Validation Record 1",
		"**Purpose**: Validates example.com (root domain)",
		"### Validation Record 2",
		"**Purpose**: Validates www.example.com",
		"## Final Checklist",
	} {
		if !strings.Contains(guide, want) {
			t.Errorf("serverless guide missing %q", want)
		}
	}
}

func TestGenerateServerlessGuide_Pending(t *testing.T) {
	t.Chdir(t.TempDir())

	err := GenerateServerlessGuide("example.com", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	guide := readGuide(t)
	if !strings.Contains(guide, "CloudFront domain not yet available") {
		t.Error("missing pending-CloudFront warning")
	}

	if !strings.Contains(guide, "No validation records needed") {
		t.Error("missing no-records note")
	}
}

func TestWriteGuideFile_Errors(t *testing.T) {
	t.Run("dir is a file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		err := os.WriteFile(filepath.Join(dir, filepath.Dir(GuidePath)), []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}

		err = GenerateVPSGuide("example.com", "1.2.3.4")
		if err == nil || !strings.Contains(err.Error(), "failed to create DNS guide directory") {
			t.Errorf("err = %v, want directory error", err)
		}
	})

	t.Run("guide path is a dir", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		err := os.MkdirAll(filepath.Join(dir, GuidePath), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		err = GenerateVPSGuide("example.com", "1.2.3.4")
		if err == nil || !strings.Contains(err.Error(), "failed to write DNS guide") {
			t.Errorf("err = %v, want write error", err)
		}
	})
}

func TestProviderHostFormats(t *testing.T) {
	tests := []struct {
		name     string
		provider ProviderRules
		host     string
		want     string
	}{
		{name: "namecheap strips domain", provider: NamecheapRules, host: "_abc.example.com.", want: "_abc"},
		{name: "namecheap bare host", provider: NamecheapRules, host: "www", want: "www"},
		{name: "cloudflare trailing dot", provider: CloudflareRules, host: "_abc.example.com.", want: "_abc.example.com"},
		{name: "godaddy trailing dot", provider: GoDaddyRules, host: "www.", want: "www"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := FormatHostForProvider(testCase.provider, testCase.host); got != testCase.want {
				t.Errorf("FormatHostForProvider(%s, %q) = %q, want %q",
					testCase.provider.Name, testCase.host, got, testCase.want)
			}
		})
	}
}

func TestGenerateQuickReference(t *testing.T) {
	got := GenerateQuickReference("example.com", "d1.cloudfront.net", []ValidationRecord{
		{Name: "_abc", Value: "_v.acm", Domain: "example.com"},
	})

	want := "# Quick DNS Reference\n\n" + mdTableHeader + mdTableSep +
		"| CNAME | `@` | `d1.cloudfront.net` |\n" +
		"| CNAME | `www` | `d1.cloudfront.net` |\n" +
		"| CNAME | `_abc` | `_v.acm` |\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
