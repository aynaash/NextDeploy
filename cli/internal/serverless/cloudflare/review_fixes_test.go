package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6/dns"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// --- rollback ---------------------------------------------------------------.

func dep(version, message, triggeredBy string) workers.Deployment {
	return workers.Deployment{
		Versions:    []workers.DeploymentVersion{{VersionID: version, Percentage: 100}},
		Annotations: workers.DeploymentAnnotations{WorkersMessage: message, WorkersTriggeredBy: triggeredBy},
	}
}

func TestSelectRollbackVersion(t *testing.T) {
	rollbackTo := func(version string) workers.Deployment {
		return dep(version, rollbackDeploymentMessage+version, "")
	}

	cases := []struct {
		name    string
		history []workers.Deployment // newest first.
		steps   int
		want    string
		wantErr bool
	}{
		{"one step back", []workers.Deployment{dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")}, 1, "v1", false},
		{"two steps back", []workers.Deployment{dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")}, 2, "v0", false},
		{
			// ship v0, v1, v2(bad); rollback → v1; rollback again must reach v0,
			// not re-activate v2 (what counting raw deployments did).
			"second rollback keeps going back",
			[]workers.Deployment{rollbackTo("v1"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")},
			1, "v0", false,
		},
		{
			// After rolling back from v2 and shipping v3, rolling back v3 must not
			// land on v2, the version that was already rolled back from.
			"skips a version already rolled back from",
			[]workers.Deployment{
				dep("v3", "", ""), rollbackTo("v1"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", ""),
			},
			1, "v1", false,
		},
		{
			// ship v0, v1, v2; roll back two steps to v0; ship v3. Rolling back
			// v3 returns to v0 (live just before it), not v1.
			"a rollback target counts as previously live",
			[]workers.Deployment{
				dep("v3", "", ""), rollbackTo("v0"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", ""),
			},
			1, "v0", false,
		},
		{
			"dashboard/wrangler rollbacks count as rollbacks",
			[]workers.Deployment{dep("v1", "", "rollback"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")},
			1, "v0", false,
		},
		{
			"repeated redeploys of the same version collapse",
			[]workers.Deployment{dep("v2", "", ""), dep("v2", "", ""), dep("v1", "", "")},
			1, "v1", false,
		},
		{"not enough history", []workers.Deployment{dep("v1", "", ""), dep("v0", "", "")}, 2, "", true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := selectRollbackVersion(testCase.history, testCase.steps)
			if testCase.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %q", got)
				}

				return
			}

			if err != nil || got != testCase.want {
				t.Fatalf("selectRollbackVersion = %q, %v; want %q", got, err, testCase.want)
			}
		})
	}
}

// --- zone_settings ------------------------------------------------------------.

func TestZoneTTLEditBody_KeepsMXPriorityAndSkipsSRV(t *testing.T) {
	mxRecord := dns.RecordResponse{
		Name: "example.com", Type: "MX", Content: "mx2.mail.example.com", Priority: 20, TTL: 3600,
	}

	body, handled := zoneTTLEditBody(&mxRecord, 300)
	if !handled {
		t.Fatal("MX records should be handled")
	}

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any

	err = json.Unmarshal(raw, &got)
	if err != nil {
		t.Fatalf("decode MX edit body: %v", err)
	}

	if got["priority"] != 20.0 || got["ttl"] != 300.0 {
		t.Fatalf("MX edit must keep priority 20 and set ttl 300, got %s", raw)
	}

	srvRecord := dns.RecordResponse{
		Name: "_sip._tcp.example.com", Type: "SRV", Content: "5 5060 sip.example.com", Priority: 10,
	}

	_, handled = zoneTTLEditBody(&srvRecord, 300)
	if handled {
		t.Fatal("SRV records must be skipped, not rewritten")
	}

	_, handled = zoneTTLEditBody(&dns.RecordResponse{Name: "example.com", Type: "A", Content: "1.2.3.4"}, 300)
	if !handled {
		t.Fatal("A records should be handled")
	}
}

// --- custom domains -----------------------------------------------------------.

type domainMock struct {
	mu       sync.Mutex
	bodies   []map[string]any
	conflict map[string]bool // hostname → respond 409.
}

// newReviewFixesDomainMock returns a domainMock that answers 409 for every
// hostname in conflictHosts.
func newReviewFixesDomainMock(conflictHosts ...string) *domainMock {
	conflict := make(map[string]bool, len(conflictHosts))
	for _, host := range conflictHosts {
		conflict[host] = true
	}

	return &domainMock{mu: sync.Mutex{}, bodies: nil, conflict: conflict}
}

func (m *domainMock) handler(t *testing.T) http.Handler {
	t.Helper()

	return http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/zones" {
			writeDomainMockZones(writer, req.URL.Query().Get("name"))

			return
		}

		if req.Method != http.MethodPut || !strings.HasSuffix(req.URL.Path, "/workers/domains") {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			writeApplySliceJSON(writer, http.StatusNotImplemented, applySliceErrorEnvelope(0, "unexpected request"))

			return
		}

		var body map[string]any

		err := json.NewDecoder(req.Body).Decode(&body)
		if err != nil {
			t.Errorf("decode domain attach body: %v", err)
		}

		m.mu.Lock()
		m.bodies = append(m.bodies, body)
		m.mu.Unlock()

		host, isString := body["hostname"].(string)
		if isString && m.conflict[host] {
			writeApplySliceJSON(writer, http.StatusConflict,
				applySliceErrorEnvelope(100117, "hostname already has externally managed DNS records"))

			return
		}

		writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{}))
	})
}

// writeDomainMockZones answers a zone lookup: the account holds only
// example.com.
func writeDomainMockZones(writer http.ResponseWriter, name string) {
	result := []any{}
	if name == "example.com" {
		result = append(result, map[string]any{"id": "zone-example", "name": name})
	}

	writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(result))
}

func newDomainTestProvider(t *testing.T, mock *domainMock) *CloudflareProvider {
	t.Helper()

	return newApplySliceServerProvider(t, mock.handler(t))
}

// reviewFixesBoolField reports whether body[key] is a JSON boolean equal to want.
func reviewFixesBoolField(body map[string]any, key string, want bool) bool {
	value, isBool := body[key].(bool)

	return isBool && value == want
}

// reviewFixesAppConfig returns a config for app "app", optionally on domain.
func reviewFixesAppConfig(domain string) *config.NextDeployConfig {
	cfg := new(config.NextDeployConfig)
	cfg.App.Name = "app"
	cfg.App.Domain.Name = domain

	return cfg
}

func TestReviewFixesBoolField(t *testing.T) {
	t.Parallel()

	body := map[string]any{"yes": true, "no": false, "str": "false"}

	cases := []struct {
		key  string
		want bool
		ok   bool
	}{
		{"yes", true, true},
		{"yes", false, false},
		{"no", false, true},
		{"str", false, false},
		{"missing", false, false},
	}
	for _, testCase := range cases {
		if got := reviewFixesBoolField(body, testCase.key, testCase.want); got != testCase.ok {
			t.Errorf("reviewFixesBoolField(%q, %v) = %v, want %v", testCase.key, testCase.want, got, testCase.ok)
		}
	}
}

func TestAttachEdgeRoutes_AutoDerivedHostnamesNeverTakeOver(t *testing.T) {
	mock := newReviewFixesDomainMock("www.example.com")
	provider := newDomainTestProvider(t, mock)

	provider.attachEdgeRoutes(context.Background(), "app-worker", reviewFixesAppConfig("example.com"), nil)

	if len(mock.bodies) != 2 {
		t.Fatalf("expected apex + www attach attempts, got %d", len(mock.bodies))
	}

	for _, body := range mock.bodies {
		if !reviewFixesBoolField(body, "override_existing_dns_record", false) ||
			!reviewFixesBoolField(body, "override_existing_origin", false) {
			t.Fatalf("auto-derived hostname %v must not override existing DNS/origin: %v", body["hostname"], body)
		}
	}
}

func TestAttachEdgeRoutes_DeclaredCustomDomainsTakeOver(t *testing.T) {
	mock := newReviewFixesDomainMock()
	provider := newDomainTestProvider(t, mock)

	cfBlock := new(config.CloudflareConfig)
	cfBlock.CustomDomains = []config.CFCustomDomain{{Hostname: "app.example.com", ZoneID: "", ZoneName: ""}}

	provider.attachEdgeRoutes(context.Background(), "app-worker", reviewFixesAppConfig(""), cfBlock)

	if len(mock.bodies) != 1 ||
		!reviewFixesBoolField(mock.bodies[0], "override_existing_dns_record", true) ||
		!reviewFixesBoolField(mock.bodies[0], "override_existing_origin", true) {
		t.Fatalf("explicitly declared custom domain should take over, got %v", mock.bodies)
	}
}

// --- R2 jurisdiction -------------------------------------------------------------.

type r2Mock struct {
	mu       sync.Mutex
	requests []string // "METHOD path jurisdiction=<header>".
	existsIn string   // jurisdiction the bucket exists in.
}

func (m *r2Mock) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	jurisdiction := req.Header.Get("Cf-R2-Jurisdiction")

	m.mu.Lock()
	m.requests = append(m.requests, req.Method+" "+req.URL.Path+" jurisdiction="+jurisdiction)
	m.mu.Unlock()

	if req.Method == http.MethodGet && jurisdiction != m.existsIn {
		// Real R2 behavior: a jurisdiction bucket is invisible without the header.
		writeApplySliceJSON(writer, http.StatusNotFound, applySliceErrorEnvelope(10006, "bucket not found"))

		return
	}

	writeApplySliceJSON(writer, http.StatusOK, applySliceSuccessEnvelope(map[string]any{"name": "eu-uploads"}))
}

