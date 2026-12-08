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

// How far past a matched line the parser looks for related context.
const (
	prerenderLookahead = 4  // lines after "Error occurred prerendering" for "Error: ...".
	swcFrameLookahead  = 12 // lines after a webpack file line for an SWC frame.
	fallbackLookahead  = 3  // lines after "Failed to compile." for a message.
	fallbackDetailMax  = 12 // lines kept after a fallback header ending in ":".
	locLineDocsSpan    = 25 // lines after a Turbopack location for a docs link.
	fileLineDocsSpan   = 15 // lines after a webpack file line for a docs link.
)

// Fix hints attached by classify. Long hints are split with + only for line
// length; the resulting strings are unchanged.
const (
	hintTypeError      = "Fix the type error at this location. Run `npx tsc --noEmit` to see every type error at once."
	hintMissingFile    = "The file imported as %q doesn't exist. Fix the import path or create the file."
	hintMissingPackage = "The package %q isn't installed. Add it to dependencies with your package manager " +
		"(e.g. `npm install %s`), or fix the import."
	hintClientOnlyInServer = `Add "use client" at the top of this file, or move the hook or browser API ` +
		`into a separate Client Component and render that from here.`
	hintServerOnlyInClient = "This server-only API can't run in a Client Component. " +
		"Call it in a Server Component (or a Server Action) and pass the result down as props."
	hintDynamicUsage = "The route reads %s, so it can't be prerendered. " +
		"Remove `export const dynamic = \"error\"` / `\"force-static\"` from the route, " +
		"or move the %s call into a component wrapped in <Suspense>."
	hintMissingSuspense = "Wrap the component that calls it in <Suspense> (in the page or a layout), " +
		"or make the route dynamic."
	hintPrerender = "The page threw while being prerendered at build time. " +
		"Usually a missing environment variable or a database/API that isn't reachable during the build. " +
		"Make sure the build has the env vars it needs (`nextdeploy secrets`), " +
		"or make the route dynamic so it renders per request."
	hintOutOfMemory = "The build ran out of memory. Raise Node's heap, " +
		"e.g. NODE_OPTIONS=--max-old-space-size=4096, or build on a bigger machine."
	hintSyntax = "Fix the syntax at this location."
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

// newDiagnostic returns a Diagnostic with only kind and message set.
func newDiagnostic(kind, message string) Diagnostic {
	return Diagnostic{
		Kind:    kind,
		File:    "",
		Line:    0,
		Column:  0,
		Route:   "",
		Code:    "",
		Message: message,
		Hint:    "",
		DocsURL: "",
	}
}

// BuildError is returned when `next build` exits non-zero. It keeps the
// parsed diagnostics so callers up the stack (ship --json, MCP, the agent
// trace) can report them, while still wrapping the original exec error.
type BuildError struct {
	Err         error
	Diagnostics []Diagnostic
}

// NewBuildError wraps err with the diagnostics found in output.
func NewBuildError(err error, output, projectDir string) *BuildError {
	return &BuildError{Err: err, Diagnostics: Diagnose(output, projectDir)}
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

func NewTailBuffer(limit int) *TailBuffer {
	return &TailBuffer{mu: sync.Mutex{}, max: limit, buf: nil}
}

func (t *TailBuffer) Write(data []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.buf = append(t.buf, data...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0:0], t.buf[over:]...)
	}

	return len(data), nil
}

func (t *TailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()

	return string(t.buf)
}

// CaptureLimit is how much build output is kept for diagnosis.
const CaptureLimit = 512 * 1024

// ─── Parsing ─────────────────────────────────────────────────────────────────.

const srcExt = `(?:tsx|ts|jsx|js|mjs|cjs|mts|cts|mdx|css|scss|sass)`

