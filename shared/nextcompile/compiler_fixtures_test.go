package nextcompile

import (
	"fmt"
	"strings"
	"sync"
)

// compilerTestPayload builds a Payload with every field explicit, so tests
// only spell out what they vary.
func compilerTestPayload(appName string, hasAppRouter bool, routes *RouteInfo) Payload {
	return Payload{
		AppName:       appName,
		DistDir:       ".next",
		OutputMode:    "",
		BasePath:      "",
		AssetPrefix:   "",
		HasAppRouter:  hasAppRouter,
		Routes:        *routes,
		Middleware:    nil,
		Proxy:         nil,
		ImageConfig:   nil,
		I18n:          nil,
		ServerActions: nil,
		BuildID:       "",
		AssetVersion:  "",
		GitCommit:     "",
		PublicFiles:   nil,

		TrailingSlash:             false,
		SkipTrailingSlashRedirect: false,
		PreviewModeID:             "",
	}
}

// compilerTestRoutes builds a RouteInfo with only static and API routes set.
func compilerTestRoutes(static, api []string) RouteInfo {
	return RouteInfo{
		StaticRoutes:     static,
		DynamicRoutes:    nil,
		SSGRoutes:        nil,
		SSRRoutes:        nil,
		ISRRoutes:        nil,
		ISRDetail:        nil,
		APIRoutes:        api,
		FallbackRoutes:   nil,
		MiddlewareRoutes: nil,
		InitialStatus:    nil,
		InitialHeaders:   nil,
	}
}

// compilerTestOpts builds CompileOpts with every field explicit.
func compilerTestOpts(standaloneDir, outDir string, payload *Payload, target Target) *CompileOpts {
	return &CompileOpts{
		StandaloneDir: standaloneDir,
		Payload:       *payload,
		OutDir:        outDir,
		Target:        target,
		Engine:        "",
		Protection:    nil,
		Extensions:    nil,
		VFSInclude:    nil,
		Verbose:       false,
		Log:           nil,
	}
}

// compilerRecordingLogger is a Logger that keeps every formatted line, so
// tests can assert on what the compiler reported.
type compilerRecordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func newCompilerRecordingLogger() *compilerRecordingLogger {
	return &compilerRecordingLogger{mu: sync.Mutex{}, lines: nil}
}

func (l *compilerRecordingLogger) Info(msg string, args ...any) { l.add("INFO", msg, args) }

func (l *compilerRecordingLogger) Warn(msg string, args ...any) { l.add("WARN", msg, args) }

func (l *compilerRecordingLogger) Debug(msg string, args ...any) { l.add("DEBUG", msg, args) }

func (l *compilerRecordingLogger) add(level, msg string, args []any) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.lines = append(l.lines, level+" "+fmt.Sprintf(msg, args...))
}

// containsLine reports whether any recorded line contains substr.
func (l *compilerRecordingLogger) containsLine(substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, line := range l.lines {
		if strings.Contains(line, substr) {
			return true
		}
	}

	return false
}

// compilerTestModuleRef builds a page ModuleRef with every field explicit.
func compilerTestModuleRef(compiledPath string, envRefs []string) ModuleRef {
	return ModuleRef{
		RoutePath:          "/",
		Kind:               RouteKindPage,
		CompiledPath:       compiledPath,
		HasActions:         false,
		UsesRSC:            false,
		UsesAfter:          false,
		ClientManifestPath: "",
		LayoutChain:        nil,
		BootstrapChunks:    nil,
		StylesheetChunks:   nil,
		EnvRefs:            envRefs,
		FetchTargets:       nil,
		ByteSize:           0,
		PPREnabled:         false,
	}
}
