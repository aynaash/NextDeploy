package config

import (
	"path/filepath"
	"testing"
)

// TestSampleConfigLoadsStrictly keeps the repo's sample.nextdeploy.yml (shipped
// in release archives) in step with the schema: it must pass the strict loader.
func TestSampleConfigLoadsStrictly(t *testing.T) {
	t.Setenv("VPS_HOST", "203.0.113.10")

	_, err := LoadFromPath(filepath.Join("..", "..", "sample.nextdeploy.yml"))
	if err != nil {
		t.Fatalf("sample.nextdeploy.yml does not load: %v", err)
	}
}
