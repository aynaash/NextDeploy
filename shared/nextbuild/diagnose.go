package nextbuild

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Diagnostic is one build failure pulled out of `next build` output, in a
// shape an agent (or a person skimming CI) can act on without reading the log.
type Diagnostic struct {
	Kind    string `json:"kind"`
	File    string `json:"file,omitempty"` // relative to the project.
	Line    int    `json:"line,omitempty"`
	Column  int    `json:"column,omitempty"`
	Route   string `json:"route,omitempty"` // for prerender errors.
	Code    string `json:"code,omitempty"`  // e.g. TS2322.
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
	DocsURL string `json:"docs_url,omitempty"`
}

// Diagnostic kinds.
const (
	KindTypeError          = "type_error"
	KindModuleNotFound     = "module_not_found"
	KindSyntaxError        = "syntax_error"
	KindClientOnlyInServer = "client_api_in_server_component"
	KindServerOnlyInClient = "server_api_in_client_component"
	KindDynamicServerUsage = "dynamic_server_usage"
	KindMissingSuspense    = "missing_suspense_boundary"
	KindPrerenderError     = "prerender_error"
	KindOutOfMemory        = "out_of_memory"
	KindBuildError         = "build_error"
	maxDiagnostics         = 10
	maxMessageLen          = 500
)

func (d Diagnostic) String() string {
	loc := d.File
	if loc != "" && d.Line > 0 {
		loc = fmt.Sprintf("%s:%d", loc, d.Line)
		if d.Column > 0 {
			loc = fmt.Sprintf("%s:%d", loc, d.Column)
		}
	}

	if loc == "" {
		loc = d.Route
	}

	if loc == "" {
		return fmt.Sprintf("%s: %s", d.Kind, d.Message)
	}

	return fmt.Sprintf("%s %s: %s", loc, d.Kind, d.Message)
}

// BuildError is returned when `next build` exits non-zero. It keeps the
// parsed diagnostics so callers up the stack (ship --json, MCP, the agent
// trace) can report them, while still wrapping the original exec error.
type BuildError struct {
	Err         error
	Diagnostics []Diagnostic
}

func (e *BuildError) Error() string {
	if len(e.Diagnostics) == 0 {
		return fmt.Sprintf("next build failed: %v", e.Err)
	}

	msg := "next build failed: " + e.Diagnostics[0].String()
	if n := len(e.Diagnostics) - 1; n > 0 {
		msg += fmt.Sprintf(" (and %d more)", n)
	}

	return msg
}

func (e *BuildError) Unwrap() error { return e.Err }

// ─── Output capture ──────────────────────────────────────────────────────────.

// TailBuffer is an io.Writer that keeps only the last max bytes written. The
// interesting part of a failed build is at the end, and builds can be chatty.
type TailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func NewTailBuffer(max int) *TailBuffer { return &TailBuffer{max: max} }

func (t *TailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0:0], t.buf[over:]...)
	}

	return len(p), nil
}

func (t *TailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return string(t.buf)
}

// CaptureLimit is how much build output is kept for diagnosis.
const CaptureLimit = 512 * 1024

// NewBuildError wraps err with the diagnostics found in output.
func NewBuildError(err error, output, projectDir string) *BuildError {
	return &BuildError{Err: err, Diagnostics: Diagnose(output, projectDir)}
}

// ─── Parsing ─────────────────────────────────────────────────────────────────.

const srcExt = `(?:tsx|ts|jsx|js|mjs|cjs|mts|cts|mdx|css|scss|sass)`

