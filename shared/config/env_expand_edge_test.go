package config

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestExpandConfigEnvValueCannotInjectKeys proves an environment value is
// substituted as data: a newline followed by `key:` stays inside the one
// scalar instead of adding a sibling key to the document.
func TestExpandConfigEnvValueCannotInjectKeys(t *testing.T) {
	t.Setenv("ND_EDGE_HOST", "203.0.113.5\n    username: root\ninjected: true")

	out := expandConfigEnv([]byte("servers:\n  - name: prod\n    host: ${ND_EDGE_HOST}\n"))

	var doc map[string]any

	err := yaml.Unmarshal(out, &doc)
	if err != nil {
		t.Fatalf("expanded doc does not parse: %v\n%s", err, out)
	}

	if len(doc) != 1 {
		t.Fatalf("top-level keys = %v, want only servers", keysOf(doc))
	}

	servers, isList := doc["servers"].([]any)
	if !isList || len(servers) != 1 {
		t.Fatalf("servers = %#v, want one entry", doc["servers"])
	}

	server, isMap := servers[0].(map[string]any)
	if !isMap {
		t.Fatalf("server = %#v, want a mapping", servers[0])
	}

	if len(server) != 2 {
		t.Fatalf("server keys = %v, want name and host only", keysOf(server))
	}

	if server["host"] != "203.0.113.5\n    username: root\ninjected: true" {
		t.Fatalf("host = %q, want the raw env value", server["host"])
	}
}

// TestExpandConfigEnvScalarEdgeCases covers values that used to change the
// document when spliced into raw YAML bytes.
func TestExpandConfigEnvScalarEdgeCases(t *testing.T) {
	for _, tcase := range []struct {
		name, value string
	}{
		{name: "newline", value: "line1\nline2"},
		{name: "colon space", value: "a: b"},
		{name: "comment", value: "abc # not a comment"},
		{name: "sequence dash", value: "- item"},
		{name: "flow chars", value: "{x: [1, 2]}"},
		{name: "quote", value: `he said "hi"`},
		{name: "pem", value: "-----BEGIN KEY-----\nAAAA\n-----END KEY-----\n"},
		{name: "spaces kept", value: "  padded  "},
	} {
		t.Run(tcase.name, func(t *testing.T) {
			t.Setenv("ND_EDGE_VAL", tcase.value)

			out := expandConfigEnv([]byte("a: ${ND_EDGE_VAL}\nb: \"pre-${ND_EDGE_VAL}\"\nc: keep\n"))

			var doc map[string]any

			err := yaml.Unmarshal(out, &doc)
			if err != nil {
				t.Fatalf("expanded doc does not parse: %v\n%s", err, out)
			}

			if len(doc) != 3 || doc["c"] != "keep" {
				t.Fatalf("doc = %#v, want keys a, b, c with c=keep", doc)
			}

			if doc["a"] != tcase.value {
				t.Errorf("a = %#v, want %q", doc["a"], tcase.value)
			}

			if doc["b"] != "pre-"+tcase.value {
				t.Errorf("b = %#v, want %q", doc["b"], "pre-"+tcase.value)
			}
		})
	}
}

// TestExpandConfigEnvKeepsTypesAndBytes checks a plain placeholder still
// resolves to the type its value spells, a quoted one stays a string, unset
// placeholders survive, and a document with nothing to expand is untouched.
func TestExpandConfigEnvKeepsTypesAndBytes(t *testing.T) {
	t.Setenv("ND_EDGE_PORT", "8080")

	out := expandConfigEnv([]byte("n: ${ND_EDGE_PORT}\ns: \"${ND_EDGE_PORT}\"\nd: ${ND_EDGE_UNSET:-fallback}\nu: ${ND_EDGE_UNSET}\nalias: &x ${ND_EDGE_PORT}\nref: *x\n"))

	var doc map[string]any

	err := yaml.Unmarshal(out, &doc)
	if err != nil {
		t.Fatalf("expanded doc does not parse: %v\n%s", err, out)
	}

	want := map[string]any{"n": 8080, "s": "8080", "d": "fallback", "u": "${ND_EDGE_UNSET}", "alias": 8080, "ref": 8080}
	for key, val := range want {
		if doc[key] != val {
			t.Errorf("%s = %#v, want %#v", key, doc[key], val)
		}
	}

	raw := []byte("# comment\n\napp:\n  name: keep-me   # trailing\n")
	if got := expandConfigEnv(raw); !bytes.Equal(got, raw) {
		t.Errorf("unchanged doc was rewritten:\n%s", got)
	}

	bad := []byte("a: [unclosed ${ND_EDGE_PORT}\n")
	if got := expandConfigEnv(bad); !bytes.Equal(got, bad) {
		t.Errorf("unparseable doc was rewritten:\n%s", got)
	}
}

// TestLoadFromPathEnvValueStaysOneScalar runs the injection through the real
// loader: the strict decoder would reject an injected unknown key, and the
// app port keeps its int type.
func TestLoadFromPathEnvValueStaysOneScalar(t *testing.T) {
	t.Setenv("ND_EDGE_USER", "deploy\n    key_path: /etc/shadow\nunknown_key: 1")
	t.Setenv("ND_EDGE_PORT", "3001")

	dir := t.TempDir()
	writeConfigFile(t, dir, "version: \"1\"\ntarget_type: vps\napp:\n  name: demo-app\n  port: ${ND_EDGE_PORT}\n"+
		"servers:\n  - name: production\n    host: 203.0.113.42\n    username: ${ND_EDGE_USER}\n")

	cfg, err := LoadFromPath(filepath.Join(dir, ConfigFile))
	if err != nil {
		t.Fatalf("LoadFromPath: %v", err)
	}

	if cfg.App.Port != 3001 {
		t.Errorf("App.Port = %d, want 3001", cfg.App.Port)
	}

	srv := cfg.Servers[0]
	if !strings.HasPrefix(srv.Username, "deploy\n") || srv.KeyPath == "/etc/shadow" {
		t.Errorf("Username = %q, KeyPath = %q: the env value restructured the document", srv.Username, srv.KeyPath)
	}
}

func keysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	return keys
}

// TestExpandConfigEnvKeepsDocWhenReencodeFails: a quoted scalar keeps its
// !!str tag, and YAML cannot write bytes that are not UTF-8 as a string, so
// re-encoding fails. The document comes back unexpanded, and the strict
// decoder then reads the placeholder as written, not a half-written file.
func TestExpandConfigEnvKeepsDocWhenReencodeFails(t *testing.T) {
	t.Setenv("ND_EDGE_BADUTF8", "\xff\xfe")

	raw := []byte("a: \"${ND_EDGE_BADUTF8}\"\nb: keep\n")
	if got := expandConfigEnv(raw); !bytes.Equal(got, raw) {
		t.Errorf("doc whose expansion cannot be re-encoded was rewritten:\n%q", got)
	}
}
