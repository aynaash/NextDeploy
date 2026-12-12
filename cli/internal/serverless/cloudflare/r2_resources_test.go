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

const r2TestBucket = "uploads"

// r2TestDecl returns a bare bucket declaration.
func r2TestDecl(name string) config.CFR2Resource {
	return config.CFR2Resource{
		Name: name, Binding: "", LocationHint: "", Jurisdiction: "", StorageClass: "",
		PublicDomain: "", Zone: "", CORS: nil, Lifecycle: nil, Shared: false, Protect: false,
	}
}

func r2TestCORSRule() config.CFR2CORSRule {
	return config.CFR2CORSRule{
		ID: "web", AllowedOrigins: []string{"https://a.example"}, AllowedMethods: []string{"GET"},
		AllowedHeaders: nil, ExposeHeaders: []string{"ETag"}, MaxAgeSeconds: 600,
	}
}

func r2TestLifecycleRule() config.CFR2Lifecycle {
	return config.CFR2Lifecycle{
		ID: "tmp", Prefix: "tmp/", ExpireAfterDays: 1, AbortMultipartDays: 2, TransitionIAToDays: 30,
	}
}

func TestR2Jurisdiction(t *testing.T) {
	cases := []struct{ in, want string }{
		{in: "", want: ""},
		{in: "default", want: ""},
		{in: "  Default\t", want: ""},
		{in: "EU", want: "eu"},
		{in: "fedramp", want: "fedramp"},
	}
	for _, testCase := range cases {
		if got := r2Jurisdiction(testCase.in); got != testCase.want {
			t.Errorf("r2Jurisdiction(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestR2JurisdictionOpts(t *testing.T) {
	if opts := r2JurisdictionOpts(""); opts != nil {
		t.Errorf("default jurisdiction must add no header, got %d options", len(opts))
	}

	if opts := r2JurisdictionOpts("eu"); len(opts) != 1 {
		t.Errorf("eu must add one header option, got %d", len(opts))
	}
}

func TestR2PlanDetailAndNeedsReconcile(t *testing.T) {
	bare := r2TestDecl(r2TestBucket)
	if got := r2PlanDetail(&bare); got != "" {
		t.Errorf("bare detail = %q, want empty", got)
	}

	if r2NeedsReconcile(&bare) {
		t.Error("bare bucket has nothing to reconcile")
	}

	full := r2TestDecl(r2TestBucket)
	full.LocationHint = "weur"
	full.Jurisdiction = "eu"
	full.CORS = []config.CFR2CORSRule{r2TestCORSRule(), r2TestCORSRule()}
	full.Lifecycle = []config.CFR2Lifecycle{r2TestLifecycleRule()}
	full.PublicDomain = "cdn.example.com"

	want := "location=weur, jurisdiction=eu, cors=2, lifecycle=1, domain=cdn.example.com"
	if got := r2PlanDetail(&full); got != want {
		t.Errorf("detail = %q, want %q", got, want)
	}

	if !r2NeedsReconcile(&full) {
		t.Error("CORS/lifecycle/domain must be reconciled")
	}

	defaultJurisdiction := r2TestDecl(r2TestBucket)
	defaultJurisdiction.Jurisdiction = "default"

	if got := r2PlanDetail(&defaultJurisdiction); got != "" {
		t.Errorf("default jurisdiction must not show in detail, got %q", got)
	}
}

func TestBuildR2CORSPayload_WireFormat(t *testing.T) {
	got := mustJSON(t, buildR2CORSPayload([]config.CFR2CORSRule{r2TestCORSRule()}))

	want := `{"rules":[{"id":"web","allowed":{"origins":["https://a.example"],"methods":["GET"]},` +
		`"exposeHeaders":["ETag"],"maxAgeSeconds":600}]}`
	if got != want {
		t.Errorf("CORS payload changed:\n got %s\nwant %s", got, want)
	}

	if empty := mustJSON(t, buildR2CORSPayload(nil)); empty != `{"rules":[]}` {
		t.Errorf("empty CORS payload = %s", empty)
	}
}

func TestBuildR2LifecyclePayload_WireFormat(t *testing.T) {
	got := mustJSON(t, buildR2LifecyclePayload([]config.CFR2Lifecycle{r2TestLifecycleRule()}))

	want := `{"rules":[{"id":"tmp","enabled":true,"conditions":{"prefix":"tmp/"},` +
		`"deleteObjectsTransition":{"condition":{"maxAge":86400,"type":"Age"}},` +
		`"abortMultipartUploadsTransition":{"condition":{"maxAge":172800,"type":"Age"}},` +
		`"storageClassTransitions":[{"condition":{"maxAge":2592000,"type":"Age"},"storageClass":"InfrequentAccess"}]}]}`
	if got != want {
		t.Errorf("lifecycle payload changed:\n got %s\nwant %s", got, want)
	}

	prefixOnly := config.CFR2Lifecycle{ID: "keep", Prefix: "", ExpireAfterDays: 0, AbortMultipartDays: 0, TransitionIAToDays: 0}

	gotBare := mustJSON(t, buildR2LifecycleRule(prefixOnly))
	if gotBare != `{"id":"keep","enabled":true,"conditions":{"prefix":""}}` {
		t.Errorf("zero day counts must omit transitions, got %s", gotBare)
	}
}

func TestR2BucketNewParams(t *testing.T) {
	decl := r2TestDecl(r2TestBucket)

	bare := r2BucketNewParams(fakeCFAccountID, &decl, "")
	if bare.LocationHint.Present || bare.StorageClass.Present || bare.Jurisdiction.Present {
		t.Errorf("unset options must stay absent: %+v", bare)
	}

	decl.LocationHint = "weur"
	decl.StorageClass = "InfrequentAccess"

	full := r2BucketNewParams(fakeCFAccountID, &decl, "eu")
	if full.Name.Value != r2TestBucket || full.LocationHint.Value != "weur" ||
		full.StorageClass.Value != "InfrequentAccess" || full.Jurisdiction.Value != "eu" {
		t.Errorf("options not copied: %+v", full)
	}
}

// r2FakeAPI wires the bucket-create, CORS, lifecycle, zone and custom-domain
// routes. The bucket GET 404s unless withExistingBucket is called.
type r2FakeAPI struct {
	*fakeCFAPI

	mu     sync.Mutex
	bodies map[string]string // request path suffix → raw JSON body.
}

func newR2FakeAPI(t *testing.T) *r2FakeAPI {
	t.Helper()

	api := &r2FakeAPI{fakeCFAPI: newFakeCFAPI(t), mu: sync.Mutex{}, bodies: map[string]string{}}
	record := func(suffix string) http.HandlerFunc {
		return func(writer http.ResponseWriter, req *http.Request) {
			var body json.RawMessage

			decodeFakeCFBody(t, req, &body)
			api.mu.Lock()
			api.bodies[suffix] = string(body)
			api.mu.Unlock()
			writeFakeCFResult(t, writer, map[string]any{})
		}
	}

	api.on(http.MethodPost, "/r2/buckets", record("/r2/buckets"))
	api.on(http.MethodPut, "/cors", record("/cors"))
	api.on(http.MethodPut, "/lifecycle", record("/lifecycle"))
	api.on(http.MethodPost, "/domains/custom", record("/domains/custom"))
	api.on(http.MethodGet, "/zones", func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, []map[string]any{{"id": "zone-1", "name": "example.com"}})
	})

	return api
}

// withExistingBucket makes the bucket GET find r2TestBucket.
func (a *r2FakeAPI) withExistingBucket() *r2FakeAPI {
	a.on(http.MethodGet, "/r2/buckets/"+r2TestBucket, func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(a.t, writer, map[string]any{"name": r2TestBucket})
	})

	return a
}

