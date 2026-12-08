package nextbuild

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures in testdata/build-errors are real `next build` output from
// Next.js 16.4.6 (Turbopack and webpack), with the project path replaced by
// /work/app.
const fixtureProject = "/work/app"

func readFixture(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("testdata", "build-errors", filepath.Base(name)))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func TestDiagnoseRealNextOutput(t *testing.T) {
	t.Parallel()

	cases := []struct {
		fixture string
		// Positional: Kind, File, Line, Column, Route, Code, Message, Hint, DocsURL.
		// Message/Hint are checked with Contains.
		want Diagnostic
	}{
		{"type_error.turbopack.txt", Diagnostic{KindTypeError, "app/page.tsx", 1, 7, "", "TS2322", "Type 'string' is not assignable to type 'number'", "", ""}},
		{"type_error.webpack.txt", Diagnostic{KindTypeError, "app/page.tsx", 1, 7, "", "TS2322", "not assignable", "", ""}},

		{"module_not_found_pkg.turbopack.txt", Diagnostic{KindModuleNotFound, "app/page.tsx", 1, 1, "", "", "clsx", "npm install clsx", "https://nextjs.org/docs/messages/module-not-found"}},
		{"module_not_found_pkg.webpack.txt", Diagnostic{KindModuleNotFound, "app/page.tsx", 0, 0, "", "", "clsx", "isn't installed", "https://nextjs.org/docs/messages/module-not-found"}},
		{"module_not_found_rel.turbopack.txt", Diagnostic{KindModuleNotFound, "app/page.tsx", 1, 0, "", "", "../lib/missing", "doesn't exist", ""}},
		{"module_not_found_rel.webpack.txt", Diagnostic{KindModuleNotFound, "app/page.tsx", 0, 0, "", "", "../lib/missing", "Fix the import path", ""}},

		{"syntax_error.turbopack.txt", Diagnostic{KindSyntaxError, "app/page.tsx", 3, 9, "", "", "Unexpected token `=`", "", ""}},
		{"syntax_error.webpack.txt", Diagnostic{KindSyntaxError, "app/page.tsx", 3, 1, "", "", "Unexpected token `=`", "", ""}},

		{"hook_in_server.turbopack.txt", Diagnostic{KindClientOnlyInServer, "app/page.tsx", 1, 10, "", "", "useState", `"use client"`, ""}},
		{"hook_in_server.webpack.txt", Diagnostic{KindClientOnlyInServer, "app/page.tsx", 0, 0, "", "", "useState", `"use client"`, ""}},

		{"server_import_in_client.turbopack.txt", Diagnostic{KindServerOnlyInClient, "app/widget.tsx", 2, 1, "", "", "next/headers", "Server Component", ""}},
		{"server_import_in_client.webpack.txt", Diagnostic{KindServerOnlyInClient, "app/widget.tsx", 2, 1, "", "", "next/headers", "", ""}},

		{"dynamic_error.turbopack.txt", Diagnostic{KindDynamicServerUsage, "", 0, 0, "/", "", "headers()", "`headers()`", "https://nextjs.org/docs/messages/prerender-error"}},
		{"dynamic_error.webpack.txt", Diagnostic{KindDynamicServerUsage, "", 0, 0, "/", "", "couldn't be rendered statically", "", ""}},

		{"prerender_throw.turbopack.txt", Diagnostic{KindPrerenderError, "app/dashboard/page.tsx", 2, 43, "/dashboard", "", "DATABASE_URL is not set", "environment variable", ""}},
		// webpack only points into the compiled .next bundle, so no source location.
		{"prerender_throw.webpack.txt", Diagnostic{KindPrerenderError, "", 0, 0, "/dashboard", "", "DATABASE_URL is not set", "", ""}},

		{"search_params_suspense.turbopack.txt", Diagnostic{KindMissingSuspense, "", 0, 0, "/search", "", "useSearchParams()", "<Suspense>", "https://nextjs.org/docs/messages/missing-suspense-with-csr-bailout"}},
		{"search_params_suspense.webpack.txt", Diagnostic{KindMissingSuspense, "", 0, 0, "/search", "", "useSearchParams()", "", ""}},
	}

	for _, testCase := range cases {
		t.Run(testCase.fixture, func(t *testing.T) {
			t.Parallel()

			diags := Diagnose(readFixture(t, testCase.fixture), fixtureProject)
			if len(diags) != 1 {
				t.Fatalf("got %d diagnostics, want 1: %+v", len(diags), diags)
			}

			got, want := diags[0], testCase.want
			if got.Kind != want.Kind {
				t.Errorf("kind = %q, want %q (%+v)", got.Kind, want.Kind, got)
			}

			if got.File != want.File {
				t.Errorf("file = %q, want %q", got.File, want.File)
			}

			if want.Line != 0 && got.Line != want.Line {
				t.Errorf("line = %d, want %d", got.Line, want.Line)
			}

			if want.Column != 0 && got.Column != want.Column {
				t.Errorf("column = %d, want %d", got.Column, want.Column)
			}

			if got.Route != want.Route {
				t.Errorf("route = %q, want %q", got.Route, want.Route)
			}

			if got.Code != want.Code {
				t.Errorf("code = %q, want %q", got.Code, want.Code)
			}

			if !strings.Contains(got.Message, want.Message) {
				t.Errorf("message = %q, want it to contain %q", got.Message, want.Message)
			}

			if got.Hint == "" {
				t.Error("every diagnostic should carry a hint")
			}

			if want.Hint != "" && !strings.Contains(got.Hint, want.Hint) {
				t.Errorf("hint = %q, want it to contain %q", got.Hint, want.Hint)
			}

			if want.DocsURL != "" && got.DocsURL != want.DocsURL {
				t.Errorf("docs_url = %q, want %q", got.DocsURL, want.DocsURL)
			}

			if strings.Contains(got.File, "/work/app") {
				t.Errorf("file should be relative to the project: %q", got.File)
			}
		})
	}
}

