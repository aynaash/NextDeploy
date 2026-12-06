package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// cfgWithResources wraps res in an otherwise-empty NextDeploy config.
func cfgWithResources(res *config.CFResources) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Cloudflare = new(config.CloudflareConfig)
	cfg.Serverless.Cloudflare.Resources = res

	return cfg
}

// loadW16State reads the encrypted manifest written by prov.
func loadW16State(t *testing.T, prov *CloudflareProvider) *cfstate.Manifest {
	t.Helper()

	key, err := prov.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest, err := cfstate.Load(prov.cfStatePath(), key)
	if err != nil {
		t.Fatal(err)
	}

	return manifest
}

func stateRecordForTest(kind, name, id string) cfstate.Record {
	return cfstate.Record{
		Kind: kind, Name: name, ID: id, UpdatedAt: "", DeletedAt: "", ConfigHash: "",
		Protected: false, Adopted: false, Jurisdiction: "",
	}
}

func TestIsAdoptionTrackedKind(t *testing.T) {
	tracked := []string{"r2", "d1", "kv", "hyperdrive", "queue", "vectorize", "ai_gateway", "secrets_store", "dispatch_namespace"}
	for _, kind := range tracked {
		if !isAdoptionTrackedKind(kind) {
			t.Errorf("%s should be adoption-tracked", kind)
		}
	}

	for _, kind := range []string{"workflow", "queue_consumer", "", "unknown"} {
		if isAdoptionTrackedKind(kind) {
			t.Errorf("%s must not be adoption-tracked", kind)
		}
	}
}

func TestResourceMap_MetaAndSnapshot(t *testing.T) {
	resources := newResourceMap()
	resources.setWithMeta("r2", "uploads", "uploads", "", true)
	resources.setJurisdiction("r2", "uploads", "eu")
	resources.set("queue", "jobs", "q-1")
	resources.markCreated("queue", "jobs")

	snap := resources.snapshot()
	if got := snap["r2:uploads"]; got.Jurisdiction != "eu" || !got.Protected || got.Created {
		t.Errorf("r2 meta = %+v", got)
	}

	if got := snap["queue:jobs"]; got.ID != "q-1" || !got.Created {
		t.Errorf("queue meta = %+v", got)
	}

	if id, ok := resources.get("queue", "jobs"); !ok || id != "q-1" {
		t.Errorf("get = (%q, %v)", id, ok)
	}

	zero := &resourceMap{mu: sync.RWMutex{}, m: map[string]resourceMeta{}, created: nil}
	zero.markCreated("kv", "cache") // must not panic on a nil created map.

	if !zero.created["kv:cache"] {
		t.Error("markCreated on nil map was dropped")
	}
}

func TestProviderMarkCreated_NoActiveRun(t *testing.T) {
	prov := newOfflineCFTestProvider()
	prov.markCreated("kv", "cache") // provisioned is nil: must be a no-op.

	prov.provisioned = newResourceMap()
	prov.markCreated("kv", "cache")

	if !prov.provisioned.created["kv:cache"] {
		t.Error("markCreated not forwarded to the active run")
	}
}

func TestCFStatePath(t *testing.T) {
	prov := newOfflineCFTestProvider()
	if got := prov.cfStatePath(); got != ".nextdeploy/cf-state.json.enc" {
		t.Errorf("production path = %q", got)
	}

	prov.environment = "preview"
	if got := prov.cfStatePath(); got != ".nextdeploy/cf-state.preview.json.enc" {
		t.Errorf("preview path = %q", got)
	}
}

func TestProvisionResources_NothingDeclared(t *testing.T) {
	prov := newOfflineCFTestProvider()
	ctx := context.Background()

	for _, cfg := range []*config.NextDeployConfig{new(config.NextDeployConfig), cfgWithResources(nil)} {
		err := prov.ProvisionResources(ctx, cfg)
		if err != nil {
			t.Fatalf("ProvisionResources: %v", err)
		}
	}

	if prov.provisioned != nil {
		t.Error("nothing declared: no provisioning run should start")
	}
}