var (
	// ANSI CSI escape: ESC [ params intermediates(0x20-0x2f) final(0x40-0x7e).
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[\x20-\x2f]*[\x40-\x7e]`)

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
	suspenseRe  = regexp.MustCompile(
		`(\w+\(\)) should be wrapped in a suspense boundary at page "([^"]+)"(?:\. Read more: (\S+))?`)
	atSourceRe = regexp.MustCompile(`^\s+at .*?\(?((?:\./)?[^\s():]+\.` + srcExt + `):(\d+):(\d+)\)?$`)
	nextDocsRe = regexp.MustCompile(`https://nextjs\.org/docs/messages/[\w-]+`)
	resolveRe  = regexp.MustCompile(`Can't resolve '([^']+)'`)
	usedAPIRe  = regexp.MustCompile("because it used `([^`]+)`")
)

// lineParser tries to read one diagnostic starting at lines[idx]; line is
// lines[idx] with trailing blanks trimmed.
// It returns nil when the line doesn't start a diagnostic.
type lineParser func(lines []string, idx int, line string) *Diagnostic

// lineParsers are tried in order; the first match wins for a line.
func lineParsers() []lineParser {
	return []lineParser{
		parseTSCLine,
		parseSuspenseLine,
		parsePrerenderLine,
		parseLocationLine,
		parseFileLine,
		parseOutOfMemoryLine,
	}
}

// diagnosisCollector normalizes, classifies and dedupes diagnostics.
type diagnosisCollector struct {
	roots []string
	seen  map[string]bool
	diags []Diagnostic
}

func (c *diagnosisCollector) add(diag *Diagnostic) {
	diag.File = relPath(diag.File, c.roots)

	diag.Message = truncate(strings.TrimSpace(diag.Message), maxMessageLen)
	if diag.Message == "" {
		return
	}

	classify(diag)

	key := fmt.Sprintf("%s|%s|%d|%s", diag.Kind, diag.File, diag.Line, diag.Message)
	if c.seen[key] || len(c.diags) >= maxDiagnostics {
		return
	}

	c.seen[key] = true
	c.diags = append(c.diags, *diag)
}

// Diagnose extracts build failures from `next build` output (Next 14-16,
// Turbopack and webpack). It returns nil when it recognizes nothing.
func Diagnose(output, projectDir string) []Diagnostic {
	output = ansiRe.ReplaceAllString(strings.ReplaceAll(output, "\r\n", "\n"), "")
	lines := strings.Split(output, "\n")
	collector := &diagnosisCollector{roots: projectRoots(projectDir), seen: map[string]bool{}, diags: nil}
	parsers := lineParsers()

	for idx := range lines {
		line := strings.TrimRight(lines[idx], " \t")

		for _, parse := range parsers {
			if diag := parse(lines, idx, line); diag != nil {
				collector.add(diag)

				break
			}
		}
	}

	if len(collector.diags) == 0 {
		if msg := fallbackMessage(lines); msg != "" {
			diag := newDiagnostic(KindBuildError, msg)
			collector.add(&diag)
		}
	}

	return dropRedundantPrerender(collector.diags)
}

func parseTSCLine(_ []string, _ int, line string) *Diagnostic {
	match := tscRe.FindStringSubmatch(line)
	if match == nil {
		return nil
	}

	diag := newDiagnostic(KindTypeError, match[5])
	diag.File, diag.Line, diag.Column, diag.Code = match[1], atoi(match[2]), atoi(match[3]), match[4]

	return &diag
}

func parseSuspenseLine(_ []string, _ int, line string) *Diagnostic {
	match := suspenseRe.FindStringSubmatch(line)
	if match == nil {
		return nil
	}

	diag := newDiagnostic(KindMissingSuspense,
		fmt.Sprintf("%s should be wrapped in a suspense boundary at page %q", match[1], match[2]))
	diag.Route = match[2]
	diag.DocsURL = match[3]

	return &diag
}

func parsePrerenderLine(lines []string, idx int, line string) *Diagnostic {
	match := prerenderRe.FindStringSubmatch(line)
	if match == nil {
		return nil
	}

	diag := newDiagnostic(KindPrerenderError, "")
	diag.Route = match[1]
	diag.DocsURL = match[2]

	fillPrerenderDetail(&diag, lines, idx)

	if diag.Message == "" {
		diag.Message = genericPrerenderMessage(match[1])
	}

	return &diag
}

