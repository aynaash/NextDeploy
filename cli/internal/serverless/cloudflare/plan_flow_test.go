package cloudflare

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"
)

const (
	planFlowD1Suffix     = "/d1/database"
	planFlowKVSuffix     = "/storage/kv/namespaces"
	planFlowQueueSuffix  = "/queues"
	planFlowHyperSuffix  = "/hyperdrive/configs"
	planFlowR2Suffix     = "/r2/buckets/shop-media"
	planFlowSecretSuffix = "/secrets_store/stores"
	planFlowDispSuffix   = "/workers/dispatch/namespaces"
)

// planFlowEmptyAccount registers empty list responses for every product the
// unmanaged scan reads.
func planFlowEmptyAccount(api *planFakeCFAPI) *planFakeCFAPI {
	return api.
		list(planFlowD1Suffix, []any{}).
		list(planFlowKVSuffix, []any{}).
		list(planFlowQueueSuffix, []any{})
}

func planFlowItemSummary(items []PlanItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.Kind+" "+item.Name+" "+string(item.Action))
	}

	return out
}

func TestPlan_NoServerlessConfig(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	cfg := new(config.NextDeployConfig)

	result, err := new(CloudflareProvider).Plan(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if len(result.Items) != 0 || len(result.Warnings) != 0 {
		t.Errorf("want empty plan, got %+v", result)
	}
}

func TestPlan_NoResourcesStillScansForOrphans(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	api := newPlanFakeCFAPI(t).
		list(planFlowD1Suffix, []map[string]any{{"uuid": "d1", "name": "shop-db"}}).
		list(planFlowKVSuffix, []any{}).
		list(planFlowQueueSuffix, []any{})

	cfg := newPlanTestConfig("shop", nil)
	cfg.Serverless.Cloudflare.Triggers = &config.CFTriggers{Crons: []string{"0 0 * * *"}}

	result, err := newPlanFakeProvider(t, api).Plan(t.Context(), cfg)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if got := planFlowItemSummary(result.Items); !reflect.DeepEqual(got, []string{"cron shop-production update"}) {
		t.Errorf("items = %q", got)
	}

	if len(result.Warnings) == 0 || !strings.Contains(strings.Join(result.Warnings, "\n"), "shop-db") {
		t.Errorf("want orphan warning naming shop-db, got %q", result.Warnings)
	}
}

func TestPlan_AllDeclaredKindsInOrder(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	api := planFlowEmptyAccount(newPlanFakeCFAPI(t)).
		list(planFlowHyperSuffix, []any{}).
		fail(http.MethodGet, planTestIndexSuffix, http.StatusNotFound).
		fail(http.MethodGet, "/ai-gateway/gateways/assist", http.StatusNotFound).
		list(planTestRecordSuffix, []any{}).
		list(planTestZoneSuffix, planTestZoneList())

	res := new(config.CFResources)
	res.D1 = []config.CFD1Resource{planTestD1("shop-db")}
	res.KV = []config.CFKVResource{planTestKV("shop-cache")}
	res.Hyperdrive = []config.CFHyperdriveResource{planTestHyperdrive("shop-pg")}
	res.Queues = []config.CFQueueResource{planTestQueue("shop-jobs")}
	res.Vectorize = []config.CFVectorizeResource{*newPlanTestVectorize(8, "cosine")}
	res.AIGateway = []config.CFAIGatewayResource{planTestAIGateway("assist")}
	res.DNS = []config.CFDNSRecord{*newPlanTestDNSRecord("www", "A", "10.0.0.1", 0, false)}
	res.ZoneSettings = &config.CFZoneSettings{Zone: "example.com", MinTTL: 0}

	result, err := newPlanFakeProvider(t, api).Plan(t.Context(), newPlanTestConfig("shop", res))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	want := []string{
		"d1 shop-db create",
		"kv shop-cache create",
		"hyperdrive shop-pg create",
		"queue shop-jobs create",
		"vectorize memory create",
		"ai_gateway assist create",
		"dns A/www.example.com create",
		"zone_settings example.com no-op",
	}
	if got := planFlowItemSummary(result.Items); !reflect.DeepEqual(got, want) {
		t.Errorf("items:\n got %q\nwant %q", got, want)
	}
}

func TestPlan_PlannerErrorIsLabelled(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	cases := []struct {
		name string
		res  func(res *config.CFResources)
		want string
	}{
		{"kv", func(res *config.CFResources) { res.KV = []config.CFKVResource{planTestKV("")} }, `plan kv "": name is required`},
		{"d1", func(res *config.CFResources) { res.D1 = []config.CFD1Resource{planTestD1("")} }, `plan d1 "": name is required`},
		{
			"ai_gateway", func(res *config.CFResources) { res.AIGateway = []config.CFAIGatewayResource{planTestAIGateway("")} },
			`plan ai_gateway "": slug is required`,
		},
		{
			"dns", func(res *config.CFResources) {
				res.DNS = []config.CFDNSRecord{*newPlanTestDNSRecord("www", "A", "", 0, false)}
			},
			"plan dns A/www: zone, name, type, content are required",
		},
		{
			"vectorize", func(res *config.CFResources) {
				res.Vectorize = []config.CFVectorizeResource{*newPlanTestVectorize(0, "cosine")}
			},
			`plan vectorize "memory": dimensions must be > 0`,
		},
		{
			"zone_settings", func(res *config.CFResources) { res.ZoneSettings = &config.CFZoneSettings{Zone: "z", MinTTL: 1} },
			`plan zone_settings "z": min_ttl=1 (auto)`,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			res := new(config.CFResources)
			testCase.res(res)

			_, err := new(CloudflareProvider).Plan(t.Context(), newPlanTestConfig("shop", res))
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("got %v, want error containing %q", err, testCase.want)
			}
		})
	}
}

