package nextcompile

import (
	"os/exec"
	"strings"
	"testing"
)

// extractJSFunction returns the source of `function name(...) { ... }` from a
// generated-JS template by brace matching from the declaration.
func extractJSFunction(t *testing.T, src, name string) string {
	t.Helper()

	start := strings.Index(src, "function "+name+"(")
	if start < 0 {
		t.Fatalf("function %s not found in template", name)
	}

	depth, opened := 0, false

	for pos := start; pos < len(src); pos++ {
		if src[pos] == '{' {
			depth++
			opened = true

			continue
		}

		if src[pos] != '}' {
			continue
		}

		depth--
		if opened && depth == 0 {
			return src[start : pos+1]
		}
	}

	t.Fatalf("unbalanced braces in %s", name)

	return ""
}

// The cron/queue routes must be refused without the internal token for every
// spelling that still routes to the handler, in both Worker entry templates.
func TestInternalTriggerPathGuard(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	cases := map[string]bool{
		"/api/cron":          true,
		"/api/cron/":         true, // trailingSlash: true.
		"/docs/api/cron":     true, // basePath "/docs".
		"/api/%63ron":        true, // percent-encoded.
		"//api//cron":        true,
		"/API/CRON":          true,
		"/api/queue/jobs":    true,
		"/base/api/queue/x":  true,
		"/api/queue":         true,
		"/api/%E0%A4%A":      false, // malformed but not a trigger path → see below.
		"/api/cronjob":       false,
		"/api/crons/list":    false,
		"/api/health":        false,
		"/blog/cron":         false,
		"/api/queueing-docs": false,
	}

	for tmplName, tmpl := range map[string]string{"legacy": entryTemplate, "nextserver": nextServerEntryTemplate} {
		if strings.Contains(tmpl, `url.pathname === "/api/cron"`) {
			t.Fatalf("%s entry still uses the exact-path check", tmplName)
		}

		fn := extractJSFunction(t, tmpl, "isInternalTriggerPath")

		var script strings.Builder
		script.WriteString(fn + "\nconst out = {};\n")

		for path := range cases {
			script.WriteString("out[" + jsQuote(path) + "] = isInternalTriggerPath(" + jsQuote(path) + ");\n")
		}

		script.WriteString("console.log(JSON.stringify(out));\n")

		raw, runErr := exec.CommandContext(t.Context(), node, "-e", script.String()).CombinedOutput() // #nosec G204 -- node from PATH running a test-generated script
		if runErr != nil {
			t.Fatalf("%s: node failed: %v\n%s", tmplName, runErr, raw)
		}

		for path, want := range cases {
			got := strings.Contains(string(raw), jsQuote(path)+":true")
			// Malformed percent-encoding is treated as protected (fails closed).
			if path == "/api/%E0%A4%A" {
				want = true
			}

			if got != want {
				t.Errorf("%s: isInternalTriggerPath(%q) = %v, want %v (out=%s)", tmplName, path, got, want, raw)
			}
		}
	}
}

func jsQuote(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `"`, `\"`) + `"`
}