// reviewFixesR2Resource returns an R2 resource declaration with every field set.
func reviewFixesR2Resource(name, jurisdiction string, cors []config.CFR2CORSRule) config.CFR2Resource {
	return config.CFR2Resource{
		Name:         name,
		Binding:      "",
		LocationHint: "",
		Jurisdiction: jurisdiction,
		StorageClass: "",
		PublicDomain: "",
		Zone:         "",
		CORS:         cors,
		Lifecycle:    nil,
		Shared:       false,
		Protect:      false,
	}
}

func TestEnsureR2Resource_SendsJurisdictionEverywhere(t *testing.T) {
	mock := &r2Mock{mu: sync.Mutex{}, requests: nil, existsIn: "eu"}
	provider := newApplySliceServerProvider(t, mock)

	decl := reviewFixesR2Resource("eu-uploads", "eu", []config.CFR2CORSRule{{
		ID:             "",
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET"},
		AllowedHeaders: nil,
		ExposeHeaders:  nil,
		MaxAgeSeconds:  0,
	}})

	_, err := provider.ensureR2Resource(context.Background(), &decl)
	if err != nil {
		t.Fatal(err)
	}

	for _, req := range mock.requests {
		if strings.HasPrefix(req, "POST") && strings.HasSuffix(strings.Fields(req)[1], "/r2/buckets") {
			t.Fatalf("existing EU bucket must be found, not re-created; requests=%v", mock.requests)
		}

		if !strings.HasSuffix(req, "jurisdiction=eu") {
			t.Fatalf("every R2 call for an EU bucket must carry the jurisdiction header: %q", req)
		}
	}
}

