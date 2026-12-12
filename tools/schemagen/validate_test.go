package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// doc is a nextdeploy.yml document as generic YAML/JSON values.
type doc = map[string]any

// absentKey is the type of absent.
type absentKey string

// absent, as a probe value, means "leave the key out".
const absent absentKey = "(absent)"

// compileSchema compiles the generated schema with a 2020-12 validator.
func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()

	data, err := generate(repoRoot)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	parsed, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}

	compiler := jsonschema.NewCompiler()

	err = compiler.AddResource(schemaID, parsed)
	if err != nil {
		t.Fatalf("add schema: %v", err)
	}

	schema, err := compiler.Compile(schemaID)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}

	return schema
}

// schemaVerdict validates value (YAML-shaped Go values) against the schema.
func schemaVerdict(t *testing.T, schema *jsonschema.Schema, value any) error {
	t.Helper()

	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("to JSON: %v", err)
	}

	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("parse instance: %v", err)
	}

	return schema.Validate(inst) //nolint:wrapcheck // the caller only checks nil.
}

// goVerdict loads value through config.LoadFromPath, the loader `ship` uses.
func goVerdict(t *testing.T, value any) error {
	t.Helper()

	data, err := yaml.Marshal(value)
	if err != nil {
		t.Fatalf("to YAML: %v", err)
	}

	return loadYAML(t, data)
}

// loadYAML writes data to a temporary nextdeploy.yml and loads it.
func loadYAML(t *testing.T, data []byte) error {
	t.Helper()

	path := filepath.Join(t.TempDir(), config.ConfigFile)

	err := os.WriteFile(path, data, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = config.LoadFromPath(path)

	return err //nolint:wrapcheck // the caller only checks nil.
}

// yamlToJSON converts a parsed YAML node to the value a JSON Schema validator
// sees. Unquoted dates stay strings, as for the string fields they land in.
func yamlToJSON(t *testing.T, yamlNode *yaml.Node) any {
	t.Helper()

	switch yamlNode.Kind {
	case yaml.DocumentNode:
		return yamlToJSON(t, yamlNode.Content[0])
	case yaml.AliasNode:
		return yamlToJSON(t, yamlNode.Alias)
	case yaml.MappingNode:
		out := doc{}
		for i := 0; i+1 < len(yamlNode.Content); i += 2 {
			out[yamlNode.Content[i].Value] = yamlToJSON(t, yamlNode.Content[i+1])
		}

		return out
	case yaml.SequenceNode:
		out := make([]any, 0, len(yamlNode.Content))
		for _, item := range yamlNode.Content {
			out = append(out, yamlToJSON(t, item))
		}

		return out
	case yaml.ScalarNode:
		if yamlNode.Tag == "!!timestamp" {
			return yamlNode.Value
		}

		var value any

		err := yamlNode.Decode(&value)
		if err != nil {
			t.Fatalf("decode scalar %q: %v", yamlNode.Value, err)
		}

		return value
	default:
		t.Fatalf("unexpected YAML node kind %v", yamlNode.Kind)

		return nil
	}
}

// fixtures are the nextdeploy.yml files the repository ships or tests with.
func fixtures(t *testing.T) []string {
	t.Helper()

	patterns := []string{
		"sample.nextdeploy.yml",
		"cli/internal/scaffold/templates/*/nextdeploy.yml",
		"evals/base/nextdeploy.yml",
		"evals/scenarios/*/*/nextdeploy.yml",
		"frontend/nextdeploy.yml",
		"test/stress/app/nextdeploy.yml",
	}

	var files []string

	for _, pattern := range patterns {
		matches, err := filepath.Glob(filepath.Join(repoRoot, pattern))
		if err != nil {
			t.Fatal(err)
		}

		files = append(files, matches...)
	}

	if len(files) < len(patterns) {
		t.Fatalf("found only %d fixtures: %v", len(files), files)
	}

	return files
}

// readFixture reads a fixture with the scaffold's __APP_NAME__ filled in.
func readFixture(t *testing.T, path string) (raw []byte, value any) {
	t.Helper()

	raw, err := os.ReadFile(path) // #nosec G304 -- a fixture path from fixtures().
	if err != nil {
		t.Fatal(err)
	}

	// Fill the placeholders the scaffolder fills (scaffold.go), as a new app
	// gets them.
	for placeholder, value := range map[string]string{
		"__APP_NAME__":       "probe-app",
		"__PLATFORM_NAME__":  "Probe",
		"__PLATFORM_SLUG__":  "probe",
		"__CF_COMPAT_DATE__": config.LatestCFCompatDate,
	} {
		raw = bytes.ReplaceAll(raw, []byte(placeholder), []byte(value))
	}

	var root yaml.Node

	err = yaml.Unmarshal(raw, &root)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}

	return raw, yamlToJSON(t, &root)
}

