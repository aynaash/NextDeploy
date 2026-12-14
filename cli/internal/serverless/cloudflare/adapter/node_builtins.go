package adapter

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/aynaash/nextdeploy/v3/shared/config"
)

// Node built-in specifiers referenced in more than one place.
const (
	nodeDNS            = "dns"
	nodeDNSPromises    = "dns/promises"
	nodeNet            = "net"
	nodeTLS            = "tls"
	nodeModule         = "module"
	nodeProcess        = "process"
	nodeTimersPromises = "timers/promises"
	nodeHTTP           = "http"
	nodeHTTPS          = "https"
	nodeFS             = "fs"
	nodeFSPromise      = "fs/promises"

	nodePrefix = "node:"

	// esbuild namespaces for built-ins bridged to workerd and for stubs.
	nodeNativeNamespace = "node-native"
	// nodeNativeRequireNamespace holds the CommonJS wrapper require() callers
	// get; it requires the ESM bridge through nodeNativeESMPrefix.
	nodeNativeRequireNamespace = "node-native-require"
	nodeNativeESMPrefix        = "nd-native-esm:"
	nodeStubNamespace          = "node-stub"
)

// nodeModuleGate says when workerd provides a working node:<module> under
// nodejs_compat: from compatibility_date `date` on, or earlier with the
// enable_nodejs_<flag> flag; disable_nodejs_<flag> turns it off again.
type nodeModuleGate struct {
	date string
	flag string
}

// Dates and flags workerd gates the functional Node built-ins behind.
const (
	nodeOS        = "os"
	nodeConsole   = "console"
	nodePunycode  = "punycode"
	nodePerfHooks = "perf_hooks"

	nodeHTTPGateDate = "2025-08-15"
	nodeFSGateDate   = "2025-09-15"
	nodeEnableFlag   = "enable_nodejs_"
	nodeDisableFlag  = "disable_nodejs_"
)

// gatedNodeModules are the built-ins workerd implements for real only from
// a compatibility_date on (workerd src/workerd/io/compatibility-date.capnp,
// v1.20261201.1, $impliedByAfterDate on nodeJsCompat). Modules workerd adds
// only as "non-functional stubs" (child_process, worker_threads, vm, http2,
// readline, ...) are not here: calling them throws on Workers whatever the
// date, so the bundle keeps stubbing them and the warning stays true.
func gatedNodeModules() map[string]nodeModuleGate {
	httpGate := nodeModuleGate{date: nodeHTTPGateDate, flag: "http_modules"}
	fsGate := nodeModuleGate{date: nodeFSGateDate, flag: "fs_module"}

	return map[string]nodeModuleGate{
		nodeHTTP:      httpGate,
		nodeHTTPS:     httpGate,
		nodeFS:        fsGate,
		nodeFSPromise: fsGate,
		nodeOS:        {date: nodeFSGateDate, flag: "os_module"},
		nodeConsole:   {date: "2025-09-21", flag: "console_module"},
		nodePunycode:  {date: "2025-12-04", flag: "punycode_module"},
		nodePerfHooks: {date: "2026-03-17", flag: "perf_hooks_module"},
	}
}

// workerNodeSupport is the part of the Worker's compatibility settings that
// decides which date-gated Node built-ins workerd provides natively.
type workerNodeSupport struct {
	date  string
	flags []string
}

// newWorkerNodeSupport reads the configured compatibility_date and flags; an
// unset date means config.LatestCFCompatDate, which the deploy uses then.
func newWorkerNodeSupport(cfCfg *config.CloudflareConfig) workerNodeSupport {
	support := workerNodeSupport{date: config.LatestCFCompatDate, flags: nil}
	if cfCfg == nil {
		return support
	}

	if date := strings.TrimSpace(cfCfg.CompatibilityDate); date != "" {
		support.date = date
	}

	support.flags = cfCfg.CompatibilityFlags

	return support
}

// provides reports whether workerd implements the date-gated module behind
// gate under these settings. A disable flag wins over an enable flag.
func (s workerNodeSupport) provides(gate nodeModuleGate) bool {
	if slices.Contains(s.flags, nodeDisableFlag+gate.flag) {
		return false
	}

	return s.date >= gate.date || slices.Contains(s.flags, nodeEnableFlag+gate.flag)
}

// isNativeNodeModule reports whether workerd implements specifier natively
// under nodejs_compat. Date-gated modules (gatedNodeModules) count only when
// support turns them on.
func isNativeNodeModule(specifier string, support workerNodeSupport) bool {
	if gate, gated := gatedNodeModules()[specifier]; gated {
		return support.provides(gate)
	}

	switch specifier {
	case "_stream_duplex", "_stream_passthrough", "_stream_readable", "_stream_transform", "_stream_writable",
		"_tls_common", "_tls_wrap", "assert", "assert/strict", "async_hooks", "buffer", "constants", "crypto",
		"diagnostics_channel", nodeDNS, nodeDNSPromises, "events", nodeNet, "path", "path/posix", "path/win32",
		nodeProcess, "querystring", nodeModule, "stream", "stream/consumers", "stream/promises", "stream/web",
		"string_decoder", "sys", "timers", nodeTimersPromises, nodeTLS, "url", "util", "util/types", "zlib":
		return true
	default:
		return false
	}
}

