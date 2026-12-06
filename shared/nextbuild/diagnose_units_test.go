package nextbuild

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The hints were split across lines for lll; pin their exact text so the
// split never changes what users and agents see.
func TestHintTextIsUnchanged(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"missing package":  fmt.Sprintf(hintMissingPackage, "clsx", "clsx"),
		"client in server": hintClientOnlyInServer,
		"server in client": hintServerOnlyInClient,
		"dynamic":          fmt.Sprintf(hintDynamicUsage, "`headers()`", "`headers()`"),
		"suspense":         hintMissingSuspense,
		"prerender":        hintPrerender,
		"oom":              hintOutOfMemory,
	}
	want := map[string]string{
		"missing package":  "The package \"clsx\" isn't installed. Add it to dependencies with your package manager (e.g. `npm install clsx`), or fix the import.",
		"client in server": `Add "use client" at the top of this file, or move the hook or browser API into a separate Client Component and render that from here.`,
		"server in client": "This server-only API can't run in a Client Component. Call it in a Server Component (or a Server Action) and pass the result down as props.",
		"dynamic":          "The route reads `headers()`, so it can't be prerendered. Remove `export const dynamic = \"error\"` / `\"force-static\"` from the route, or move the `headers()` call into a component wrapped in <Suspense>.",
		"suspense":         "Wrap the component that calls it in <Suspense> (in the page or a layout), or make the route dynamic.",
		"prerender":        "The page threw while being prerendered at build time. Usually a missing environment variable or a database/API that isn't reachable during the build. Make sure the build has the env vars it needs (`nextdeploy secrets`), or make the route dynamic so it renders per request.",
		"oom":              "The build ran out of memory. Raise Node's heap, e.g. NODE_OPTIONS=--max-old-space-size=4096, or build on a bigger machine.",
	}

	for name, got := range tests {
		if got != want[name] {
			t.Errorf("%s hint changed:\n got %q\nwant %q", name, got, want[name])
		}
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		kind     string
		message  string
		wantKind string
		wantHint string
	}{
		{name: "type error keeps kind", kind: KindTypeError, message: "Module not found", wantKind: KindTypeError, wantHint: hintTypeError},
		{name: "module without resolve", kind: KindBuildError, message: "Module not found: weird", wantKind: KindModuleNotFound, wantHint: ""},
		{name: "dynamic without api", kind: KindPrerenderError, message: "couldn't be rendered statically because it used stuff", wantKind: KindDynamicServerUsage, wantHint: fmt.Sprintf(hintDynamicUsage, "request data", "request data")},
		{name: "suspense", kind: KindMissingSuspense, message: "Unexpected token", wantKind: KindMissingSuspense, wantHint: hintMissingSuspense},
		{name: "oom", kind: KindOutOfMemory, message: "heap", wantKind: KindOutOfMemory, wantHint: hintOutOfMemory},
		{name: "syntax", kind: KindBuildError, message: "Expected ';'", wantKind: KindSyntaxError, wantHint: hintSyntax},
		{name: "unknown stays generic", kind: KindBuildError, message: "boom", wantKind: KindBuildError, wantHint: ""},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			diag := newDiagnostic(testCase.kind, testCase.message)
			classify(&diag)

			if diag.Kind != testCase.wantKind || diag.Hint != testCase.wantHint {
				t.Fatalf("classify = %q / %q, want %q / %q", diag.Kind, diag.Hint, testCase.wantKind, testCase.wantHint)
			}
		})
	}
}

func TestIsSyntaxMessage(t *testing.T) {
	t.Parallel()

	for _, msg := range []string{"Unexpected token `=`", "Expected '}'", "Syntax Error", "Parsing ecmascript source code failed"} {
		if !isSyntaxMessage(msg) {
			t.Errorf("%q should be a syntax message", msg)
		}
	}

	if isSyntaxMessage("Cannot read properties of undefined") {
		t.Error("runtime error is not a syntax message")
	}
}

func TestDiagnosticString(t *testing.T) {
	t.Parallel()

	withFile := newDiagnostic(KindTypeError, "bad")
	withFile.File, withFile.Line, withFile.Column = "app/page.tsx", 3, 9

	lineOnly := newDiagnostic(KindTypeError, "bad")
	lineOnly.File, lineOnly.Line = "app/page.tsx", 3

	withRoute := newDiagnostic(KindPrerenderError, "threw")
	withRoute.Route = "/dash"

	tests := []struct {
		diag Diagnostic
		want string
	}{
		{diag: withFile, want: "app/page.tsx:3:9 type_error: bad"},
		{diag: lineOnly, want: "app/page.tsx:3 type_error: bad"},
		{diag: withRoute, want: "/dash prerender_error: threw"},
		{diag: newDiagnostic(KindBuildError, "boom"), want: "build_error: boom"},
	}
	for _, testCase := range tests {
		if got := testCase.diag.String(); got != testCase.want {
			t.Errorf("String() = %q, want %q", got, testCase.want)
		}
	}
}

func TestBuildErrorMessages(t *testing.T) {
	t.Parallel()

	empty := &BuildError{Err: errTestExitStatus, Diagnostics: nil}
	if got := empty.Error(); got != "next build failed: exit status 1" {
		t.Errorf("Error() = %q", got)
	}

	several := &BuildError{Err: errTestExitStatus, Diagnostics: []Diagnostic{
		newDiagnostic(KindBuildError, "one"),
		newDiagnostic(KindBuildError, "two"),
		newDiagnostic(KindBuildError, "three"),
	}}
	if got := several.Error(); got != "next build failed: build_error: one (and 2 more)" {
		t.Errorf("Error() = %q", got)
	}
}