func TestProvisionResources_ProvisionsAndPersists(t *testing.T) {
	useTempStateDir(t)

	api, _ := hyperdriveFakeAPI(t, nil)
	api.on(http.MethodGet, kvNamespacesPathSuffix, func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, []any{})
	})
	api.on(http.MethodPost, kvNamespacesPathSuffix, func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, map[string]any{"id": "ns-1", "title": "cache"})
	})

	prov := api.provider()
	prov.apiToken = "test-token"

	res := new(config.CFResources)
	res.KV = []config.CFKVResource{kvTestResource("cache")}
	res.Hyperdrive = []config.CFHyperdriveResource{
		hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "db.example", "main"), ""),
	}

	err := prov.ProvisionResources(context.Background(), cfgWithResources(res))
	if err != nil {
		t.Fatalf("ProvisionResources: %v", err)
	}

	manifest := loadW16State(t, prov)

	kvRec, kvFound := manifest.Get("kv", "cache")
	if !kvFound || kvRec.ID != "ns-1" || kvRec.Adopted {
		t.Errorf("kv record = %+v (found %v), want owned ns-1", kvRec, kvFound)
	}

	hdRec, hdFound := manifest.Get("hyperdrive", "app-db")
	if !hdFound || hdRec.ID != "hd-new" || hdRec.ConfigHash == "" {
		t.Errorf("hyperdrive record = %+v (found %v), want hd-new with a config hash", hdRec, hdFound)
	}
}

func TestProvisionResources_PartialFailureStillPersists(t *testing.T) {
	useTempStateDir(t)

	api := newFakeCFAPI(t)
	api.on(http.MethodGet, kvNamespacesPathSuffix, func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, []map[string]any{{"id": "ns-old", "title": "cache"}})
	})
	api.on(http.MethodGet, "/hyperdrive/configs", func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFError(t, writer, http.StatusForbidden, "denied")
	})

	prov := api.provider()
	prov.apiToken = "test-token"

	res := new(config.CFResources)
	res.KV = []config.CFKVResource{kvTestResource("cache")}
	res.Hyperdrive = []config.CFHyperdriveResource{
		hyperdriveTestDecl("app-db", dbTestURL("postgres", "u", "p", "db.example", "main"), ""),
	}

	err := prov.ProvisionResources(context.Background(), cfgWithResources(res))
	if err == nil || !strings.Contains(err.Error(), `hyperdrive "app-db"`) {
		t.Fatalf("got %v, want hyperdrive failure", err)
	}

	kvRec, ok := loadW16State(t, prov).Get("kv", "cache")
	if !ok || kvRec.ID != "ns-old" || !kvRec.Adopted {
		t.Errorf("kv record = %+v (found %v), want adopted ns-old persisted despite the failure", kvRec, ok)
	}
}