// isStubbedNodeModule reports whether specifier is a Node built-in workerd
// does not provide (or, for gatedNodeModules, may not provide), which the
// bundle replaces with a no-op proxy when isNativeNodeModule says no.
func isStubbedNodeModule(specifier string) bool {
	switch specifier {
	case "child_process", "cluster", nodeConsole, "dgram", "domain", nodeFS, nodeFSPromise, nodeHTTP, "http2",
		nodeHTTPS, "inspector", "inspector/promises", nodeOS, nodePerfHooks, nodePunycode, "readline",
		"readline/promises", "repl", "trace_events", "tty", "v8", "vm", "wasi", "worker_threads":
		return true
	default:
		return false
	}
}

// builtinResolver maps Node built-in imports onto workerd-native modules or
// stubs, recording each decision on the compatibility tracker. It logs
// nothing itself: the compatibility report sums the stubs up in one warning.
type builtinResolver struct {
	tracker *compatibilityTracker
	support workerNodeSupport
}

func newBuiltinResolver(tracker *compatibilityTracker, support workerNodeSupport) *builtinResolver {
	return &builtinResolver{
		tracker: tracker,
		support: support,
	}
}

// recordStub records a stubbed built-in against the code that imports it.
func (r *builtinResolver) recordStub(specifier, importer string) {
	if isFrameworkInternalImporter(importer) {
		r.tracker.recordStubbedFrameworkBuiltin(specifier, importer)

		return
	}

	r.tracker.recordStubbedAppBuiltin(specifier, importer)
}

// resolve decides how one import of path (from importer) is bundled.
func (r *builtinResolver) resolve(path, importer string, kind api.ResolveKind) api.OnResolveResult {
	specifier := strings.TrimPrefix(path, nodePrefix)
	isRequire := kind == api.ResolveJSRequireCall

	if isNativeNodeModule(specifier, r.support) {
		r.tracker.recordNativeBuiltin(specifier)

		prefixed := nodePrefix + specifier
		if isRequire {
			return api.OnResolveResult{Path: prefixed, Namespace: nodeNativeRequireNamespace}
		}

		return api.OnResolveResult{Path: prefixed, External: true}
	}

	// Any remaining `require("node:...")` would otherwise match External:
	// "node:*" and compile to esbuild's ESM `__require("node:...")`, which
	// always throws "Dynamic require of ... is not supported" in workerd.
	if isStubbedNodeModule(specifier) || (strings.HasPrefix(path, nodePrefix) && isRequire) {
		r.recordStub(specifier, importer)

		return api.OnResolveResult{Path: specifier, Namespace: nodeStubNamespace}
	}

	return api.OnResolveResult{}
}

// nodeBuiltinsPlugin handles Node.js built-ins in the Worker bundle:
//  1. Modules natively supported by Cloudflare Workers (workerd) via nodejs_compat
//     (like util, path, crypto, buffer, process) are mapped to ESM bridge modules
//     importing "node:<mod>".
//  2. Modules not available in workerd (like child_process, worker_threads, vm)
//     are stubbed so dead-code / try-catch requires inside Next.js internals do
//     not break Cloudflare's upload validation; imports outside Next.js
//     internals are summed up in one compatibility warning.
func nodeBuiltinsPlugin(tracker *compatibilityTracker, support workerNodeSupport) api.Plugin {
	resolver := newBuiltinResolver(tracker, support)

	onResolve := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		return resolver.resolve(args.Path, args.Importer, args.Kind)
	})
	onResolveESMBridge := resolveCallback(func(args api.OnResolveArgs) api.OnResolveResult {
		return api.OnResolveResult{Path: strings.TrimPrefix(args.Path, nodeNativeESMPrefix), Namespace: nodeNativeNamespace}
	})
	onLoadNative := loadCallback(func(args api.OnLoadArgs) api.OnLoadResult {
		return jsLoadResult(fmt.Sprintf(nodeNativeBridgeJS, args.Path, args.Path), "")
	})
	onLoadNativeRequire := loadCallback(func(args api.OnLoadArgs) api.OnLoadResult {
		return jsLoadResult(fmt.Sprintf(nodeNativeRequireJS, nodeNativeESMPrefix+args.Path), "")
	})
	onLoadStub := loadCallback(func(args api.OnLoadArgs) api.OnLoadResult {
		return jsLoadResult(nodeStubSource(args.Path), "")
	})

	return api.Plugin{
		Name: "node-builtins",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `^(node:|[a-z0-9_/-]+$)`}, onResolve)
			build.OnResolve(api.OnResolveOptions{Filter: "^" + nodeNativeESMPrefix}, onResolveESMBridge)
			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: nodeNativeNamespace}, onLoadNative)
			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: nodeNativeRequireNamespace}, onLoadNativeRequire)
			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: nodeStubNamespace}, onLoadStub)
		},
	}
}

// isFrameworkInternalImporter reports whether importer belongs to Next.js's
// own server internals, Turbopack's chunk runtime, or NextDeploy's runtime
// shims — where conditional dead-code requires of Node-only modules are expected.
func isFrameworkInternalImporter(importer string) bool {
	if importer == "" {
		return true
	}

	slash := filepath.ToSlash(importer)

	return strings.Contains(slash, "/node_modules/next/") ||
		strings.Contains(slash, "/node_modules/@next/") ||
		strings.Contains(slash, "/[turbopack]") ||
		strings.Contains(slash, "/.nextdeploy-cf")
}
