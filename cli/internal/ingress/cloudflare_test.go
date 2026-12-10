package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/option"
)

// cfServer is the Cloudflare v4 API for monitors, pools and load balancers,
// in memory, recording every request the SDK makes. It answers like the
// real API: a JSON envelope with Content-Type application/json (the SDK
// refuses a response without it).
type cfServer struct {
	t     *testing.T
	mu    sync.Mutex
	store map[string]map[string]map[string]any // collection -> id -> object.
	log   []string
	n     int
}

func newCFServer(t *testing.T) *cfServer {
	t.Helper()

	return &cfServer{t: t, mu: sync.Mutex{}, store: map[string]map[string]map[string]any{}, log: nil, n: 0}
}

// route splits a request path into the collection and the id.
func route(path string) (collection, id string, ok bool) {
	parts := strings.Split(strings.Trim(path, "/"), "/")

	switch {
	case len(parts) >= 4 && parts[0] == "accounts" && parts[1] == "acc1" && parts[2] == "load_balancers":
		if len(parts) == 5 {
			id = parts[4]
		}

		return parts[3], id, true
	case len(parts) == 1 && parts[0] == "zones":
		return "zones", "", true
	case len(parts) == 2 && parts[0] == "zones":
		return "zones", parts[1], true
	case len(parts) >= 3 && parts[0] == "zones" && parts[1] == "zone1" && parts[2] == "load_balancers":
		if len(parts) == 4 {
			id = parts[3]
		}

		return "lbs", id, true
	default:
		return "", "", false
	}
}

func (s *cfServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	writer.Header().Set("Content-Type", "application/json")

	if request.Header.Get("Authorization") != "Bearer test-token" {
		s.write(writer, http.StatusUnauthorized,
			`{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`)

		return
	}

	body, err := io.ReadAll(request.Body)
	s.check(err)
	s.log = append(s.log, request.Method+" "+request.URL.Path+" "+string(body))

	coll, objectID, ok := route(request.URL.Path)
	if !ok {
		s.write(writer, http.StatusNotFound, `{"success":false,"errors":[{"code":7003,"message":"No route for that URI"}]}`)

		return
	}

	if s.store[coll] == nil {
		s.store[coll] = map[string]map[string]any{}
	}

	var (
		result any
		status int
	)

	if coll == "zones" {
		result, status = s.zones(request.URL.Query().Get("name"), objectID)
	} else {
		result, status = s.serve(request.Method, coll, objectID, body)
	}

	envelope, err := json.Marshal(map[string]any{"success": true, "errors": []any{}, "messages": []any{}, "result": result})
	s.check(err)
	s.write(writer, status, string(envelope))
}

// zones is the account's one zone, example.com (id zone1): listed by exact
// name, or read by id.
func (*cfServer) zones(name, zoneID string) (result any, status int) {
	zone := map[string]any{"id": "zone1", "name": "example.com"}

	switch {
	case zoneID == "zone1":
		return zone, http.StatusOK
	case zoneID != "":
		return nil, http.StatusNotFound
	case name == "example.com":
		return []any{zone}, http.StatusOK
	default:
		return []any{}, http.StatusOK
	}
}

// serve applies one request to the store and returns the result.
func (s *cfServer) serve(method, coll, objectID string, body []byte) (result any, status int) {
	switch {
	case method == http.MethodGet && objectID == "":
		list := make([]any, 0, len(s.store[coll]))
		for _, object := range s.store[coll] {
			list = append(list, object)
		}

		return list, http.StatusOK
	case method == http.MethodPost && objectID == "":
		var object map[string]any

		s.check(json.Unmarshal(body, &object))
		s.n++
		object["id"] = fmt.Sprintf("%s-%d", coll, s.n)
		s.store[coll][fmt.Sprint(object["id"])] = object

		return object, http.StatusOK
	case method == http.MethodPatch && objectID != "":
		object := s.store[coll][objectID]

		var patch map[string]any

		s.check(json.Unmarshal(body, &patch))
		maps.Copy(object, patch)

		return object, http.StatusOK
	default:
		return nil, http.StatusMethodNotAllowed
	}
}

