package cloudflare

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"

	"github.com/aynaash/nextdeploy/v2/shared"
)

// cfStubClientTimeout bounds raw HTTP calls made against the stub in tests.
const cfStubClientTimeout = 5 * time.Second

// cfStubErrorEnvelope is the body the stub sends for any non-2xx reply.
const cfStubErrorEnvelope = `{"success":false,"errors":[{"code":10000,"message":"stub error"}],` +
	`"messages":[],"result":null}`

// cfStubReply is the canned answer for one route.
type cfStubReply struct {
	status int    // HTTP status; 0 means 200.
	result string // JSON placed in the envelope's "result" field.
}

// cfStubRequest is one request the stub received.
type cfStubRequest struct {
	method string
	path   string
	body   string
}

// cfRouteStub is a tiny Cloudflare API fake: exact "METHOD /path" routes
// answer with a canned result in the CF envelope, everything else is a 404.
// List requests for page 2+ get an empty result so SDK auto-pagers stop.
type cfRouteStub struct {
	t        *testing.T
	mu       sync.Mutex
	routes   map[string]cfStubReply
	requests []cfStubRequest
}

func newCFRouteStub(t *testing.T) *cfRouteStub {
	t.Helper()

	return &cfRouteStub{
		t:        t,
		mu:       sync.Mutex{},
		routes:   map[string]cfStubReply{},
		requests: nil,
	}
}

func (s *cfRouteStub) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		s.t.Errorf("stub: read body: %v", err)
	}

	cleanPath := path.Clean(req.URL.Path)

	s.mu.Lock()
	s.requests = append(s.requests, cfStubRequest{method: req.Method, path: cleanPath, body: string(body)})
	reply, found := s.routes[req.Method+" "+cleanPath]
	s.mu.Unlock()

	if !found {
		reply = cfStubReply{status: http.StatusNotFound, result: ""}
	}

	status := reply.status
	if status == 0 {
		status = http.StatusOK
	}

	result := reply.result
	if page := req.URL.Query().Get("page"); page != "" && page != "1" {
		result = "[]"
	}

	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)

	payload := cfStubErrorEnvelope
	if status < http.StatusBadRequest {
		payload = `{"success":true,"errors":[],"messages":[],"result":` + result + `}`
	}

	_, err = io.WriteString(writer, payload)
	if err != nil {
		s.t.Errorf("stub: write response: %v", err)
	}
}

// on registers a route. path is matched after path.Clean, without the query.
func (s *cfRouteStub) on(method, routePath string, status int, result string) *cfRouteStub {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.routes[method+" "+routePath] = cfStubReply{status: status, result: result}

	return s
}

// calls counts received requests with the given method whose path contains pathPart.
func (s *cfRouteStub) calls(method, pathPart string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := 0

	for _, req := range s.requests {
		if req.method == method && strings.Contains(req.path, pathPart) {
			count++
		}
	}

	return count
}

// lastBody returns the body of the most recent request matching method and exact path.
func (s *cfRouteStub) lastBody(method, routePath string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, req := range slices.Backward(s.requests) {
		if req.method == method && req.path == routePath {
			return req.body
		}
	}

	return ""
}

// newCFRouteStubProvider returns a provider whose management client talks to stub.
func newCFRouteStubProvider(t *testing.T, stub *cfRouteStub) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.cf = cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)
	provider.accountID = "acc123"

	return provider
}

func TestCFRouteStub_UnknownRouteIs404AndPagesStop(t *testing.T) {
	stub := newCFRouteStub(t).on(http.MethodGet, "/list", 0, `[1]`)
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)

	client := &http.Client{Timeout: cfStubClientTimeout}

	cases := []struct {
		url        string
		wantStatus int
		wantBody   string
	}{
		{url: srv.URL + "/list", wantStatus: http.StatusOK, wantBody: `"result":[1]`},
		{url: srv.URL + "/list?page=2", wantStatus: http.StatusOK, wantBody: `"result":[]`},
		{url: srv.URL + "/nope", wantStatus: http.StatusNotFound, wantBody: `"success":false`},
	}

	for _, testCase := range cases {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, testCase.url, http.NoBody)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", testCase.url, err)
		}

		raw, err := io.ReadAll(resp.Body)

		closeErr := resp.Body.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("read %s: %v / %v", testCase.url, err, closeErr)
		}

		if resp.StatusCode != testCase.wantStatus || !strings.Contains(string(raw), testCase.wantBody) {
			t.Errorf("GET %s = %d %s, want %d containing %s",
				testCase.url, resp.StatusCode, raw, testCase.wantStatus, testCase.wantBody)
		}
	}

	if stub.calls(http.MethodGet, "/list") != 2 || stub.lastBody(http.MethodGet, "/nope") != "" {
		t.Errorf("request log wrong: %+v", stub.requests)
	}
}
