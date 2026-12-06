package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// cfWithResources wraps res in an otherwise empty Cloudflare serverless config.
func cfWithResources(res *config.CFResources) *config.NextDeployConfig {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Resources = res

	serverless := new(config.ServerlessConfig)
	serverless.Cloudflare = cfBlock

	cfg := new(config.NextDeployConfig)
	cfg.Serverless = serverless

	return cfg
}

func cfWithKVResource(name string) *config.NextDeployConfig {
	res := new(config.CFResources)
	res.KV = []config.CFKVResource{{Name: name, Binding: "", Shared: false, Protect: false}}

	return cfWithResources(res)
}

func TestApply_NoResourcesIsEmptyNoop(t *testing.T) {
	provider := newKVTestProvider(t, &kvMock{mu: sync.Mutex{}, existing: nil, created: nil})

	plan, err := provider.Apply(context.Background(), new(config.NextDeployConfig))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if len(plan.Items) != 0 {
		t.Errorf("expected empty plan, got %+v", plan.Items)
	}
}

func TestApply_CreatesMissingResource(t *testing.T) {
	mock := &kvMock{mu: sync.Mutex{}, existing: nil, created: nil} // namespace absent → must be created.
	provider := newKVTestProvider(t, mock)

	plan, err := provider.Apply(context.Background(), cfWithKVResource("app-rate-limit"))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// Plan reported a create...
	if len(plan.Items) != 1 || plan.Items[0].Action != PlanCreate || plan.Items[0].Kind != "kv" {
		t.Fatalf("expected one kv create in plan, got %+v", plan.Items)
	}
	// ...and provisioning actually created it.
	if len(mock.created) != 1 || mock.created[0] != "app-rate-limit" {
		t.Errorf("resource not recreated: created=%v", mock.created)
	}
	// id is stashed for ref resolution.
	id, ok := provider.provisioned.get("kv", "app-rate-limit")
	if !ok || id == "" {
		t.Errorf("provisioned id not stashed: %q ok=%v", id, ok)
	}
}

func TestApply_ExistingResourceIsNoop(t *testing.T) {
	mock := &kvMock{
		mu:       sync.Mutex{},
		existing: []map[string]string{{"id": "x", "title": "app-rate-limit"}},
		created:  nil,
	}
	provider := newKVTestProvider(t, mock)

	plan, err := provider.Apply(context.Background(), cfWithKVResource("app-rate-limit"))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if len(plan.Items) != 1 || plan.Items[0].Action != PlanNoOp {
		t.Errorf("expected no-op plan, got %+v", plan.Items)
	}

	if len(mock.created) != 0 {
		t.Errorf("existing resource should not be recreated, created=%v", mock.created)
	}
}

// applyFailingKVHandler lists no KV namespaces and fails every other call
// with the given status, so a test can make either Plan or Provision fail.
func applyFailingKVHandler(listStatus, createStatus int) http.HandlerFunc {
	return func(writer http.ResponseWriter, req *http.Request) {
		if !strings.HasSuffix(req.URL.Path, "/storage/kv/namespaces") {
			writeApplySliceJSON(writer, http.StatusNotFound, applySliceErrorEnvelope(7003, "no route"))

			return
		}

		if req.Method == http.MethodGet {
			if listStatus != http.StatusOK {
				writeApplySliceJSON(writer, listStatus, applySliceErrorEnvelope(10000, "list failed"))

				return
			}

			writeEnvelopeArray(writer, []map[string]string{})

			return
		}

		writeApplySliceJSON(writer, createStatus, applySliceErrorEnvelope(10000, "create failed"))
	}
}

func TestApply_PlanFailureReturnsWrappedError(t *testing.T) {
	provider := newApplySliceServerProvider(t, applyFailingKVHandler(http.StatusForbidden, http.StatusOK))

	plan, err := provider.Apply(context.Background(), cfWithKVResource("app-kv"))
	if err == nil || !strings.HasPrefix(err.Error(), "plan:") {
		t.Fatalf("expected a plan: error, got %v", err)
	}

	if plan != nil {
		t.Fatalf("a failed plan must not return a result, got %+v", plan)
	}
}