// TestFixturesPassSchema checks every shipped nextdeploy.yml against the
// generated schema.
func TestFixturesPassSchema(t *testing.T) {
	schema := compileSchema(t)

	for _, path := range fixtures(t) {
		t.Run(strings.TrimPrefix(path, repoRoot+"/"), func(t *testing.T) {
			_, value := readFixture(t, path)

			err := schemaVerdict(t, schema, value)
			if err != nil {
				t.Errorf("schema rejects it:\n%v", err)
			}
		})
	}
}

// TestFixturesLoad checks every shipped nextdeploy.yml through the Go loader:
// a sample or scaffold the CLI refuses is a broken first run.
func TestFixturesLoad(t *testing.T) {
	for _, path := range fixtures(t) {
		raw, _ := readFixture(t, path)

		err := loadYAML(t, raw)
		if err != nil {
			t.Errorf("%s: the loader refuses it: %v", path, err)
		}
	}
}

// TestUnknownKeysFail adds an unknown key to every object in every fixture
// the Go loader accepts: the schema must refuse it exactly when the loader
// does (KnownFields(true)), and allow it only in free-form maps.
func TestUnknownKeysFail(t *testing.T) {
	schema := compileSchema(t)
	rejected := 0

	for _, path := range fixtures(t) {
		_, value := readFixture(t, path)

		for _, objPath := range objectPaths(value, "") {
			mutated := deepCopy(value)
			objectAt(mutated, objPath)["zz_not_a_key"] = "x"

			goErr := goVerdict(t, mutated)
			schemaErr := schemaVerdict(t, schema, mutated)

			if (goErr == nil) != (schemaErr == nil) {
				t.Errorf("%s at %q: Go loader err=%v, schema err=%v", path, objPath, goErr, schemaErr)
			}

			if schemaErr != nil {
				rejected++
			}
		}
	}

	if rejected == 0 {
		t.Fatal("no unknown key was rejected; the check is not running")
	}
}

// objectPaths lists the slash-separated paths of every object in value.
func objectPaths(value any, prefix string) []string {
	var out []string

	switch typed := value.(type) {
	case doc:
		out = append(out, prefix)
		for key, child := range typed {
			out = append(out, objectPaths(child, prefix+"/"+key)...)
		}
	case []any:
		for i, child := range typed {
			out = append(out, objectPaths(child, fmt.Sprintf("%s/%d", prefix, i))...)
		}
	default:
		// Scalars hold no objects.
	}

	slices.Sort(out)

	return out
}

// objectAt returns the object at a path from objectPaths.
func objectAt(value any, path string) doc {
	for part := range strings.SplitSeq(strings.TrimPrefix(path, "/"), "/") {
		if part == "" {
			break
		}

		switch typed := value.(type) {
		case doc:
			value = typed[part]
		case []any:
			var idx int

			_, _ = fmt.Sscanf(part, "%d", &idx) //nolint:errcheck // paths come from objectPaths.
			value = typed[idx]
		default:
			return nil
		}
	}

	obj, isObject := value.(doc)
	if !isObject {
		return nil
	}

	return obj
}

// deepCopy copies a JSON-shaped value.
func deepCopy(value any) any {
	switch typed := value.(type) {
	case doc:
		out := make(doc, len(typed))
		for key, child := range typed {
			out[key] = deepCopy(child)
		}

		return out
	case []any:
		out := make([]any, len(typed))
		for i, child := range typed {
			out[i] = deepCopy(child)
		}

		return out
	default:
		return value
	}
}