func TestPlan_DriverErrorIsLabelled(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	api := newPlanFakeCFAPI(t).fail(http.MethodGet, planFlowR2Suffix, http.StatusInternalServerError)

	res := new(config.CFResources)
	res.R2 = []config.CFR2Resource{planTestR2("shop-media")}

	_, err := newPlanFakeProvider(t, api).Plan(t.Context(), newPlanTestConfig("shop", res))
	if err == nil || !strings.HasPrefix(err.Error(), "plan r2: ") {
		t.Fatalf("want error prefixed with the driver kind, got %v", err)
	}
}

func TestPlan_RemoteStateKeyTooShort(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "short")

	_, err := new(CloudflareProvider).Plan(t.Context(), newPlanTestConfig("shop", nil))
	if !errors.Is(err, errCFStateKeyTooShort) {
		t.Fatalf("want errCFStateKeyTooShort, got %v", err)
	}
}

func TestPlanQueueAndKVAndHyperdrive_Existing(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	api := newPlanFakeCFAPI(t).
		list(planFlowQueueSuffix, []map[string]any{{"queue_id": "q1", "queue_name": "shop-jobs"}}).
		list(planFlowKVSuffix, []map[string]any{{"id": "ns1", "title": "shop-cache"}}).
		list(planFlowHyperSuffix, []map[string]any{{"id": "h1", "name": "shop-pg"}})
	provider := newPlanFakeProvider(t, api)

	queueItem, err := provider.planQueue(t.Context(), planTestQueue("shop-jobs"))
	if err != nil || queueItem.Action != PlanNoOp {
		t.Errorf("queue: got %+v, %v; want no-op", queueItem, err)
	}

	kvItem, err := provider.planKV(t.Context(), planTestKV("shop-cache"))
	if err != nil || kvItem.Action != PlanNoOp {
		t.Errorf("kv: got %+v, %v; want no-op", kvItem, err)
	}

	decl := new(config.CFHyperdriveResource)
	decl.Name = "shop-pg"
	decl.Origin = "postgres://user:pw@db.example.com:5432/app"

	hyperItem, err := provider.planHyperdrive(t.Context(), newPlanTestConfig("shop", nil), decl)
	if err != nil {
		t.Fatalf("hyperdrive: %v", err)
	}

	if hyperItem.Action != PlanUpdate || hyperItem.Detail != "origin/caching will be reconciled" {
		t.Errorf("hyperdrive without stored hash: got %+v, want update", hyperItem)
	}
}

func TestPlanLookupErrorsPropagate(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		fail(http.MethodGet, planFlowQueueSuffix, http.StatusInternalServerError).
		fail(http.MethodGet, planFlowHyperSuffix, http.StatusInternalServerError).
		fail(http.MethodGet, planFlowD1Suffix, http.StatusInternalServerError).
		fail(http.MethodGet, planTestZoneSuffix, http.StatusInternalServerError)
	provider := newPlanFakeProvider(t, api)

	_, err := provider.planQueue(t.Context(), planTestQueue("q"))
	if err == nil {
		t.Error("queue: want error")
	}

	_, err = provider.planHyperdrive(t.Context(), newPlanTestConfig("shop", nil), new(planTestHyperdrive("h")))
	if err == nil {
		t.Error("hyperdrive: want error")
	}

	_, err = provider.planD1(t.Context(), new(planTestD1("d")))
	if err == nil {
		t.Error("d1: want error")
	}

	_, err = provider.planZoneSettings(t.Context(), config.CFZoneSettings{Zone: "example.com", MinTTL: 60})
	if err == nil {
		t.Error("zone settings: want error")
	}

	_, err = provider.planDNSRecord(t.Context(), newPlanTestDNSRecord("www", "A", "10.0.0.1", 0, false))
	if err == nil {
		t.Error("dns: want error")
	}
}