func (a *r2FakeAPI) body(suffix string) string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.bodies[suffix]
}

func TestPlanR2Resource(t *testing.T) {
	ctx := context.Background()

	_, err := newOfflineCFTestProvider().planR2Resource(ctx, new(r2TestDecl("  ")))
	if !errors.Is(err, errR2ResourceNameRequired) {
		t.Fatalf("got %v, want errR2ResourceNameRequired", err)
	}

	missing := newR2FakeAPI(t).provider()

	item, err := missing.planR2Resource(ctx, new(r2TestDecl(r2TestBucket)))
	if err != nil || item.Action != PlanCreate || item.Kind != "r2" {
		t.Fatalf("got (%+v, %v), want create", item, err)
	}

	existing := newR2FakeAPI(t).withExistingBucket().provider()

	item, err = existing.planR2Resource(ctx, new(r2TestDecl(r2TestBucket)))
	if err != nil || item.Action != PlanNoOp {
		t.Fatalf("got (%+v, %v), want no-op", item, err)
	}

	withCORS := r2TestDecl(r2TestBucket)
	withCORS.CORS = []config.CFR2CORSRule{r2TestCORSRule()}

	item, err = existing.planR2Resource(ctx, &withCORS)
	if err != nil || item.Action != PlanUpdate || item.Detail != "reconcile cors=1" {
		t.Fatalf("got (%+v, %v), want update with detail", item, err)
	}

	denied := newFakeCFAPI(t)
	denied.on(http.MethodGet, "/r2/buckets/"+r2TestBucket, func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFError(t, writer, http.StatusForbidden, "denied")
	})

	_, err = denied.provider().planR2Resource(ctx, new(r2TestDecl(r2TestBucket)))
	if err == nil || !strings.Contains(err.Error(), `plan r2 "uploads"`) {
		t.Fatalf("got %v, want wrapped lookup error", err)
	}
}

