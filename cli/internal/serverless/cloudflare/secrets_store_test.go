package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// secretsStoreFake serves the Secrets Store endpoints with switchable
// failures. stores maps store name → ID.
type secretsStoreFake struct {
	mu           sync.Mutex
	stores       map[string]string
	listStatus   int // non-zero: list fails with this status.
	createStatus int // non-zero: create fails with this status.
	syncStatus   int // non-zero: secret upsert fails with this status.
	deleteStatus int // non-zero: delete fails with this status.
	created      []string
	synced       []secretsStoreSecret
	deleted      []string
}

func newSecretsStoreFake(stores map[string]string) *secretsStoreFake {
	return &secretsStoreFake{
		mu:           sync.Mutex{},
		stores:       stores,
		listStatus:   0,
		createStatus: 0,
		syncStatus:   0,
		deleteStatus: 0,
		created:      nil,
		synced:       nil,
		deleted:      nil,
	}
}

func (f *secretsStoreFake) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path := req.URL.Path

	switch {
	case strings.HasSuffix(path, "/secrets_store/stores") && req.Method == http.MethodGet:
		f.serveList(writer, req)
	case strings.HasSuffix(path, "/secrets_store/stores") && req.Method == http.MethodPost:
		f.serveCreate(writer, req)
	case strings.HasSuffix(path, "/secrets") && req.Method == http.MethodPost:
		f.serveSync(writer, req)
	case strings.Contains(path, "/secrets_store/stores/") && req.Method == http.MethodDelete:
		if f.deleteStatus != 0 {
			writeApplySliceJSON(writer, f.deleteStatus, applySliceErrorEnvelope(f.deleteStatus, "delete failed"))

			return
		}

		f.deleted = append(f.deleted, path[strings.LastIndex(path, "/")+1:])

		writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{}))
	default:
		writeApplySliceJSON(writer, http.StatusNotFound, applySliceErrorEnvelope(7003, "no route"))
	}
}

// serveList pages like the real API: one store per page here, sorted by
// name, and an empty page past the end.
func (f *secretsStoreFake) serveList(writer http.ResponseWriter, req *http.Request) {
	if f.listStatus != 0 {
		writeApplySliceJSON(writer, f.listStatus, applySliceErrorEnvelope(f.listStatus, "list failed"))

		return
	}

	names := slices.Sorted(maps.Keys(f.stores))

	page, err := strconv.Atoi(req.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}

	list := []map[string]string{}
	if page <= len(names) {
		list = append(list, map[string]string{"id": f.stores[names[page-1]], "name": names[page-1]})
	}

	writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(list))
}

func (f *secretsStoreFake) serveCreate(writer http.ResponseWriter, req *http.Request) {
	if f.createStatus != 0 {
		writeApplySliceJSON(writer, f.createStatus, applySliceErrorEnvelope(f.createStatus, "create failed"))

		return
	}

	var body secretsStoreCreateRequest

	err := json.NewDecoder(req.Body).Decode(&body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	f.created = append(f.created, body.Name)

	writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]string{"id": "store-new"}))
}

func (f *secretsStoreFake) serveSync(writer http.ResponseWriter, req *http.Request) {
	if f.syncStatus != 0 {
		writeApplySliceJSON(writer, f.syncStatus, applySliceErrorEnvelope(f.syncStatus, "sync failed"))

		return
	}

	var batch []secretsStoreSecret

	err := json.NewDecoder(req.Body).Decode(&batch)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	f.synced = append(f.synced, batch...)

	writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope([]any{}))
}

func (f *secretsStoreFake) snapshot() (created []string, synced []secretsStoreSecret, deleted []string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.created...),
		append([]secretsStoreSecret(nil), f.synced...),
		append([]string(nil), f.deleted...)
}

// secretsStoreDecl is a CFSecretsStoreResource with every field spelled out.
func secretsStoreDecl(name string, secrets map[string]string) config.CFSecretsStoreResource {
	return config.CFSecretsStoreResource{Name: name, Secrets: secrets, Shared: false}
}

// isolateSecretsStoreTest runs the test from an empty temp project with an
// empty HOME, so local secret loading sees nothing from the real machine.
func isolateSecretsStoreTest(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
}

func TestFindSecretsStoreID(t *testing.T) {
	cases := []struct {
		name       string
		stores     map[string]string
		listStatus int
		want       string
		wantErr    bool
	}{
		{"match", map[string]string{"app-secrets": "s-1", "other": "s-2"}, 0, "s-1", false},
		{"match past the first page", map[string]string{"a-first": "s-0", "app-secrets": "s-1"}, 0, "s-1", false},
		{"no match", map[string]string{"other": "s-2"}, 0, "", false},
		{"not found means none", nil, http.StatusNotFound, "", false},
		{"other errors propagate", nil, http.StatusForbidden, "", true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newSecretsStoreFake(testCase.stores)
			fake.listStatus = testCase.listStatus
			provider := newApplySliceServerProvider(t, fake)

			got, err := provider.findSecretsStoreID(context.Background(), "app-secrets")
			if testCase.wantErr {
				if err == nil || !strings.Contains(err.Error(), "secrets_store/stores") {
					t.Fatalf("expected a wrapped list error, got %v", err)
				}

				return
			}

			if err != nil || got != testCase.want {
				t.Fatalf("got %q, %v; want %q", got, err, testCase.want)
			}
		})
	}
}

