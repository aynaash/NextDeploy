package cloudflare

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/shared/config"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"
)

const kvNamespacesPathSuffix = "/storage/kv/namespaces"

// kvMock serves the KV namespace list/create endpoints and records creations.
type kvMock struct {
	mu       sync.Mutex
	existing []map[string]string // {id,title} returned by list page 1.
	created  []string            // titles POSTed to the create endpoint.
}

func (m *kvMock) handler(t *testing.T) http.HandlerFunc {
	t.Helper()

	return func(writer http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, kvNamespacesPathSuffix):
			result := []map[string]string{}
			if isFirstListPage(req) {
				result = m.existing
			}

			writeFakeCFResult(t, writer, result)
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, kvNamespacesPathSuffix):
			var body struct {
				Title string `json:"title"`
			}

			decodeFakeCFBody(t, req, &body)

			m.mu.Lock()
			m.created = append(m.created, body.Title)
			m.mu.Unlock()
			writeFakeCFResult(t, writer, map[string]string{"id": "new-ns-id", "title": body.Title})
		default:
			writeFakeCFError(t, writer, http.StatusNotFound, "unexpected: "+req.Method+" "+req.URL.Path)
		}
	}
}

func newKVMock(existing []map[string]string) *kvMock {
	return &kvMock{mu: sync.Mutex{}, existing: existing, created: nil}
}

func newKVTestProvider(t *testing.T, mock *kvMock) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(mock.handler(t))
	t.Cleanup(srv.Close)

	prov := newOfflineCFTestProvider()
	prov.cf = cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)

	return prov
}

func kvTestResource(name string) config.CFKVResource {
	return config.CFKVResource{Name: name, Binding: "", Shared: false, Protect: false}
}

// cfConfigWithKVBinding returns a Cloudflare block with a single KV binding.
func cfConfigWithKVBinding(name, namespaceID, ref string) *config.CloudflareConfig {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.KV = []config.CFKVBinding{{Name: name, NamespaceID: namespaceID, IDAlias: "", Ref: ref}}

	return cfBlock
}

func TestEnsureKVNamespace_CreatesWhenMissing(t *testing.T) {
	mock := newKVMock(nil)
	prov := newKVTestProvider(t, mock)
	prov.provisioned = newResourceMap()

	namespaceID, err := prov.ensureKVNamespace(context.Background(), "app-rate-limit")
	if err != nil {
		t.Fatalf("ensureKVNamespace: %v", err)
	}

	if namespaceID != "new-ns-id" {
		t.Errorf("got id %q, want new-ns-id", namespaceID)
	}

	if len(mock.created) != 1 || mock.created[0] != "app-rate-limit" {
		t.Errorf("expected create for app-rate-limit, got %v", mock.created)
	}

	if !prov.provisioned.created["kv:app-rate-limit"] {
		t.Error("create was not recorded with markCreated")
	}
}

func TestEnsureKVNamespace_ReusesExisting(t *testing.T) {
	mock := newKVMock([]map[string]string{
		{"id": "other", "title": "something-else"},
		{"id": "mine", "title": "app-rate-limit"},
	})
	prov := newKVTestProvider(t, mock)

	namespaceID, err := prov.ensureKVNamespace(context.Background(), "app-rate-limit")
	if err != nil {
		t.Fatalf("ensureKVNamespace: %v", err)
	}

	if namespaceID != "mine" {
		t.Errorf("got %q, want mine", namespaceID)
	}

	if len(mock.created) != 0 {
		t.Errorf("should not create when namespace exists, got %v", mock.created)
	}
}