func TestEnsureR2Resource_CreatesAndReconcilesEverything(t *testing.T) {
	api := newR2FakeAPI(t)
	prov := api.provider()
	prov.provisioned = newResourceMap()

	decl := r2TestDecl(r2TestBucket)
	decl.LocationHint = "weur"
	decl.CORS = []config.CFR2CORSRule{r2TestCORSRule()}
	decl.Lifecycle = []config.CFR2Lifecycle{r2TestLifecycleRule()}
	decl.PublicDomain = "cdn.example.com"

	name, err := prov.ensureR2Resource(context.Background(), &decl)
	if err != nil || name != r2TestBucket {
		t.Fatalf("got (%q, %v)", name, err)
	}

	if !strings.Contains(api.body("/r2/buckets"), `"locationHint":"weur"`) {
		t.Errorf("create body = %s", api.body("/r2/buckets"))
	}

	if !strings.Contains(api.body("/cors"), `"origins":["https://a.example"]`) {
		t.Errorf("cors body = %s", api.body("/cors"))
	}

	if !strings.Contains(api.body("/lifecycle"), `"maxAge":86400`) {
		t.Errorf("lifecycle body = %s", api.body("/lifecycle"))
	}

	if got := api.body("/domains/custom"); !strings.Contains(got, `"zoneId":"zone-1"`) ||
		!strings.Contains(got, `"domain":"cdn.example.com"`) {
		t.Errorf("domain body = %s", got)
	}

	if !prov.provisioned.created["r2:uploads"] {
		t.Error("create was not recorded with markCreated")
	}
}

func TestEnsureR2Resource_ExistingBucketIsNotRecreated(t *testing.T) {
	api := newR2FakeAPI(t).withExistingBucket()

	name, err := api.provider().ensureR2Resource(context.Background(), new(r2TestDecl(r2TestBucket)))
	if err != nil || name != r2TestBucket {
		t.Fatalf("got (%q, %v)", name, err)
	}

	if api.called(http.MethodPost, "/r2/buckets") {
		t.Error("existing bucket must not be re-created")
	}
}

func TestEnsureR2Resource_CustomDomainConflictIsSuccess(t *testing.T) {
	api := newFakeCFAPI(t)
	api.on(http.MethodGet, "/r2/buckets/"+r2TestBucket, func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, map[string]any{"name": r2TestBucket})
	})
	api.on(http.MethodGet, "/zones", func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFResult(t, writer, []map[string]any{{"id": "zone-1"}})
	})
	api.on(http.MethodPost, "/domains/custom", func(writer http.ResponseWriter, _ *http.Request) {
		writeFakeCFError(t, writer, http.StatusConflict, "already attached")
	})

	decl := r2TestDecl(r2TestBucket)
	decl.PublicDomain = "cdn.example.com"
	decl.Zone = "example.com"

	_, err := api.provider().ensureR2Resource(context.Background(), &decl)
	if err != nil {
		t.Fatalf("409 on attach means already attached, got %v", err)
	}
}

