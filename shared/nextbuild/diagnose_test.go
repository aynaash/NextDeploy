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

	data, err := os.ReadFile(filepath.Join("testdata", "build-errors", name))
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func TestDiagnoseRealNextOutput(t *testing.T) {
	cases := []struct {
		fixture string
		want    Diagnostic // Message/Hint are checked with Contains.
	}{
		{"type_error.turbopack.txt", Diagnostic{Kind: KindTypeError, File: "app/page.tsx", Line: 1, Column: 7, Code: "TS2322", Message: "Type 'string' is not assignable to type 'number'"}},
		{"type_error.webpack.txt", Diagnostic{Kind: KindTypeError, File: "app/page.tsx", Line: 1, Column: 7, Code: "TS2322", Message: "not assignable"}},

		{"module_not_found_pkg.turbopack.txt", Diagnostic{Kind: KindModuleNotFound, File: "app/page.tsx", Line: 1, Column: 1, Message: "clsx", Hint: "npm install clsx", DocsURL: "https://nextjs.org/docs/messages/module-not-found"}},
		{"module_not_found_pkg.webpack.txt", Diagnostic{Kind: KindModuleNotFound, File: "app/page.tsx", Message: "clsx", Hint: "isn't installed", DocsURL: "https://nextjs.org/docs/messages/module-not-found"}},
		{"module_not_found_rel.turbopack.txt", Diagnostic{Kind: KindModuleNotFound, File: "app/page.tsx", Line: 1, Message: "../lib/missing", Hint: "doesn't exist"}},
		{"module_not_found_rel.webpack.txt", Diagnostic{Kind: KindModuleNotFound, File: "app/page.tsx", Message: "../lib/missing", Hint: "Fix the import path"}},

		{"syntax_error.turbopack.txt", Diagnostic{Kind: KindSyntaxError, File: "app/page.tsx", Line: 3, Column: 9, Message: "Unexpected token `=`"}},
		{"syntax_error.webpack.txt", Diagnostic{Kind: KindSyntaxError, File: "app/page.tsx", Line: 3, Column: 1, Message: "Unexpected token `=`"}},

		{"hook_in_server.turbopack.txt", Diagnostic{Kind: KindClientOnlyInServer, File: "app/page.tsx", Line: 1, Column: 10, Message: "useState", Hint: `"use client"`}},
		{"hook_in_server.webpack.txt", Diagnostic{Kind: KindClientOnlyInServer, File: "app/page.tsx", Message: "useState", Hint: `"use client"`}},

		{"server_import_in_client.turbopack.txt", Diagnostic{Kind: KindServerOnlyInClient, File: "app/widget.tsx", Line: 2, Column: 1, Message: "next/headers", Hint: "Server Component"}},
		{"server_import_in_client.webpack.txt", Diagnostic{Kind: KindServerOnlyInClient, File: "app/widget.tsx", Line: 2, Column: 1, Message: "next/headers"}},

		{"dynamic_error.turbopack.txt", Diagnostic{Kind: KindDynamicServerUsage, Route: "/", Message: "headers()", Hint: "`headers()`", DocsURL: "https://nextjs.org/docs/messages/prerender-error"}},
		{"dynamic_error.webpack.txt", Diagnostic{Kind: KindDynamicServerUsage, Route: "/", Message: "couldn't be rendered statically"}},

		{"prerender_throw.turbopack.txt", Diagnostic{Kind: KindPrerenderError, Route: "/dashboard", File: "app/dashboard/page.tsx", Line: 2, Column: 43, Message: "DATABASE_URL is not set", Hint: "environment variable"}},
		// webpack only points into the compiled .next bundle, so no source location.
		{"prerender_throw.webpack.txt", Diagnostic{Kind: KindPrerenderError, Route: "/dashboard", Message: "DATABASE_URL is not set"}},

		{"search_params_suspense.turbopack.txt", Diagnostic{Kind: KindMissingSuspense, Route: "/search", Message: "useSearchParams()", Hint: "<Suspense>", DocsURL: "https://nextjs.org/docs/messages/missing-suspense-with-csr-bailout"}},
		{"search_params_suspense.webpack.txt", Diagnostic{Kind: KindMissingSuspense, Route: "/search", Message: "useSearchParams()"}},
	}

	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			diags := Diagnose(readFixture(t, c.fixture), fixtureProject)
			if len(diags) != 1 {
				t.Fatalf("got %d diagnostics, want 1: %+v", len(diags), diags)
			}

			got, want := diags[0], c.want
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
	// Next 14/15 printed type errors as a location line plus "Type error:".
	out := "Failed to compile.\n\n./app/page.tsx:12:5\nType error: Property 'foo' does not exist on type '{}'.\n\n  10 | x\n"

	d := Diagnose(out, fixtureProject)
	if len(d) != 1 || d[0].Kind != KindTypeError || d[0].Line != 12 || !strings.Contains(d[0].Message, "Property 'foo'") {
		t.Fatalf("unexpected: %+v", d)
	}
}

