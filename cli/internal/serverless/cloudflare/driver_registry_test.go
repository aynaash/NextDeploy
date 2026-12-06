package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared/config"
)

const (
	driverTestBucketSuffix    = "/r2/buckets/shop-media"
	driverTestStoresSuffix    = "/secrets_store/stores"
	driverTestNamespaceSuffix = "/workers/dispatch/namespaces/shop-tenants"
)

var errDriverTestBoom = errors.New("driver boom")

func newDriverTestResources() *config.CFResources {
	res := new(config.CFResources)

	bucket := new(config.CFR2Resource)
	bucket.Name = "shop-media"
	bucket.Jurisdiction = "eu"
	bucket.Protect = true
	res.R2 = []config.CFR2Resource{*bucket}

	res.SecretsStore = []config.CFSecretsStoreResource{{Name: "shop-secrets", Secrets: nil, Shared: false}}
	res.DispatchNamespaces = []config.CFDispatchNamespaceResource{{Name: "shop-tenants", Binding: "", Shared: false}}

	return res
}

func TestFuncResourceDriver_NilFuncsAreNoOps(t *testing.T) {
	t.Parallel()

	driver := funcResourceDriver{kind: "x", planFn: nil, applyFn: nil, destroyFn: nil, findLiveFn: nil}

	items, err := driver.Plan(t.Context(), nil)
	if items != nil || err != nil {
		t.Errorf("Plan = %v, %v", items, err)
	}

	if err = driver.Apply(t.Context(), nil, nil); err != nil {
		t.Errorf("Apply = %v", err)
	}

	if err = driver.Destroy(t.Context(), cfstate.Record{}); err != nil {
		t.Errorf("Destroy = %v", err)
	}

	liveID, err := driver.FindLiveID(t.Context(), "n")
	if liveID != "" || err != nil {
		t.Errorf("FindLiveID = %q, %v", liveID, err)
	}

	if driver.Kind() != "x" {
		t.Errorf("Kind = %q", driver.Kind())
	}
}

func TestFuncResourceDriver_Delegates(t *testing.T) {
	t.Parallel()

	var destroyedID string

	driver := funcResourceDriver{
		kind: "x",
		planFn: func(context.Context, *config.NextDeployConfig) ([]PlanItem, error) {
			return []PlanItem{{Kind: "x", Name: "a", Action: PlanCreate, Detail: ""}}, nil
		},
		applyFn: func(context.Context, *config.NextDeployConfig, *resourceMap) error { return errDriverTestBoom },
		destroyFn: func(_ context.Context, rec *cfstate.Record) error {
			destroyedID = rec.ID

			return nil
		},
		findLiveFn: func(_ context.Context, name string) (string, error) { return "id-" + name, nil },
	}

	items, err := driver.Plan(t.Context(), nil)
	if err != nil || len(items) != 1 || items[0].Name != "a" {
		t.Errorf("Plan = %v, %v", items, err)
	}

	if err = driver.Apply(t.Context(), nil, nil); !errors.Is(err, errDriverTestBoom) {
		t.Errorf("Apply = %v", err)
	}

	rec := cfstate.Record{}
	rec.ID = "bucket-1"

	if err = driver.Destroy(t.Context(), rec); err != nil || destroyedID != "bucket-1" {
		t.Errorf("Destroy = %v, destroyed %q", err, destroyedID)
	}

	liveID, err := driver.FindLiveID(t.Context(), "n")
	if liveID != "id-n" || err != nil {
		t.Errorf("FindLiveID = %q, %v", liveID, err)
	}
}

func TestResourceDrivers_Order(t *testing.T) {
	t.Parallel()

	kinds := make([]string, 0, 3)
	for _, drv := range new(CloudflareProvider).resourceDrivers() {
		kinds = append(kinds, drv.Kind())
	}

	want := []string{"r2", "secrets_store", "dispatch_namespace"}
	if !reflect.DeepEqual(kinds, want) {
		t.Errorf("kinds = %v, want %v", kinds, want)
	}
}