// fillPrerenderDetail looks a few lines past a prerender failure for the
// thrown "Error: ..." and, right after it, a source location in the stack.
func fillPrerenderDetail(diag *Diagnostic, lines []string, idx int) {
	for next := idx + 1; next < len(lines) && next <= idx+prerenderLookahead; next++ {
		msg, ok := strings.CutPrefix(strings.TrimSpace(lines[next]), "Error: ")
		if !ok {
			continue
		}

		diag.Message = msg

		if next+1 < len(lines) {
			loc := atSourceRe.FindStringSubmatch(lines[next+1])
			if len(loc) > 3 && isSourcePath(loc[1]) {
				diag.File, diag.Line, diag.Column = loc[1], atoi(loc[2]), atoi(loc[3])
			}
		}

		return
	}
}

func parseLocationLine(lines []string, idx int, line string) *Diagnostic {
	match := locLineRe.FindStringSubmatch(line)
	if match == nil || idx+1 >= len(lines) {
		return nil
	}

	msg, ok := messageAfter(lines, idx+1)
	if !ok {
		return nil
	}

	diag := newDiagnostic(KindBuildError, msg)
	diag.File, diag.Line, diag.Column = match[1], atoi(match[2]), atoi(match[3])

	if rest, isType := strings.CutPrefix(msg, "Type error: "); isType {
		diag.Kind, diag.Message = KindTypeError, rest
	}

	diag.DocsURL = docsNear(lines, idx, locLineDocsSpan)

	return &diag
}

func parseFileLine(lines []string, idx int, line string) *Diagnostic {
	match := fileLineRe.FindStringSubmatch(line)
	if match == nil || idx+1 >= len(lines) {
		return nil
	}

	msg, ok := messageAfter(lines, idx+1)
	if !ok {
		return nil
	}

	diag := newDiagnostic(KindBuildError, msg)
	diag.File = match[1]

	for next := idx + 1; next < len(lines) && next <= idx+swcFrameLookahead; next++ {
		if frame := swcFrameRe.FindStringSubmatch(lines[next]); frame != nil {
			diag.File, diag.Line, diag.Column = frame[1], atoi(frame[2]), atoi(frame[3])

			break
		}
	}

	diag.DocsURL = docsNear(lines, idx, fileLineDocsSpan)

	return &diag
}

func parseOutOfMemoryLine(_ []string, _ int, line string) *Diagnostic {
	if !strings.Contains(line, "JavaScript heap out of memory") {
		return nil
	}

	diag := newDiagnostic(KindOutOfMemory, strings.TrimSpace(line))

	return &diag
}

func genericPrerenderMessage(route string) string {
	return fmt.Sprintf("page %q threw while prerendering", route)
}

// dropRedundantPrerender removes the bare "Error occurred prerendering page"
// entry when a more specific diagnostic (e.g. missing Suspense) names the
// same route.
func dropRedundantPrerender(diags []Diagnostic) []Diagnostic {
	specific := map[string]bool{}

	for i := range diags {
		if diags[i].Route != "" && diags[i].Kind != KindPrerenderError {
			specific[diags[i].Route] = true
		}
	}

	out := diags[:0]
	for i := range diags {
		diag := &diags[i]
		if diag.Kind == KindPrerenderError && specific[diag.Route] && diag.Message == genericPrerenderMessage(diag.Route) {
			continue
		}

		out = append(out, *diag)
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
			for j := i + 1; j < len(lines) && j <= i+fallbackLookahead; j++ {
				if msg := strings.TrimSpace(lines[j]); msg != "" {
					msg = strings.TrimPrefix(msg, "Error: ")

					return msg + fallbackDetail(msg, lines[j+1:])
				}
			}
		}
	}

	return ""
}

// fallbackDetail returns the lines Next prints under a header that ends in
// ":" ("Turbopack build failed with 1 error:"), newline-prefixed, up to the
// stack trace or fallbackDetailMax lines. Without them the report is just the
// header. Other messages get "".
func fallbackDetail(header string, rest []string) string {
	if !strings.HasSuffix(header, ":") {
		return ""
	}

	var detail strings.Builder

	for idx, line := range rest {
		trimmed := strings.TrimSpace(line)
		if idx >= fallbackDetailMax || strings.HasPrefix(trimmed, "at ") {
			break
		}

		if trimmed != "" && detail.Len()+len(header) < maxMessageLen {
			detail.WriteString("\n" + trimmed)
		}
	}

	return detail.String()
}