func TestDiagnoseMultipleAndDedupe(t *testing.T) {
	out := "app/a.tsx(1,1): error TS2322: bad\napp/b.tsx(2,2): error TS2551: worse\napp/a.tsx(1,1): error TS2322: bad\n"

	d := Diagnose(out, fixtureProject)
	if len(d) != 2 || d[1].File != "app/b.tsx" || d[1].Code != "TS2551" {
		t.Fatalf("unexpected: %+v", d)
	}
}

func TestDiagnoseOutOfMemoryAndFallback(t *testing.T) {
	d := Diagnose("<--- Last few GCs --->\nFATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory\n", fixtureProject)
	if len(d) != 1 || d[0].Kind != KindOutOfMemory || !strings.Contains(d[0].Hint, "max-old-space-size") {
		t.Fatalf("unexpected: %+v", d)
	}

	d = Diagnose("Creating an optimized production build ...\n\n> Build error occurred\nError: something new and unknown\n", fixtureProject)
	if len(d) != 1 || d[0].Kind != KindBuildError || d[0].Message != "something new and unknown" {
		t.Fatalf("unexpected fallback: %+v", d)
	}

	if d := Diagnose("all good\n✓ Compiled successfully\n", fixtureProject); d != nil {
		t.Fatalf("expected nothing, got %+v", d)
	}
}

func TestDiagnoseScopedPackageHint(t *testing.T) {
	out := "./app/page.tsx:1:1\nError: Module not found: Can't resolve '@acme/ui/button'\n"

	d := Diagnose(out, fixtureProject)
	if len(d) != 1 || !strings.Contains(d[0].Hint, "npm install @acme/ui`") {
		t.Fatalf("unexpected: %+v", d)
	}

	out = "./app/page.tsx:1:1\nError: Module not found: Can't resolve '@/lib/db'\n"
	if d := Diagnose(out, fixtureProject); len(d) != 1 || !strings.Contains(d[0].Hint, "doesn't exist") {
		t.Fatalf("path alias should be treated as a file: %+v", d)
	}
}

func TestBuildErrorWrapsAndSummarizes(t *testing.T) {
	base := errors.New("exit status 1")

	be := NewBuildError(base, readFixture(t, "type_error.turbopack.txt"), fixtureProject)
	if !errors.Is(be, base) {
		t.Error("BuildError must unwrap to the exec error")
	}

	if !strings.Contains(be.Error(), "app/page.tsx:1:7 type_error") {
		t.Errorf("error string should lead with the diagnostic: %q", be.Error())
	}

	if _, ok := errors.AsType[*BuildError](errors.Join(errors.New("generate metadata"), be)); !ok {
		t.Error("BuildError should be findable through wrapping")
	}
}

func TestTailBufferKeepsEnd(t *testing.T) {
	tb := NewTailBuffer(10)
	_, _ = tb.Write([]byte("0123456789"))

	_, _ = tb.Write([]byte("abc"))
	if got := tb.String(); got != "3456789abc" {
		t.Errorf("got %q", got)
	}
}