func TestTailBufferConcurrentWrites(t *testing.T) {
	t.Parallel()

	buf := NewTailBuffer(64)

	var writers sync.WaitGroup
	for range 8 {
		writers.Go(func() {
			for range 100 {
				_, err := buf.Write([]byte("abcdefgh"))
				if err != nil {
					t.Error(err)
				}
			}
		})
	}

	writers.Wait()

	if got := buf.String(); len(got) != 64 {
		t.Fatalf("len = %d, want 64", len(got))
	}
}

func TestDiagnoseStripsANSIAndCRLF(t *testing.T) {
	t.Parallel()

	out := "\x1b[31m\x1b[1mapp/a.tsx(4,2): error TS2304: Cannot find name 'x'.\x1b[0m\r\n"

	diags := Diagnose(out, fixtureProject)
	if len(diags) != 1 || diags[0].Message != "Cannot find name 'x'." || diags[0].Line != 4 {
		t.Fatalf("unexpected: %+v", diags)
	}
}

func TestDiagnoseCapsAtMaxDiagnostics(t *testing.T) {
	t.Parallel()

	var sb strings.Builder
	for i := range maxDiagnostics + 5 {
		fmt.Fprintf(&sb, "app/f%d.tsx(1,1): error TS1: e%d\n", i, i)
	}

	if diags := Diagnose(sb.String(), fixtureProject); len(diags) != maxDiagnostics {
		t.Fatalf("got %d diagnostics, want %d", len(diags), maxDiagnostics)
	}
}

func TestDiagnoseDropsGenericPrerenderWhenSpecificExists(t *testing.T) {
	t.Parallel()

	out := "useSearchParams() should be wrapped in a suspense boundary at page \"/s\"\n" +
		"Error occurred prerendering page \"/s\"\n"

	diags := Diagnose(out, fixtureProject)
	if len(diags) != 1 || diags[0].Kind != KindMissingSuspense {
		t.Fatalf("unexpected: %+v", diags)
	}
}

func TestFillPrerenderDetail(t *testing.T) {
	t.Parallel()

	lines := []string{
		`Error occurred prerendering page "/x"`,
		"",
		"Error: boom",
		"    at Page (./app/x/page.tsx:5:3)",
	}

	diag := newDiagnostic(KindPrerenderError, "")
	fillPrerenderDetail(&diag, lines, 0)

	if diag.Message != "boom" || diag.File != "./app/x/page.tsx" || diag.Line != 5 || diag.Column != 3 {
		t.Fatalf("unexpected: %+v", diag)
	}

	vendor := []string{lines[0], "Error: boom", "    at x (node_modules/lib/index.js:1:1)"}
	diag = newDiagnostic(KindPrerenderError, "")
	fillPrerenderDetail(&diag, vendor, 0)

	if diag.Message != "boom" || diag.File != "" {
		t.Fatalf("node_modules frames must not become the location: %+v", diag)
	}
}

func TestParsersRejectUnrelatedLines(t *testing.T) {
	t.Parallel()

	lines := []string{"just some log line"}
	for i, parse := range lineParsers() {
		if diag := parse(lines, 0, lines[0]); diag != nil {
			t.Errorf("parser %d matched an unrelated line: %+v", i, diag)
		}
	}

	// A location line at the very end has no message line to read.
	end := []string{"./app/page.tsx:1:1"}
	if diag := parseLocationLine(end, 0, end[0]); diag != nil {
		t.Errorf("location line without a message matched: %+v", diag)
	}

	file := []string{"./app/page.tsx", "nothing useful"}
	if diag := parseFileLine(file, 0, file[0]); diag != nil {
		t.Errorf("file line without a message matched: %+v", diag)
	}
}

func TestRelPathAndRoots(t *testing.T) {
	t.Parallel()

	roots := []string{"/work/app"}

	tests := map[string]string{
		"":                      "",
		"./app/page.tsx":        "app/page.tsx",
		"/work/app/lib/a.ts":    "lib/a.ts",
		"/elsewhere/lib/a.ts":   "/elsewhere/lib/a.ts",
		"components/button.tsx": "components/button.tsx",
	}
	for in, want := range tests {
		if got := relPath(in, roots); got != want {
			t.Errorf("relPath(%q) = %q, want %q", in, got, want)
		}
	}

	if len(projectRoots("")) < 2 {
		t.Error("empty dir should resolve to the absolute path and the working directory")
	}
}

func TestSmallHelpers(t *testing.T) {
	t.Parallel()

	if atoi("42") != 42 || atoi("x") != 0 {
		t.Error("atoi")
	}

	if truncate("abc", 5) != "abc" || truncate("abcdef", 3) != "abc…" {
		t.Error("truncate")
	}

	if packageName("@scope/pkg/deep") != "@scope/pkg" || packageName("lodash/fp") != "lodash" {
		t.Error("packageName")
	}

	if !isPathSpecifier("~/lib") || isPathSpecifier("react") {
		t.Error("isPathSpecifier")
	}

	if got := buildArgs(TargetCloudflareWorker, []string{"--debug"}); !slices.Equal(got, []string{"build", "--webpack", "--debug"}) {
		t.Errorf("buildArgs = %v", got)
	}
}
