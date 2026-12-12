package config

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// fuzzEnvVar is the variable FuzzExpandConfigEnvKeepsKeys sets.
const fuzzEnvVar = "NEXTDEPLOY_FUZZ_VALUE"

// fuzzEnvTemplate places the placeholder where real configs do: a plain
// scalar, a quoted scalar and a list item.
const fuzzEnvTemplate = `app:
  name: demo
  domain: ${` + fuzzEnvVar + `}
servers:
  - name: web-01
    host: "${` + fuzzEnvVar + `}"
    port: 22
  - ${` + fuzzEnvVar + `}
`

// FuzzExpandConfigEnvKeepsKeys checks the invariant that ${VAR} expansion
// only changes values, never the set of keys: the env var is outside the
// config file, so it must not be able to add a server or a field. Every
// value is fuzzed, YAML structure characters (line breaks, "{", "[", ": ")
// included, because expansion happens inside parsed scalars.
func FuzzExpandConfigEnvKeepsKeys(f *testing.F) {
	for _, seed := range []string{
		"", "example.com", "203.0.113.10", "host with spaces", "${NESTED}", "a=b", "ünïcode",
		"x\nextra: injected", "{evil: 1}", "[1, 2]", "a: b", "# comment", "&anchor", "*alias",
	} {
		f.Add(seed)
	}

	baseline := yamlKeyPaths(f, []byte(strings.ReplaceAll(fuzzEnvTemplate, "${"+fuzzEnvVar+"}", "placeholder")))

	f.Fuzz(func(t *testing.T, value string) {
		if strings.ContainsRune(value, 0) {
			t.Skip("an environment variable cannot hold a NUL byte: setenv refuses it")
		}

		t.Setenv(fuzzEnvVar, value)

		expanded := expandConfigEnv([]byte(fuzzEnvTemplate))

		var root yaml.Node

		err := yaml.Unmarshal(expanded, &root)
		if err != nil {
			return // A value YAML cannot parse is rejected by Load, which is safe.
		}

		got := keyPaths(&root, "")
		if !slices.Equal(got, baseline) {
			t.Fatalf("value %q changed the keys:\n got %v\nwant %v\nexpanded:\n%s", value, got, baseline, expanded)
		}
	})
}

// injectionTestApp is the app block TestExpandConfigEnvDoesNotInjectYAMLKeys decodes.
type injectionTestApp struct {
	Domain string `yaml:"domain"`
}

// injectionTestDoc is the document TestExpandConfigEnvDoesNotInjectYAMLKeys decodes.
type injectionTestDoc struct {
	App injectionTestApp `yaml:"app"`
}

// TestExpandConfigEnvDoesNotInjectYAMLKeys: expandConfigEnv used to splice
// the raw env value into the YAML text, so a value with a newline or a flow
// mapping added keys, and anyone who could set the env var of a `nextdeploy`
// run could add config the file never had. Expansion now happens inside
// parsed scalars, so the value stays one string and the keys stay the same.
func TestExpandConfigEnvDoesNotInjectYAMLKeys(t *testing.T) {
	doc := []byte("app:\n  name: demo\n  domain: ${" + fuzzEnvVar + "}\n")
	want := []string{".app", ".app.domain", ".app.name"}

	for _, value := range []string{
		"example.com\n  port: 1",
		"{port: 1}",
		"[1, 2]",
		"a: b",
		"x\r\nport: 1",
	} {
		t.Setenv(fuzzEnvVar, value)

		var root yaml.Node

		err := yaml.Unmarshal(expandConfigEnv(doc), &root)
		if err != nil {
			t.Fatalf("value %q: %v", value, err)
		}

		paths := keyPaths(&root, "")
		if !slices.Equal(paths, want) {
			t.Errorf("value %q changed the keys: got %v, want %v", value, paths, want)
		}

		var cfg injectionTestDoc

		err = root.Decode(&cfg)
		if err != nil {
			t.Fatalf("value %q: decode: %v", value, err)
		}

		if cfg.App.Domain != value {
			t.Errorf("value %q: domain = %q, want the value verbatim", value, cfg.App.Domain)
		}
	}
}

// yamlKeyPaths parses doc and returns its key paths.
func yamlKeyPaths(tb testing.TB, doc []byte) []string {
	tb.Helper()

	var root yaml.Node

	err := yaml.Unmarshal(doc, &root)
	if err != nil {
		tb.Fatal(err)
	}

	return keyPaths(&root, "")
}

// keyPaths lists every mapping key under node as a dotted path, with list
// items as [i], sorted.
func keyPaths(node *yaml.Node, prefix string) []string {
	var out []string

	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += yamlPairLen {
			path := prefix + "." + node.Content[i].Value
			out = append(out, path)
			out = append(out, keyPaths(node.Content[i+1], path)...)
		}
	} else {
		// A document or a list; scalars and aliases have no Content.
		for i, child := range node.Content {
			childPrefix := prefix
			if node.Kind == yaml.SequenceNode {
				childPrefix += "[" + strconv.Itoa(i) + "]"
			}

			out = append(out, keyPaths(child, childPrefix)...)
		}
	}

	slices.Sort(out)

	return out
}
