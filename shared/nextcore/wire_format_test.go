package nextcore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// metadata.json is read by the daemon, so the explicit json tags on
// DetectedFeatures must keep the keys it always had: the Go field names.
func TestDetectedFeaturesJSONKeysAreFieldNames(t *testing.T) {
	t.Parallel()

	features := DetectedFeatures{
		HasYouTube:         true,
		HasGoogleFonts:     false,
		HasGoogleAnalytics: true,
		HasStripe:          false,
		HasCloudinary:      true,
		HasExternalImages:  []string{"img.example.com"},
		HasServerActions:   true,
		HasI18n:            false,
		UserDefinedCSP:     true,
		AllowedOrigins:     []string{"https://a.example.com"},
		DistDir:            ".next",
		ExportDir:          "out",
	}

	got, err := json.Marshal(&features)
	if err != nil {
		t.Fatal(err)
	}

	const want = `{"HasYouTube":true,"HasGoogleFonts":false,"HasGoogleAnalytics":true,"HasStripe":false,` +
		`"HasCloudinary":true,"HasExternalImages":["img.example.com"],"HasServerActions":true,"HasI18n":false,` +
		`"UserDefinedCSP":true,"AllowedOrigins":["https://a.example.com"],"DistDir":".next","ExportDir":"out"}`
	if string(got) != want {
		t.Fatalf("DetectedFeatures wire format changed\n got: %s\nwant: %s", got, want)
	}

	var back DetectedFeatures

	err = json.Unmarshal(got, &back)
	if err != nil {
		t.Fatal(err)
	}

	if !back.HasYouTube || back.ExportDir != "out" || len(back.AllowedOrigins) != 1 {
		t.Fatalf("round trip lost data: %+v", back)
	}
}

// "config" was tagged omitempty, which encoding/json ignores on a struct, so
// it was always written. Dropping the inert option must keep it that way, and
// metadata.json must still round-trip through LoadMetadata.
func TestMetadataAlwaysEmitsConfig(t *testing.T) {
	t.Chdir(t.TempDir())

	err := os.MkdirAll(filepath.Dir(MetadataFileName), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	var payload NextCorePayload

	payload.AppName = "demo"

	err = createBuildLock(&payload, "hash", "")
	if err != nil {
		t.Fatal(err)
	}

	written, err := os.ReadFile(MetadataFileName)
	if err != nil {
		t.Fatal(err)
	}

	const zeroConfig = `"config": {
    "app_name": "",
    "domain": "",
    "port": 0,
    "environment": "",
    "target_type": ""
  },`
	if !strings.Contains(string(written), zeroConfig) {
		t.Fatalf("zero config not emitted as\n%s\nin:\n%s", zeroConfig, written)
	}

	payload.Config = config.SafeConfig{
		AppName:     "demo",
		Domain:      "example.com",
		Port:        3000,
		Environment: "production",
		TargetType:  "vps",
		HSTS:        nil,
		// zero values are omitted from the wire format (omitempty).
		BehindCloudflare: false,
		WAF:              nil,
		CSP:              nil,
		TrustedProxies:   nil,
		ProxyProtocol:    false,
		OriginCA:         false,
		DNSProvider:      "",
	}

	err = createBuildLock(&payload, "hash", "")
	if err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadMetadata()
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(loaded.Config, payload.Config) || loaded.AppName != "demo" {
		t.Fatalf("metadata round trip = %+v, want config %+v", loaded.Config, payload.Config)
	}
}
