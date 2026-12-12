package cloudflare

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/aynaash/nextdeploy/v2/shared/config"

	"github.com/cloudflare/cloudflare-go/v6/dns"
	"github.com/cloudflare/cloudflare-go/v6/vectorize"
)

const (
	planTestZoneSuffix   = "/zones"
	planTestRecordSuffix = "/zones/zone1/dns_records"
	planTestIndexSuffix  = "/vectorize/v2/indexes/memory"
	planTestMetaSuffix   = "/vectorize/v2/indexes/memory/metadata_index/list"
)

func planTestZoneList() []map[string]any {
	return []map[string]any{{"id": "zone1", "name": "example.com"}}
}

func newPlanTestDNSRecord(name, recType, content string, ttl int, proxied bool) *config.CFDNSRecord {
	return &config.CFDNSRecord{
		Zone: "example.com", Name: name, Type: recType, Content: content, TTL: ttl, Proxied: proxied, Priority: nil,
	}
}

func newPlanTestVectorize(dims int, metric string, indexes ...config.CFVectorizeMetaIndex) *config.CFVectorizeResource {
	return &config.CFVectorizeResource{
		Name: "memory", Binding: "", Dimensions: dims, Metric: metric, Description: "",
		MetadataIndexes: indexes, Shared: false,
	}
}

func TestPlanResult_HasChanges(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		actions []PlanAction
		want    bool
	}{
		{name: "empty", actions: nil, want: false},
		{name: "noop only", actions: []PlanAction{PlanNoOp, PlanNoOp}, want: false},
		{name: "create", actions: []PlanAction{PlanNoOp, PlanCreate}, want: true},
		{name: "update", actions: []PlanAction{PlanUpdate}, want: true},
		{name: "drift", actions: []PlanAction{PlanImmutableDrift}, want: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result := &PlanResult{Items: nil, Warnings: nil}
			for _, action := range testCase.actions {
				result.Items = append(result.Items, PlanItem{Kind: "kv", Name: "x", Action: action, Detail: ""})
			}

			if got := result.HasChanges(); got != testCase.want {
				t.Errorf("HasChanges() = %v, want %v", got, testCase.want)
			}
		})
	}
}

