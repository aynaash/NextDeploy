package nextcore

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseMiddlewareMatchers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    []MiddlewareRoute
	}{
		{
			name:    "config object with string array",
			content: `export const config = { matcher: ['/a/:path*', '/b'], };`,
			want:    []MiddlewareRoute{interceptorMatcherRoute("/a/:path*", ""), interceptorMatcherRoute("/b", "")},
		},
		{
			name:    "inline single string matcher",
			content: `const settings = 1; matcher: '/only'`,
			want:    []MiddlewareRoute{interceptorMatcherRoute("/only", "")},
		},
		{
			name:    "inline array matcher outside a config object",
			content: `foo({ matcher: ['/x', '/y'] })`,
			want:    []MiddlewareRoute{interceptorMatcherRoute("/x", ""), interceptorMatcherRoute("/y", "")},
		},
		{
			name:    "simple path entries",
			content: "routes = [{ path: '/one' }, { path: \"/two\" }]",
			want:    []MiddlewareRoute{interceptorMatcherRoute("/one", ""), interceptorMatcherRoute("/two", "")},
		},
		{
			name:    "nothing recognizable",
			content: `export default function middleware() {}`,
			want:    nil,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := parseMiddlewareMatchers(testCase.content)
			if !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("parseMiddlewareMatchers() = %+v, want %+v", got, testCase.want)
			}
		})
	}
}

func TestParseConfigObjectMatchers(t *testing.T) {
	t.Parallel()

	t.Run("no config object", func(t *testing.T) {
		t.Parallel()

		if _, ok := parseConfigObjectMatchers("nothing here"); ok {
			t.Error("expected no match")
		}
	})

	t.Run("unparseable body", func(t *testing.T) {
		t.Parallel()

		if _, ok := parseConfigObjectMatchers("config = { matcher: [oops }"); ok {
			t.Error("expected invalid JSON to be rejected")
		}
	})

	t.Run("matcher is neither list of strings nor routes", func(t *testing.T) {
		t.Parallel()

		if _, ok := parseConfigObjectMatchers("config = { matcher: 5 }"); ok {
			t.Error("expected a numeric matcher to be rejected")
		}
	})
}

func TestParseInlineMatcher(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    []MiddlewareRoute
		wantOK  bool
	}{
		{name: "no matcher", content: "nothing", want: nil, wantOK: false},
		{name: "double quoted string", content: `matcher: "/dq"`, want: []MiddlewareRoute{interceptorMatcherRoute("/dq", "")}, wantOK: true},
		{name: "array", content: `matcher: ['/a']`, want: []MiddlewareRoute{interceptorMatcherRoute("/a", "")}, wantOK: true},
		{name: "invalid array", content: `matcher: [/a]`, want: nil, wantOK: false},
		{
			name:    "object",
			content: `matcher: {"pathname": "/p", "pattern": "^/p"}`,
			want:    []MiddlewareRoute{interceptorMatcherRoute("/p", "^/p")},
			wantOK:  true,
		},
		{name: "bare-key object", content: `matcher: {pathname: '/p'}`, want: []MiddlewareRoute{interceptorMatcherRoute("/p", "")}, wantOK: true},
		{name: "object without a path", content: `matcher: {locale: false}`, want: nil, wantOK: false},
		{name: "unterminated string", content: `matcher: '/p`, want: nil, wantOK: false},
		{name: "unterminated array", content: `matcher: ['/p'`, want: nil, wantOK: false},
		{name: "number", content: `matcher: 5`, want: nil, wantOK: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, ok := parseInlineMatcher(testCase.content)
			if ok != testCase.wantOK || !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("parseInlineMatcher() = (%+v, %v), want (%+v, %v)", got, ok, testCase.want, testCase.wantOK)
			}
		})
	}
}

func TestNormalizeJSObjectToJSON(t *testing.T) {
	t.Parallel()

	got := normalizeJSObjectToJSON(" matcher: ['/a', '/b',],\n runtime: 'edge', ")

	want := `{ "matcher": ["/a", "/b"], "runtime": "edge" }`
	if got != want {
		t.Errorf("normalizeJSObjectToJSON = %q, want %q", got, want)
	}
}

func TestInterceptorRuntime(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		`export const config = { runtime: 'edge' }`:   "edge",
		`export const config = { runtime: "edge" }`:   "edge",
		`export const config = { runtime: 'nodejs' }`: "nodejs",
		``: "nodejs",
	}
	for source, want := range cases {
		if got := interceptorRuntime(source); got != want {
			t.Errorf("interceptorRuntime(%q) = %q, want %q", source, got, want)
		}
	}
}