var (
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

	// tsc style, used by Next 15+: app/page.tsx(1,7): error TS2322: Type 'string' ...
	tscRe = regexp.MustCompile(`^\s*(\S+\.` + srcExt + `)\((\d+),(\d+)\): error (TS\d+): (.+)$`)

	// Turbopack (and Next 14's type errors): ./app/page.tsx:1:1 on its own line,
	// message on the next line.
	locLineRe = regexp.MustCompile(`^(\.?/?[^\s:()]+\.` + srcExt + `):(\d+):(\d+)$`)

	// Webpack: ./app/page.tsx on its own line, then "Module not found: ..." or "Error: ...".
	fileLineRe = regexp.MustCompile(`^(\./[^\s:()]+\.` + srcExt + `)$`)

	// SWC code frame header: ,-[/abs/path/app/page.tsx:3:1].
	swcFrameRe = regexp.MustCompile(`,-\[(.+?):(\d+):(\d+)\]`)

	prerenderRe = regexp.MustCompile(`Error occurred prerendering page "([^"]+)"(?:\. Read more: (\S+))?`)
	suspenseRe  = regexp.MustCompile(`(\w+\(\)) should be wrapped in a suspense boundary at page "([^"]+)"(?:\. Read more: (\S+))?`)
	atSourceRe  = regexp.MustCompile(`^\s+at .*?\(?((?:\./)?[^\s():]+\.` + srcExt + `):(\d+):(\d+)\)?$`)
	nextDocsRe  = regexp.MustCompile(`https://nextjs\.org/docs/messages/[\w-]+`)
	resolveRe   = regexp.MustCompile(`Can't resolve '([^']+)'`)
	usedAPIRe   = regexp.MustCompile("because it used `([^`]+)`")
)

// Diagnose extracts build failures from `next build` output (Next 14-16,
// Turbopack and webpack). It returns nil when it recognizes nothing.
func Diagnose(output, projectDir string) []Diagnostic {
	output = ansiRe.ReplaceAllString(strings.ReplaceAll(output, "\r\n", "\n"), "")
	lines := strings.Split(output, "\n")
	roots := projectRoots(projectDir)

	var diags []Diagnostic

	seen := map[string]bool{}
	add := func(d Diagnostic) {
		d.File = relPath(d.File, roots)

		d.Message = truncate(strings.TrimSpace(d.Message), maxMessageLen)
		if d.Message == "" {
			return
		}

		classify(&d)

		key := fmt.Sprintf("%s|%s|%d|%s", d.Kind, d.File, d.Line, d.Message)
		if seen[key] || len(diags) >= maxDiagnostics {
			return
		}

		seen[key] = true

		diags = append(diags, d)
	}

	for i := range lines {
		line := strings.TrimRight(lines[i], " \t")

		if m := tscRe.FindStringSubmatch(line); m != nil {
			add(Diagnostic{Kind: KindTypeError, File: m[1], Line: atoi(m[2]), Column: atoi(m[3]), Code: m[4], Message: m[5]})

			continue
		}

		if m := suspenseRe.FindStringSubmatch(line); m != nil {
			add(Diagnostic{
				Kind:    KindMissingSuspense,
				Route:   m[2],
				Message: fmt.Sprintf("%s should be wrapped in a suspense boundary at page %q", m[1], m[2]),
				DocsURL: m[3],
			})

			continue
		}

		if m := prerenderRe.FindStringSubmatch(line); m != nil {
			d := Diagnostic{Kind: KindPrerenderError, Route: m[1], DocsURL: m[2]}

			for j := i + 1; j < len(lines) && j <= i+4; j++ {
				if msg, ok := strings.CutPrefix(strings.TrimSpace(lines[j]), "Error: "); ok {
					d.Message = msg

					if j+1 < len(lines) {
						if loc := atSourceRe.FindStringSubmatch(lines[j+1]); loc != nil && isSourcePath(loc[1]) {
							d.File, d.Line, d.Column = loc[1], atoi(loc[2]), atoi(loc[3])
						}
					}

					break
				}
			}

			if d.Message == "" {
				d.Message = genericPrerenderMessage(m[1])
			}

			add(d)

			continue
		}

		if m := locLineRe.FindStringSubmatch(line); m != nil && i+1 < len(lines) {
			if msg, ok := messageAfter(lines, i+1); ok {
				d := Diagnostic{Kind: KindBuildError, File: m[1], Line: atoi(m[2]), Column: atoi(m[3]), Message: msg}
				if rest, ok := strings.CutPrefix(msg, "Type error: "); ok {
					d.Kind, d.Message = KindTypeError, rest
				}

				d.DocsURL = docsNear(lines, i, 25)
				add(d)

				continue
			}
		}

		if m := fileLineRe.FindStringSubmatch(line); m != nil && i+1 < len(lines) {
			if msg, ok := messageAfter(lines, i+1); ok {
				d := Diagnostic{Kind: KindBuildError, File: m[1], Message: msg}

				for j := i + 1; j < len(lines) && j <= i+12; j++ {
					if f := swcFrameRe.FindStringSubmatch(lines[j]); f != nil {
						d.File, d.Line, d.Column = f[1], atoi(f[2]), atoi(f[3])

						break
					}
				}

				d.DocsURL = docsNear(lines, i, 15)
				add(d)

				continue
			}
		}

		if strings.Contains(line, "JavaScript heap out of memory") {
			add(Diagnostic{Kind: KindOutOfMemory, Message: strings.TrimSpace(line)})
		}
	}

	if len(diags) == 0 {
		if msg := fallbackMessage(lines); msg != "" {
			add(Diagnostic{Kind: KindBuildError, Message: msg})
		}
	}

	return dropRedundantPrerender(diags)
}

