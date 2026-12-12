package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// schemaDoc is the slice of a JSON Schema this test reads: nested properties
// and their patterns.
type schemaDoc struct {
	Properties map[string]schemaDoc `json:"properties"`
	Pattern    string               `json:"pattern"`
}

// TestSchemaAppNameMatchesValidator keeps the app.name pattern in
// nextdeploy.schema.json in step with ValidateAppName, so an editor using the
// schema accepts exactly the names the loader accepts.
func TestSchemaAppNameMatchesValidator(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "nextdeploy.schema.json"))
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}

	var schema schemaDoc

	err = json.Unmarshal(raw, &schema)
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}

	pattern := regexp.MustCompile(schema.Properties["app"].Properties["name"].Pattern)

	for _, name := range []string{
		"a", "ab", "abc", "my-app", "a-", "-ab", "ab-", "app1", "Abc", "a_b",
		"a23456789012345678901234567890123456789012345678901234567890123",
		"a234567890123456789012345678901234567890123456789012345678901234",
	} {
		want := ValidateAppName(name) == nil
		if got := pattern.MatchString(name); got != want {
			t.Errorf("schema pattern on %q = %v, ValidateAppName accepts it = %v", name, got, want)
		}
	}
}