func TestParseUnstableFlag(t *testing.T) {
	t.Parallel()

	if got := parseUnstableFlag("unstable_allowDynamic: true"); got != "allowDynamic" {
		t.Errorf("parseUnstableFlag = %q, want allowDynamic", got)
	}

	if disabled := parseUnstableFlag("unstable_allowDynamic: false"); disabled != "" {
		t.Errorf("parseUnstableFlag(false) = %q, want empty", disabled)
	}
}

func TestInterceptorMatcherRoutes(t *testing.T) {
	t.Parallel()

	got := interceptorMatcherRoutes([]string{"/a", "/b"})

	want := []MiddlewareRoute{interceptorMatcherRoute("/a", ""), interceptorMatcherRoute("/b", "")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("interceptorMatcherRoutes = %+v, want %+v", got, want)
	}

	if empty := interceptorMatcherRoutes(nil); empty == nil || len(empty) != 0 {
		t.Errorf("nil paths should give an empty, non-nil slice, got %#v", empty)
	}
}

func TestFirstExistingInterceptorPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	second := filepath.Join(dir, "b.ts")
	writeInterceptorTestFile(t, second, "x")

	got := firstExistingInterceptorPath([]string{filepath.Join(dir, "a.ts"), second})
	if got != second {
		t.Errorf("firstExistingInterceptorPath = %q, want %q", got, second)
	}

	if none := firstExistingInterceptorPath([]string{filepath.Join(dir, "none.ts")}); none != "" {
		t.Errorf("expected empty result, got %q", none)
	}
}

func TestParseInterceptorFiles(t *testing.T) {
	t.Parallel()

	t.Run("no candidate exists", func(t *testing.T) {
		t.Parallel()

		cfg, err := parseInterceptorFiles([]string{filepath.Join(t.TempDir(), "middleware.ts")})
		if err != nil || cfg != nil {
			t.Fatalf("got (%+v, %v), want (nil, nil)", cfg, err)
		}
	})

	t.Run("edge runtime and unstable flag", func(t *testing.T) {
		t.Parallel()

		path := filepath.Join(t.TempDir(), "middleware.js")
		writeInterceptorTestFile(t, path,
			`export const config = { matcher: ['/api/:path*'], runtime: 'edge', unstable_allowDynamic: true };`)

		cfg, err := parseInterceptorFiles([]string{path})
		if err != nil {
			t.Fatal(err)
		}

		want := &MiddlewareConfig{
			Path:         path,
			Matchers:     []MiddlewareRoute{interceptorMatcherRoute("/api/:path*", "")},
			Runtime:      "edge",
			UnstableFlag: "allowDynamic",
		}
		if !reflect.DeepEqual(cfg, want) {
			t.Errorf("parseInterceptorFiles = %+v, want %+v", cfg, want)
		}
	})

	t.Run("unreadable candidate", func(t *testing.T) {
		t.Parallel()

		// A directory passes os.Stat but cannot be read as a file.
		path := filepath.Join(t.TempDir(), "middleware.ts")

		err := os.Mkdir(path, 0o750)
		if err != nil {
			t.Fatal(err)
		}

		_, err = parseInterceptorFiles([]string{path})
		if err == nil || !strings.Contains(err.Error(), "failed to read middleware.ts") {
			t.Fatalf("err = %v, want read failure", err)
		}
	})
}

func TestParseInterceptors(t *testing.T) {
	t.Parallel()

	t.Run("middleware and proxy", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeInterceptorTestFile(t, filepath.Join(dir, "middleware.ts"), `export const config = { matcher: ['/m'] };`)
		writeInterceptorTestFile(t, filepath.Join(dir, "proxy.ts"), `export const config = { matcher: ['/p'] };`)

		middleware, proxy, err := parseInterceptors(dir, nil)
		if err != nil {
			t.Fatal(err)
		}

		if middleware == nil || middleware.Matchers[0].Pathname != "/m" {
			t.Errorf("middleware = %+v", middleware)
		}

		if proxy == nil || proxy.Matchers[0].Pathname != "/p" {
			t.Errorf("proxy = %+v", proxy)
		}
	})

	t.Run("middleware read error", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		err := os.Mkdir(filepath.Join(dir, "middleware.ts"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = parseInterceptors(dir, nil)
		if err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("proxy read error", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeInterceptorTestFile(t, filepath.Join(dir, "middleware.ts"), `export default function m() {}`)

		err := os.Mkdir(filepath.Join(dir, "proxy.ts"), 0o750)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = parseInterceptors(dir, nil)
		if err == nil {
			t.Fatal("expected an error")
		}
	})
}
