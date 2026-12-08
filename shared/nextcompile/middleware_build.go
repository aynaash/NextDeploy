package nextcompile

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// ErrMiddlewareNotLoadable stops a build whose middleware.ts / proxy.ts the
// Worker could not run. Deploying it would skip the app's auth checks,
// rewrites and headers on every request it matches.
var ErrMiddlewareNotLoadable = errors.New("the app's middleware cannot run on Cloudflare Workers")

// MiddlewareRuntime is the runtime Next compiled a middleware / proxy for.
type MiddlewareRuntime string

const (
	// MiddlewareNone: the build has no middleware or proxy.
	MiddlewareNone MiddlewareRuntime = ""
	// MiddlewareEdge: middleware.ts on the Edge runtime (Next 16's default
	// for middleware.ts), listed in server/middleware-manifest.json.
	MiddlewareEdge MiddlewareRuntime = "edge"
	// MiddlewareNode: proxy.ts, or middleware.ts with runtime "nodejs",
	// listed in server/functions-config-manifest.json as /_middleware and
	// compiled to server/middleware.js.
	MiddlewareNode MiddlewareRuntime = "nodejs"
	// MiddlewareGo: Next 16.5's proxy.go, run as a Go binary.
	MiddlewareGo MiddlewareRuntime = "go"
)

// nodeMiddlewareModule is where Next compiles a Node-runtime middleware or
// proxy, for webpack and Turbopack alike (Next 16.0-16.5).
const nodeMiddlewareModule = "server/middleware.js"

// MiddlewareBuild is the request interceptor a Next build compiled, read from
// Next's own manifests (the ones NextNodeServer reads to run it), never from
// a guessed file path: Turbopack compiles an Edge middleware.ts to
// server/edge/chunks/*, webpack to server/middleware.js +
// server/edge-runtime-webpack.js, and both compile proxy.ts to
// server/middleware.js.
type MiddlewareBuild struct {
	Runtime MiddlewareRuntime
	// Name is the Edge function's name ("middleware"): it registers itself
	// on self._ENTRIES as middleware_<Name>.
	Name string
	// Files are the dist-relative files the runtime evaluates, in order.
	Files []string
	// Wasm and Assets count the Edge function's WebAssembly and asset
	// bindings.
	Wasm   int
	Assets int
}

// Present reports whether the build has a middleware or proxy.
func (m *MiddlewareBuild) Present() bool {
	return m.Runtime != MiddlewareNone
}

// edgeFunctionManifest is the part of server/middleware-manifest.json the
// runtime needs.
type edgeFunctionManifest struct {
	Middleware map[string]struct {
		Name   string            `json:"name"`
		Files  []string          `json:"files"`
		Wasm   []json.RawMessage `json:"wasm"`
		Assets []json.RawMessage `json:"assets"`
	} `json:"middleware"`
}

// middlewareFunctionsManifest is the part of
// server/functions-config-manifest.json the runtime needs.
type middlewareFunctionsManifest struct {
	Functions map[string]struct {
		Runtime string `json:"runtime"`
	} `json:"functions"`
}

// DetectMiddlewareBuild reads the middleware or proxy Next compiled from
// <standaloneDir>/<distDir>/server/middleware-manifest.json (Edge runtime)
// and functions-config-manifest.json (Node.js / Go runtime). A manifest that
// exists but cannot be read is an error: guessing "no middleware" there would
// deploy an app with its middleware silently off.
func DetectMiddlewareBuild(standaloneDir, distDir string) (MiddlewareBuild, error) {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	server := filepath.Join(standaloneDir, distDir, "server")

	var edge edgeFunctionManifest

	_, err := readOptionalManifest(filepath.Join(server, edgeMiddlewareManifestName), &edge)
	if err != nil {
		return noMiddlewareBuild(), err
	}

	if len(edge.Middleware) > 0 {
		return edgeMiddlewareBuild(&edge)
	}

	var functions middlewareFunctionsManifest

	found, err := readOptionalManifest(filepath.Join(server, functionsConfigManifestName), &functions)
	if err != nil || !found {
		return noMiddlewareBuild(), err
	}

	fn, ok := functions.Functions[nodeMiddlewareFunction]
	if !ok {
		return noMiddlewareBuild(), nil
	}

	if fn.Runtime == string(MiddlewareGo) {
		return MiddlewareBuild{Runtime: MiddlewareGo, Name: "", Files: nil, Wasm: 0, Assets: 0}, nil
	}

	return MiddlewareBuild{
		Runtime: MiddlewareNode, Name: "", Files: []string{nodeMiddlewareModule}, Wasm: 0, Assets: 0,
	}, nil
}

// noMiddlewareBuild is the build with no middleware or proxy.
func noMiddlewareBuild() MiddlewareBuild {
	return MiddlewareBuild{Runtime: MiddlewareNone, Name: "", Files: nil, Wasm: 0, Assets: 0}
}

