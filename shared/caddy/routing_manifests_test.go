package caddy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcompile"
)

// distWith writes files under a fresh .next directory and returns its path.
func distWith(t *testing.T, files map[string]string) string {
	t.Helper()

	return filepath.Join(releaseDir(t, files), ".next")
}

func TestRoutesManifestEmpty(t *testing.T) {
	cases := []struct {
		name     string
		manifest string // "" means no routes-manifest.json at all.
		want     bool
	}{
		{"missing manifest", "", false},
		{"unparseable manifest", "{not json", false},
		{"no rewrites key", `{"basePath":""}`, true},
		{"null rewrites", `{"rewrites":null}`, true},
		{"empty flat rewrites", `{"rewrites":[]}`, true},
		{"flat rewrite", `{"rewrites":[{"source":"/a","destination":"/b"}]}`, false},
		{"empty phased rewrites", `{"rewrites":{"beforeFiles":[],"afterFiles":[],"fallback":[]}}`, true},
		{"phased rewrite", `{"rewrites":{"beforeFiles":[],"afterFiles":[{"source":"/a"}],"fallback":[]}}`, false},
		{"rewrites of an unknown shape", `{"rewrites":"x"}`, false},
		{"basePath", `{"basePath":"/docs"}`, false},
		{"headers", `{"headers":[{"source":"/(.*)"}]}`, false},
		{"i18n", `{"i18n":{"locales":["en"]}}`, false},
		{"user redirect", `{"redirects":[{"internal":false}]}`, false},
		{"internal redirect only", `{"redirects":[{"internal":true}]}`, true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			files := map[string]string{"placeholder": ""}
			if testCase.manifest != "" {
				files["routes-manifest.json"] = testCase.manifest
			}

			got := routesManifestEmpty(distWith(t, files))
			if got != testCase.want {
				t.Errorf("routesManifestEmpty(%s) = %v, want %v", testCase.manifest, got, testCase.want)
			}
		})
	}
}

func TestMiddlewareMatchersUnreadableManifests(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{"no edge manifest", map[string]string{"placeholder": ""}},
		{"unparseable edge manifest", map[string]string{"server/middleware-manifest.json": "{not json"}},
		{"unparseable node manifest", map[string]string{
			"server/middleware-manifest.json":       emptyEdgeManifest,
			"server/functions-config-manifest.json": "{not json",
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matchers, known := middlewareMatchers(distWith(t, tc.files))
			if known || matchers != nil {
				t.Errorf("middlewareMatchers = %v, %v; want nil, false", matchers, known)
			}
		})
	}
}

// A node manifest that exists but cannot be read (here a directory) is not
// the same as an older Next that writes none: the build is unknown.
func TestMiddlewareMatchersNodeManifestUnreadable(t *testing.T) {
	dist := distWith(t, map[string]string{"server/middleware-manifest.json": emptyEdgeManifest})

	err := os.Mkdir(filepath.Join(dist, "server", "functions-config-manifest.json"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	matchers, known := middlewareMatchers(dist)
	if known || matchers != nil {
		t.Errorf("middlewareMatchers = %v, %v; want nil, false", matchers, known)
	}
}

// An edge middleware without matchers runs for every path, so it gets a
// catch-all that also covers /_next/static.
func TestEdgeMiddlewareWithoutMatchersCatchesAll(t *testing.T) {
	dist := distWith(t, map[string]string{
		"server/middleware-manifest.json": `{"middleware":{"/":{"matchers":[]}}}`,
	})

	matchers, known := middlewareMatchers(dist)
	if !known || len(matchers) != 1 || matchers[0].Regexp != "^.*$" {
		t.Fatalf("middlewareMatchers = %v, %v; want one catch-all, true", matchers, known)
	}

	if !anyMatches(matchers, staticProbePath) {
		t.Error("catch-all should match /_next/static")
	}
}

// The Caddy check is the shared nextcompile verdict plus basePath: a
// routes-manifest rule means the same thing to Caddy, the nextserver fast
// path and the workers_assets edge upload.
func TestRoutesManifestEmptyAgreesWithNextcompile(t *testing.T) {
	manifests := []string{
		`{}`, `{"rewrites":[{"source":"/a"}]}`, `{"rewrites":{"beforeFiles":[],"afterFiles":[],"fallback":[]}}`,
		`{"headers":[{"source":"/(.*)"}]}`, `{"i18n":{"locales":["en"]}}`, `{"redirects":[{"internal":true}]}`,
		`{"redirects":[{"internal":false}]}`, `{"basePath":"/docs"}`, `{not json`,
	}

	for _, manifest := range manifests {
		got := routesManifestEmpty(distWith(t, map[string]string{"routes-manifest.json": manifest}))
		want := nextcompile.RoutesManifestRuleFree([]byte(manifest)) && !strings.Contains(manifest, "basePath")

		if got != want {
			t.Errorf("routesManifestEmpty(%s) = %v, want %v", manifest, got, want)
		}
	}
}