func TestProvisionDeclaredResources_WrapsEachKind(t *testing.T) {
	cases := []struct {
		name    string
		fill    func(res *config.CFResources)
		wantSub string
	}{
		{
			name: "d1",
			fill: func(res *config.CFResources) {
				res.D1 = []config.CFD1Resource{{
					Name: "db", Binding: "", MigrationsDir: "", LocationHint: "", ReadReplication: "",
					Shared: false, Protect: false,
				}}
			},
			wantSub: `d1 "db"`,
		},
		{
			name:    "kv",
			fill:    func(res *config.CFResources) { res.KV = []config.CFKVResource{kvTestResource("cache")} },
			wantSub: `kv "cache"`,
		},
		{
			name: "hyperdrive",
			fill: func(res *config.CFResources) {
				res.Hyperdrive = []config.CFHyperdriveResource{hyperdriveTestDecl("hd", "", "")}
			},
			wantSub: `hyperdrive "hd"`,
		},
		{
			name: "queue",
			fill: func(res *config.CFResources) {
				res.Queues = []config.CFQueueResource{{Name: "jobs", Binding: "", DeliveryDelay: 0, Shared: false}}
			},
			wantSub: `queue "jobs"`,
		},
		{
			name: "vectorize",
			fill: func(res *config.CFResources) {
				res.Vectorize = []config.CFVectorizeResource{{
					Name: "idx", Binding: "", Dimensions: 3, Metric: "cosine", Description: "",
					MetadataIndexes: nil, Shared: false,
				}}
			},
			wantSub: `vectorize "idx"`,
		},
		{
			name: "ai gateway",
			fill: func(res *config.CFResources) {
				res.AIGateway = []config.CFAIGatewayResource{{
					Slug: "gw", CacheTTL: 0, CollectLogs: nil, RateLimitingInterval: 0, RateLimitingLimit: 0,
					RateLimitingTechnique: "", Authentication: false, Shared: false,
				}}
			},
			wantSub: `ai_gateway "gw"`,
		},
		{
			name: "dns",
			fill: func(res *config.CFResources) {
				res.DNS = []config.CFDNSRecord{{
					Zone: "example.com", Name: "www", Type: "CNAME", Content: "app.example.com",
					TTL: 1, Proxied: false, Priority: nil,
				}}
			},
			wantSub: "dns CNAME/www",
		},
		{
			name: "zone settings",
			fill: func(res *config.CFResources) {
				res.ZoneSettings = &config.CFZoneSettings{Zone: "example.com", MinTTL: 60}
			},
			wantSub: "zone_settings",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Chdir(t.TempDir())

			api := newFakeCFAPI(t)
			api.on(http.MethodGet, "", func(writer http.ResponseWriter, _ *http.Request) {
				writeFakeCFError(t, writer, http.StatusForbidden, "denied")
			})

			prov := api.provider()
			prov.provisioned = newResourceMap()

			res := new(config.CFResources)
			testCase.fill(res)

			err := prov.provisionDeclaredResources(context.Background(), res, cfgWithResources(res))
			if err == nil || !strings.Contains(err.Error(), testCase.wantSub) {
				t.Fatalf("got %v, want error containing %q", err, testCase.wantSub)
			}
		})
	}
}

func TestRefResolverWithFallback(t *testing.T) {
	useTempStateDir(t)

	prov := newFakeCFAPI(t).provider()
	resolve := prov.refResolverWithFallback(t.Context())

	if _, ok := resolve("kv", "cache"); ok {
		t.Error("no run, no token: nothing should resolve")
	}

	prov.provisioned = newResourceMap()
	prov.provisioned.set("kv", "cache", "ns-mem")

	if id, ok := resolve("kv", "cache"); !ok || id != "ns-mem" {
		t.Errorf("in-memory: got (%q, %v)", id, ok)
	}

	prov.apiToken = "test-token"

	key, err := prov.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(new(stateRecordForTest("d1", "db", "d1-state")))

	err = cfstate.Save(prov.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	if id, ok := resolve("d1", "db"); !ok || id != "d1-state" {
		t.Errorf("state manifest: got (%q, %v)", id, ok)
	}

	if id, ok := resolve("workflow", "wf"); !ok || id != "wf" {
		t.Errorf("live fallback for name-keyed kinds: got (%q, %v)", id, ok)
	}

	if _, ok := resolve("kv", "absent"); ok {
		t.Error("absent everywhere must not resolve")
	}

	if _, ok := resolve("bogus", "x"); ok {
		t.Error("unknown kind must not resolve")
	}
}

func TestRefResolverWithFallback_BadStateKey(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(cfStateKeyEnv, "too-short")

	prov := newOfflineCFTestProvider()
	prov.apiToken = "test-token"

	if _, ok := prov.refResolverWithFallback(t.Context())("kv", "cache"); ok {
		t.Error("an unusable state key must not resolve")
	}
}

func TestFindResourceIDLive(t *testing.T) {
	api := newFakeCFAPI(t)
	api.on(http.MethodGet, "/r2/buckets/denied", func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFError(t, writer, http.StatusForbidden, "denied")
	})

	prov := api.provider()
	ctx := context.Background()

	_, err := prov.findResourceIDLive(ctx, "bogus", "x")
	if !errors.Is(err, errUnknownResourceKind) || err.Error() != "unknown resource kind: bogus" {
		t.Errorf("got %v, want errUnknownResourceKind", err)
	}

	for _, kind := range []string{"vectorize", "ai_gateway", "workflow"} {
		id, findErr := prov.findResourceIDLive(ctx, kind, "same-as-name")
		if findErr != nil || id != "same-as-name" {
			t.Errorf("%s: got (%q, %v), want the name back", kind, id, findErr)
		}
	}

	for _, kind := range []string{"kv", "hyperdrive", "r2"} {
		id, findErr := prov.findResourceIDLive(ctx, kind, "absent")
		if findErr != nil || id != "" {
			t.Errorf("%s: got (%q, %v), want absent", kind, id, findErr)
		}
	}

	_, err = prov.findResourceIDLive(ctx, "r2", "denied")
	if err == nil || !strings.Contains(err.Error(), `find live r2 "denied"`) {
		t.Errorf("driver errors must be wrapped, got %v", err)
	}
}