func TestEnsureKVNamespace_Errors(t *testing.T) {
	t.Run("list fails", func(t *testing.T) {
		api := newFakeCFAPI(t)
		api.on(http.MethodGet, kvNamespacesPathSuffix, func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFError(t, writer, http.StatusForbidden, "denied")
		})

		_, err := api.provider().ensureKVNamespace(context.Background(), "rl")
		if err == nil || !strings.Contains(err.Error(), "list kv namespaces") {
			t.Fatalf("got %v, want list error", err)
		}
	})

	t.Run("create fails", func(t *testing.T) {
		api := newFakeCFAPI(t)
		api.on(http.MethodGet, kvNamespacesPathSuffix, func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFResult(t, writer, []any{})
		})
		api.on(http.MethodPost, kvNamespacesPathSuffix, func(writer http.ResponseWriter, _ *http.Request) {
			writeFakeCFError(t, writer, http.StatusBadRequest, "quota")
		})

		_, err := api.provider().ensureKVNamespace(context.Background(), "rl")
		if err == nil || !strings.Contains(err.Error(), `create kv namespace "rl"`) {
			t.Fatalf("got %v, want create error", err)
		}
	})
}

func TestFindKVNamespaceID_Absent(t *testing.T) {
	prov := newKVTestProvider(t, newKVMock(nil))

	namespaceID, err := prov.findKVNamespaceID(context.Background(), "nope")
	if err != nil {
		t.Fatalf("findKVNamespaceID: %v", err)
	}

	if namespaceID != "" {
		t.Errorf("got %q, want empty", namespaceID)
	}
}

func TestPlanKV(t *testing.T) {
	create := newKVTestProvider(t, newKVMock(nil))

	item, err := create.planKV(context.Background(), kvTestResource("rl"))
	if err != nil {
		t.Fatal(err)
	}

	if item.Action != PlanCreate || item.Kind != "kv" {
		t.Errorf("got %+v, want create/kv", item)
	}

	exists := newKVTestProvider(t, newKVMock([]map[string]string{{"id": "x", "title": "rl"}}))

	item, err = exists.planKV(context.Background(), kvTestResource("rl"))
	if err != nil {
		t.Fatal(err)
	}

	if item.Action != PlanNoOp {
		t.Errorf("got %v, want no-op", item.Action)
	}

	_, err = create.planKV(context.Background(), kvTestResource(""))
	if err == nil {
		t.Error("expected name-required error")
	}
}

// --- binding ref resolution (no network) ------------------------------------.

func TestBuildScriptMetadata_KVRefResolved(t *testing.T) {
	resolver := func(kind, name string) (string, bool) {
		if kind == "kv" && name == "app-rl" {
			return "ns-uuid-1", true
		}

		return "", false
	}

	meta, err := buildScriptMetadata(cfConfigWithKVBinding("RATE_LIMIT", "", "app-rl"), "bucket", "worker.mjs", resolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw := mustJSON(t, meta)
	if !strings.Contains(raw, `"namespace_id":"ns-uuid-1"`) {
		t.Errorf("KV ref→id resolution missing:\n%s", raw)
	}
}

func TestBuildScriptMetadata_KVExplicitIDStillWorks(t *testing.T) {
	cfBlock := cfConfigWithKVBinding("CACHE", "explicit-id", "")

	meta, err := buildScriptMetadata(cfBlock, "bucket", "worker.mjs", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	if !strings.Contains(mustJSON(t, meta), `"namespace_id":"explicit-id"`) {
		t.Error("explicit KV id lost")
	}
}

func TestBuildScriptMetadata_KVMissingIDAndRefErrors(t *testing.T) {
	_, err := buildScriptMetadata(cfConfigWithKVBinding("CACHE", "", ""), "bucket", "worker.mjs", noResolver, nil)
	if err == nil || !strings.Contains(err.Error(), "namespace_id or ref required") {
		t.Fatalf("expected namespace_id-or-ref error, got %v", err)
	}
}

func TestBuildScriptMetadata_KVUnresolvedRefErrors(t *testing.T) {
	_, err := buildScriptMetadata(cfConfigWithKVBinding("CACHE", "", "missing"), "bucket", "worker.mjs", noResolver, nil)
	if err == nil || !strings.Contains(err.Error(), `ref "missing" not found`) {
		t.Fatalf("expected unresolved-ref error, got %v", err)
	}
}
