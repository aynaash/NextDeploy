package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// repoRoot is the repository root, two levels above this package.
const repoRoot = "../.."

// TestSchemaUpToDate fails when the committed schema differs from what the Go
// types generate: a config key, comment or override changed without
// regenerating.
func TestSchemaUpToDate(t *testing.T) {
	want, err := generate(repoRoot)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(repoRoot, schemaFile))
	if err != nil {
		t.Fatalf("read %s: %v", schemaFile, err)
	}

	if !bytes.Equal(got, want) {
		t.Fatalf("%s is out of date with the Go config types in %s.\n"+
			"Regenerate it and commit the result:\n\n\t%s\n\n"+
			"Do not edit the file by hand: enums, patterns and defaults live in tools/schemagen/overrides.go.",
			schemaFile, configDir, regenerateHint)
	}
}

// TestGenerateIsDeterministic guards the sorted, stable output.
func TestGenerateIsDeterministic(t *testing.T) {
	first, err := generate(repoRoot)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	second, err := generate(repoRoot)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	if !bytes.Equal(first, second) {
		t.Fatal("two runs produced different schemas")
	}

	if !bytes.HasSuffix(first, []byte("}\n")) {
		t.Error("schema should end with a newline")
	}

	escaped := "\\" + "u00"
	if bytes.Contains(first, []byte(escaped+"3c")) || bytes.Contains(first, []byte(escaped+"26")) {
		t.Error("descriptions should not HTML-escape < > &")
	}
}

func TestGenerate_MissingConfigDir(t *testing.T) {
	_, err := generate(t.TempDir())
	if err == nil {
		t.Fatal("want an error when shared/config is missing")
	}
}

// TestRun writes the schema into a temporary module and reports failures.
func TestRun(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module example.com/probe\n")
	mustWrite(t, filepath.Join(dir, configDir, "types.go"), "package config\n")

	t.Chdir(filepath.Join(dir, configDir))

	var stderr bytes.Buffer
	if code := run(&stderr); code != 0 {
		t.Fatalf("run = %d, stderr %q", code, stderr.String())
	}

	data, err := os.ReadFile(filepath.Join(dir, schemaFile)) // #nosec G304 -- inside t.TempDir().
	if err != nil {
		t.Fatalf("schema not written: %v", err)
	}

	if !bytes.Contains(data, []byte(draft2020)) {
		t.Error("written schema has no $schema")
	}
}

