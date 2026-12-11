package daemon

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/nextcore"
)

func middlewareTestCondition(kind, key, value string) nextcore.MiddlewareCondition {
	return nextcore.MiddlewareCondition{Type: kind, Key: key, Value: value}
}

func middlewareTestRequest(t *testing.T) *http.Request {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://app.example.com/p?debug=1", http.NoBody)
	req.Header.Set("X-Flag", "on")
	req.Header.Set("Cookie", "session=abc")

	return req
}

func TestSplitRegexAlternatives(t *testing.T) {
	tests := []struct {
		expression string
		want       []string
		wantOK     bool
	}{
		{expression: "api|_next/static", want: []string{"api", "_next/static"}, wantOK: true},
		{expression: "a(b|c)|d", want: []string{"a(b|c)", "d"}, wantOK: true},
		{expression: "[|]|x", want: []string{"[|]", "x"}, wantOK: true},
		{expression: `a\|b|c`, want: []string{`a\|b`, "c"}, wantOK: true},
		{expression: "[(]|x", want: []string{"[(]", "x"}, wantOK: true},
		{expression: "a)|b", want: []string{"a)", "b"}, wantOK: true},
		{expression: "a]|b", want: []string{"a]", "b"}, wantOK: true},
		{expression: "(a|b", want: nil, wantOK: false},
		{expression: "[ab", want: nil, wantOK: false},
		{expression: `a\`, want: nil, wantOK: false},
		{expression: "a||b", want: nil, wantOK: false},
	}

	for _, testCase := range tests {
		got, ok := splitRegexAlternatives(testCase.expression)
		if ok != testCase.wantOK || !slices.Equal(got, testCase.want) {
			t.Errorf("splitRegexAlternatives(%q) = %q, %v; want %q, %v",
				testCase.expression, got, ok, testCase.want, testCase.wantOK)
		}
	}
}

func TestNextNegativeLookaheadMatches(t *testing.T) {
	const matcher = "/((?!api|_next/static|favicon.ico).*)"

	tests := []struct {
		pathname    string
		requestPath string
		wantMatch   bool
		wantKnown   bool
	}{
		{pathname: matcher, requestPath: "/dashboard", wantMatch: true, wantKnown: true},
		{pathname: matcher, requestPath: "/api/users", wantMatch: false, wantKnown: true},
		{pathname: "/plain", requestPath: "/plain", wantMatch: false, wantKnown: false},
		{pathname: "/((?!a||b).*)", requestPath: "/x", wantMatch: true, wantKnown: false},
		{pathname: "/((?!a[).*)", requestPath: "/x", wantMatch: true, wantKnown: false},
		{pathname: "/((?!a)b|c).*)", requestPath: "/x", wantMatch: true, wantKnown: false},
	}

	for _, testCase := range tests {
		matches, known := nextNegativeLookaheadMatches(testCase.pathname, testCase.requestPath)
		if matches != testCase.wantMatch || known != testCase.wantKnown {
			t.Errorf("nextNegativeLookaheadMatches(%q, %q) = %v, %v", testCase.pathname, testCase.requestPath,
				matches, known)
		}
	}
}

func TestMiddlewarePathMatchesForms(t *testing.T) {
	tests := []struct {
		pathname, pattern, path string
		wantMatch, wantKnown    bool
	}{
		{pathname: "", pattern: "^/admin", path: "/admin/x", wantMatch: true, wantKnown: true},
		{pathname: "", pattern: "", path: "/x", wantMatch: true, wantKnown: false},
		{pathname: "/blog/:slug", pattern: "", path: "/blog/hello", wantMatch: true, wantKnown: true},
		{pathname: "/blog/:slug", pattern: "", path: "/blog/a/b", wantMatch: false, wantKnown: true},
		{pathname: "/docs/:rest+", pattern: "", path: "/docs/a/b", wantMatch: true, wantKnown: true},
		{pathname: "/opt/:maybe?", pattern: "", path: "/opt/", wantMatch: true, wantKnown: true},
		{pathname: "/files/**", pattern: "", path: "/files/a/b", wantMatch: true, wantKnown: true},
		{pathname: "/one/*", pattern: "", path: "/one/a/b", wantMatch: false, wantKnown: true},
	}

	for _, testCase := range tests {
		matches, known := middlewarePathMatches(testCase.pathname, testCase.pattern, testCase.path)
		if matches != testCase.wantMatch || known != testCase.wantKnown {
			t.Errorf("middlewarePathMatches(%q, %q, %q) = %v, %v", testCase.pathname, testCase.pattern,
				testCase.path, matches, known)
		}
	}
}

func TestMiddlewareConditionMatches(t *testing.T) {
	req := middlewareTestRequest(t)

	tests := []struct {
		name          string
		condition     nextcore.MiddlewareCondition
		wantMatched   bool
		wantSupported bool
	}{
		{name: "header present", condition: middlewareTestCondition("header", "X-Flag", ""), wantMatched: true, wantSupported: true},
		{name: "header absent", condition: middlewareTestCondition("Header", "X-None", ""), wantMatched: false, wantSupported: true},
		{name: "header regex", condition: middlewareTestCondition("header", "X-Flag", "o.*"), wantMatched: true, wantSupported: true},
		{name: "cookie present", condition: middlewareTestCondition("cookie", "session", ""), wantMatched: true, wantSupported: true},
		{name: "cookie absent", condition: middlewareTestCondition("cookie", "none", ""), wantMatched: false, wantSupported: true},
		{name: "query value", condition: middlewareTestCondition("query", "debug", "1"), wantMatched: true, wantSupported: true},
		{name: "host", condition: middlewareTestCondition("host", "", `app\.example\.com`), wantMatched: true, wantSupported: true},
		{name: "unknown type", condition: middlewareTestCondition("ip", "", ""), wantMatched: false, wantSupported: false},
		{name: "invalid regex", condition: middlewareTestCondition("header", "X-Flag", "["), wantMatched: false, wantSupported: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			matched, supported := middlewareConditionMatches(testCase.condition, req)
			if matched != testCase.wantMatched || supported != testCase.wantSupported {
				t.Errorf("got %v, %v; want %v, %v", matched, supported, testCase.wantMatched, testCase.wantSupported)
			}
		})
	}
}

func TestMiddlewareRouteConditionsMatch(t *testing.T) {
	req := middlewareTestRequest(t)

	route := func(has, missing []nextcore.MiddlewareCondition) *nextcore.MiddlewareRoute {
		value := new(nextcore.MiddlewareRoute)
		value.Has = has
		value.Missing = missing

		return value
	}

	flag := middlewareTestCondition("header", "X-Flag", "")
	none := middlewareTestCondition("header", "X-None", "")
	unknown := middlewareTestCondition("ip", "", "")

	tests := []struct {
		name          string
		route         *nextcore.MiddlewareRoute
		wantMatched   bool
		wantSupported bool
	}{
		{name: "no conditions", route: route(nil, nil), wantMatched: true, wantSupported: true},
		{name: "has satisfied", route: route([]nextcore.MiddlewareCondition{flag}, nil), wantMatched: true, wantSupported: true},
		{name: "has unmet", route: route([]nextcore.MiddlewareCondition{none}, nil), wantMatched: false, wantSupported: true},
		{name: "missing satisfied", route: route(nil, []nextcore.MiddlewareCondition{none}), wantMatched: true, wantSupported: true},
		{name: "missing unmet", route: route(nil, []nextcore.MiddlewareCondition{flag}), wantMatched: false, wantSupported: true},
		{name: "has unsupported", route: route([]nextcore.MiddlewareCondition{unknown}, nil), wantMatched: false, wantSupported: false},
		{name: "missing unsupported", route: route(nil, []nextcore.MiddlewareCondition{unknown}), wantMatched: false, wantSupported: false},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			matched, supported := middlewareRouteConditionsMatch(testCase.route, req)
			if matched != testCase.wantMatched || supported != testCase.wantSupported {
				t.Errorf("got %v, %v; want %v, %v", matched, supported, testCase.wantMatched, testCase.wantSupported)
			}
		})
	}
}

func TestMiddlewareMayMatchDecisions(t *testing.T) {
	req := middlewareTestRequest(t)

	newHandler := func(hasMiddleware bool, matchers []nextcore.MiddlewareRoute) *SidecarHandler {
		handler := new(SidecarHandler)
		handler.hasMiddleware = hasMiddleware
		handler.meta = new(nextcore.NextCorePayload)

		if matchers != nil {
			handler.meta.Middleware = new(nextcore.MiddlewareConfig)
			handler.meta.Middleware.Matchers = matchers
		}

		return handler
	}

	matcher := func(pathname string, has ...nextcore.MiddlewareCondition) nextcore.MiddlewareRoute {
		var route nextcore.MiddlewareRoute

		route.Pathname = pathname
		route.Has = has

		return route
	}

	tests := []struct {
		name    string
		handler *SidecarHandler
		path    string
		want    bool
	}{
		{name: "no middleware", handler: newHandler(false, nil), path: "/p", want: false},
		{name: "middleware without matchers runs everywhere", handler: newHandler(true, nil), path: "/p", want: true},
		{
			name:    "unparseable matcher is assumed to run",
			handler: newHandler(true, []nextcore.MiddlewareRoute{matcher("")}),
			path:    "/p", want: true,
		},
		{
			name:    "path miss",
			handler: newHandler(true, []nextcore.MiddlewareRoute{matcher("/admin")}),
			path:    "/p", want: false,
		},
		{
			name:    "path hit without conditions",
			handler: newHandler(true, []nextcore.MiddlewareRoute{matcher("/p")}),
			path:    "/p", want: true,
		},
		{
			name: "path hit with unmet condition",
			handler: newHandler(true, []nextcore.MiddlewareRoute{
				matcher("/p", middlewareTestCondition("header", "X-None", "")),
			}),
			path: "/p", want: false,
		},
		{
			name: "path hit with unsupported condition",
			handler: newHandler(true, []nextcore.MiddlewareRoute{
				matcher("/p", middlewareTestCondition("ip", "", "")),
			}),
			path: "/p", want: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			if got := testCase.handler.middlewareMayMatch(req, testCase.path); got != testCase.want {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestRegexAlternativeScanner(t *testing.T) {
	var scanner regexAlternativeScanner

	for _, char := range "[a|(]" {
		if scanner.isTopLevelBar(char) {
			t.Fatalf("%q inside a class was treated as a top-level bar", char)
		}
	}

	if !scanner.balanced() {
		t.Fatal("closed class should leave the scanner balanced")
	}

	if scanner.trackGroup('(') || scanner.balanced() {
		t.Fatal("an open group must unbalance the scanner")
	}

	if scanner.trackGroup('|') {
		t.Fatal("a bar inside a group is not top-level")
	}

	scanner.trackGroup(')')

	if !scanner.trackGroup('|') {
		t.Fatal("a bar after the group closes is top-level")
	}

	if !scanner.consumedByClass('[') || !scanner.consumedByClass('x') || !scanner.consumedByClass(']') {
		t.Fatal("class tracking did not consume the class")
	}

	if scanner.consumedByClass('x') {
		t.Fatal("outside a class nothing is consumed")
	}
}
