package nextcompile

import (
	"path/filepath"
	"testing"
)

// A real Next 16 functions-config-manifest.json for a node-runtime proxy.ts.
const nodeFunctionsConfig = `{
  "version": 1,
  "functions": {
    "/_middleware": {
      "runtime": "nodejs",
      "matchers": [
        {
          "regexp": "^(?:\\/(_next\\/data\\/[^/]{1,}))?(?:\\/((?!_next\\/static|_next\\/image|favicon.ico).*))(\\.json)?[\\/#\\?]?$",
          "originalSource": "/((?!_next/static|_next/image|favicon.ico).*)",
          "has": [{"type": "cookie", "key": "session"}],
          "missing": [{"type": "header", "key": "x-skip", "value": "1"}]
        }
      ]
    }
  }
}`

const edgeMiddlewareFixture = `{
  "version": 3,
  "middleware": {
    "/": {
      "files": [],
      "name": "middleware",
      "page": "/",
      "matchers": [
        {"regexp": "^\\/docs(?:\\/(_next\\/data\\/[^/]{1,}))?\\/dashboard(?:\\/((?:[^\\/#\\?]+?)(?:\\/(?:[^\\/#\\?]+?))*))?(\\.json)?[\\/#\\?]?$", "originalSource": "/dashboard/:path*"}
      ]
    }
  },
  "sortedMiddleware": ["/"],
  "functions": {}
}`

func TestDetectCompiledMatchers(t *testing.T) {
	dir := t.TempDir()

	if got := DetectCompiledMatchers(dir, ""); got != nil {
		t.Fatalf("no manifests: got %+v, want nil", got)
	}

	writeFile(t, filepath.Join(dir, ".next", "server", "middleware-manifest.json"), edgeMiddlewareFixture)

	edge := DetectCompiledMatchers(dir, "")
	if len(edge) != 1 || edge[0].Pathname != "/dashboard/:path*" ||
		edge[0].Pattern == "" || edge[0].Pattern[:7] != `^\/docs` {
		t.Fatalf("edge matchers: got %+v", edge)
	}

	// The node-runtime manifest wins: Next 16 writes an empty edge manifest
	// next to it, and a proxy.ts only ever lands in functions-config.
	writeFile(t, filepath.Join(dir, ".next", "server", "functions-config-manifest.json"), nodeFunctionsConfig)

	node := DetectCompiledMatchers(dir, "")
	if len(node) != 1 {
		t.Fatalf("node matchers: got %+v", node)
	}

	matcher := node[0]
	if matcher.Pathname != "/((?!_next/static|_next/image|favicon.ico).*)" {
		t.Fatalf("pathname: got %q", matcher.Pathname)
	}

	if matcher.Pattern != `^(?:\/(_next\/data\/[^/]{1,}))?(?:\/((?!_next\/static|_next\/image|favicon.ico).*))(\.json)?[\/#\?]?$` {
		t.Fatalf("pattern: got %q", matcher.Pattern)
	}

	if len(matcher.Has) != 1 || matcher.Has[0].Key != "session" || len(matcher.Missing) != 1 || matcher.Missing[0].Value != "1" {
		t.Fatalf("has/missing: got %+v / %+v", matcher.Has, matcher.Missing)
	}

	writeFile(t, filepath.Join(dir, "bad", "server", "functions-config-manifest.json"), `{not json`)

	if got := DetectCompiledMatchers(dir, "bad"); got != nil {
		t.Fatalf("malformed manifest: got %+v, want nil", got)
	}
}

func TestApplyCompiledMatchers(t *testing.T) {
	var withMiddleware Manifest

	withMiddleware.Middleware = &ManifestMiddle{
		Path:     "middleware.ts",
		Matchers: []ManifestMiddleMat{{Pathname: "/dashboard/*", Pattern: "", Has: nil, Missing: nil}},
		Runtime:  "",
	}
	compiled := []ManifestMiddleMat{{Pathname: "/dashboard/:path*", Pattern: "^x$", Has: nil, Missing: nil}}

	applyCompiledMatchers(&withMiddleware, compiled)

	if len(withMiddleware.Middleware.Matchers) != 1 || withMiddleware.Middleware.Matchers[0].Pattern != "^x$" {
		t.Fatalf("middleware matchers: got %+v", withMiddleware.Middleware.Matchers)
	}

	if withMiddleware.Proxy != nil {
		t.Fatalf("proxy invented: %+v", withMiddleware.Proxy)
	}

	// Nothing compiled: the source-parsed matchers stay.
	var withProxy Manifest

	withProxy.Proxy = &ManifestMiddle{
		Path:     "proxy.ts",
		Matchers: []ManifestMiddleMat{{Pathname: "/a", Pattern: "", Has: nil, Missing: nil}},
		Runtime:  "",
	}
	applyCompiledMatchers(&withProxy, nil)

	if withProxy.Proxy.Matchers[0].Pathname != "/a" || withProxy.Proxy.Matchers[0].Pattern != "" {
		t.Fatalf("proxy kept: got %+v", withProxy.Proxy.Matchers)
	}

	applyCompiledMatchers(&withProxy, compiled)

	if withProxy.Proxy.Matchers[0].Pattern != "^x$" {
		t.Fatalf("proxy matchers: got %+v", withProxy.Proxy.Matchers)
	}

	applyCompiledMatchers(nil, compiled)
}

func TestHasEdgeMiddleware(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if HasEdgeMiddleware(dir, "") {
		t.Fatal("no manifest: no edge middleware")
	}

	manifest := filepath.Join(dir, ".next", "server", "middleware-manifest.json")

	// What Next 16 writes next to a Node-runtime proxy.ts (nextdeployfrontend).
	writeFile(t, manifest, `{"version": 3, "middleware": {}, "sortedMiddleware": [], "functions": {}}`)

	if HasEdgeMiddleware(dir, "") {
		t.Fatal("an empty edge manifest is no edge middleware")
	}

	writeFile(t, manifest, edgeMiddlewareFixture)

	if !HasEdgeMiddleware(dir, ".next") {
		t.Fatal("an edge middleware entry must be detected")
	}

	writeFile(t, manifest, "{not json")

	if !HasEdgeMiddleware(dir, "") {
		t.Fatal("an unreadable manifest must count as edge middleware (fail closed)")
	}
}
