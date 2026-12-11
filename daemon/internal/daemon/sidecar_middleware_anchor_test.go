package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Next tests a has/missing value with new RegExp('^' + value + '$')
// (prepare-destination.ts matchHas). The sidecar did not anchor it, so with
// `missing: [{type: cookie, key: session, value: a}]` and session=ab Next
// treats the cookie as missing and runs middleware, while the sidecar saw a
// match, judged middleware not to run and served the cached page. matchHas
// also never matches an empty value, compares the host without its port and
// lowercased, and reads the last of repeated query values.
func TestMiddlewareConditionValueIsAnchoredLikeNext(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"http://App.Example.com:8443/p?tab=a&tab=b&empty=", http.NoBody)
	req.Header.Set("Cookie", "session=ab")

	tests := []struct {
		name      string
		condition [3]string
		want      bool
	}{
		{name: "prefix only", condition: [3]string{"cookie", "session", "a"}, want: false},
		{name: "whole value", condition: [3]string{"cookie", "session", "ab"}, want: true},
		{name: "alternation as JS anchors it", condition: [3]string{"cookie", "session", "x|ab"}, want: true},
		{name: "empty value never matches", condition: [3]string{"query", "empty", ".*"}, want: false},
		{name: "last query value", condition: [3]string{"query", "tab", "b"}, want: true},
		{name: "host without port, lowercased", condition: [3]string{"host", "", `app\.example\.com`}, want: true},
	}

	for _, testCase := range tests {
		condition := middlewareTestCondition(testCase.condition[0], testCase.condition[1], testCase.condition[2])

		matched, supported := middlewareConditionMatches(condition, req)
		if matched != testCase.want || !supported {
			t.Errorf("%s: got %v, %v; want %v, true", testCase.name, matched, supported, testCase.want)
		}
	}
}
