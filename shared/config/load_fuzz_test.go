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

// yamlInjectionChars are the characters an environment value can use to
// change the YAML document's structure, because expandConfigEnv splices the
// raw value into the text before parsing: a line break starts a new key, a
// flow collection ({ or [) turns a scalar into a mapping or list, and ": "
// turns a list item into a mapping. Values with any of them are a known gap
// (see TestExpandConfigEnvInjectsYAMLKeys). Fuzzing with only these skipped
// found no other way in; everything else must leave the keys alone.
const yamlInjectionChars = "\n\r{[:"

// FuzzExpandConfigEnvKeepsKeys checks the invariant that ${VAR} expansion
// only changes values, never the set of keys: the env var is outside the
// config file, so it must not be able to add a server or a field.
func FuzzExpandConfigEnvKeepsKeys(f *testing.F) {
	for _, seed := range []string{
		"", "example.com", "203.0.113.10", "host with spaces", "${NESTED}", "a=b", "ünïcode",
		"x\nextra: injected", "{evil: 1}", "[1, 2]", "a: b", "# comment", "&anchor", "*alias",
	} {
		f.Add(seed)
	}

	baseline := yamlKeyPaths(f, []byte(strings.ReplaceAll(fuzzEnvTemplate, "${"+fuzzEnvVar+"}", "placeholder")))

	f.Fuzz(func(t *testing.T, value string) {
		if strings.ContainsAny(value, yamlInjectionChars) || strings.ContainsRune(value, 0) {
			t.Skip("value holds YAML structure characters: known injection, see TestExpandConfigEnvInjectsYAMLKeys")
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

// TestExpandConfigEnvInjectsYAMLKeys pins a known weakness, kept visible
// rather than fixed here: expandConfigEnv splices the raw env value into the
// YAML text, so a value with a newline or a flow mapping adds keys. Anyone
// who can set the env var of a `nextdeploy` run can add config the file
// never had. The fix is to expand inside parsed scalars instead of text.
func TestExpandConfigEnvInjectsYAMLKeys(t *testing.T) {
	doc := []byte("app:\n  name: demo\n  domain: ${" + fuzzEnvVar + "}\n")

	for _, value := range []string{
		"example.com\n  port: 1",
		"{port: 1}",
	} {
		t.Setenv(fuzzEnvVar, value)

		var root yaml.Node

		err := yaml.Unmarshal(expandConfigEnv(doc), &root)
		if err != nil {
			t.Fatalf("value %q: %v", value, err)
		}

		paths := keyPaths(&root, "")
		if !slices.ContainsFunc(paths, func(path string) bool { return strings.HasSuffix(path, ".port") }) {
			t.Errorf("value %q no longer injects a port key (%v): the gap is fixed; "+
				"drop the Skip in FuzzExpandConfigEnvKeepsKeys", value, paths)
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