func TestEnsureR2Resource_Errors(t *testing.T) {
	cases := []struct {
		name    string
		failing string // route suffix that fails.
		method  string
		status  int
		message string
		mutate  func(decl *config.CFR2Resource)
		wantSub string
	}{
		{
			name: "lookup", failing: "/r2/buckets/" + r2TestBucket, method: http.MethodGet,
			status: http.StatusForbidden, message: "denied", mutate: func(*config.CFR2Resource) {},
			wantSub: `get r2 bucket "uploads"`,
		},
		{
			name: "create", failing: "/r2/buckets", method: http.MethodPost,
			status: http.StatusBadRequest, message: "bad name", mutate: func(*config.CFR2Resource) {},
			wantSub: `create r2 bucket "uploads"`,
		},
		{
			name: "r2 not enabled", failing: "/r2/buckets", method: http.MethodPost,
			status: http.StatusForbidden, message: "R2 not enabled (10042)", mutate: func(*config.CFR2Resource) {},
			wantSub: "R2 is not enabled on your Cloudflare account yet",
		},
		{
			name: "cors", failing: "/cors", method: http.MethodPut,
			status: http.StatusBadRequest, message: "bad cors",
			mutate:  func(decl *config.CFR2Resource) { decl.CORS = []config.CFR2CORSRule{r2TestCORSRule()} },
			wantSub: `r2 "uploads" cors`,
		},
		{
			name: "lifecycle", failing: "/lifecycle", method: http.MethodPut,
			status: http.StatusBadRequest, message: "bad lifecycle",
			mutate:  func(decl *config.CFR2Resource) { decl.Lifecycle = []config.CFR2Lifecycle{r2TestLifecycleRule()} },
			wantSub: `r2 "uploads" lifecycle`,
		},
		{
			name: "custom domain", failing: "/domains/custom", method: http.MethodPost,
			status: http.StatusBadRequest, message: "bad domain",
			mutate:  func(decl *config.CFR2Resource) { decl.PublicDomain = "cdn.example.com" },
			wantSub: `r2 "uploads" public_domain "cdn.example.com": attach custom domain`,
		},
		{
			name: "zone lookup", failing: "/zones", method: http.MethodGet,
			status: http.StatusForbidden, message: "denied",
			mutate:  func(decl *config.CFR2Resource) { decl.PublicDomain = "cdn.example.com" },
			wantSub: "resolve zone for cdn.example.com",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			api := newFakeCFAPI(t)
			api.on(testCase.method, testCase.failing, func(writer http.ResponseWriter, _ *http.Request) {
				writeFakeCFError(t, writer, testCase.status, testCase.message)
			})

			fallback := newR2FakeAPI(t)
			for _, route := range fallback.routes {
				api.on(route.method, route.pathSuffix, route.respond)
			}

			decl := r2TestDecl(r2TestBucket)
			testCase.mutate(&decl)

			_, err := api.provider().ensureR2Resource(context.Background(), &decl)
			if err == nil || !strings.Contains(err.Error(), testCase.wantSub) {
				t.Fatalf("got %v, want error containing %q", err, testCase.wantSub)
			}
		})
	}
}

func TestEnsureR2Resource_NameRequired(t *testing.T) {
	_, err := newOfflineCFTestProvider().ensureR2Resource(context.Background(), new(r2TestDecl("")))
	if !errors.Is(err, errR2ResourceNameRequired) {
		t.Fatalf("got %v, want errR2ResourceNameRequired", err)
	}
}

func TestFindR2BucketName_NotFound(t *testing.T) {
	name, err := newFakeCFAPI(t).provider().findR2BucketName(context.Background(), r2TestBucket)
	if err != nil || name != "" {
		t.Fatalf("got (%q, %v), want absent", name, err)
	}
}

func TestDeleteR2Resource_JurisdictionNeedsManualCleanup(t *testing.T) {
	err := newOfflineCFTestProvider().deleteR2Resource(context.Background(), "eu-uploads", "eu")
	if !errors.Is(err, errR2JurisdictionManualDelete) {
		t.Fatalf("got %v, want errR2JurisdictionManualDelete", err)
	}

	want := `r2 bucket "eu-uploads" is in jurisdiction "eu": empty and delete it manually ` +
		"(dashboard or `wrangler r2 bucket delete eu-uploads --jurisdiction eu`)"
	if err.Error() != want {
		t.Errorf("message changed:\n got %s\nwant %s", err, want)
	}
}