func TestPersistResourceState_SkipsWithoutRunOrToken(t *testing.T) {
	prov := newOfflineCFTestProvider()
	ctx := context.Background()

	err := prov.persistResourceState(ctx, nil)
	if err != nil {
		t.Fatalf("no run: %v", err)
	}

	prov.provisioned = newResourceMap()

	err = prov.persistResourceState(ctx, nil)
	if err != nil {
		t.Fatalf("no token: %v", err)
	}
}

func TestPersistResourceState_KeepsOrphans(t *testing.T) {
	useTempStateDir(t)

	prov := newOfflineCFTestProvider()
	prov.apiToken = "test-token"

	key, err := prov.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	prior := cfstate.New()
	prior.SetRecord(new(stateRecordForTest("kv", "old-cache", "ns-old")))
	prior.SetRecord(new(stateRecordForTest("queue_consumer", "jobs:app", "c-1")))

	err = cfstate.Save(prov.cfStatePath(), prior, key)
	if err != nil {
		t.Fatal(err)
	}

	prov.provisioned = newResourceMap()
	prov.provisioned.set("kv", "cache", "ns-new")
	prov.provisioned.m["nocolon"] = resourceMeta{ID: "x", ConfigHash: "", Protected: false, Created: false, Jurisdiction: ""}

	err = prov.persistResourceState(context.Background(), nil)
	if err != nil {
		t.Fatalf("persistResourceState: %v", err)
	}

	manifest := loadW16State(t, prov)
	if _, ok := manifest.Get("kv", "old-cache"); !ok {
		t.Error("orphaned record must be kept until destroy")
	}

	if rec, ok := manifest.Get("kv", "cache"); !ok || rec.ID != "ns-new" {
		t.Errorf("new record = %+v (found %v)", rec, ok)
	}

	if _, ok := manifest.Get("nocolon", ""); ok {
		t.Error("keys without a kind separator must be skipped")
	}

	prov.consumersWired = true

	err = prov.persistResourceState(context.Background(), nil)
	if err != nil {
		t.Fatalf("persistResourceState after wiring: %v", err)
	}
}

func TestPersistResourceState_BadStateKey(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(cfStateKeyEnv, "too-short")

	prov := newOfflineCFTestProvider()
	prov.apiToken = "test-token"
	prov.provisioned = newResourceMap()

	err := prov.persistResourceState(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "derive encryption key") {
		t.Fatalf("got %v, want key error", err)
	}
}