// check reports a failure of the fake itself.
func (s *cfServer) check(err error) {
	if err != nil {
		s.t.Errorf("fake Cloudflare: %v", err)
	}
}

// write sends a raw JSON body.
func (s *cfServer) write(writer http.ResponseWriter, status int, body string) {
	writer.WriteHeader(status)

	_, err := io.WriteString(writer, body)
	s.check(err)
}

func TestCloudflareAdapterAgainstTheAPI(t *testing.T) {
	fakeAPI := newCFServer(t)
	srv := httptest.NewServer(fakeAPI)

	defer srv.Close()

	api := NewCloudflare("test-token", "acc1", "zone1", option.WithBaseURL(srv.URL+"/"))
	ctx := context.Background()

	want := &Desired{
		App: "shop", Hostname: "shop.example.com", HealthPath: "/api/health", Affinity: "cookie", Zone: "example.com",
		Servers: []Origin{{Name: "web-01", Address: "203.0.113.1", Enabled: false}, {Name: "web-02", Address: "203.0.113.2", Enabled: false}},
	}

	_, err := Reconcile(ctx, api, want, false)
	if err != nil {
		t.Fatalf("reconcile: %v\n%s", err, strings.Join(fakeAPI.log, "\n"))
	}

	// The requests Cloudflare would see, in order.
	requests := []string{
		`GET /accounts/acc1/load_balancers/monitors`,
		`POST /accounts/acc1/load_balancers/monitors {`,
		`GET /accounts/acc1/load_balancers/pools`,
		`POST /accounts/acc1/load_balancers/pools {`,
		`GET /zones/zone1/load_balancers`,
		`POST /zones/zone1/load_balancers {`,
	}
	if len(fakeAPI.log) != len(requests) {
		t.Fatalf("requests:\n%s", strings.Join(fakeAPI.log, "\n"))
	}

	for i, prefix := range requests {
		if !strings.HasPrefix(fakeAPI.log[i], prefix) {
			t.Errorf("request %d = %q, want prefix %q", i, fakeAPI.log[i], prefix)
		}
	}

	checkBody(t, "monitor", fakeAPI.log[1], `"type":"https"`, `"path":"/api/health"`, `"header":{"Host":["shop.example.com"]}`,
		`"expected_codes":"2xx"`, `"allow_insecure":false`, `"probe_zone":"example.com"`, `"description":"nextdeploy:shop"`)
	checkBody(t, "pool", fakeAPI.log[3], `"name":"nextdeploy-shop"`, `"monitor":"monitors-1"`,
		`{"address":"203.0.113.1","enabled":true,"name":"web-01","weight":1}`)
	checkBody(t, "load balancer", fakeAPI.log[5], `"name":"shop.example.com"`, `"default_pools":["pools-2"]`,
		`"fallback_pool":"pools-2"`, `"proxied":true`, `"session_affinity":"cookie"`, `"steering_policy":"off"`)

	// A second run reads everything back through the SDK and changes nothing.
	fakeAPI.log = nil

	changes, err := Reconcile(ctx, api, want, false)
	if err != nil || len(changes) != 0 {
		t.Fatalf("second run: %v %+v\n%s", err, changes, strings.Join(fakeAPI.log, "\n"))
	}

	// Drain is one PATCH of the pool with web-02 disabled and web-01 kept.
	fakeAPI.log = nil

	err = SetServerEnabled(ctx, api, "shop", "web-02", false)
	if err != nil {
		t.Fatal(err)
	}

	last := fakeAPI.log[len(fakeAPI.log)-1]
	if !strings.HasPrefix(last, "PATCH /accounts/acc1/load_balancers/pools/pools-2 ") ||
		!strings.Contains(last, `"enabled":false,"name":"web-02"`) || !strings.Contains(last, `"enabled":true,"name":"web-01"`) {
		t.Errorf("drain request: %s", last)
	}
}

