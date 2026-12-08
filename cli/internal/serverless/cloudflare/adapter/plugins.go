package adapter

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

const (
	// trimStubNamespace is the esbuild namespace for packages the nextserver
	// engine replaces with trimStubJS.
	trimStubNamespace = "next-trim-stub"

	// trimFilter matches build-time / native-binary packages NextNodeServer
	// references conditionally but never needs on Workers.
	trimFilter = `^(sharp|webpack|webpack/.*|terser|typescript|@next/swc-.*|@babel/.*|styled-jsx/macro|` +
		`caniuse-lite|caniuse-lite/.*|browserslist|@vercel/og|react-dom/static|next/dist/compiled/webpack/.*|` +
		`next/dist/compiled/edge-runtime.*|next/dist/compiled/next-server/.*-experimental\.runtime\..*|` +
		`next/dist/compiled/next-server/.*\.runtime\.dev\.js|next/dist/telemetry/.*|next/dist/trace/.*|` +
		`next/dist/build/.*)$`

	// routerDevOnlyFilter matches the dev-only modules router-server and the
	// next() wrapper require behind `if (dev)`. Standalone output tracing
	// omits them, so they are stubbed when missing from the build.
	routerDevOnlyFilter = `^(\./router-utils/setup-dev-bundler|\.\./\.\./lib/upgrade/nudge|\./dev/next-dev-server|` +
		`next/dist/compiled/browserslist)$`

	nextServerRuntimeFilter = `^next/dist/compiled/next-server/.*\.runtime\.prod\.js$`

	// nativeRouteFilter matches Next 16.5's route.go / proxy.go runtime
	// (next/dist/server/lib/native-route.external.js), required by
	// next-server.js and switchyard.js. Standalone tracing leaves it out.
	nativeRouteFilter = `^\./(lib/)?native-route\.external(\.js)?$`

	// nativeRouteStubNamespace is the esbuild namespace for nativeRouteStubJS.
	nativeRouteStubNamespace = "next-native-route-stub"
	turboRuntimeSuffix       = "-turbo.runtime.prod.js"
	prodRuntimeSuffix        = ".runtime.prod.js"
)

// jsLoadResult builds an OnLoad result that feeds contents to esbuild as JS.
func jsLoadResult(contents, resolveDir string) api.OnLoadResult {
	return api.OnLoadResult{
		Contents:   &contents,
		Loader:     api.LoaderJS,
		ResolveDir: resolveDir,
	}
}

// pluginError builds an OnLoad result carrying one build error.
func pluginError(text string) api.OnLoadResult {
	return api.OnLoadResult{Errors: []api.Message{{Text: text}}}
}

func fileOrDirExists(p string) bool {
	_, err := os.Stat(p)

	return err == nil
}

// isFile reports whether path exists and is not a directory.
func isFile(path string) bool {
	info, err := os.Stat(path)

	return err == nil && !info.IsDir()
}

// nativeAddonRejectPlugin rejects genuine native `.node` binary addons during
// bundling instead of copying an unexecutable binary alongside worker.mjs.
//
// Hooked on OnLoad (not OnResolve) so extensionless JS modules whose basename
// ends in `.node` — such as Next.js's `require("./react-server.node")` which
// resolves to `react-server.node.js` — are bundled normally, while real `.node`
// files on disk fail with an actionable error.
func nativeAddonRejectPlugin() api.Plugin {
	onLoad := loadCallback(func(args api.OnLoadArgs) api.OnLoadResult {
		return pluginError(nativeAddonMessage(args.Path))
	})

	return api.Plugin{
		Name: "native-addon-reject",
		Setup: func(build api.PluginBuild) {
			build.OnLoad(api.OnLoadOptions{Filter: `\.node$`, Namespace: "file"}, onLoad)
		},
	}
}

func nativeAddonMessage(path string) string {
	return fmt.Sprintf("native Node addon %q cannot run on Cloudflare Workers — "+
		"replace with a pure JS/WASM package or move it behind a remote service", path)
}

