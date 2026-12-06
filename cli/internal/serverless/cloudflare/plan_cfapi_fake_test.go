package cloudflare

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
)

// planFakeAccountID is the account ID every planFakeCFAPI provider uses.
const planFakeAccountID = "acc123"

// planFakeRoute is one canned Cloudflare API response, matched by method and
// URL path suffix.
type planFakeRoute struct {
	method string
	suffix string
	status int
	result any
	list   bool
	// handler, when set, writes the whole response itself.
	handler http.HandlerFunc
}

// planFakeCFAPI is a tiny route table standing in for the Cloudflare API. An
// unmatched request fails the test, so every call a planner makes is explicit.
type planFakeCFAPI struct {
	t        *testing.T
	mu       sync.Mutex
	routes   []planFakeRoute
	requests []string
}

func newPlanFakeCFAPI(t *testing.T) *planFakeCFAPI {
	t.Helper()

	return &planFakeCFAPI{t: t, mu: sync.Mutex{}, routes: nil, requests: nil}
}

func (f *planFakeCFAPI) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, req.Method+" "+req.URL.Path)
	f.mu.Unlock()

	writer.Header().Set("Content-Type", "application/json")

	for _, route := range f.routes {
		if route.method != req.Method || !strings.HasSuffix(req.URL.Path, route.suffix) {
			continue
		}

		if route.handler != nil {
			route.handler(writer, req)

			return
		}

		f.writeRoute(writer, req, route)

		return
	}

	f.t.Errorf("planFakeCFAPI: unexpected request %s %s", req.Method, req.URL.Path)
	writer.WriteHeader(http.StatusInternalServerError)
}

// object registers an object response for method + path suffix.
func (f *planFakeCFAPI) object(method, suffix string, result any) *planFakeCFAPI {
	f.routes = append(f.routes, planFakeRoute{
		method: method, suffix: suffix, status: http.StatusOK, result: result, list: false, handler: nil,
	})

	return f
}

// customPost registers a handler that writes the whole response for a POST to
// the path suffix (for envelopes the canned routes cannot express).
func (f *planFakeCFAPI) customPost(suffix string, handler http.HandlerFunc) *planFakeCFAPI {
	f.routes = append(f.routes, planFakeRoute{
		method: http.MethodPost, suffix: suffix, status: http.StatusOK, result: nil, list: false, handler: handler,
	})

	return f
}

// list registers a paginated GET list response; pages after the first are empty.
func (f *planFakeCFAPI) list(suffix string, items any) *planFakeCFAPI {
	f.routes = append(f.routes, planFakeRoute{
		method: http.MethodGet, suffix: suffix, status: http.StatusOK, result: items, list: true, handler: nil,
	})

	return f
}

// fail registers an API error response with the given HTTP status.
func (f *planFakeCFAPI) fail(method, suffix string, status int) *planFakeCFAPI {
	f.routes = append(f.routes, planFakeRoute{
		method: method, suffix: suffix, status: status, result: nil, list: false, handler: nil,
	})

	return f
}

func (f *planFakeCFAPI) requestLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.requests...)
}

func (f *planFakeCFAPI) writeRoute(writer http.ResponseWriter, req *http.Request, route planFakeRoute) {
	if route.status != http.StatusOK {
		writer.WriteHeader(route.status)
		f.encode(writer, map[string]any{
			"success":  false,
			"errors":   []map[string]any{{"code": 1000, "message": "fake error"}},
			"messages": []any{},
			"result":   nil,
		})

		return
	}

	envelope := map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": route.result}

	if route.list {
		page := req.URL.Query().Get("page")
		if page != "" && page != "1" {
			envelope["result"] = []any{}
		}

		envelope["result_info"] = map[string]int{"page": 1, "per_page": 100, "count": 1, "total_count": 1}
	}

	f.encode(writer, envelope)
}

func (f *planFakeCFAPI) encode(writer http.ResponseWriter, body any) {
	err := json.NewEncoder(writer).Encode(body)
	if err != nil {
		f.t.Errorf("planFakeCFAPI: encode response: %v", err)
	}
}

// newPlanFakeProvider returns a provider whose Cloudflare client talks to api.
func newPlanFakeProvider(t *testing.T, api *planFakeCFAPI) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.cf = cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)
	provider.accountID = planFakeAccountID

	return provider
}

// newPlanTestConfig returns a Cloudflare config for app with the given
// resources block (nil means no resources declared).
func newPlanTestConfig(app string, res *config.CFResources) *config.NextDeployConfig {
	cfCfg := new(config.CloudflareConfig)
	cfCfg.Resources = res

	serverless := new(config.ServerlessConfig)
	serverless.Provider = "cloudflare"
	serverless.Cloudflare = cfCfg

	cfg := new(config.NextDeployConfig)
	cfg.App.Name = app
	cfg.Serverless = serverless

	return cfg
}