func TestApply_ProvisionFailureReturnsWrappedError(t *testing.T) {
	provider := newApplySliceServerProvider(t, applyFailingKVHandler(http.StatusOK, http.StatusInternalServerError))

	plan, err := provider.Apply(context.Background(), cfWithKVResource("app-kv"))
	if err == nil || !strings.HasPrefix(err.Error(), "provision:") {
		t.Fatalf("expected a provision: error, got %v", err)
	}

	if errors.Is(err, errApplyImmutableDrift) {
		t.Fatalf("a provisioning failure is not drift: %v", err)
	}

	if plan != nil && plan.HasDrift() {
		t.Fatalf("a provisioning failure must not report drift, got %+v", plan)
	}
}

func TestApply_ImmutableDriftStopsBeforeProvisioning(t *testing.T) {
	var mutating []string

	var mutatingMu sync.Mutex

	handler := func(writer http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			mutatingMu.Lock()

			mutating = append(mutating, req.Method+" "+req.URL.Path)

			mutatingMu.Unlock()
		}

		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/vectorize/v2/indexes/memory") {
			writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{
				"name":   "memory",
				"config": map[string]any{"dimensions": 768, "metric": "cosine"},
			}))

			return
		}

		writeApplySliceJSON(writer, http.StatusNotFound, applySliceErrorEnvelope(7003, "no route"))
	}
	provider := newApplySliceServerProvider(t, http.HandlerFunc(handler))

	res := new(config.CFResources)
	res.Vectorize = []config.CFVectorizeResource{{
		Name: "memory", Binding: "", Dimensions: 1536, Metric: "cosine",
		Description: "", MetadataIndexes: nil, Shared: false,
	}}

	plan, err := provider.Apply(context.Background(), cfWithResources(res))
	if !errors.Is(err, errApplyImmutableDrift) {
		t.Fatalf("expected errApplyImmutableDrift, got %v", err)
	}

	if plan != nil {
		t.Fatalf("the plan travels in the error, not the result; got %+v", plan)
	}

	driftErr, isDrift := errors.AsType[*ApplyDriftError](err)
	if !isDrift || driftErr.Plan == nil || !driftErr.Plan.HasDrift() {
		t.Fatalf("the drifting plan must be carried by *ApplyDriftError, got %#v", err)
	}

	if err.Error() != errApplyImmutableDrift.Error() {
		t.Fatalf("message = %q, want %q", err.Error(), errApplyImmutableDrift.Error())
	}

	mutatingMu.Lock()
	defer mutatingMu.Unlock()

	if len(mutating) != 0 {
		t.Fatalf("drift must stop before any write, got %v", mutating)
	}
}

// Secret Store bindings must reference the store, never inline a value.
func TestBuildScriptMetadata_SecretsStoreBinding(t *testing.T) {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.SecretsStore = []config.CFSecretStoreBinding{
		{Name: "STRIPE_KEY", StoreID: "store-1", Ref: "", SecretName: "stripe_live"},
	}

	meta, err := buildScriptMetadata(cfBlock, "bucket", noResolver, nil)
	if err != nil {
		t.Fatalf("buildScriptMetadata: %v", err)
	}

	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}

	got := string(raw)
	for _, frag := range []string{
		`"name":"STRIPE_KEY"`, `"store_id":"store-1"`,
		`"secret_name":"stripe_live"`, `"type":"secrets_store_secret"`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("secrets_store binding missing %q\n%s", frag, got)
		}
	}
}

func TestBuildScriptMetadata_SecretsStoreValidation(t *testing.T) {
	cfBlock := new(config.CloudflareConfig)
	cfBlock.Bindings = new(config.CFBindings)
	cfBlock.Bindings.SecretsStore = []config.CFSecretStoreBinding{
		{Name: "X", StoreID: "", Ref: "", SecretName: "s"}, // missing store_id.
	}

	_, err := buildScriptMetadata(cfBlock, "bucket", noResolver, nil)
	if err == nil {
		t.Error("expected error for secrets_store binding missing store_id")
	}
}
