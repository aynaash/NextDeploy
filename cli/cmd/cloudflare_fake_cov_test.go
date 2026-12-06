package cmd

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

const (
	// cfFakeAccountID is a well-formed (32 hex chars) account id, so the
	// provider uses it as is instead of discovering one.
	cfFakeAccountID = "0123456789abcdef0123456789abcdef"

	cfFakeVerifyRoute = "GET /client/v4/user/tokens/verify"
)

// cfFakeReply is one canned Cloudflare API answer.
type cfFakeReply struct {
	status int
	result any
}

// cfFakeAPI is a minimal Cloudflare API: known "METHOD path" routes answer
// with a success envelope (or an error envelope when their status is 4xx or
// 5xx), everything else with a 404 error envelope.
type cfFakeAPI struct {
	mu     sync.Mutex
	routes map[string]cfFakeReply
	calls  []string
}

func (f *cfFakeAPI) serveHTTP(writer http.ResponseWriter, req *http.Request) {
	key := req.Method + " " + req.URL.Path

	f.mu.Lock()
	f.calls = append(f.calls, key)
	reply, known := f.routes[key]
	f.mu.Unlock()

	if !known {
		reply = cfFakeReply{status: http.StatusNotFound, result: nil}
	}

	body := map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": reply.result}
	status := reply.status

	if status >= http.StatusBadRequest {
		body = map[string]any{
			"success": false, "messages": []any{}, "result": nil,
			"errors": []any{map[string]any{"code": 10007, "message": "not found in fake"}},
		}
	}

	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)

	err := json.NewEncoder(writer).Encode(body)
	if err != nil {
		panic(err) // the bodies above are plain maps; encoding can't fail.
	}
}

func (f *cfFakeAPI) called(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Contains(f.calls, key)
}

// cfFakeRejectToken is a route set whose token check fails, so provider
// initialization stops there.
func cfFakeRejectToken() map[string]cfFakeReply {
	return map[string]cfFakeReply{cfFakeVerifyRoute: {status: http.StatusUnauthorized, result: nil}}
}

// cfFakeStart serves routes and points the Cloudflare SDK at it with a
// token and account id. The token check passes unless routes override it.
func cfFakeStart(t *testing.T, routes map[string]cfFakeReply) *cfFakeAPI {
	t.Helper()

	logsTestNoCloudflareCreds(t)

	all := map[string]cfFakeReply{
		cfFakeVerifyRoute: {status: http.StatusOK, result: map[string]any{"id": "tok-1", "status": "active"}},
	}
	maps.Copy(all, routes)

	fake := &cfFakeAPI{mu: sync.Mutex{}, routes: all, calls: nil}

	srv := httptest.NewServer(http.HandlerFunc(fake.serveHTTP))
	t.Cleanup(srv.Close)

	t.Setenv("CLOUDFLARE_BASE_URL", srv.URL+"/client/v4/")
	t.Setenv("CLOUDFLARE_API_TOKEN", "test-token")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", cfFakeAccountID)

	return fake
}
