package daemon

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

// The nested detected_features and resources objects in metadata.json used
// to be untagged, so encoding/json wrote their Go field names as keys. The
// explicit tags added for musttag must keep those exact keys: a daemon must
// still read metadata.json files written by older CLIs, and vice versa.
func TestMetadataNestedKeysAreTheOldGoFieldNames(t *testing.T) {
	t.Parallel()

	var payload nextcore.NextCorePayload

	payload.DetectedFeatures = &nextcore.DetectedFeatures{
		HasYouTube:         true,
		HasGoogleFonts:     false,
		HasGoogleAnalytics: false,
		HasStripe:          false,
		HasCloudinary:      false,
		HasExternalImages:  nil,
		HasServerActions:   false,
		HasI18n:            false,
		UserDefinedCSP:     false,
		AllowedOrigins:     nil,
		DistDir:            ".next",
		ExportDir:          "out",
	}
	payload.Resources = &config.ResourceLimits{CPUQuota: "50%", MemoryMax: "1G", MemoryHigh: "800M"}

	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	var decoded map[string]json.RawMessage

	err = json.Unmarshal(data, &decoded)
	if err != nil {
		t.Fatal(err)
	}

	assertObjectKeys(t, decoded["detected_features"], []string{
		"AllowedOrigins", "DistDir", "ExportDir", "HasCloudinary", "HasExternalImages",
		"HasGoogleAnalytics", "HasGoogleFonts", "HasI18n", "HasServerActions",
		"HasStripe", "HasYouTube", "UserDefinedCSP",
	})
	assertObjectKeys(t, decoded["resources"], []string{"CPUQuota", "MemoryHigh", "MemoryMax"})
}

// A metadata.json written before the tags existed still decodes through
// readMetadata with every nested field populated.
func TestReadMetadataDecodesPreTagFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeCommandHandlerFile(t, filepath.Join(dir, "metadata.json"), `{
		"app_name": "old",
		"detected_features": {"HasStripe": true, "AllowedOrigins": ["https://a.example"]},
		"resources": {"CPUQuota": "25%", "MemoryMax": "512M", "MemoryHigh": "400M"}
	}`)

	meta, err := readMetadata(dir)
	if err != nil {
		t.Fatal(err)
	}

	if meta.DetectedFeatures == nil || !meta.DetectedFeatures.HasStripe ||
		!slices.Equal(meta.DetectedFeatures.AllowedOrigins, []string{"https://a.example"}) {
		t.Errorf("detected features = %+v", meta.DetectedFeatures)
	}

	want := config.ResourceLimits{CPUQuota: "25%", MemoryMax: "512M", MemoryHigh: "400M"}
	if meta.Resources == nil || *meta.Resources != want {
		t.Errorf("resources = %+v, want %+v", meta.Resources, want)
	}
}

func assertObjectKeys(t *testing.T, raw json.RawMessage, want []string) {
	t.Helper()

	var object map[string]json.RawMessage

	err := json.Unmarshal(raw, &object)
	if err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}

	got := make([]string, 0, len(object))
	for key := range object {
		got = append(got, key)
	}

	slices.Sort(got)

	if !slices.Equal(got, want) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}
