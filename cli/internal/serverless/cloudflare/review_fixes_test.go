package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/dns"
	"github.com/cloudflare/cloudflare-go/v6/option"
	"github.com/cloudflare/cloudflare-go/v6/workers"

	"github.com/aynaash/nextdeploy/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/shared"
	"github.com/aynaash/nextdeploy/shared/config"
)

// --- rollback ---------------------------------------------------------------.

func dep(version, message, triggeredBy string) workers.Deployment {
	return workers.Deployment{
		Versions:    []workers.DeploymentVersion{{VersionID: version, Percentage: 100}},
		Annotations: workers.DeploymentAnnotations{WorkersMessage: message, WorkersTriggeredBy: triggeredBy},
	}
}

func TestSelectRollbackVersion(t *testing.T) {
	rb := func(v string) workers.Deployment { return dep(v, rollbackDeploymentMessage+v, "") }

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
			[]workers.Deployment{rb("v1"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")},
			1, "v0", false,
		},
		{
			// After rolling back from v2 and shipping v3, rolling back v3 must not
			// land on v2, the version that was already rolled back from.
			"skips a version already rolled back from",
			[]workers.Deployment{dep("v3", "", ""), rb("v1"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")},
			1, "v1", false,
		},
		{
			// ship v0, v1, v2; roll back two steps to v0; ship v3. Rolling back
			// v3 returns to v0 (live just before it), not v1.
			"a rollback target counts as previously live",
			[]workers.Deployment{dep("v3", "", ""), rb("v0"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")},
			1, "v0", false,
		},
		{
			"dashboard/wrangler rollbacks count as rollbacks",
			[]workers.Deployment{dep("v1", "", "rollback"), dep("v2", "", ""), dep("v1", "", ""), dep("v0", "", "")},
			1, "v0", false,
		},
		{"repeated redeploys of the same version collapse", []workers.Deployment{dep("v2", "", ""), dep("v2", "", ""), dep("v1", "", "")}, 1, "v1", false},
		{"not enough history", []workers.Deployment{dep("v1", "", ""), dep("v0", "", "")}, 2, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectRollbackVersion(tc.history, tc.steps)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %q", got)
				}

				return
			}

			if err != nil || got != tc.want {
				t.Fatalf("selectRollbackVersion = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// --- zone_settings ------------------------------------------------------------.

func TestZoneTTLEditBody_KeepsMXPriorityAndSkipsSRV(t *testing.T) {
	mx := dns.RecordResponse{Name: "example.com", Type: "MX", Content: "mx2.mail.example.com", Priority: 20, TTL: 3600}

	body, ok := zoneTTLEditBody(&mx, 300)
	if !ok {
		t.Fatal("MX records should be handled")
	}

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any

	_ = json.Unmarshal(raw, &got)
	if got["priority"] != 20.0 || got["ttl"] != 300.0 {
		t.Fatalf("MX edit must keep priority 20 and set ttl 300, got %s", raw)
	}

	if _, ok := zoneTTLEditBody(&dns.RecordResponse{Name: "_sip._tcp.example.com", Type: "SRV", Content: "5 5060 sip.example.com", Priority: 10}, 300); ok {
		t.Fatal("SRV records must be skipped, not rewritten")
	}

	if _, ok := zoneTTLEditBody(&dns.RecordResponse{Name: "example.com", Type: "A", Content: "1.2.3.4"}, 300); !ok {
		t.Fatal("A records should be handled")
	}
}

// --- custom domains -----------------------------------------------------------.

type domainMock struct {
	mu       sync.Mutex
	bodies   []map[string]any
	conflict map[string]bool // hostname → respond 409.
}

func (m *domainMock) server(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/workers/domains") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotImplemented)

			return
		}

		var body map[string]any

		_ = json.NewDecoder(r.Body).Decode(&body)

		m.mu.Lock()
		m.bodies = append(m.bodies, body)
		m.mu.Unlock()

		if host, _ := body["hostname"].(string); m.conflict[host] {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":100117,"message":"hostname already has externally managed DNS records"}],"messages":[],"result":null}`)

			return
		}

		_, _ = io.WriteString(w, `{"success":true,"errors":[],"messages":[],"result":{}}`)
	}))
}

func newDomainTestProvider(t *testing.T, m *domainMock) *CloudflareProvider {
	srv := m.server(t)
	t.Cleanup(srv.Close)

	return &CloudflareProvider{
		log:       shared.PackageLogger("test", ""),
		cf:        cloudflare.NewClient(option.WithBaseURL(srv.URL+"/"), option.WithAPIToken("t"), option.WithMaxRetries(0)),
		accountID: "acc123",
	}
}

func TestAttachEdgeRoutes_AutoDerivedHostnamesNeverTakeOver(t *testing.T) {
	m := &domainMock{conflict: map[string]bool{"www.example.com": true}}
	p := newDomainTestProvider(t, m)
	cfg := &config.NextDeployConfig{App: config.AppConfig{Name: "app", Domain: config.DomainConfig{Name: "example.com"}}}

	p.attachEdgeRoutes(context.Background(), "app-worker", cfg, nil)

	if len(m.bodies) != 2 {
		t.Fatalf("expected apex + www attach attempts, got %d", len(m.bodies))
	}

	for _, b := range m.bodies {
		if b["override_existing_dns_record"] != false || b["override_existing_origin"] != false {
			t.Fatalf("auto-derived hostname %v must not override existing DNS/origin: %v", b["hostname"], b)
		}
	}
}

func TestAttachEdgeRoutes_DeclaredCustomDomainsTakeOver(t *testing.T) {
	m := &domainMock{}
	p := newDomainTestProvider(t, m)
	cfg := &config.NextDeployConfig{App: config.AppConfig{Name: "app"}}
	cf := &config.CloudflareConfig{CustomDomains: []config.CFCustomDomain{{Hostname: "app.example.com"}}}

	p.attachEdgeRoutes(context.Background(), "app-worker", cfg, cf)

	if len(m.bodies) != 1 || m.bodies[0]["override_existing_dns_record"] != true || m.bodies[0]["override_existing_origin"] != true {
		t.Fatalf("explicitly declared custom domain should take over, got %v", m.bodies)
	}
}

// --- R2 jurisdiction -------------------------------------------------------------.

type r2Mock struct {
	mu       sync.Mutex
	requests []string // "METHOD path jurisdiction=<header>".
	existsIn string   // jurisdiction the bucket exists in.
}

func (m *r2Mock) server(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j := r.Header.Get("Cf-R2-Jurisdiction")

		m.mu.Lock()
		m.requests = append(m.requests, r.Method+" "+r.URL.Path+" jurisdiction="+j)
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodGet && j != m.existsIn {
			// Real R2 behavior: a jurisdiction bucket is invisible without the header.
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":10006,"message":"bucket not found"}],"messages":[],"result":null}`)

			return
		}

		_, _ = io.WriteString(w, `{"success":true,"errors":[],"messages":[],"result":{"name":"eu-uploads"}}`)
	}))
}

