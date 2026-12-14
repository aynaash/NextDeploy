package cloudflare

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v3/shared"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
)

const fakeCFAccountID = "acc123"

// fakeCFRoute answers requests whose method matches and whose path ends with
// pathSuffix.
type fakeCFRoute struct {
	method     string
	pathSuffix string
	respond    http.HandlerFunc
}

// fakeCFAPI is a tiny Cloudflare API stand-in for httptest. Unmatched requests
// get a Cloudflare-shaped 404, which is what the real API returns for a
// missing resource.
type fakeCFAPI struct {
	t      *testing.T
	mu     sync.Mutex
	routes []fakeCFRoute
	calls  []string // "METHOD /path" of every request, in order.
}

func newFakeCFAPI(t *testing.T) *fakeCFAPI {
	t.Helper()

	return &fakeCFAPI{t: t, mu: sync.Mutex{}, routes: nil, calls: nil}
}

func (f *fakeCFAPI) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	f.calls = append(f.calls, req.Method+" "+req.URL.Path)
	routes := append([]fakeCFRoute(nil), f.routes...)
	f.mu.Unlock()

	for _, route := range routes {
		if route.method == req.Method && strings.HasSuffix(req.URL.Path, route.pathSuffix) {
			route.respond(writer, req)

			return
		}
	}

	writeFakeCFError(f.t, writer, http.StatusNotFound, "not found: "+req.Method+" "+req.URL.Path)
}

// on registers a route. Earlier routes win when several match.
func (f *fakeCFAPI) on(method, pathSuffix string, respond http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.routes = append(f.routes, fakeCFRoute{method: method, pathSuffix: pathSuffix, respond: respond})
}

// called reports whether any request matched method and pathSuffix.
func (f *fakeCFAPI) called(method, pathSuffix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, call := range f.calls {
		gotMethod, gotPath, _ := strings.Cut(call, " ")
		if gotMethod == method && strings.HasSuffix(gotPath, pathSuffix) {
			return true
		}
	}

	return false
}

// provider returns a CloudflareProvider whose management client talks to f.
func (f *fakeCFAPI) provider() *CloudflareProvider {
	f.t.Helper()

	srv := httptest.NewServer(f)
	f.t.Cleanup(srv.Close)

	prov := newOfflineCFTestProvider()
	prov.cf = cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)

	return prov
}

// newOfflineCFTestProvider returns a provider with no API client, for code
// paths that never reach the network.
func newOfflineCFTestProvider() *CloudflareProvider {
	return &CloudflareProvider{
		log:                 shared.PackageLogger("test", ""),
		cf:                  nil,
		cfUpload:            nil,
		r2s3:                nil,
		accountID:           fakeCFAccountID,
		workersSubdomain:    "",
		apiToken:            "",
		apiTokenID:          "",
		r2AccessKey:         "",
		r2SecretKey:         "",
		r2ParentKeyID:       "",
		environment:         "",
		provisioned:         nil,
		consumersWired:      false,
		bundleSizeKB:        0,
		bundleGzipKB:        0,
		assetsCompletionJWT: "",
		assetsBasePath:      "",
		canaryPercent:       0,
		pendingRelease:      nil,
		fullAssetSync:       false,
		stubSmokePaths:      nil,
		pendingSecrets:      nil,

		staleSecretsChecked:  false,
		staleSecretsToDelete: nil,
		readOnly:             nil,
	}
}

// useTempStateDir points the relative cf-state path at a fresh temp dir and
// keys state encryption by the provider's API token.
func useTempStateDir(t *testing.T) {
	t.Helper()
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())
}

// writeFakeCFResult writes a successful Cloudflare v4 envelope. List
// endpoints read result_info for paging; object endpoints ignore it.
func writeFakeCFResult(t *testing.T, writer http.ResponseWriter, result any) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")

	err := json.NewEncoder(writer).Encode(map[string]any{
		"success": true, "errors": []any{}, "messages": []any{}, "result": result,
		"result_info": map[string]int{"page": 1, "per_page": 100, "count": 1, "total_count": 1},
	})
	if err != nil {
		t.Errorf("encode fake Cloudflare response: %v", err)
	}
}

// writeFakeCFError writes a failed Cloudflare v4 envelope with status and
// the generic error code 10000.
func writeFakeCFError(t *testing.T, writer http.ResponseWriter, status int, message string) {
	t.Helper()
	writeFakeCFErrorWithCode(t, writer, status, 10000, message)
}

// writeFakeCFErrorWithCode writes a failed envelope carrying a specific
// Cloudflare error code (e.g. 11004 for "queue already has a consumer").
func writeFakeCFErrorWithCode(t *testing.T, writer http.ResponseWriter, status, code int, message string) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)

	err := json.NewEncoder(writer).Encode(map[string]any{
		"success": false, "messages": []any{}, "result": nil,
		"errors": []map[string]any{{"code": code, "message": message}},
	})
	if err != nil {
		t.Errorf("encode fake Cloudflare error: %v", err)
	}
}

// isFirstListPage reports whether req asks for the first page of a list. The
// SDK's auto-pagers keep asking for pages until one comes back empty.
func isFirstListPage(req *http.Request) bool {
	page := req.URL.Query().Get("page")

	return page == "" || page == "1"
}

// decodeFakeCFBody decodes a JSON request body into dst.
func decodeFakeCFBody(t *testing.T, req *http.Request, dst any) {
	t.Helper()

	err := json.NewDecoder(req.Body).Decode(dst)
	if err != nil {
		t.Errorf("decode request body for %s %s: %v", req.Method, req.URL.Path, err)
	}
}