// classify refines the kind and adds a fix hint based on the message. The
// order matters: message patterns for module/RSC/dynamic errors win over
// the parser-assigned kind, except for type errors.
func classify(diag *Diagnostic) {
	msg := diag.Message
	switch {
	case diag.Kind == KindTypeError:
		diag.Hint = hintTypeError
	case strings.Contains(msg, "Module not found"):
		classifyModuleNotFound(diag)
	case strings.Contains(msg, "into a React Server Component module"):
		diag.Kind = KindClientOnlyInServer
		diag.Hint = hintClientOnlyInServer
	case strings.Contains(msg, "into a React Client Component module"):
		diag.Kind = KindServerOnlyInClient
		diag.Hint = hintServerOnlyInClient
	case strings.Contains(msg, "couldn't be rendered statically because it used"):
		classifyDynamicUsage(diag)
	default:
		classifyByKind(diag)
	}
}

func classifyModuleNotFound(diag *Diagnostic) {
	msg := diag.Message
	diag.Kind = KindModuleNotFound
	diag.Message = strings.TrimSpace(strings.TrimPrefix(msg, "Module not found:"))

	match := resolveRe.FindStringSubmatch(msg)
	if match == nil {
		return
	}

	spec := match[1]
	if isPathSpecifier(spec) {
		diag.Hint = fmt.Sprintf(hintMissingFile, spec)

		return
	}

	pkg := packageName(spec)
	diag.Hint = fmt.Sprintf(hintMissingPackage, pkg, pkg)
}

func classifyDynamicUsage(diag *Diagnostic) {
	diag.Kind = KindDynamicServerUsage

	api := "request data"
	if match := usedAPIRe.FindStringSubmatch(diag.Message); match != nil {
		api = "`" + match[1] + "`"
	}

	diag.Hint = fmt.Sprintf(hintDynamicUsage, api, api)
}

// classifyByKind adds hints for parser-assigned kinds, and recognizes
// syntax errors in otherwise generic build errors.
func classifyByKind(diag *Diagnostic) {
	switch diag.Kind {
	case KindMissingSuspense:
		diag.Hint = hintMissingSuspense
	case KindPrerenderError:
		diag.Hint = hintPrerender
	case KindOutOfMemory:
		diag.Hint = hintOutOfMemory
	default:
		if isSyntaxMessage(diag.Message) {
			diag.Kind = KindSyntaxError
			diag.Hint = hintSyntax
		}
	}
}

func isSyntaxMessage(msg string) bool {
	return strings.Contains(msg, "Unexpected token") || strings.Contains(msg, "Expected ") ||
		strings.Contains(msg, "Syntax Error") || strings.Contains(msg, "Parsing ecmascript source code failed")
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

func isSourcePath(path string) bool {
	return !strings.Contains(path, "node_modules") && !strings.Contains(path, ".next/")
}

// projectRoots returns the project dir and its symlink-resolved form, so
// absolute paths in SWC frames (/private/tmp/... vs /tmp/...) both match.
func projectRoots(dir string) []string {
	if dir == "" {
		dir = "."
	}

	var roots []string

	abs, absErr := filepath.Abs(dir)
	if absErr == nil {
		roots = append(roots, abs)

		resolved, evalErr := filepath.EvalSymlinks(abs)
		if evalErr == nil && resolved != abs {
			roots = append(roots, resolved)
		}
	}

	if dir == "." {
		wd, wdErr := os.Getwd()
		if wdErr == nil {
			roots = append(roots, wd)
		}
	}

	return roots
}

func relPath(path string, roots []string) string {
	if path == "" {
		return ""
	}

	if !filepath.IsAbs(path) {
		return strings.TrimPrefix(filepath.ToSlash(path), "./")
	}

	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}

	return path
}

// atoi parses a regexp-captured run of digits; anything unparsable is 0.
func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}

	return n
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}

	return s[:n] + "…"
}