func TestDiagnoseOlderNextFormats(t *testing.T) {
	t.Parallel()

	// Next 14/15 printed type errors as a location line plus "Type error:".
	out := "Failed to compile.\n\n./app/page.tsx:12:5\nType error: Property 'foo' does not exist on type '{}'.\n\n  10 | x\n"

	diags := Diagnose(out, fixtureProject)
	if len(diags) != 1 || diags[0].Kind != KindTypeError || diags[0].Line != 12 ||
		!strings.Contains(diags[0].Message, "Property 'foo'") {
		t.Fatalf("unexpected: %+v", diags)
	}
}

func TestDiagnoseMultipleAndDedupe(t *testing.T) {
	t.Parallel()

	out := "app/a.tsx(1,1): error TS2322: bad\napp/b.tsx(2,2): error TS2551: worse\napp/a.tsx(1,1): error TS2322: bad\n"

	diags := Diagnose(out, fixtureProject)
	if len(diags) != 2 || diags[1].File != "app/b.tsx" || diags[1].Code != "TS2551" {
		t.Fatalf("unexpected: %+v", diags)
	}
}

func TestDiagnoseOutOfMemoryAndFallback(t *testing.T) {
	t.Parallel()

	diags := Diagnose("<--- Last few GCs --->\nFATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory\n", fixtureProject)
	if len(diags) != 1 || diags[0].Kind != KindOutOfMemory || !strings.Contains(diags[0].Hint, "max-old-space-size") {
		t.Fatalf("unexpected: %+v", diags)
	}

	diags = Diagnose("Creating an optimized production build ...\n\n> Build error occurred\nError: something new and unknown\n", fixtureProject)
	if len(diags) != 1 || diags[0].Kind != KindBuildError || diags[0].Message != "something new and unknown" {
		t.Fatalf("unexpected fallback: %+v", diags)
	}

	if none := Diagnose("all good\n✓ Compiled successfully\n", fixtureProject); none != nil {
		t.Fatalf("expected nothing, got %+v", none)
	}
}