// The zone is found through the API, walking up from the hostname, and the
// zone id given explicitly is only read back for its name.
func TestCloudflareAdapterResolvesTheZone(t *testing.T) {
	fake := newCFServer(t)
	srv := httptest.NewServer(fake)

	defer srv.Close()

	api := NewCloudflare("test-token", "acc1", "", option.WithBaseURL(srv.URL+"/"))

	zone, err := ResolveZone(context.Background(), api, "shop.example.com", "")
	if err != nil || zone.ID != "zone1" || zone.Name != "example.com" {
		t.Fatalf("zone %+v, err %v\n%s", zone, err, strings.Join(fake.log, "\n"))
	}

	if len(fake.log) != 2 || !strings.HasPrefix(fake.log[0], "GET /zones ") {
		t.Errorf("requests:\n%s", strings.Join(fake.log, "\n"))
	}

	zone, err = ResolveZone(context.Background(), api, "shop.example.com", "zone1")
	if err != nil || zone.Name != "example.com" || !strings.HasPrefix(fake.log[len(fake.log)-1], "GET /zones/zone1") {
		t.Errorf("explicit zone: %+v %v", zone, err)
	}

	_, err = ResolveZone(context.Background(), api, "shop.other.org", "")
	if !errors.Is(err, ErrNoZone) {
		t.Errorf("unknown domain: %v", err)
	}
}

func checkBody(t *testing.T, what, request string, fragments ...string) {
	t.Helper()

	for _, fragment := range fragments {
		if !strings.Contains(request, fragment) {
			t.Errorf("%s body missing %s: %s", what, fragment, request)
		}
	}
}

func TestCloudflareAdapterSurfacesAPIErrors(t *testing.T) {
	srv := httptest.NewServer(newCFServer(t))
	defer srv.Close()

	api := NewCloudflare("wrong-token", "acc1", "zone1", option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))
	d := &Desired{
		App: "a", Hostname: "a.example.com", HealthPath: "/", Affinity: "", Zone: "example.com",
		Servers: []Origin{{Name: "w", Address: "192.0.2.1", Enabled: false}},
	}

	_, err := Reconcile(context.Background(), api, d, false)
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "find monitor") {
		t.Fatalf("want a 401 from find monitor, got %v", err)
	}
}

// TestCloudflareAdapterUpdatesWhatDrifted starts with no zone id (as
// `ingress apply` does before ResolveZone), points the adapter at the
// resolved zone, and then fixes a monitor, a pool and a load balancer that
// drifted, skipping another app's resources in the same account.
func TestCloudflareAdapterUpdatesWhatDrifted(t *testing.T) {
	fakeAPI := newCFServer(t)
	srv := httptest.NewServer(fakeAPI)

	defer srv.Close()

	api := NewCloudflare("test-token", "acc1", "", option.WithBaseURL(srv.URL+"/"))
	ctx := context.Background()

	zone, err := ResolveZone(ctx, api, "shop.example.com", "")
	if err != nil {
		t.Fatal(err)
	}

	api.UseZone(zone.ID)

	// Another app's resources come first in every listing's store.
	other := &Desired{
		App: "blog", Hostname: "blog.example.com", HealthPath: "/", Affinity: "", Zone: "example.com",
		Servers: []Origin{{Name: "web-09", Address: "203.0.113.9", Enabled: false}},
	}

	_, err = Reconcile(ctx, api, other, false)
	if err != nil {
		t.Fatalf("reconcile blog: %v\n%s", err, strings.Join(fakeAPI.log, "\n"))
	}

	want := &Desired{
		App: "shop", Hostname: "shop.example.com", HealthPath: "/api/health", Affinity: "cookie", Zone: "example.com",
		Servers: []Origin{{Name: "web-01", Address: "203.0.113.1", Enabled: false}},
	}

	_, err = Reconcile(ctx, api, want, false)
	if err != nil {
		t.Fatalf("reconcile shop: %v\n%s", err, strings.Join(fakeAPI.log, "\n"))
	}

	// Someone turned certificate checks off by hand; the app's health path
	// and affinity changed in nextdeploy.yml.
	fakeAPI.mu.Lock()
	for _, monitor := range fakeAPI.store["monitors"] {
		if monitor["description"] == "nextdeploy:shop" {
			monitor["allow_insecure"] = true
		}
	}

	fakeAPI.log = nil
	fakeAPI.mu.Unlock()

	want.HealthPath = "/healthz"
	want.Affinity = ""

	changes, err := Reconcile(ctx, api, want, false)
	if err != nil {
		t.Fatalf("drift: %v\n%s", err, strings.Join(fakeAPI.log, "\n"))
	}

	if len(changes) != 2 {
		t.Errorf("changes = %+v, want the monitor and the load balancer updated", changes)
	}

	var monitorPatch, lbPatch string

	for _, request := range fakeAPI.log {
		switch {
		case strings.HasPrefix(request, "PATCH /accounts/acc1/load_balancers/monitors/"):
			monitorPatch = request
		case strings.HasPrefix(request, "PATCH /zones/zone1/load_balancers/"):
			lbPatch = request
		case strings.HasPrefix(request, "PATCH ") || strings.HasPrefix(request, "POST "):
			t.Errorf("unexpected write: %s", request)
		default:
			// Reads are expected: every resource is looked up first.
		}
	}

	checkBody(t, "monitor patch", monitorPatch, `"path":"/healthz"`, `"header":{"Host":["shop.example.com"]}`,
		`"allow_insecure":false`, `"probe_zone":"example.com"`)
	checkBody(t, "load balancer patch", lbPatch, `"proxied":true`, `"session_affinity":"none"`, `"fallback_pool":"pools-`)

	// Fixed: a further run is a no-op.
	changes, err = Reconcile(ctx, api, want, false)
	if err != nil || len(changes) != 0 {
		t.Fatalf("after the fix: %v %+v", err, changes)
	}
}

