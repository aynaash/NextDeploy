package adapter

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/aynaash/nextdeploy/v2/shared"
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

	nodePrefix = "node:"

	// esbuild namespaces for built-ins bridged to workerd and for stubs.
	nodeNativeNamespace = "node-native"
	// nodeNativeRequireNamespace holds the CommonJS wrapper require() callers
	// get; it requires the ESM bridge through nodeNativeESMPrefix.
	nodeNativeRequireNamespace = "node-native-require"
	nodeNativeESMPrefix        = "nd-native-esm:"
	nodeStubNamespace          = "node-stub"
)

// isNativeNodeModule reports whether workerd implements specifier natively
// under nodejs_compat. node:http/https count only when nativeHTTP is set
// (compatibility_date >= 2025-08-15).
func isNativeNodeModule(specifier string, nativeHTTP bool) bool {
	switch specifier {
	case "_stream_duplex", "_stream_passthrough", "_stream_readable", "_stream_transform", "_stream_writable",
		"_tls_common", "_tls_wrap", "assert", "assert/strict", "async_hooks", "buffer", "constants", "crypto",
		"diagnostics_channel", nodeDNS, nodeDNSPromises, "events", nodeNet, "path", "path/posix", "path/win32",
		nodeProcess, "querystring", nodeModule, "stream", "stream/consumers", "stream/promises", "stream/web",
		"string_decoder", "sys", "timers", nodeTimersPromises, nodeTLS, "url", "util", "util/types", "zlib":
		return true
	case nodeHTTP, nodeHTTPS:
		return nativeHTTP
	default:
		return false
	}
}

// isStubbedNodeModule reports whether specifier is a Node built-in workerd
// does not provide, which the bundle replaces with a no-op proxy.
func isStubbedNodeModule(specifier string) bool {
	switch specifier {
	case "child_process", "cluster", "console", "dgram", "domain", "fs", "fs/promises", nodeHTTP, "http2",
		nodeHTTPS, "inspector", "inspector/promises", "os", "perf_hooks", "punycode", "readline",
		"readline/promises", "repl", "trace_events", "tty", "v8", "vm", "wasi", "worker_threads":
		return true
	default:
		return false
	}
}

// builtinResolver maps Node built-in imports onto workerd-native modules or
// stubs, recording each decision on the compatibility tracker.
type builtinResolver struct {
	tracker    *compatibilityTracker
	log        *shared.Logger
	nativeHTTP bool

	warnMu sync.Mutex
	warned map[string]struct{}
}

func newBuiltinResolver(tracker *compatibilityTracker, log *shared.Logger, nativeHTTP bool) *builtinResolver {
	return &builtinResolver{
		tracker:    tracker,
		log:        log,
		nativeHTTP: nativeHTTP,
		warnMu:     sync.Mutex{},
		warned:     make(map[string]struct{}),
	}
}

// recordStub records a stubbed built-in and warns once per
// (specifier, importer) pair when the importer is application code.
func (r *builtinResolver) recordStub(specifier, importer string) {
	if isFrameworkInternalImporter(importer) {
		r.tracker.recordStubbedFrameworkBuiltin(specifier, importer)

		return
	}

	r.tracker.recordStubbedAppBuiltin(specifier, importer)

	if r.log == nil {
		return
	}

	if r.firstWarning(specifier + "|" + importer) {
		r.log.Warn("Unsupported Node built-in %q imported by %s — stubbed with no-op proxy; "+
			"runtime calls will not work on Cloudflare Workers", specifier, importer)
	}
}

// firstWarning reports whether key has not been warned about yet, and marks
// it as warned.
func (r *builtinResolver) firstWarning(key string) bool {
	r.warnMu.Lock()
	defer r.warnMu.Unlock()

	if _, seen := r.warned[key]; seen {
		return false
	}

	r.warned[key] = struct{}{}

	return true
}

// resolve decides how one import of path (from importer) is bundled.
func (r *builtinResolver) resolve(path, importer string, kind api.ResolveKind) api.OnResolveResult {
	specifier := strings.TrimPrefix(path, nodePrefix)
	isRequire := kind == api.ResolveJSRequireCall

	if isNativeNodeModule(specifier, r.nativeHTTP) {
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
//     not break Cloudflare's upload validation; when imported outside Next.js
//     internals, a warning is logged so operators know the module is stubbed.
func nodeBuiltinsPlugin(tracker *compatibilityTracker, log *shared.Logger, nativeHTTP bool) api.Plugin {
	resolver := newBuiltinResolver(tracker, log, nativeHTTP)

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