func TestDeleteR2Resource_RefusesJurisdictionBucket(t *testing.T) {
	provider := newApplySliceProvider(nil, "")

	err := provider.deleteR2Resource(context.Background(), "eu-uploads", "eu")
	if err == nil || isCFNotFound(err) {
		t.Fatalf("expected a manual-cleanup error (not a not-found), got %v", err)
	}
	// Through the teardown path the record is kept and reported, never tombstoned.
	if !strings.Contains(err.Error(), "delete it manually") {
		t.Fatalf("error should explain the manual step: %v", err)
	}

	record := cfstate.Record{
		Kind:         "r2",
		Name:         "eu-uploads",
		ID:           "eu-uploads",
		UpdatedAt:    "",
		DeletedAt:    "",
		ConfigHash:   "",
		Protected:    false,
		Adopted:      false,
		Jurisdiction: "eu",
	}

	err = provider.deleteProvisionedRecord(context.Background(), &record)
	if err == nil || !strings.Contains(err.Error(), `jurisdiction "eu"`) {
		t.Fatalf("teardown must pass the record's jurisdiction through to the R2 driver, got %v", err)
	}
}

func TestBuildBindings_R2JurisdictionFromResources(t *testing.T) {
	resources := new(config.CFResources)
	resources.R2 = []config.CFR2Resource{
		reviewFixesR2Resource("eu-uploads", "eu", nil),
		reviewFixesR2Resource("plain", "", nil),
	}

	bindingDecls := new(config.CFBindings)
	bindingDecls.R2 = []config.CFR2Binding{
		{Name: "UPLOADS", Bucket: "", Ref: "eu-uploads"},
		{Name: "PLAIN", Bucket: "", Ref: "plain"},
	}

	cfBlock := new(config.CloudflareConfig)
	cfBlock.Resources = resources
	cfBlock.Bindings = bindingDecls

	resolve := func(_, name string) (string, bool) { return name, true }

	bindings, err := buildBindings(cfBlock, "assets-bucket", resolve)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(bindings)
	if err != nil {
		t.Fatalf("marshal bindings: %v", err)
	}

	var out []map[string]any

	err = json.Unmarshal(raw, &out)
	if err != nil {
		t.Fatalf("decode bindings: %v", err)
	}

	found := map[string]any{}

	for _, binding := range out {
		name, isString := binding["name"].(string)
		if isString && (name == "UPLOADS" || name == "PLAIN") {
			found[name] = binding["jurisdiction"]
		}
	}

	if found["UPLOADS"] != "eu" {
		t.Fatalf("EU bucket binding must carry jurisdiction=eu, got %s", raw)
	}

	if found["PLAIN"] != nil {
		t.Fatalf("default-jurisdiction binding must not set jurisdiction, got %s", raw)
	}
}

// --- Hyperdrive ---------------------------------------------------------------------.

func TestResolveHyperdriveOrigin_ParseErrorDoesNotLeakPassword(t *testing.T) {
	const password = "p%zzw0rd-very-secret" // #nosec G101 -- test fixture asserting it never leaks

	_, err := resolveHyperdriveOriginWithConfig(t.Context(), &config.CFHyperdriveResource{
		Name:                  "db",
		Binding:               "",
		Origin:                "postgres://admin:" + password + "@db.example.com:5432/app",
		OriginEnv:             "",
		AccessClientIDEnv:     "",
		AccessClientSecretEnv: "",
		Caching:               nil,
		Shared:                false,
	}, nil)
	if err == nil {
		t.Fatal("expected a parse error for an unescaped % in the password")
	}

	for _, leaked := range []string{password, "%zz", "w0rd", "admin:"} {
		if strings.Contains(err.Error(), leaked) {
			t.Fatalf("error leaks credential material %q: %v", leaked, err)
		}
	}

	var unwrapped interface{ Unwrap() error }
	if errors.As(err, &unwrapped) && unwrapped.Unwrap() != nil && strings.Contains(unwrapped.Unwrap().Error(), "w0rd") {
		t.Fatal("wrapped error leaks the password")
	}
}