// vfsFsPlugin routes `fs` / `node:fs` and `fs/promises` / `node:fs/promises`
// to our Virtual Filesystem shim so NextNodeServer's manifest reads succeed
// inside Cloudflare Workers without a disk.
func vfsFsPlugin(runtimeRoot string) api.Plugin {
	fsShim := filepath.Join(runtimeRoot, "nextserver", "vfs_fs_shim.mjs")
	fsPromisesShim := filepath.Join(runtimeRoot, "nextserver", "vfs_fs_promises_shim.mjs")

	return api.Plugin{
		Name: "nextserver-vfs-fs",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^(node:)?fs$`}, resolveTo(fsShim))
			build.OnResolve(api.OnResolveOptions{Filter: `^(node:)?fs/promises$`}, resolveTo(fsPromisesShim))
		},
	}
}

// resolveCallback adapts an infallible resolver to esbuild's OnResolve
// callback signature.
func resolveCallback(
	resolve func(api.OnResolveArgs) api.OnResolveResult,
) func(api.OnResolveArgs) (api.OnResolveResult, error) {
	return func(args api.OnResolveArgs) (api.OnResolveResult, error) {
		return resolve(args), nil
	}
}

// loadCallback adapts an infallible loader to esbuild's OnLoad callback
// signature.
func loadCallback(load func(api.OnLoadArgs) api.OnLoadResult) func(api.OnLoadArgs) (api.OnLoadResult, error) {
	return func(args api.OnLoadArgs) (api.OnLoadResult, error) {
		return load(args), nil
	}
}

// resolveTo returns an OnResolve callback that always resolves to path.
func resolveTo(path string) func(api.OnResolveArgs) (api.OnResolveResult, error) {
	return resolveCallback(func(api.OnResolveArgs) api.OnResolveResult {
		return api.OnResolveResult{Path: path}
	})
}

// resolveNextCompiledReactServer maps Next.js internal bare requires like
// `react-server-dom-webpack/client` or `react-server-dom-turbopack/server` to
// Next's bundled copies under `next/dist/compiled/...` when present.
func resolveNextCompiledReactServer(spec string, nodePaths []string) string {
	for _, nodePath := range nodePaths {
		base := filepath.Join(nodePath, "next", "dist", "compiled", filepath.FromSlash(spec))
		for _, cand := range []string{base, base + ".js", base + ".edge.js", base + ".node.js"} {
			if isFile(cand) {
				return cand
			}
		}
	}

	return ""
}

// findInNodePaths returns the first nodePaths/<spec> that is a file, or "".
func findInNodePaths(nodePaths []string, spec string) string {
	for _, nodePath := range nodePaths {
		cand := filepath.Join(nodePath, filepath.FromSlash(spec))
		if isFile(cand) {
			return cand
		}
	}

	return ""
}

// siblingRuntime maps a Next.js compiled server runtime to the other
// bundler's counterpart (`app-page.runtime.prod.js` <-> `app-page-turbo.runtime.prod.js`).
func siblingRuntime(spec string) string {
	if strings.Contains(spec, turboRuntimeSuffix) {
		return strings.Replace(spec, turboRuntimeSuffix, prodRuntimeSuffix, 1)
	}

	return strings.Replace(spec, prodRuntimeSuffix, turboRuntimeSuffix, 1)
}

// trimStub records spec as trimmed and resolves it into the stub namespace.
func trimStub(tracker *compatibilityTracker, spec, importer string) api.OnResolveResult {
	tracker.recordTrimmedPackage(spec, importer)

	return api.OnResolveResult{Path: spec, Namespace: trimStubNamespace}
}

// resolveNextServerRuntime resolves `next/dist/compiled/next-server/*.runtime.prod.js`.
//
// Next.js standalone NFT tracing only copies the active bundler's compiled
// server runtimes (e.g. `app-page-turbo.runtime.prod.js` for Turbopack,
// omitting `app-page.runtime.prod.js`). When building from an extracted
// standalone tarball without project-root node_modules, a missing runtime is
// redirected to the traced sibling (or stubbed if unused) so esbuild does not
// fail on dead bundler branches in module.compiled.js.
func resolveNextServerRuntime(
	spec, importer string, nodePaths []string, tracker *compatibilityTracker,
) api.OnResolveResult {
	if strings.Contains(spec, "-experimental.runtime.") {
		return trimStub(tracker, spec, importer)
	}

	if found := findInNodePaths(nodePaths, spec); found != "" {
		return api.OnResolveResult{Path: found}
	}

	if found := findInNodePaths(nodePaths, siblingRuntime(spec)); found != "" {
		return api.OnResolveResult{Path: found}
	}

	return trimStub(tracker, spec, importer)
}

// resolveRouterDevOnly stubs a dev-only module that router-server (or the
// next() wrapper) requires behind `if (dev)`, but only when it is missing from
// the standalone build and the importer is Next.js itself. A module that is
// present resolves normally (an empty result defers to esbuild).
func resolveRouterDevOnly(
	spec, importer, resolveDir string, nodePaths []string, tracker *compatibilityTracker,
) api.OnResolveResult {
	if !strings.Contains(filepath.ToSlash(importer), "/next/dist/") {
		return api.OnResolveResult{}
	}

	if moduleOnDisk(spec, resolveDir, nodePaths) {
		return api.OnResolveResult{}
	}

	return trimStub(tracker, spec, importer)
}

// moduleOnDisk reports whether spec (relative to resolveDir, or a bare
// specifier under nodePaths) names a file in the build.
func moduleOnDisk(spec, resolveDir string, nodePaths []string) bool {
	if strings.HasPrefix(spec, ".") {
		base := filepath.Join(resolveDir, filepath.FromSlash(spec))

		return isFile(base) || isFile(base+".js")
	}

	return findInNodePaths(nodePaths, spec) != "" || findInNodePaths(nodePaths, spec+".js") != "" ||
		findInNodePaths(nodePaths, spec+"/index.js") != ""
}

// resolveNativeRoute replaces Next's native (route.go / proxy.go) route
// runtime with nativeRouteStubJS when Next.js itself requires it. That runtime
// starts Go binaries as child processes, which a Worker cannot do, and Next
// 16.5's standalone output does not even include it. Next reaches it only for
// an app with experimental.goRoutes routes or a proxy.go; any other app never
// loads it. The same specifier from application code resolves normally.
func resolveNativeRoute(spec, importer string, tracker *compatibilityTracker) api.OnResolveResult {
	if !strings.Contains(filepath.ToSlash(importer), "/next/dist/server/") {
		return api.OnResolveResult{}
	}

	tracker.recordTrimmedPackage(spec, importer)

	return api.OnResolveResult{Path: spec, Namespace: nativeRouteStubNamespace}
}

// nextServerTrimPlugin stubs build-time / native-binary packages conditionally
// referenced by NextNodeServer (sharp, swc, webpack, terser, telemetry, etc.)
// and resolves our internal Cloudflare CacheHandler specifier + Next's compiled
// react-server-dom-{webpack,turbopack} modules.
func nextServerTrimPlugin(runtimeRoot string, nodePaths []string, tracker *compatibilityTracker) api.Plugin {
	cacheHandlerPath := filepath.Join(runtimeRoot, "nextserver", "cf_cache_handler.mjs")

	onReactServerDOM := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		if resolved := resolveNextCompiledReactServer(args.Path, nodePaths); resolved != "" {
			return api.OnResolveResult{Path: resolved}
		}

		return trimStub(tracker, args.Path, args.Importer)
	})
	onServerRuntime := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		return resolveNextServerRuntime(args.Path, args.Importer, nodePaths, tracker)
	})
	onTrimmed := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		return trimStub(tracker, args.Path, args.Importer)
	})
	onDevOnly := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		return resolveRouterDevOnly(args.Path, args.Importer, args.ResolveDir, nodePaths, tracker)
	})
	onLoadStub := loadCallback(func(api.OnLoadArgs) api.OnLoadResult {
		return jsLoadResult(trimStubJS, "")
	})
	onNativeRoute := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		return resolveNativeRoute(args.Path, args.Importer, tracker)
	})
	onLoadNativeRoute := loadCallback(func(api.OnLoadArgs) api.OnLoadResult {
		return jsLoadResult(nativeRouteStubJS, "")
	})

	return api.Plugin{
		Name: "nextserver-trim",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^__nextdeploy_cf_cache_handler__$`}, resolveTo(cacheHandlerPath))
			build.OnResolve(api.OnResolveOptions{Filter: `^react-server-dom-(webpack|turbopack)/`}, onReactServerDOM)
			build.OnResolve(api.OnResolveOptions{Filter: nextServerRuntimeFilter}, onServerRuntime)
			build.OnResolve(api.OnResolveOptions{Filter: trimFilter}, onTrimmed)
			build.OnResolve(api.OnResolveOptions{Filter: routerDevOnlyFilter}, onDevOnly)
			build.OnResolve(api.OnResolveOptions{Filter: nativeRouteFilter}, onNativeRoute)
			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: trimStubNamespace}, onLoadStub)
			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: nativeRouteStubNamespace}, onLoadNativeRoute)
		},
	}
}

// nextServerModuleShim returns the replacement source for Next.js server
// modules that cannot run on Workers as shipped:
//   - require-hook.js monkey-patches Node's Module.prototype.require, which
//     does not exist in Cloudflare Workers / ESM bundles.
//   - build/next-config-ts/require-hook.js reads require.extensions at load
//     time; router-server's config loader imports it, but it only transpiles
//     next.config.ts, which never happens on Workers.
//   - serve-static.js loads Next's compiled send, whose depd dependency calls
//     new Function at load time; the Worker never serves files from disk.
//   - web/sandbox/index.js runs Edge-runtime middleware and edge routes in a
//     node:vm context built by the edge-runtime package; workerd has neither
//     eval nor node:vm, so the runtime's edge sandbox runs them instead.
//   - node-environment.js loads Node-only process/console/crypto monkey-patches
//     (e.g. unhandled-rejection.js calling process.listeners, which does not
//     exist in Cloudflare workerd).
//   - load-manifest.external.js uses vm.runInNewContext for evalManifest,
//     which is forbidden in Cloudflare Workers.
//   - fast-set-immediate.external.js mutates require("node:timers").setImmediate
//     at load time, which throws on esbuild's read-only ESM namespace wrapper.
//   - compiled/raw-body/index.js bundles depd, which calls new Function at
//     load time; the Pages API runtime reads every request body with it.
func nextServerModuleShim(slashPath string) (string, bool) {
	shims := []struct{ suffix, source string }{
		{suffix: "/next/dist/server/require-hook.js", source: requireHookShimJS},
		{suffix: "/next/dist/build/next-config-ts/require-hook.js", source: configTSRequireHookShimJS},
		{suffix: "/next/dist/server/serve-static.js", source: serveStaticShimJS},
		{suffix: "/next/dist/server/web/sandbox/index.js", source: edgeSandboxShimJS},
		{suffix: "/next/dist/server/node-environment.js", source: nodeEnvironmentShimJS},
		{suffix: "/next/dist/server/load-manifest.external.js", source: loadManifestShimJS},
		{suffix: "/next/dist/compiled/raw-body/index.js", source: rawBodyShimJS},
		{
			suffix: "/next/dist/server/node-environment-extensions/fast-set-immediate.external.js",
			source: fastSetImmediateShimJS,
		},
	}
	for _, shim := range shims {
		if strings.HasSuffix(slashPath, shim.suffix) {
			return shim.source, true
		}
	}

	return "", false
}

// needsDynamicRequirePatch reports whether a module may contain dynamic
// requires that must be rewritten: Turbopack chunks and Next.js server
// internals (excluding its precompiled vendor bundles).
func needsDynamicRequirePatch(slashPath string) bool {
	return strings.Contains(slashPath, "/[turbopack]") ||
		(strings.Contains(slashPath, "/next/dist/server/") && !strings.Contains(slashPath, "/compiled/"))
}

// loadWithDynamicRequirePatch is the OnLoad body of dynamicRequirePatchPlugin.
// An empty result lets esbuild load the file itself.
func loadWithDynamicRequirePatch(path string) (api.OnLoadResult, error) {
	slash := filepath.ToSlash(path)

	if shim, ok := nextServerModuleShim(slash); ok {
		return jsLoadResult(shim, filepath.Dir(path)), nil
	}

	if !needsDynamicRequirePatch(slash) {
		return api.OnLoadResult{}, nil
	}

	raw, err := os.ReadFile(path) // #nosec G304 — esbuild resolved module path
	if err != nil {
		return api.OnLoadResult{}, fmt.Errorf("read module for dynamic require rewrite: %w", err)
	}

	src := string(raw)

	patched, patchErr := patchDynamicRequires(src)
	if patchErr != nil {
		return pluginError(fmt.Sprintf("dynamic require rewrite failed in %s: %v", path, patchErr)), nil
	}

	if patched == src {
		return api.OnLoadResult{}, nil
	}

	return jsLoadResult(dynamicRequireHelper+"\n"+patched, filepath.Dir(path)), nil
}

// dynamicRequirePatchPlugin rewrites dynamic `require(expr)` calls inside
// Next.js's server internals and Turbopack's server chunk runtime so they
// resolve synchronously against the build-time static chunk registry.
func dynamicRequirePatchPlugin() api.Plugin {
	onLoad := func(args api.OnLoadArgs) (api.OnLoadResult, error) {
		return loadWithDynamicRequirePatch(args.Path)
	}

	return api.Plugin{
		Name: "nextserver-dynamic-require-patch",
		Setup: func(build api.PluginBuild) {
			build.OnLoad(api.OnLoadOptions{Filter: `\.(c?js)$`}, onLoad)
		},
	}
}

// isSSRImporter reports whether importer is part of the SSR layer, which
// needs the standard React build rather than react.react-server.
func isSSRImporter(importer string) bool {
	imp := filepath.ToSlash(importer)

	return strings.Contains(imp, "/vendor/react-dom/") ||
		strings.Contains(imp, "/vendor/react-server-dom-webpack/client.edge") ||
		strings.HasSuffix(imp, "/runtime/ssr.mjs")
}

// resolveReactImport picks the React build for one bare `react` import.
func resolveReactImport(importer, ssrReact, reactServerPath string) api.OnResolveResult {
	if isSSRImporter(importer) {
		if isFile(ssrReact) {
			return api.OnResolveResult{Path: ssrReact}
		}

		if reactServerPath != "" {
			return api.OnResolveResult{
				Errors: []api.Message{{Text: fmt.Sprintf(
					"SSR module %q requires standard React (vendored at %s), refusing to fall back to react.react-server",
					importer, ssrReact,
				)}},
			}
		}
	}

	if reactServerPath != "" {
		return api.OnResolveResult{Path: reactServerPath}
	}

	return api.OnResolveResult{}
}

// reactConditionPlugin resolves bare `react` (and Next's internal
// `next/dist/compiled/react`) imports per importer so a single Worker bundle
// can hold both react.react-server (for RSC encoding) and the standard React
// build (for react-dom/server.edge and Suspense use() streaming).
func reactConditionPlugin(runtimeRoot, reactServerPath string) api.Plugin {
	ssrReact := filepath.Join(runtimeRoot, "vendor", "react", "index.mjs")

	onResolve := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		return resolveReactImport(args.Importer, ssrReact, reactServerPath)
	})

	return api.Plugin{
		Name: "react-dual-condition",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^(react|next/dist/compiled/react)$`}, onResolve)
		},
	}
}