func genericPrerenderMessage(route string) string {
	return fmt.Sprintf("page %q threw while prerendering", route)
}

// dropRedundantPrerender removes the bare "Error occurred prerendering page"
// entry when a more specific diagnostic (e.g. missing Suspense) names the
// same route.
func dropRedundantPrerender(diags []Diagnostic) []Diagnostic {
	specific := map[string]bool{}

	for _, d := range diags {
		if d.Route != "" && d.Kind != KindPrerenderError {
			specific[d.Route] = true
		}
	}

	out := diags[:0]
	for _, d := range diags {
		if d.Kind == KindPrerenderError && specific[d.Route] && d.Message == genericPrerenderMessage(d.Route) {
			continue
		}

		out = append(out, d)
	}

	if len(out) == 0 {
		return nil
	}

	return out
}

// messageAfter reads the error message that follows a location line, in
// either the Turbopack ("Error: msg") or webpack ("Error:   x msg",
// "Module not found: ...") form.
func messageAfter(lines []string, i int) (string, bool) {
	l := strings.TrimSpace(lines[i])
	switch {
	case strings.HasPrefix(l, "Module not found:"), strings.HasPrefix(l, "Type error:"):
		return l, true
	case strings.HasPrefix(l, "Error:"):
		msg := strings.TrimSpace(strings.TrimPrefix(l, "Error:"))
		msg = strings.TrimSpace(strings.TrimPrefix(msg, "x "))

		return msg, msg != ""
	}

	return "", false
}

func docsNear(lines []string, i, span int) string {
	for j := i; j < len(lines) && j <= i+span; j++ {
		if u := nextDocsRe.FindString(lines[j]); u != "" {
			return u
		}
	}

	return ""
}

func fallbackMessage(lines []string) string {
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "> Build error occurred" || t == "Failed to compile." {
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				if msg := strings.TrimSpace(lines[j]); msg != "" {
					return strings.TrimPrefix(msg, "Error: ")
				}
			}
		}
	}

	return ""
}

