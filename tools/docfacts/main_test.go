package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

type inner struct {
	Leaf string `yaml:"leaf"`
}

// Embedded is exported: an embedded struct of an unexported type is an
// unexported field, which the walker skips.
type Embedded struct {
	Shared string `yaml:"shared"`
}

type tree struct {
	Embedded

	Name      string                    `yaml:"name"`
	Default   string                    // no tag: lower-cased field name.
	Skipped   string                    `yaml:"-"`
	unexport  string                    //nolint:unused // exercises the unexported-field skip via reflection.
	Inline    inner                     `yaml:",inline"`
	Child     *inner                    `yaml:"child,omitempty"`
	List      []inner                   `yaml:"list"`
	ByName    map[string]inner          `yaml:"by_name"`
	Free      map[string]any            `yaml:"free"`
	FreePtr   map[string]*any           `yaml:"free_ptr"`
	Anything  any                       `yaml:"anything"`
	Self      *tree                     `yaml:"self"`
	Scalars   map[string]int            `yaml:"scalars"`
	Nested    [][]inner                 `yaml:"nested"`
	PtrValues map[string]*inner         `yaml:"ptr_values"`
	Deep      map[string]map[string]any `yaml:"deep"`
	Lists     map[string][]string       `yaml:"lists"`
}

func TestConfigKeys(t *testing.T) {
	keys, open := configKeys(reflect.TypeFor[*tree]())

	wantKeys := []string{
		"anything", "by_name", "by_name.*", "by_name.*.leaf", "child", "child.leaf", "deep", "deep.*",
		"default", "free", "free_ptr", "leaf", "list", "list[].leaf", "lists", "lists.*", "name",
		"nested", "nested[][].leaf", "ptr_values", "ptr_values.*", "ptr_values.*.leaf",
		"scalars", "scalars.*", "self", "shared",
	}
	if !slices.Equal(keys, wantKeys) {
		t.Errorf("keys =\n%v\nwant\n%v", keys, wantKeys)
	}

	wantOpen := []string{"anything", "deep.*", "free", "free_ptr"}
	if !slices.Equal(open, wantOpen) {
		t.Errorf("open = %v, want %v", open, wantOpen)
	}
}

func TestWalkType_TopLevelInterfaceIsNotOpen(t *testing.T) {
	keys, open := configKeys(reflect.TypeFor[any]())
	if len(keys) != 0 || len(open) != 0 {
		t.Errorf("configKeys(any) = %v, %v; want nothing", keys, open)
	}
}

func TestYamlName(t *testing.T) {
	typ := reflect.TypeFor[tree]()

	tests := []struct {
		field      string
		wantName   string
		wantInline bool
	}{
		{field: "Name", wantName: "name", wantInline: false},
		{field: "Default", wantName: "", wantInline: false},
		{field: "Inline", wantName: "", wantInline: true},
		{field: "Child", wantName: "child", wantInline: false},
		{field: "Skipped", wantName: "-", wantInline: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.field, func(t *testing.T) {
			field, ok := typ.FieldByName(testCase.field)
			if !ok {
				t.Fatalf("no field %s", testCase.field)
			}

			name, inline := yamlName(&field)
			if name != testCase.wantName || inline != testCase.wantInline {
				t.Errorf("yamlName(%s) = %q, %v", testCase.field, name, inline)
			}
		})
	}
}

func TestJoin(t *testing.T) {
	if got := join("", "a"); got != "a" {
		t.Errorf("join(\"\", a) = %q", got)
	}

	if got := join("a", "b"); got != "a.b" {
		t.Errorf("join(a, b) = %q", got)
	}
}