// edgeMiddlewareBuild picks the root middleware ("/") from an Edge manifest.
func edgeMiddlewareBuild(edge *edgeFunctionManifest) (MiddlewareBuild, error) {
	keys := make([]string, 0, len(edge.Middleware))
	for key := range edge.Middleware {
		keys = append(keys, key)
	}

	slices.Sort(keys)

	key := keys[0]
	if _, ok := edge.Middleware["/"]; ok {
		key = "/"
	}

	entry := edge.Middleware[key]
	if entry.Name == "" || len(entry.Files) == 0 {
		return noMiddlewareBuild(), fmt.Errorf("%w: server/%s lists middleware %q without a name or files",
			ErrMiddlewareNotLoadable, edgeMiddlewareManifestName, key)
	}

	return MiddlewareBuild{
		Runtime: MiddlewareEdge,
		Name:    entry.Name,
		Files:   slices.Clone(entry.Files),
		Wasm:    len(entry.Wasm),
		Assets:  len(entry.Assets),
	}, nil
}

// readOptionalManifest decodes the JSON manifest at manifestPath into out,
// reporting whether it exists. One that exists but cannot be read or parsed
// is an error.
func readOptionalManifest(manifestPath string, out any) (bool, error) {
	data, err := os.ReadFile(manifestPath) // #nosec G304 -- the build's own output
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("%w: read %s: %w", ErrMiddlewareNotLoadable, filepath.Base(manifestPath), err)
	}

	err = json.Unmarshal(data, out)
	if err != nil {
		return false, fmt.Errorf("%w: parse %s: %w", ErrMiddlewareNotLoadable, filepath.Base(manifestPath), err)
	}

	return true, nil
}

// VerifyLoadable checks that the nextserver Worker can run the middleware:
// every file it evaluates is in the standalone tree (the chunk registry
// bundles every .js under server/), it binds no WebAssembly or assets (the
// Worker's edge sandbox loads neither), and it is not a Go proxy. Nil when
// the build has no middleware.
func (m *MiddlewareBuild) VerifyLoadable(standaloneDir, distDir string) error {
	if distDir == "" {
		distDir = nextDefaultDistDirName
	}

	switch m.Runtime {
	case MiddlewareNone:
		return nil
	case MiddlewareGo:
		return fmt.Errorf("%w: proxy.go runs as a Go binary, which a Worker cannot start; use proxy.ts",
			ErrMiddlewareNotLoadable)
	case MiddlewareEdge, MiddlewareNode:
		return m.verifyFiles(standaloneDir, distDir)
	default:
		return fmt.Errorf("%w: unknown middleware runtime %q", ErrMiddlewareNotLoadable, m.Runtime)
	}
}

// verifyFiles checks the bindings and files of an Edge or Node middleware.
func (m *MiddlewareBuild) verifyFiles(standaloneDir, distDir string) error {
	if m.Wasm > 0 || m.Assets > 0 {
		return fmt.Errorf("%w: the Edge middleware binds %d WebAssembly module(s) and %d asset(s), which "+
			"NextDeploy's edge sandbox cannot load; move that work out of middleware.ts or into proxy.ts",
			ErrMiddlewareNotLoadable, m.Wasm, m.Assets)
	}

	var missing []string

	for _, file := range m.Files {
		rel := path.Clean(filepath.ToSlash(file))
		if !strings.HasPrefix(rel, serverDirPrefix) || !isServerChunkFile(rel) ||
			!isRegularFile(filepath.Join(standaloneDir, distDir, filepath.FromSlash(rel))) {
			missing = append(missing, file)
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("%w: Next's manifest lists %s middleware files the Worker bundle cannot include: %s "+
			"(not JavaScript under %s/server/ in the standalone output). Rebuild; if it persists, report it to "+
			"NextDeploy with your Next.js version", ErrMiddlewareNotLoadable, m.Runtime, strings.Join(missing, ", "), distDir)
	}

	return nil
}

// isRegularFile reports whether p exists and is a regular file.
func isRegularFile(p string) bool {
	info, err := os.Stat(p)

	return err == nil && info.Mode().IsRegular()
}

// applyMiddlewareFeatures records the middleware Next's manifests list in
// the manifest features. The scan of compiled module paths only sees
// server/middleware.js, which Turbopack never writes for an Edge
// middleware.ts (it compiles it to server/edge/chunks/*), so Turbopack apps
// were reported (and fast-pathed) as having none. A Node-runtime interceptor
// counts as proxy when the app's source is a proxy.ts.
func applyMiddlewareFeatures(features *ManifestFeatures, build *MiddlewareBuild, payload *Payload) {
	if !build.Present() {
		return
	}

	nodeProxy := build.Runtime != MiddlewareEdge &&
		payload != nil && payload.Proxy != nil && payload.Middleware == nil
	if nodeProxy {
		features.Proxy = true
	} else {
		features.Middleware = true
	}
}