// classify refines the kind and adds a fix hint based on the message.
func classify(d *Diagnostic) {
	msg := d.Message
	switch {
	case d.Kind == KindTypeError:
		d.Hint = "Fix the type error at this location. Run `npx tsc --noEmit` to see every type error at once."

	case strings.Contains(msg, "Module not found"):
		d.Kind = KindModuleNotFound

		d.Message = strings.TrimSpace(strings.TrimPrefix(msg, "Module not found:"))
		if m := resolveRe.FindStringSubmatch(msg); m != nil {
			spec := m[1]
			if isPathSpecifier(spec) {
				d.Hint = fmt.Sprintf("The file imported as %q doesn't exist. Fix the import path or create the file.", spec)
			} else {
				pkg := packageName(spec)
				d.Hint = fmt.Sprintf("The package %q isn't installed. Add it to dependencies with your package manager (e.g. `npm install %s`), or fix the import.", pkg, pkg)
			}
		}

	case strings.Contains(msg, "into a React Server Component module"):
		d.Kind = KindClientOnlyInServer
		d.Hint = `Add "use client" at the top of this file, or move the hook or browser API into a separate Client Component and render that from here.`

	case strings.Contains(msg, "into a React Client Component module"):
		d.Kind = KindServerOnlyInClient
		d.Hint = "This server-only API can't run in a Client Component. Call it in a Server Component (or a Server Action) and pass the result down as props."

	case strings.Contains(msg, "couldn't be rendered statically because it used"):
		d.Kind = KindDynamicServerUsage

		api := "request data"
		if m := usedAPIRe.FindStringSubmatch(msg); m != nil {
			api = "`" + m[1] + "`"
		}

		d.Hint = fmt.Sprintf("The route reads %s, so it can't be prerendered. Remove `export const dynamic = \"error\"` / `\"force-static\"` from the route, or move the %s call into a component wrapped in <Suspense>.", api, api)

	case d.Kind == KindMissingSuspense:
		d.Hint = "Wrap the component that calls it in <Suspense> (in the page or a layout), or make the route dynamic."

	case d.Kind == KindPrerenderError:
		d.Hint = "The page threw while being prerendered at build time. Usually a missing environment variable or a database/API that isn't reachable during the build. Make sure the build has the env vars it needs (`nextdeploy secrets`), or make the route dynamic so it renders per request."

	case d.Kind == KindOutOfMemory:
		d.Hint = "The build ran out of memory. Raise Node's heap, e.g. NODE_OPTIONS=--max-old-space-size=4096, or build on a bigger machine."

	case strings.Contains(msg, "Unexpected token"), strings.Contains(msg, "Expected "),
		strings.Contains(msg, "Syntax Error"), strings.Contains(msg, "Parsing ecmascript source code failed"):
		d.Kind = KindSyntaxError
		d.Hint = "Fix the syntax at this location."
	}
}

func isPathSpecifier(spec string) bool {
	return strings.HasPrefix(spec, ".") || strings.HasPrefix(spec, "/") ||
		strings.HasPrefix(spec, "@/") || strings.HasPrefix(spec, "~/")
}

func packageName(spec string) string {
	parts := strings.Split(spec, "/")
	if strings.HasPrefix(spec, "@") && len(parts) > 1 {
		return parts[0] + "/" + parts[1]
	}

	return parts[0]
}

func isSourcePath(p string) bool {
	return !strings.Contains(p, "node_modules") && !strings.Contains(p, ".next/")
}

// projectRoots returns the project dir and its symlink-resolved form, so
// absolute paths in SWC frames (/private/tmp/... vs /tmp/...) both match.
func projectRoots(dir string) []string {
	if dir == "" {
		dir = "."
	}

	var roots []string
	if abs, err := filepath.Abs(dir); err == nil {
		roots = append(roots, abs)
		if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
			roots = append(roots, real)
		}
	}

	if wd, err := os.Getwd(); err == nil && dir == "." {
		roots = append(roots, wd)
	}

	return roots
}

func relPath(p string, roots []string) string {
	if p == "" {
		return ""
	}

	if filepath.IsAbs(p) {
		for _, r := range roots {
			if rel, err := filepath.Rel(r, p); err == nil && !strings.HasPrefix(rel, "..") {
				return filepath.ToSlash(rel)
			}
		}

		return p
	}

	return strings.TrimPrefix(filepath.ToSlash(p), "./")
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)

	return n
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "…"
}