func TestWalkCommand(t *testing.T) {
	root := &cobra.Command{Use: "tool", Version: "1.0"}
	root.PersistentFlags().StringP("config", "c", "", "config file")

	child := &cobra.Command{Use: "ship", Aliases: []string{"deploy"}, Run: func(*cobra.Command, []string) {}}
	child.Flags().Bool("dry-run", false, "dry run")

	hidden := &cobra.Command{Use: "secret", Hidden: true, Run: func(*cobra.Command, []string) {}}

	root.AddCommand(child, hidden)

	var out []command

	walkCommand(root, &out)

	if len(out) != 3 {
		t.Fatalf("commands = %+v, want 3", out)
	}

	rootCmd := out[0]
	if rootCmd.Path != "tool" || rootCmd.Runnable || !rootCmd.HasSubs {
		t.Errorf("root = %+v", rootCmd)
	}

	for _, flag := range []string{"--config", "-c", "--help", "-h", "--version", "-v"} {
		if !slices.Contains(rootCmd.Flags, flag) {
			t.Errorf("root flags %v missing %s", rootCmd.Flags, flag)
		}
	}

	ship := findCommand(t, out, "tool ship")
	if !ship.Runnable || ship.HasSubs || !slices.Equal(ship.Aliases, []string{"deploy"}) {
		t.Errorf("ship = %+v", ship)
	}

	if !slices.Contains(ship.Flags, "--dry-run") || !slices.Contains(ship.Flags, "--config") {
		t.Errorf("ship flags = %v, want own and inherited", ship.Flags)
	}

	if secret := findCommand(t, out, "tool secret"); !secret.Hidden {
		t.Errorf("secret should be hidden: %+v", secret)
	}
}

func findCommand(t *testing.T, cmds []command, path string) command {
	t.Helper()

	for _, cmd := range cmds {
		if cmd.Path == path {
			return cmd
		}
	}

	t.Fatalf("command %q not found in %+v", path, cmds)

	return command{Path: "", Aliases: nil, Flags: nil, Runnable: false, HasSubs: false, Hidden: false}
}

func TestBuildFacts_RealTree(t *testing.T) {
	all := buildFacts()

	if !slices.Contains(all.ConfigKeys, "app") {
		t.Errorf("config keys missing app: %v", all.ConfigKeys)
	}

	paths := make([]string, 0, len(all.Commands))
	for _, cmd := range all.Commands {
		paths = append(paths, cmd.Path)
	}

	for _, want := range []string{"nextdeploy", "nextdeploy help", "nextdeploy completion"} {
		if !slices.Contains(paths, want) {
			t.Errorf("commands missing %q", want)
		}
	}

	if !slices.IsSorted(all.ConfigKeys) || !slices.IsSorted(all.OpenKeys) {
		t.Error("keys must be sorted for stable output")
	}
}

func TestWriteFacts(t *testing.T) {
	all := facts{
		ConfigKeys: []string{"a"},
		OpenKeys:   []string{},
		Commands: []command{{
			Path: "x", Aliases: nil, Flags: []string{"--help"}, Runnable: true, HasSubs: false, Hidden: false,
		}},
		MCPTools: []string{"t"},
	}

	var buf bytes.Buffer

	err := writeFacts(&buf, &all)
	if err != nil {
		t.Fatal(err)
	}

	var back map[string]any

	err = json.Unmarshal(buf.Bytes(), &back)
	if err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
	}

	for _, key := range []string{"configKeys", "openKeys", "commands", "mcpTools"} {
		if _, ok := back[key]; !ok {
			t.Errorf("JSON missing %q:\n%s", key, buf.String())
		}
	}

	if !bytes.Contains(buf.Bytes(), []byte("\n  \"configKeys\"")) {
		t.Errorf("output not indented:\n%s", buf.String())
	}
}

var errWrite = errors.New("write failed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errWrite }

func TestWriteFacts_WriteError(t *testing.T) {
	var all facts

	err := writeFacts(failingWriter{}, &all)
	if !errors.Is(err, errWrite) {
		t.Errorf("err = %v, want errWrite", err)
	}
}

func TestRun_WriteErrorIsPrinted(t *testing.T) {
	var stderr bytes.Buffer

	code := run(failingWriter{}, &stderr)
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}

	if !strings.Contains(stderr.String(), errWrite.Error()) {
		t.Errorf("stderr = %q, want it to name the error %q", stderr.String(), errWrite)
	}
}

func TestRun_Success(t *testing.T) {
	var stdout, stderr bytes.Buffer

	code := run(&stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}

	if !json.Valid(stdout.Bytes()) {
		t.Error("stdout is not valid JSON")
	}

	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty", stderr.String())
	}
}
