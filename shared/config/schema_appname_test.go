package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// schemaDoc is the slice of a JSON Schema this test reads: nested properties,
// their patterns and their length limits.
type schemaDoc struct {
	Properties map[string]schemaDoc `json:"properties"`
	Pattern    string               `json:"pattern"`
	MinLength  int                  `json:"minLength"`
	MaxLength  int                  `json:"maxLength"`
}

// TestSchemaAppNameMatchesValidator keeps the app.name rules in
// nextdeploy.schema.json (pattern, minLength, maxLength) in step with
// ValidateAppName, so an editor using the schema accepts exactly the names
// the loader accepts.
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

	name := schema.Properties["app"].Properties["name"]
	pattern := regexp.MustCompile(name.Pattern)

	if name.MinLength == 0 || name.MaxLength == 0 {
		t.Fatalf("app.name in the schema has no length limits: %+v", name)
	}

	// An editor applies all three, as a JSON Schema validator does.
	accepts := func(candidate string) bool {
		return pattern.MatchString(candidate) && len(candidate) >= name.MinLength && len(candidate) <= name.MaxLength
	}

	for _, candidate := range []string{
		"a", "ab", "abc", "my-app", "a-", "-ab", "ab-", "app1", "Abc", "a_b",
		"a23456789012345678901234567890123456789012345678901234567890123",
		"a234567890123456789012345678901234567890123456789012345678901234",
	} {
		want := ValidateAppName(candidate) == nil
		if got := accepts(candidate); got != want {
			t.Errorf("schema accepts %q = %v, ValidateAppName accepts it = %v", candidate, got, want)
		}
	}
}
