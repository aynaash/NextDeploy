package nextcompile

import "testing"

// routesManifestCases is the routes-manifest.json table the one shared
// verdict is held to. The Caddy public/ check and the workers_assets edge
// upload used to carry their own copies of this logic.
type routesManifestCase struct {
	name     string
	manifest string
	want     bool
}

func routesManifestCases() []routesManifestCase {
	return []routesManifestCase{
		{"missing manifest", "", false},
		{"unparseable manifest", "{not json", false},
		{"no rewrites key", `{"basePath":""}`, true},
		{"basePath is not a rule here", `{"basePath":"/docs"}`, true},
		{"null rewrites", `{"rewrites":null}`, true},
		{"empty flat rewrites", `{"rewrites":[]}`, true},
		{"flat rewrite", `{"rewrites":[{"source":"/a","destination":"/b"}]}`, false},
		{"empty phased rewrites", `{"rewrites":{"beforeFiles":[],"afterFiles":[],"fallback":[]}}`, true},
		{"phased rewrite", `{"rewrites":{"beforeFiles":[],"afterFiles":[{"source":"/a"}],"fallback":[]}}`, false},
		{"rewrites of an unknown shape", `{"rewrites":"x"}`, false},
		{"headers", `{"headers":[{"source":"/(.*)"}]}`, false},
		{"null i18n", `{"i18n":null}`, true},
		{"i18n", `{"i18n":{"locales":["en"]}}`, false},
		{"user redirect", `{"redirects":[{"internal":false}]}`, false},
		{"internal redirect only", `{"redirects":[{"internal":true}]}`, true},
	}
}

func TestRoutesManifestRuleFree(t *testing.T) {
	t.Parallel()

	for _, testCase := range routesManifestCases() {
		got := RoutesManifestRuleFree([]byte(testCase.manifest))
		if got != testCase.want {
			t.Errorf("%s: RoutesManifestRuleFree(%s) = %v, want %v", testCase.name, testCase.manifest, got, testCase.want)
		}
	}
}

// RouterLayerEmpty reads the routes manifest through RoutesManifestRuleFree:
// with no middleware and no trailingSlash, the two verdicts must match.
func TestRouterLayerEmptyAgreesWithRoutesManifestRuleFree(t *testing.T) {
	t.Parallel()

	for _, testCase := range routesManifestCases() {
		files := map[string]string{
			".next/server/middleware-manifest.json": `{"middleware":{}}`,
		}
		if testCase.manifest != "" {
			files[".next/"+routesManifestName] = testCase.manifest
		}

		got := RouterLayerEmpty(files, ".next")
		if got != testCase.want {
			t.Errorf("%s: RouterLayerEmpty = %v, RoutesManifestRuleFree = %v", testCase.name, got, testCase.want)
		}
	}
}