// errOnly drops a call's result and keeps its error.
func errOnly[T any](_ T, err error) error { return err }

// TestCloudflareAdapterWrapsEveryCallError checks each adapter call returns
// the API's error marked as Cloudflare's, never a zero value as success.
func TestCloudflareAdapterWrapsEveryCallError(t *testing.T) {
	srv := httptest.NewServer(newCFServer(t))
	defer srv.Close()

	api := NewCloudflare("wrong-token", "acc1", "zone1", option.WithBaseURL(srv.URL+"/"), option.WithMaxRetries(0))
	ctx := context.Background()
	monitor := &Monitor{ID: "m1", Description: "nextdeploy:a", Path: "/", Host: "a.example.com", ProbeZone: "example.com"}
	pool := &Pool{ID: "p1", Name: "nextdeploy-a", MonitorID: "m1", Origins: nil}
	balancer := &LB{ID: "l1", Name: "a.example.com", PoolID: "p1", Proxied: true, Affinity: "none"}

	calls := map[string]func() error{
		"UpdateMonitor": func() error { return api.UpdateMonitor(ctx, monitor) },
		"CreateMonitor": func() error { return errOnly(api.CreateMonitor(ctx, monitor)) },
		"GetZone":       func() error { return errOnly(api.GetZone(ctx, "zone1")) },
		"FindZone":      func() error { return errOnly(api.FindZone(ctx, "example.com")) },
		"FindPool":      func() error { return errOnly(api.FindPool(ctx, pool.Name)) },
		"CreatePool":    func() error { return errOnly(api.CreatePool(ctx, pool)) },
		"UpdatePool":    func() error { return api.UpdatePool(ctx, pool) },
		"FindLB":        func() error { return errOnly(api.FindLB(ctx, balancer.Name)) },
		"CreateLB":      func() error { return errOnly(api.CreateLB(ctx, balancer)) },
		"UpdateLB":      func() error { return api.UpdateLB(ctx, balancer) },
	}

	for name, call := range calls {
		err := call()
		if err == nil || !strings.HasPrefix(err.Error(), "cloudflare: ") || !strings.Contains(err.Error(), "401") ||
			errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want the wrapped 401", name, err)
		}
	}
}