func TestPlanSecretsStore(t *testing.T) {
	secrets := map[string]string{"stripe": "STRIPE_KEY"}
	cases := []struct {
		name       string
		stores     map[string]string
		decl       config.CFSecretsStoreResource
		wantAction PlanAction
		wantDetail string
	}{
		{"missing store", nil, secretsStoreDecl("app-secrets", secrets), PlanCreate, "1 secret(s) synced"},
		{"existing store with secrets", map[string]string{"app-secrets": "s-1"}, secretsStoreDecl("app-secrets", secrets), PlanUpdate, "1 secret(s) synced"},
		{"existing store without secrets", map[string]string{"app-secrets": "s-1"}, secretsStoreDecl("app-secrets", nil), PlanNoOp, ""},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			provider := newApplySliceServerProvider(t, newSecretsStoreFake(testCase.stores))

			item, err := provider.planSecretsStore(context.Background(), testCase.decl)
			if err != nil {
				t.Fatalf("planSecretsStore: %v", err)
			}

			if item.Kind != secretsStoreKind || item.Name != "app-secrets" ||
				item.Action != testCase.wantAction || item.Detail != testCase.wantDetail {
				t.Fatalf("got %+v, want %s %q", item, testCase.wantAction, testCase.wantDetail)
			}
		})
	}
}

func TestPlanSecretsStore_Errors(t *testing.T) {
	provider := newApplySliceServerProvider(t, newSecretsStoreFake(nil))

	_, err := provider.planSecretsStore(context.Background(), secretsStoreDecl("  ", nil))
	if !errors.Is(err, errSecretsStoreNameRequired) {
		t.Fatalf("expected errSecretsStoreNameRequired, got %v", err)
	}

	fake := newSecretsStoreFake(nil)
	fake.listStatus = http.StatusInternalServerError

	_, err = newApplySliceServerProvider(t, fake).planSecretsStore(context.Background(), secretsStoreDecl("app-secrets", nil))
	if err == nil || !strings.Contains(err.Error(), `plan secrets_store "app-secrets"`) {
		t.Fatalf("expected a wrapped plan error, got %v", err)
	}
}

func TestEnsureSecretsStore_CreatesStoreAndSyncsFromEnv(t *testing.T) {
	isolateSecretsStoreTest(t)
	t.Setenv("W17_STRIPE_KEY", "  sk_live_123  ")

	fake := newSecretsStoreFake(nil)
	provider := newApplySliceServerProvider(t, fake)
	provider.provisioned = newResourceMap()

	storeID, err := provider.ensureSecretsStore(context.Background(), new(config.NextDeployConfig),
		secretsStoreDecl("app-secrets", map[string]string{"stripe": "W17_STRIPE_KEY"}))
	if err != nil {
		t.Fatalf("ensureSecretsStore: %v", err)
	}

	if storeID != "store-new" {
		t.Fatalf("got %q, want store-new", storeID)
	}

	created, synced, _ := fake.snapshot()
	if len(created) != 1 || created[0] != "app-secrets" {
		t.Fatalf("expected app-secrets to be created, got %v", created)
	}

	if len(synced) != 1 || synced[0].Name != "stripe" || synced[0].Value != "sk_live_123" ||
		len(synced[0].Scopes) != 1 || synced[0].Scopes[0] != "workers" {
		t.Fatalf("unexpected synced secrets: %+v", synced)
	}

	if !provider.provisioned.created["secrets_store:app-secrets"] {
		t.Fatal("a created store must be marked as created this run")
	}
}

