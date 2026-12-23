package nextcompile

import (
	"os"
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

// trigger_path.mjs repeats the templates' function for the image optimizer:
// the two must not drift apart.
func TestInternalTriggerPathCopiesMatch(t *testing.T) {
	src, err := os.ReadFile("runtime_src/trigger_path.mjs")
	if err != nil {
		t.Fatal(err)
	}

	want := extractJSFunction(t, string(src), "isInternalTriggerPath")
	for name, tmpl := range map[string]string{"legacy": entryTemplate, "nextserver": nextServerEntryTemplate} {
		if got := extractJSFunction(t, tmpl, "isInternalTriggerPath"); got != want {
			t.Errorf("%s: isInternalTriggerPath differs from trigger_path.mjs:\n%s", name, got)
		}
	}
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

// The nextserver entry's cron and queue triggers post to the app's routes,
// which Next serves under the basePath: "/api/cron" outside it is a 404, and
// every scheduled run and queue batch would fail.
func TestNextServerTriggerPathsUseBasePath(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	if !strings.Contains(nextServerEntryTemplate, `new URL(triggerPath("/api/cron"), "http://localhost")`) ||
		!strings.Contains(nextServerEntryTemplate, `new URL(triggerPath("/api/queue/" + encodeURIComponent(batch.queue || "")), "http://localhost")`) {
		t.Fatal("cron/queue requests must be built with triggerPath")
	}

	triggerPathJS := extractJSFunction(t, nextServerEntryTemplate, "triggerPath")

	for basePath, want := range map[string]string{
		`{ basePath: "/docs" }`: "/docs/api/cron",
		`{ basePath: "" }`:      "/api/cron",
		`{}`:                    "/api/cron",
		`null`:                  "/api/cron",
	} {
		script := "const manifest = " + basePath + ";\n" + triggerPathJS + "\nconsole.log(triggerPath(\"/api/cron\"));\n"

		raw, runErr := exec.CommandContext(t.Context(), node, "-e", script).CombinedOutput() // #nosec G204 -- node from PATH running a test-generated script
		if runErr != nil {
			t.Fatalf("node failed: %v\n%s", runErr, raw)
		}

		if got := strings.TrimSpace(string(raw)); got != want {
			t.Errorf("manifest %s: triggerPath = %q, want %q", basePath, got, want)
		}
	}
}

// Regression: the legacy entry's scheduled() and queue() dispatched "/api/cron" and
// "/api/queue/<name>" with neither basePath nor the trailingSlash spelling, so
// under basePath every run 404ed and under trailingSlash: true it got the
// 308 meant for browsers. The path is now built like the app's own routes.
func TestLegacyTriggerPathsUseBasePathAndTrailingSlash(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	if !strings.Contains(entryTemplate, `new URL(triggerPath("/api/cron"), "http://localhost")`) ||
		!strings.Contains(entryTemplate, `new URL(triggerPath("/api/queue/" + encodeURIComponent(batch.queue || "")), "http://localhost")`) {
		t.Fatal("legacy cron/queue requests must be built with triggerPath")
	}

	triggerPathJS := extractJSFunction(t, entryTemplate, "triggerPath")

	for manifest, want := range map[string]string{
		`{ basePath: "/docs" }`:                      "/docs/api/cron",
		`{ basePath: "/docs", trailingSlash: true }`: "/docs/api/cron/",
		`{ trailingSlash: true }`:                    "/api/cron/",
		`{}`:                                         "/api/cron",
		`null`:                                       "/api/cron",
	} {
		script := "const manifest = " + manifest + ";\n" + triggerPathJS + "\nconsole.log(triggerPath(\"/api/cron\"));\n"

		raw, runErr := exec.CommandContext(t.Context(), node, "-e", script).CombinedOutput() // #nosec G204 -- node from PATH running a test-generated script
		if runErr != nil {
			t.Fatalf("node failed: %v\n%s", runErr, raw)
		}

		if got := strings.TrimSpace(string(raw)); got != want {
			t.Errorf("manifest %s: triggerPath = %q, want %q", manifest, got, want)
		}
	}
}