func TestFilepathBase(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"0001_init.sql":                 "0001_init.sql",
		"migrations/0002_users.sql":     "0002_users.sql",
		`migrations\windows\0003_x.sql`: "0003_x.sql",
		"migrations/":                   "",
		"/abs/path/to/0004_last.sql":    "0004_last.sql",
		`mixed/sep\then/0005_mixed.sql`: "0005_mixed.sql",
		"no-separators-at-all-0006.sql": "no-separators-at-all-0006.sql",
	}
	for in, want := range cases {
		if got := filepathBase(in); got != want {
			t.Errorf("filepathBase(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestZoneSettingsPlanItem(t *testing.T) {
	t.Parallel()

	settings := config.CFZoneSettings{Zone: "example.com", MinTTL: 300}
	cases := []struct {
		name       string
		toLower    int
		skipped    int
		wantAction PlanAction
		wantDetail string
	}{
		{"nothing to do", 0, 0, PlanNoOp, "all supported records already <= 300s"},
		{"nothing to do, some skipped", 0, 2, PlanNoOp, "all supported records already <= 300s (2 unsupported record(s) skipped)"},
		{"lower some", 3, 0, PlanUpdate, "will lower TTL on 3 record(s) to 300s"},
		{"lower some, some skipped", 1, 1, PlanUpdate, "will lower TTL on 1 record(s) to 300s (1 unsupported record(s) skipped)"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := zoneSettingsPlanItem(settings, testCase.toLower, testCase.skipped)

			want := PlanItem{Kind: "zone_settings", Name: "example.com", Action: testCase.wantAction, Detail: testCase.wantDetail}
			if got != want {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestDNSRecordPlanItem(t *testing.T) {
	t.Parallel()

	cname := func(content string, ttl int, proxied bool) dns.RecordResponse {
		return dns.RecordResponse{Content: content, TTL: dns.TTL(ttl), Proxied: proxied, Type: "CNAME"}
	}

	mxDecl := newPlanTestDNSRecord("@", "MX", "mail.example.com", 0, false)
	mxPriority := 20
	mxDecl.Priority = &mxPriority

	cases := []struct {
		name       string
		decl       *config.CFDNSRecord
		recType    string
		existing   []dns.RecordResponse
		wantAction PlanAction
		wantDetail string
	}{
		{
			name: "missing record creates with auto ttl", decl: newPlanTestDNSRecord("www", "CNAME", "app.example.net", 0, true),
			recType: "CNAME", existing: nil,
			wantAction: PlanCreate, wantDetail: "→ app.example.net (ttl=1, proxied=true)",
		},
		{
			name: "matching record is a no-op", decl: newPlanTestDNSRecord("www", "CNAME", "app.example.net", 300, false),
			recType: "CNAME", existing: []dns.RecordResponse{cname("app.example.net", 300, false)},
			wantAction: PlanNoOp, wantDetail: "",
		},
		{
			name: "single-valued type updates in place", decl: newPlanTestDNSRecord("www", "CNAME", "new.example.net", 300, true),
			recType: "CNAME", existing: []dns.RecordResponse{cname("old.example.net", 120, false)},
			wantAction: PlanUpdate,
			wantDetail: `content: "old.example.net" → "new.example.net", ttl: 120 → 300, proxied: false → true`,
		},
		{
			name: "multi-valued type adds a sibling", decl: newPlanTestDNSRecord("@", "A", "10.0.0.2", 300, false),
			recType: "A", existing: []dns.RecordResponse{{Content: "10.0.0.1", TTL: 300, Type: "A"}},
			wantAction: PlanCreate, wantDetail: "→ 10.0.0.2 (ttl=300, proxied=false)",
		},
		{
			name: "match anywhere in a multi-record set", decl: newPlanTestDNSRecord("@", "A", "10.0.0.2", 300, false),
			recType: "A",
			existing: []dns.RecordResponse{
				{Content: "10.0.0.1", TTL: 300, Type: "A"},
				{Content: "10.0.0.2", TTL: 300, Type: "A"},
			},
			wantAction: PlanNoOp, wantDetail: "",
		},
		{
			name: "MX priority change updates in place", decl: mxDecl,
			recType: "MX", existing: []dns.RecordResponse{{Content: "mail.example.com", TTL: 1, Priority: 10, Type: "MX"}},
			wantAction: PlanUpdate, wantDetail: "priority: 10 → 20",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := dnsRecordPlanItem(testCase.decl, "rec.example.com", testCase.recType, testCase.existing)

			if got.Kind != "dns" || got.Name != testCase.recType+"/rec.example.com" {
				t.Errorf("kind/name = %q/%q", got.Kind, got.Name)
			}

			if got.Action != testCase.wantAction || got.Detail != testCase.wantDetail {
				t.Errorf("got %s %q, want %s %q", got.Action, got.Detail, testCase.wantAction, testCase.wantDetail)
			}
		})
	}
}

func TestVectorizeImmutableDrifts(t *testing.T) {
	t.Parallel()

	live := &vectorize.IndexDimensionConfiguration{
		Dimensions: 768, Metric: vectorize.IndexDimensionConfigurationMetricCosine,
	}

	if got := vectorizeImmutableDrifts(768, vectorize.IndexDimensionConfigurationMetricCosine, live); got != nil {
		t.Errorf("matching config drifted: %v", got)
	}

	got := vectorizeImmutableDrifts(1024, vectorize.IndexDimensionConfigurationMetricEuclidean, live)

	want := []string{"dimensions: declared=1024 existing=768", `metric: declared="euclidean" existing="cosine"`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestWorkerAndEdgePlanItems(t *testing.T) {
	t.Parallel()

	bindings := new(config.CFBindings)
	bindings.Workflows = []config.CFWorkflowBinding{
		{Name: "ingest", Binding: "INGEST", ClassName: "Ingest", ScriptName: ""},
		{Name: "report", Binding: "REPORT", ClassName: "Report", ScriptName: " other-worker "},
	}
	bindings.Queues = &config.CFQueueBindings{
		Producers: nil,
		Consumers: []config.CFQueueConsumer{
			planTestConsumer("jobs", "jobs-dlq"),
			planTestConsumer("events", ""),
		},
	}

	gotWorkflows := workflowBindingPlanItems(bindings, "shop-worker")
	wantWorkflows := []PlanItem{
		{Kind: "workflow", Name: "ingest", Action: PlanUpdate, Detail: "class=Ingest script=shop-worker (reconciled on ship)"},
		{Kind: "workflow", Name: "report", Action: PlanUpdate, Detail: "class=Report script=other-worker (reconciled on ship)"},
	}

	if !reflect.DeepEqual(gotWorkflows, wantWorkflows) {
		t.Errorf("workflows:\n got %+v\nwant %+v", gotWorkflows, wantWorkflows)
	}

	gotConsumers := queueConsumerPlanItems(bindings, "shop-worker")
	wantConsumers := []PlanItem{
		{Kind: "queue_consumer", Name: "jobs", Action: PlanUpdate, Detail: "worker=shop-worker dlq=jobs-dlq (wired on ship)"},
		{Kind: "queue_consumer", Name: "events", Action: PlanUpdate, Detail: "worker=shop-worker (wired on ship)"},
	}

	if !reflect.DeepEqual(gotConsumers, wantConsumers) {
		t.Errorf("consumers:\n got %+v\nwant %+v", gotConsumers, wantConsumers)
	}

	gotCron := cronTriggerPlanItems(&config.CFTriggers{Crons: []string{"0 * * * *", "*/5 * * * *"}}, "shop-worker")
	wantCron := []PlanItem{{Kind: "cron", Name: "shop-worker", Action: PlanUpdate, Detail: "2 schedule(s): 0 * * * *, */5 * * * *"}}

	if !reflect.DeepEqual(gotCron, wantCron) {
		t.Errorf("cron:\n got %+v\nwant %+v", gotCron, wantCron)
	}

	gotDomains := customDomainPlanItems([]config.CFCustomDomain{{Hostname: "shop.example.com", ZoneID: "", ZoneName: ""}}, "w")
	wantDomains := []PlanItem{{Kind: "custom_domain", Name: "shop.example.com", Action: PlanUpdate, Detail: "→ w (attached on ship)"}}

	if !reflect.DeepEqual(gotDomains, wantDomains) {
		t.Errorf("domains:\n got %+v\nwant %+v", gotDomains, wantDomains)
	}
}

func TestWorkerAndEdgePlanItems_NilInputs(t *testing.T) {
	t.Parallel()

	if got := workflowBindingPlanItems(nil, "w"); got != nil {
		t.Errorf("workflows(nil) = %v", got)
	}

	if got := queueConsumerPlanItems(new(config.CFBindings), "w"); got != nil {
		t.Errorf("consumers(no queues) = %v", got)
	}

	if got := cronTriggerPlanItems(&config.CFTriggers{Crons: nil}, "w"); got != nil {
		t.Errorf("cron(empty) = %v", got)
	}

	if got := customDomainPlanItems(nil, "w"); len(got) != 0 {
		t.Errorf("domains(nil) = %v", got)
	}
}

func TestPlanAIGateway(t *testing.T) {
	t.Parallel()

	const suffix = "/ai-gateway/gateways/assist"

	decl := planTestAIGateway("assist")

	t.Run("exists", func(t *testing.T) {
		t.Parallel()

		provider := newPlanFakeProvider(t, newPlanFakeCFAPI(t).object(http.MethodGet, suffix, map[string]any{"id": "assist"}))

		item, err := provider.planAIGateway(t.Context(), decl)
		if err != nil || item.Action != PlanNoOp || item.Kind != "ai_gateway" {
			t.Fatalf("got %+v, %v; want no-op", item, err)
		}
	})

	t.Run("missing", func(t *testing.T) {
		t.Parallel()

		provider := newPlanFakeProvider(t, newPlanFakeCFAPI(t).fail(http.MethodGet, suffix, http.StatusNotFound))

		item, err := provider.planAIGateway(t.Context(), decl)
		if err != nil || item.Action != PlanCreate {
			t.Fatalf("got %+v, %v; want create", item, err)
		}
	})

	t.Run("api error", func(t *testing.T) {
		t.Parallel()

		provider := newPlanFakeProvider(t, newPlanFakeCFAPI(t).fail(http.MethodGet, suffix, http.StatusForbidden))

		_, err := provider.planAIGateway(t.Context(), decl)
		if err == nil || !strings.Contains(err.Error(), "get gateway") {
			t.Fatalf("want wrapped get error, got %v", err)
		}
	})

	t.Run("slug required", func(t *testing.T) {
		t.Parallel()

		_, err := new(CloudflareProvider).planAIGateway(t.Context(), planTestAIGateway(""))
		if !errors.Is(err, errPlanSlugRequired) {
			t.Fatalf("want errPlanSlugRequired, got %v", err)
		}
	})
}

func TestPlanVectorize(t *testing.T) {
	t.Parallel()

	liveIndex := map[string]any{"name": "memory", "config": map[string]any{"dimensions": 768, "metric": "cosine"}}
	tagIndex := config.CFVectorizeMetaIndex{PropertyName: "tag", Type: "string"}

	cases := []struct {
		name       string
		api        func(api *planFakeCFAPI)
		decl       *config.CFVectorizeResource
		wantAction PlanAction
		wantDetail string
	}{
		{
			name:       "missing index is created",
			api:        func(api *planFakeCFAPI) { api.fail(http.MethodGet, planTestIndexSuffix, http.StatusNotFound) },
			decl:       newPlanTestVectorize(768, "cosine"),
			wantAction: PlanCreate, wantDetail: "dims=768 metric=cosine",
		},
		{
			name:       "immutable drift",
			api:        func(api *planFakeCFAPI) { api.object(http.MethodGet, planTestIndexSuffix, liveIndex) },
			decl:       newPlanTestVectorize(1536, "dot_product"),
			wantAction: PlanImmutableDrift,
			wantDetail: `dimensions: declared=1536 existing=768; metric: declared="dot-product" existing="cosine"` +
				" (immutable; manual delete required)",
		},
		{
			name: "missing metadata index is an update",
			api: func(api *planFakeCFAPI) {
				api.object(http.MethodGet, planTestMetaSuffix, map[string]any{"metadataIndexes": []any{}})
				api.object(http.MethodGet, planTestIndexSuffix, liveIndex)
			},
			decl:       newPlanTestVectorize(768, "cosine", tagIndex),
			wantAction: PlanUpdate, wantDetail: "create 1 metadata index(es): tag:string",
		},
		{
			name: "metadata index present is a no-op",
			api: func(api *planFakeCFAPI) {
				api.object(http.MethodGet, planTestMetaSuffix, map[string]any{
					"metadataIndexes": []map[string]any{{"propertyName": "tag", "indexType": "STRING"}},
				})
				api.object(http.MethodGet, planTestIndexSuffix, liveIndex)
			},
			decl:       newPlanTestVectorize(768, "cosine", tagIndex),
			wantAction: PlanNoOp, wantDetail: "",
		},
		{
			name: "metadata list failure stays a no-op",
			api: func(api *planFakeCFAPI) {
				api.fail(http.MethodGet, planTestMetaSuffix, http.StatusInternalServerError)
				api.object(http.MethodGet, planTestIndexSuffix, liveIndex)
			},
			decl:       newPlanTestVectorize(768, "cosine", tagIndex),
			wantAction: PlanNoOp, wantDetail: "",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			api := newPlanFakeCFAPI(t)
			testCase.api(api)

			item, err := newPlanFakeProvider(t, api).planVectorize(t.Context(), testCase.decl)
			if err != nil {
				t.Fatalf("planVectorize: %v", err)
			}

			if item.Action != testCase.wantAction || item.Detail != testCase.wantDetail || item.Kind != "vectorize" {
				t.Errorf("got %s %q, want %s %q", item.Action, item.Detail, testCase.wantAction, testCase.wantDetail)
			}
		})
	}
}

func TestPlanVectorize_Errors(t *testing.T) {
	t.Parallel()

	_, err := new(CloudflareProvider).planVectorize(t.Context(), newPlanTestVectorize(0, "cosine"))
	if !errors.Is(err, errVectorizeDimsNotPositive) {
		t.Errorf("zero dims: want errVectorizeDimsNotPositive, got %v", err)
	}

	_, err = new(CloudflareProvider).planVectorize(t.Context(), newPlanTestVectorize(8, "manhattan"))
	if !errors.Is(err, errUnknownVectorizeMetric) {
		t.Errorf("bad metric: want errUnknownVectorizeMetric, got %v", err)
	}

	api := newPlanFakeCFAPI(t).fail(http.MethodGet, planTestIndexSuffix, http.StatusInternalServerError)

	_, err = newPlanFakeProvider(t, api).planVectorize(t.Context(), newPlanTestVectorize(8, "cosine"))
	if err == nil || !strings.Contains(err.Error(), "get index") {
		t.Errorf("api failure: want wrapped get error, got %v", err)
	}
}

func TestPlanDNSRecord(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		list(planTestRecordSuffix, []map[string]any{
			{"id": "r1", "name": "www.example.com", "type": "CNAME", "content": "old.example.net", "ttl": 1, "proxied": true},
		}).
		list(planTestZoneSuffix, planTestZoneList())

	item, err := newPlanFakeProvider(t, api).planDNSRecord(t.Context(),
		newPlanTestDNSRecord("www", "cname", "new.example.net", 0, true))
	if err != nil {
		t.Fatalf("planDNSRecord: %v", err)
	}

	want := PlanItem{
		Kind: "dns", Name: "CNAME/www.example.com", Action: PlanUpdate,
		Detail: `content: "old.example.net" → "new.example.net"`,
	}
	if item != want {
		t.Errorf("got %+v, want %+v", item, want)
	}
}

func TestPlanDNSRecord_Errors(t *testing.T) {
	t.Parallel()

	_, err := new(CloudflareProvider).planDNSRecord(t.Context(), newPlanTestDNSRecord("www", "A", "", 0, false))
	if !errors.Is(err, errPlanDNSFieldsRequired) {
		t.Errorf("missing content: want errPlanDNSFieldsRequired, got %v", err)
	}

	noZone := newPlanFakeCFAPI(t).list(planTestZoneSuffix, []any{})

	_, err = newPlanFakeProvider(t, noZone).planDNSRecord(t.Context(), newPlanTestDNSRecord("www", "A", "10.0.0.1", 0, false))
	if err == nil || !strings.Contains(err.Error(), "no Cloudflare zone found") {
		t.Errorf("unknown zone: got %v", err)
	}
}

func TestPlanZoneSettings_CountsRecords(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		list(planTestRecordSuffix, []map[string]any{
			{"id": "a", "name": "a.example.com", "type": "A", "content": "10.0.0.1", "ttl": 3600},
			{"id": "b", "name": "b.example.com", "type": "A", "content": "10.0.0.2", "ttl": 60},
			{"id": "c", "name": "c.example.com", "type": "A", "content": "10.0.0.3", "ttl": 1},
			{"id": "d", "name": "d.example.com", "type": "PTR", "content": "x.example.com", "ttl": 7200},
		}).
		list(planTestZoneSuffix, planTestZoneList())

	item, err := newPlanFakeProvider(t, api).planZoneSettings(t.Context(),
		config.CFZoneSettings{Zone: "example.com", MinTTL: 300})
	if err != nil {
		t.Fatalf("planZoneSettings: %v", err)
	}

	want := "will lower TTL on 1 record(s) to 300s (1 unsupported record(s) skipped)"
	if item.Action != PlanUpdate || item.Detail != want {
		t.Errorf("got %s %q, want update %q", item.Action, item.Detail, want)
	}
}

func TestPlanZoneSettings_ListFailure(t *testing.T) {
	t.Parallel()

	api := newPlanFakeCFAPI(t).
		fail(http.MethodGet, planTestRecordSuffix, http.StatusInternalServerError).
		list(planTestZoneSuffix, planTestZoneList())

	_, err := newPlanFakeProvider(t, api).planZoneSettings(t.Context(),
		config.CFZoneSettings{Zone: "example.com", MinTTL: 300})
	if err == nil || !strings.Contains(err.Error(), "list records") {
		t.Fatalf("want list records error, got %v", err)
	}
}

func TestPlanZoneSettings_SentinelErrors(t *testing.T) {
	t.Parallel()

	provider := new(CloudflareProvider)

	_, err := provider.planZoneSettings(t.Context(), config.CFZoneSettings{Zone: "", MinTTL: 0})
	if !errors.Is(err, errPlanZoneRequired) {
		t.Errorf("empty zone: got %v", err)
	}

	_, err = provider.planZoneSettings(t.Context(), config.CFZoneSettings{Zone: "example.com", MinTTL: 1})
	if !errors.Is(err, errPlanMinTTLAuto) {
		t.Errorf("min_ttl=1: got %v", err)
	}
}
