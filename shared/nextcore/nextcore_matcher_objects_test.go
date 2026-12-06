package nextcore

import (
	"reflect"
	"testing"
)

// Next.js matcher objects nest braces ({source, has: [{...}]}). A regex that
// stops at the first "}" used to drop them silently; these pin the fix.
func TestParseMiddlewareMatchers_ObjectForms(t *testing.T) {
	t.Parallel()

	header := MiddlewareCondition{Type: "header", Key: "x-preview", Value: ""}
	cookie := MiddlewareCondition{Type: "cookie", Key: "session", Value: "1"}

	withConditions := func(route MiddlewareRoute, has, missing []MiddlewareCondition) MiddlewareRoute {
		route.Has = has
		route.Missing = missing

		return route
	}

	tests := []struct {
		name    string
		content string
		want    []MiddlewareRoute
	}{
		{
			name:    "config object with a source object",
			content: "export const config = {\n  matcher: [{ source: '/api/:path*' }],\n}",
			want:    []MiddlewareRoute{interceptorMatcherRoute("/api/:path*", "")},
		},
		{
			name: "has and missing conditions",
			content: `export const config = {
  matcher: [
    {
      source: '/((?!_next/static).*)',
      has: [{ type: 'header', key: 'x-preview' }],
      missing: [{ type: 'cookie', key: 'session', value: '1' }],
    },
  ],
}`,
			want: []MiddlewareRoute{withConditions(
				interceptorMatcherRoute("/((?!_next/static).*)", ""),
				[]MiddlewareCondition{header}, []MiddlewareCondition{cookie})},
		},
		{
			name:    "strings and objects mixed",
			content: `export const config = { matcher: ['/dashboard/:path*', { source: '/api/:path*', regexp: '^/api' }] }`,
			want: []MiddlewareRoute{
				interceptorMatcherRoute("/dashboard/:path*", ""),
				interceptorMatcherRoute("/api/:path*", "^/api"),
			},
		},
		{
			name:    "single string matcher",
			content: `export const config = { matcher: '/about' }`,
			want:    []MiddlewareRoute{interceptorMatcherRoute("/about", "")},
		},
		{
			name:    "braces inside a string do not end the object",
			content: `export const config = { matcher: ['/a/{b}'], runtime: 'nodejs' }`,
			want:    []MiddlewareRoute{interceptorMatcherRoute("/a/{b}", "")},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := parseMiddlewareMatchers(testCase.content)
			if !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("parseMiddlewareMatchers() =\n %+v\nwant\n %+v", got, testCase.want)
			}
		})
	}
}

func TestBalancedSpan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    string
		wantOK  bool
	}{
		{name: "nested", content: `{a: [{b: 1}]} tail`, want: `{a: [{b: 1}]}`, wantOK: true},
		{name: "quoted brackets", content: `{a: "}]"} tail`, want: `{a: "}]"}`, wantOK: true},
		{name: "escaped quote", content: `{a: 'it\'s }'}`, want: `{a: 'it\'s }'}`, wantOK: true},
		{name: "template literal", content: "{a: `}`}", want: "{a: `}`}", wantOK: true},
		{name: "unclosed", content: `{a: [1}`, want: "", wantOK: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, ok := balancedSpan(testCase.content, 0)
			if got != testCase.want || ok != testCase.wantOK {
				t.Errorf("balancedSpan(%q) = (%q, %v), want (%q, %v)", testCase.content, got, ok, testCase.want, testCase.wantOK)
			}
		})
	}
}