func TestEnsureR2Resource_SendsJurisdictionEverywhere(t *testing.T) {
	m := &r2Mock{existsIn: "eu"}
	srv := m.server(t)
	t.Cleanup(srv.Close)
	p := &CloudflareProvider{
		log:       shared.PackageLogger("test", ""),
		cf:        cloudflare.NewClient(option.WithBaseURL(srv.URL+"/"), option.WithAPIToken("t"), option.WithMaxRetries(0)),
		accountID: "acc123",
	}

	decl := config.CFR2Resource{
		Name:         "eu-uploads",
		Jurisdiction: "eu",
		CORS:         []config.CFR2CORSRule{{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}}},
	}
	if _, err := p.ensureR2Resource(context.Background(), decl); err != nil {
		t.Fatal(err)
	}

	for _, req := range m.requests {
		if strings.HasPrefix(req, "POST") && strings.HasSuffix(strings.Fields(req)[1], "/r2/buckets") {
			t.Fatalf("existing EU bucket must be found, not re-created; requests=%v", m.requests)
		}

		if !strings.HasSuffix(req, "jurisdiction=eu") {
			t.Fatalf("every R2 call for an EU bucket must carry the jurisdiction header: %q", req)
		}
	}
}

func TestDeleteR2Resource_RefusesJurisdictionBucket(t *testing.T) {
	p := &CloudflareProvider{log: shared.PackageLogger("test", "")}

	err := p.deleteR2Resource(context.Background(), "eu-uploads", "eu")
	if err == nil || isCFNotFound(err) {
		t.Fatalf("expected a manual-cleanup error (not a not-found), got %v", err)
	}
	// Through the teardown path the record is kept and reported, never tombstoned.
	if !strings.Contains(err.Error(), "delete it manually") {
		t.Fatalf("error should explain the manual step: %v", err)
	}

	err = p.deleteProvisionedRecord(context.Background(), &cfstate.Record{Kind: "r2", Name: "eu-uploads", ID: "eu-uploads", Jurisdiction: "eu"})
	if err == nil || !strings.Contains(err.Error(), `jurisdiction "eu"`) {
		t.Fatalf("teardown must pass the record's jurisdiction through to the R2 driver, got %v", err)
	}
}

func TestBuildBindings_R2JurisdictionFromResources(t *testing.T) {
	cf := &config.CloudflareConfig{
		Resources: &config.CFResources{R2: []config.CFR2Resource{{Name: "eu-uploads", Jurisdiction: "eu"}, {Name: "plain"}}},
		Bindings:  &config.CFBindings{R2: []config.CFR2Binding{{Name: "UPLOADS", Ref: "eu-uploads"}, {Name: "PLAIN", Ref: "plain"}}},
	}
	resolve := func(kind, name string) (string, bool) { return name, true }

	bindings, err := buildBindings(cf, "assets-bucket", resolve)
	if err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(bindings)

	var out []map[string]any

	_ = json.Unmarshal(raw, &out)
	found := map[string]any{}

	for _, b := range out {
		if name, _ := b["name"].(string); name == "UPLOADS" || name == "PLAIN" {
			found[name] = b["jurisdiction"]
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

	_, err := resolveHyperdriveOrigin(config.CFHyperdriveResource{
		Name:   "db",
		Origin: "postgres://admin:" + password + "@db.example.com:5432/app",
	})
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