func TestDiagnoseScopedPackageHint(t *testing.T) {
	t.Parallel()

	out := "./app/page.tsx:1:1\nError: Module not found: Can't resolve '@acme/ui/button'\n"

	diags := Diagnose(out, fixtureProject)
	if len(diags) != 1 || !strings.Contains(diags[0].Hint, "npm install @acme/ui`") {
		t.Fatalf("unexpected: %+v", diags)
	}

	out = "./app/page.tsx:1:1\nError: Module not found: Can't resolve '@/lib/db'\n"
	if alias := Diagnose(out, fixtureProject); len(alias) != 1 || !strings.Contains(alias[0].Hint, "doesn't exist") {
		t.Fatalf("path alias should be treated as a file: %+v", alias)
	}
}

var (
	errTestExitStatus = errors.New("exit status 1")
	errTestMetadata   = errors.New("generate metadata")
)

func TestBuildErrorWrapsAndSummarizes(t *testing.T) {
	t.Parallel()

	buildErr := NewBuildError(errTestExitStatus, readFixture(t, "type_error.turbopack.txt"), fixtureProject)
	if !errors.Is(buildErr, errTestExitStatus) {
		t.Error("BuildError must unwrap to the exec error")
	}

	if !strings.Contains(buildErr.Error(), "app/page.tsx:1:7 type_error") {
		t.Errorf("error string should lead with the diagnostic: %q", buildErr.Error())
	}

	if _, ok := errors.AsType[*BuildError](errors.Join(errTestMetadata, buildErr)); !ok {
		t.Error("BuildError should be findable through wrapping")
	}
}

func TestTailBufferKeepsEnd(t *testing.T) {
	t.Parallel()

	buf := NewTailBuffer(10)
	writeAll(t, buf, "0123456789")
	writeAll(t, buf, "abc")

	if got := buf.String(); got != "3456789abc" {
		t.Errorf("got %q", got)
	}
}

func writeAll(t *testing.T, buf *TailBuffer, s string) {
	t.Helper()

	n, err := buf.Write([]byte(s))
	if err != nil || n != len(s) {
		t.Fatalf("Write = %d, %v", n, err)
	}
}

// Smoke repro: a Turbopack failure whose detail no parser knows was reported
// as just "Turbopack build failed with 1 error:", hiding what Next said.
// The fallback now carries the lines that follow a header ending in ":".
func TestDiagnoseFallbackKeepsTheTurbopackDetail(t *testing.T) {
	t.Parallel()

	output := "   Creating an optimized production build ...\n\n" +
		"> Build error occurred\n" +
		"Error: Turbopack build failed with 1 error:\n" +
		"[next]/internal/font/google/inter_5972bc34.module.css\n" +
		"next/font: error:\n" +
		"Failed to fetch `Inter` from Google Fonts.\n" +
		"\n" +
		"    at <unknown> (./.next/server/chunks/ssr/a.js:1:1)\n"

	diags := Diagnose(output, fixtureProject)
	if len(diags) != 1 {
		t.Fatalf("want one fallback diagnostic, got %+v", diags)
	}

	msg := diags[0].Message
	for _, want := range []string{"Turbopack build failed with 1 error:", "inter_5972bc34.module.css", "Failed to fetch `Inter`"} {
		if !strings.Contains(msg, want) {
			t.Errorf("fallback message %q is missing %q", msg, want)
		}
	}

	if strings.Contains(msg, "    at ") {
		t.Errorf("the stack is not part of the message: %q", msg)
	}

	long := "> Build error occurred\nError: Turbopack build failed with 1 error:\n" + strings.Repeat("x", 2*maxMessageLen) + "\n"
	if got := Diagnose(long, fixtureProject)[0].Message; len(got) > maxMessageLen+len("…") {
		t.Errorf("fallback message is not bounded: %d bytes", len(got))
	}
}