func TestResourceDrivers_PlanAndApplyExisting(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		object(http.MethodGet, driverTestBucketSuffix, map[string]any{"name": "shop-media"}).
		object(http.MethodGet, driverTestStoresSuffix, []map[string]any{{"id": "store-1", "name": "shop-secrets"}}).
		object(http.MethodGet, driverTestNamespaceSuffix, map[string]any{"namespace_name": "shop-tenants"})
	provider := newPlanFakeProvider(t, api)
	cfg := newPlanTestConfig("shop", newDriverTestResources())

	var planned []string

	for _, drv := range provider.resourceDrivers() {
		items, err := drv.Plan(t.Context(), cfg)
		if err != nil {
			t.Fatalf("%s plan: %v", drv.Kind(), err)
		}

		planned = append(planned, planFlowItemSummary(items)...)
	}

	wantPlanned := []string{"r2 shop-media no-op", "secrets_store shop-secrets no-op", "dispatch_namespace shop-tenants no-op"}
	if !reflect.DeepEqual(planned, wantPlanned) {
		t.Errorf("planned = %q, want %q", planned, wantPlanned)
	}

	provisioned := newResourceMap()
	for _, drv := range provider.resourceDrivers() {
		err := drv.Apply(t.Context(), cfg, provisioned)
		if err != nil {
			t.Fatalf("%s apply: %v", drv.Kind(), err)
		}
	}

	bucket := provisioned.m["r2:shop-media"]
	if bucket.ID != "shop-media" || !bucket.Protected || bucket.Jurisdiction != "eu" {
		t.Errorf("r2 meta = %+v", bucket)
	}

	if got := provisioned.m["secrets_store:shop-secrets"].ID; got != "store-1" {
		t.Errorf("secrets store id = %q", got)
	}

	if got := provisioned.m["dispatch_namespace:shop-tenants"].ID; got != "shop-tenants" {
		t.Errorf("dispatch namespace id = %q", got)
	}
}

func TestResourceDrivers_ErrorsStopTheKind(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		fail(http.MethodGet, driverTestBucketSuffix, http.StatusInternalServerError).
		fail(http.MethodGet, driverTestStoresSuffix, http.StatusInternalServerError).
		fail(http.MethodGet, driverTestNamespaceSuffix, http.StatusInternalServerError)
	provider := newPlanFakeProvider(t, api)
	cfg := newPlanTestConfig("shop", newDriverTestResources())

	for _, drv := range provider.resourceDrivers() {
		items, err := drv.Plan(t.Context(), cfg)
		if err == nil || items != nil {
			t.Errorf("%s plan: got %v, %v; want error", drv.Kind(), items, err)
		}

		err = drv.Apply(t.Context(), cfg, newResourceMap())
		if err == nil {
			t.Errorf("%s apply: want error", drv.Kind())
		}
	}
}

func TestResourceDrivers_DestroyAndFindLive(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		object(http.MethodDelete, "/secrets_store/stores/store-1", map[string]any{}).
		object(http.MethodDelete, driverTestNamespaceSuffix, map[string]any{}).
		fail(http.MethodGet, driverTestNamespaceSuffix, http.StatusNotFound)
	provider := newPlanFakeProvider(t, api)

	// R2 is left out: deleting a bucket first sweeps it through the
	// S3-compatible API, which needs real R2 credentials.
	ids := map[string]string{"secrets_store": "store-1", "dispatch_namespace": "shop-tenants"}
	for _, drv := range provider.resourceDrivers()[1:] {
		rec := cfstate.Record{}
		rec.ID = ids[drv.Kind()]

		err := drv.Destroy(t.Context(), rec)
		if err != nil {
			t.Errorf("%s destroy: %v", drv.Kind(), err)
		}
	}

	liveID, err := provider.resourceDrivers()[2].FindLiveID(t.Context(), "shop-tenants")
	if liveID != "" || err != nil {
		t.Errorf("dispatch namespace FindLiveID = %q, %v; want absent", liveID, err)
	}
}