func TestRun_NoModule(t *testing.T) {
	t.Chdir(t.TempDir())

	var stderr bytes.Buffer
	if code := run(&stderr); code != 1 {
		t.Fatalf("run = %d, want 1", code)
	}

	if !strings.Contains(stderr.String(), errNoModuleRoot.Error()) {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRun_ParseErrorAndBrokenStderr(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module example.com/probe\n")
	mustWrite(t, filepath.Join(dir, configDir, "bad.go"), "package config\nfunc {\n")
	t.Chdir(dir)

	if code := run(failingWriter{}); code != 1 {
		t.Fatalf("run = %d, want 1", code)
	}
}

func TestRun_WriteError(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "go.mod"), "module example.com/probe\n")
	mustWrite(t, filepath.Join(dir, configDir, "types.go"), "package config\n")
	// A directory where the schema file goes makes the write fail.
	err := os.Mkdir(filepath.Join(dir, schemaFile), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(dir)

	var stderr bytes.Buffer
	if code := run(&stderr); code != 1 {
		t.Fatalf("run = %d, want 1", code)
	}

	if !strings.Contains(stderr.String(), "write "+schemaFile) {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestRun_GetwdError(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// Removing the working directory makes os.Getwd fail on Unix.
	err := os.Remove(dir)
	if err != nil {
		t.Skipf("cannot remove the working directory here: %v", err)
	}

	var stderr bytes.Buffer
	if code := run(&stderr); code != 1 {
		t.Skip("os.Getwd still works in a removed directory on this platform")
	}
}

type failingWriter struct{}

var errBrokenWriter = errors.New("broken writer")

func (failingWriter) Write([]byte) (int, error) { return 0, errBrokenWriter }

func mustWrite(t *testing.T, path, content string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(content), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

// Toy types for the walker.

type inner struct {
	// Leaf is documented.
	Leaf string `yaml:"leaf"`
}

// Embedded is exported: an embedded struct of an unexported type is an
// unexported field, which the walker skips.
type Embedded struct {
	Shared string `yaml:"shared"`
}

type tree struct {
	Embedded

	Name     string                    `yaml:"name"`
	Default  string                    // no tag: lower-cased field name.
	Skipped  string                    `yaml:"-"`
	unexport string                    //nolint:unused // exercises the unexported-field skip via reflection.
	Inline   inner                     `yaml:",inline"`
	Child    *inner                    `yaml:"child,omitempty"`
	List     []inner                   `yaml:"list"`
	ByName   map[string]*inner         `yaml:"by_name"`
	Free     map[string]any            `yaml:"free"`
	Anything any                       `yaml:"anything"`
	Count    uint16                    `yaml:"count"`
	Ratio    float32                   `yaml:"ratio"`
	On       *bool                     `yaml:"on"`
	Deep     map[string]map[string]int `yaml:"deep"`
}

func TestBuildSchema_Tree(t *testing.T) {
	docs := &docIndex{
		types:  map[string]string{"inner": "An inner block."},
		fields: map[string]map[string]string{"tree": {"Name": "The name."}},
	}
	list := []override{{paths: []string{"name"}, mirror: "test", required: true, set: node{"minLength": 1}}}

	schema, err := buildSchema(reflect.TypeFor[tree](), docs, list, nil)
	if err != nil {
		t.Fatal(err)
	}

	got, err := encode(schema)
	if err != nil {
		t.Fatal(err)
	}

	want := `{
  "additionalProperties": false,
  "properties": {
    "anything": {},
    "by_name": {
      "additionalProperties": {
        "additionalProperties": false,
        "properties": {
          "leaf": {
            "type": "string"
          }
        },
        "type": "object"
      },
      "type": "object"
    },
    "child": {
      "additionalProperties": false,
      "description": "An inner block.",
      "properties": {
        "leaf": {
          "type": "string"
        }
      },
      "type": "object"
    },
    "count": {
      "minimum": 0,
      "type": "integer"
    },
    "deep": {
      "additionalProperties": {
        "additionalProperties": {
          "type": "integer"
        },
        "type": "object"
      },
      "type": "object"
    },
    "default": {
      "type": "string"
    },
    "free": {
      "type": "object"
    },
    "leaf": {
      "type": "string"
    },
    "list": {
      "items": {
        "additionalProperties": false,
        "properties": {
          "leaf": {
            "type": "string"
          }
        },
        "type": "object"
      },
      "type": "array"
    },
    "name": {
      "description": "The name.",
      "minLength": 1,
      "type": "string"
    },
    "on": {
      "type": "boolean"
    },
    "ratio": {
      "type": "number"
    },
    "shared": {
      "type": "string"
    }
  },
  "required": [
    "name"
  ],
  "type": "object"
}
`
	if string(got) != want {
		t.Errorf("schema =\n%s\nwant\n%s", got, want)
	}
}

type recursive struct {
	Next *recursive `yaml:"next"`
}

type intKeys struct {
	M map[int]string `yaml:"m"`
}

type chanField struct {
	C chan int `yaml:"c"`
}

type dupKeys struct {
	X     string // yaml.v3 default key: "x".
	Other string `yaml:"x"`
}

type dupInline struct {
	A     string `yaml:"leaf"`
	Inner inner  `yaml:",inline"`
}

type selfDecoding struct {
	V string `yaml:"v"`
}

func (s *selfDecoding) UnmarshalYAML(value *yaml.Node) error {
	return value.Decode(&s.V) //nolint:wrapcheck // test type; the error is not inspected.
}

type withSelf struct {
	S selfDecoding `yaml:"s"`
}

type badInSelf struct {
	C chan int `yaml:"c"`
}

func (*badInSelf) UnmarshalYAML(*yaml.Node) error { return nil }

type withBadSelf struct {
	S badInSelf `yaml:"s"`
}

type badList struct {
	L []chan int `yaml:"l"`
}

type badMap struct {
	M map[string]chan int `yaml:"m"`
}

func TestBuildSchema_Errors(t *testing.T) {
	empty := &docIndex{types: map[string]string{}, fields: map[string]map[string]string{}}
	selfForm := []customForm{{goType: reflect.TypeFor[selfDecoding](), scalar: typeString, mirror: "test"}}
	badForm := []customForm{{goType: reflect.TypeFor[badInSelf](), scalar: typeString, mirror: "test"}}

	cases := []struct {
		name  string
		typ   reflect.Type
		list  []override
		forms []customForm
		want  error
	}{
		{"recursive", reflect.TypeFor[recursive](), nil, nil, errRecursiveType},
		{"int map key", reflect.TypeFor[intKeys](), nil, nil, errMapKey},
		{"chan", reflect.TypeFor[chanField](), nil, nil, errUnsupportedKind},
		{"chan in list", reflect.TypeFor[badList](), nil, nil, errUnsupportedKind},
		{"chan in map", reflect.TypeFor[badMap](), nil, nil, errUnsupportedKind},
		{"duplicate key", reflect.TypeFor[dupKeys](), nil, nil, errDuplicateKey},
		{"duplicate inline key", reflect.TypeFor[dupInline](), nil, nil, errDuplicateKey},
		{"unmarshaler without form", reflect.TypeFor[withSelf](), nil, nil, errUnmarshaler},
		{"bad block in custom form", reflect.TypeFor[withBadSelf](), nil, badForm, errUnsupportedKind},
		{
			"override replaces type", reflect.TypeFor[inner](),
			[]override{{paths: []string{"leaf"}, mirror: "test", required: false, set: node{kwType: "integer"}}},
			nil, errOverride,
		},
		{
			"override path missing", reflect.TypeFor[inner](),
			[]override{{paths: []string{"nope"}, mirror: "test", required: false, set: nil}},
			nil, errOverride,
		},
		{
			"override path twice", reflect.TypeFor[inner](),
			[]override{
				{paths: []string{"leaf"}, mirror: "a", required: false, set: nil},
				{paths: []string{"leaf"}, mirror: "b", required: false, set: nil},
			},
			nil, errOverride,
		},
		{"form never reached", reflect.TypeFor[inner](), nil, selfForm, errOverride},
		{
			"override on list item", reflect.TypeFor[tree](),
			[]override{{paths: []string{"list[].leaf"}, mirror: "test", required: false, set: node{kwType: "x"}}},
			nil, errOverride,
		},
		{
			"override on map value", reflect.TypeFor[tree](),
			[]override{{paths: []string{"by_name.*.leaf"}, mirror: "test", required: false, set: node{kwType: "x"}}},
			nil, errOverride,
		},
		{
			"override on inline field", reflect.TypeFor[tree](),
			[]override{{paths: []string{"leaf"}, mirror: "test", required: false, set: node{kwType: "x"}}},
			nil, errOverride,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildSchema(tc.typ, empty, tc.list, tc.forms)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestBuildSchema_CustomForm(t *testing.T) {
	empty := &docIndex{types: map[string]string{}, fields: map[string]map[string]string{}}
	forms := []customForm{{goType: reflect.TypeFor[selfDecoding](), scalar: typeString, mirror: "test"}}

	schema, err := buildSchema(reflect.TypeFor[withSelf](), empty, nil, forms)
	if err != nil {
		t.Fatal(err)
	}

	props, isNode := schema[kwProperties].(node)
	if !isNode {
		t.Fatalf("properties = %T", schema[kwProperties])
	}

	field, isNode := props["s"].(node)
	if !isNode {
		t.Fatalf("s = %T", props["s"])
	}

	oneOf, isList := field[kwOneOf].([]any)
	if !isList || len(oneOf) != 2 {
		t.Fatalf("oneOf = %#v", field[kwOneOf])
	}
}

func TestEncode_Error(t *testing.T) {
	_, err := encode(node{"bad": make(chan int)})
	if err == nil {
		t.Fatal("want an encode error")
	}
}

func TestParseDocs(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.go"), `package config

// Single is one type.
type Single struct {
	// A is documented
	// over two lines.
	A string `+"`yaml:\"a\"`"+` // and has a line comment.
	// #nosec G117
	B, C string
	D string // Only a line comment.
}

type (
	// Grouped is in a group.
	Grouped struct{}
	Plain   int
)

// Block has an example.
//
//	block:
//	  key: value
type Block struct{}

var x = 1

func f() {}
`)
	mustWrite(t, filepath.Join(dir, "a_test.go"), "package config\n\n// Ignored is in a test file.\ntype Ignored struct{}\n")
	mustWrite(t, filepath.Join(dir, "notes.txt"), "not go")

	err := os.Mkdir(filepath.Join(dir, "sub"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	docs, err := parseDocs(dir)
	if err != nil {
		t.Fatal(err)
	}

	checks := map[string][2]string{
		"Single":  {docs.typeDoc("Single"), "Single is one type."},
		"Grouped": {docs.typeDoc("Grouped"), "Grouped is in a group."},
		"Plain":   {docs.typeDoc("Plain"), ""},
		"Block":   {docs.typeDoc("Block"), "Block has an example.\n\n\tblock:\n\t  key: value"},
		"Ignored": {docs.typeDoc("Ignored"), ""},
		"A":       {docs.fieldDoc("Single", "A"), "A is documented over two lines.\n\nand has a line comment."},
		"B":       {docs.fieldDoc("Single", "B"), ""},
		"C":       {docs.fieldDoc("Single", "C"), ""},
		"D":       {docs.fieldDoc("Single", "D"), "Only a line comment."},
	}
	for name, pair := range checks {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", name, pair[0], pair[1])
		}
	}
}

func TestParseDocs_Errors(t *testing.T) {
	_, err := parseDocs(filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Error("want an error for a missing directory")
	}

	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "bad.go"), "package config\ntype {\n")

	_, err = parseDocs(dir)
	if err == nil {
		t.Error("want a parse error")
	}
}

func TestDescribe_Nil(t *testing.T) {
	if got := describe(nil); got != "" {
		t.Errorf("describe(nil) = %q", got)
	}
}

func TestYamlName(t *testing.T) {
	typ := reflect.TypeFor[tree]()

	cases := map[string]struct {
		name   string
		inline bool
	}{
		"Embedded": {"", false},
		"Name":     {"name", false},
		"Default":  {"default", false},
		"Skipped":  {"-", false},
		"Inline":   {"inline", true},
		"Child":    {"child", false},
	}
	for field, want := range cases {
		sf, ok := typ.FieldByName(field)
		if !ok {
			t.Fatalf("no field %s", field)
		}

		name, inline := yamlName(&sf)
		if name != want.name || inline != want.inline {
			t.Errorf("%s: yamlName = %q, %v; want %q, %v", field, name, inline, want.name, want.inline)
		}
	}
}

func TestModuleRoot(t *testing.T) {
	root, err := moduleRoot(filepath.Join(repoRoot, configDir))
	if err != nil {
		t.Fatal(err)
	}

	if filepath.Clean(root) != filepath.Clean(repoRoot) {
		t.Errorf("moduleRoot = %q, want %q", root, repoRoot)
	}
}