func TestEnsureSecretsStore_ExistingStoreFallsBackToDotEnv(t *testing.T) {
	isolateSecretsStoreTest(t)
	t.Setenv("W17_DB_PASSWORD", "")

	err := os.WriteFile(".env", []byte("W17_DB_PASSWORD=from-dotenv\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	fake := newSecretsStoreFake(map[string]string{"app-secrets": "s-1"})
	provider := newApplySliceServerProvider(t, fake)

	storeID, err := provider.ensureSecretsStore(context.Background(), new(config.NextDeployConfig),
		secretsStoreDecl("app-secrets", map[string]string{"db": "W17_DB_PASSWORD"}))
	if err != nil {
		t.Fatalf("ensureSecretsStore: %v", err)
	}

	created, synced, _ := fake.snapshot()
	if storeID != "s-1" || len(created) != 0 {
		t.Fatalf("existing store must be reused: id=%q created=%v", storeID, created)
	}

	if len(synced) != 1 || synced[0].Value != "from-dotenv" {
		t.Fatalf("expected the .env value to be synced, got %+v", synced)
	}
}

func TestEnsureSecretsStore_NoSecretsSkipsSync(t *testing.T) {
	fake := newSecretsStoreFake(map[string]string{"app-secrets": "s-1"})
	provider := newApplySliceServerProvider(t, fake)

	storeID, err := provider.ensureSecretsStore(context.Background(), new(config.NextDeployConfig),
		secretsStoreDecl("app-secrets", nil))
	if err != nil || storeID != "s-1" {
		t.Fatalf("got %q, %v; want s-1", storeID, err)
	}

	if _, synced, _ := fake.snapshot(); len(synced) != 0 {
		t.Fatalf("nothing to sync, got %+v", synced)
	}
}

func TestEnsureSecretsStore_Errors(t *testing.T) {
	isolateSecretsStoreTest(t)
	t.Setenv("W17_PRESENT", "value")
	t.Setenv("W17_EMPTY", "")

	present := map[string]string{"s": "W17_PRESENT"}
	cases := []struct {
		name      string
		decl      config.CFSecretsStoreResource
		configure func(fake *secretsStoreFake)
		wantErr   string
		sentinel  error
	}{
		{"blank name", secretsStoreDecl("", present), func(*secretsStoreFake) {}, "name is required", errSecretsStoreNameRequired},
		{
			"list fails", secretsStoreDecl("app-secrets", present),
			func(fake *secretsStoreFake) { fake.listStatus = http.StatusForbidden },
			"list secrets_store stores", nil,
		},
		{
			"create fails", secretsStoreDecl("app-secrets", present),
			func(fake *secretsStoreFake) { fake.createStatus = http.StatusBadRequest },
			`create secrets_store "app-secrets"`, nil,
		},
		{
			"empty secret", secretsStoreDecl("app-secrets", map[string]string{"s": "W17_EMPTY"}),
			func(*secretsStoreFake) {},
			`secrets_store "app-secrets" secret "s": env var W17_EMPTY is empty`, errSecretsStoreSecretEmpty,
		},
		{
			"sync fails", secretsStoreDecl("app-secrets", present),
			func(fake *secretsStoreFake) { fake.syncStatus = http.StatusInternalServerError },
			`sync secrets to store "app-secrets"`, nil,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			fake := newSecretsStoreFake(nil)
			testCase.configure(fake)
			provider := newApplySliceServerProvider(t, fake)

			_, err := provider.ensureSecretsStore(context.Background(), new(config.NextDeployConfig), testCase.decl)
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("expected error containing %q, got %v", testCase.wantErr, err)
			}

			if testCase.sentinel != nil && !errors.Is(err, testCase.sentinel) {
				t.Fatalf("expected errors.Is(err, %v), got %v", testCase.sentinel, err)
			}
		})
	}
}

func TestSecretsStoreBatch_BrokenLocalSourcesStillUseEnv(t *testing.T) {
	isolateSecretsStoreTest(t)
	t.Setenv("W17_TOKEN", "from-env")

	cfg := new(config.NextDeployConfig)
	cfg.Secrets.Files = []config.SecretFile{{Path: "missing-secrets.env", Secret: ""}}

	provider := newApplySliceProvider(nil, "")
	decl := secretsStoreDecl("app-secrets", map[string]string{"token": "W17_TOKEN"})

	batch, err := provider.secretsStoreBatch(t.Context(), cfg, &decl)
	if err != nil {
		t.Fatalf("secretsStoreBatch: %v", err)
	}

	if len(batch) != 1 || batch[0].Value != "from-env" {
		t.Fatalf("expected the env value despite broken local sources, got %+v", batch)
	}
}

func TestSecretsStoreSecret_WireFormat(t *testing.T) {
	raw, err := json.Marshal(secretsStoreSecret{Name: "n", Value: "v", Scopes: []string{"workers"}})
	if err != nil {
		t.Fatal(err)
	}

	if string(raw) != `{"name":"n","value":"v","scopes":["workers"]}` {
		t.Fatalf("wire format changed: %s", raw)
	}
}

func TestDeleteSecretsStore(t *testing.T) {
	fake := newSecretsStoreFake(nil)
	provider := newApplySliceServerProvider(t, fake)

	err := provider.deleteSecretsStore(context.Background(), "s-1")
	if err != nil {
		t.Fatalf("deleteSecretsStore: %v", err)
	}

	if _, _, deleted := fake.snapshot(); len(deleted) != 1 || deleted[0] != "s-1" {
		t.Fatalf("expected s-1 deleted, got %v", deleted)
	}

	fake.deleteStatus = http.StatusNotFound

	err = provider.deleteSecretsStore(context.Background(), "s-2")
	if err == nil || !isCFNotFound(err) || !strings.Contains(err.Error(), "delete secrets store s-2") {
		t.Fatalf("a 404 must stay detectable through the wrap, got %v", err)
	}
}
