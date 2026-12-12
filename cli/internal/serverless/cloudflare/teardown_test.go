package cloudflare

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/cloudflare/cloudflare-go/v6"
	"github.com/cloudflare/cloudflare-go/v6/option"

	"github.com/aynaash/nextdeploy/v2/cli/internal/serverless/cloudflare/cfstate"
	"github.com/aynaash/nextdeploy/v2/shared"
	"github.com/aynaash/nextdeploy/v2/shared/config"
)

// teardownMock records the (method, path) of every request and replies with the
// configured status + a Cloudflare-shaped envelope.
type teardownMock struct {
	mu       sync.Mutex
	requests []string
	status   int // 0 → 200
}

func (m *teardownMock) handler() http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		m.mu.Lock()
		m.requests = append(m.requests, req.Method+" "+req.URL.Path)
		m.mu.Unlock()

		status := m.status
		if status == 0 {
			status = http.StatusOK
		}

		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)

		body := `{"success":true,"errors":[],"messages":[],"result":{}}`
		if status >= http.StatusBadRequest {
			body = `{"success":false,"errors":[{"code":10000,"message":"nope"}],"messages":[],"result":null}`
		}

		_, err := io.WriteString(writer, body)
		if err != nil {
			m.mu.Lock()
			m.requests = append(m.requests, "WRITE-ERROR "+err.Error())
			m.mu.Unlock()
		}
	})
}

func (m *teardownMock) hit(substr string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, req := range m.requests {
		if strings.Contains(req, substr) {
			return true
		}
	}

	return false
}

// errTeardownTestBoom is a stand-in non-API error for teardown tests.
var errTeardownTestBoom = errors.New("boom")

func newTeardownMock(status int) *teardownMock {
	return &teardownMock{mu: sync.Mutex{}, requests: nil, status: status}
}

func newTeardownTestProvider(t *testing.T, m *teardownMock) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(m.handler())
	t.Cleanup(srv.Close)

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.cf = cloudflare.NewClient(
		option.WithBaseURL(srv.URL+"/"),
		option.WithAPIToken("test-token"),
		option.WithMaxRetries(0),
	)
	provider.accountID = "acc123"

	return provider
}

func TestDeleteProvisionedResource_UnknownKind(t *testing.T) {
	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")

	err := provider.deleteProvisionedResource(context.Background(), "mystery", "x")
	if err == nil {
		t.Fatal("expected an error for an unknown resource kind")
	}

	if !errors.Is(err, errUnknownTeardownResourceKind) || err.Error() != `unknown resource kind "mystery"` {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestDeleteProvisionedResource_EachKind(t *testing.T) {
	cases := map[string]struct{ kind, id, pathPart string }{
		"d1":         {"d1", "db-uuid", "/d1/database/db-uuid"},
		"kv":         {"kv", "ns-id", "/storage/kv/namespaces/ns-id"},
		"hyperdrive": {"hyperdrive", "hd-id", "/hyperdrive/configs/hd-id"},
		"vectorize":  {"vectorize", "idx-name", "/vectorize/v2/indexes/idx-name"},
		"queue":      {"queue", "q-id", "/queues/q-id"},
		"ai_gateway": {"ai_gateway", "gw-slug", "gateways/gw-slug"},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			mock := newTeardownMock(0)
			provider := newTeardownTestProvider(t, mock)

			err := provider.deleteProvisionedResource(context.Background(), testCase.kind, testCase.id)
			if err != nil {
				t.Fatalf("delete %s: %v", testCase.kind, err)
			}

			if !mock.hit("DELETE") || !mock.hit(testCase.pathPart) {
				t.Errorf("%s: expected a DELETE hitting %q; requests=%v", testCase.kind, testCase.pathPart, mock.requests)
			}
		})
	}
}

func TestIsCFNotFound(t *testing.T) {
	// A 404 from the API → isCFNotFound true (treated as already-gone).
	p404 := newTeardownTestProvider(t, newTeardownMock(http.StatusNotFound))

	err := p404.deleteProvisionedResource(context.Background(), "d1", "gone")
	if err == nil || !isCFNotFound(err) {
		t.Fatalf("expected a 404 recognized by isCFNotFound, got %v", err)
	}

	if !strings.Contains(err.Error(), `delete d1 "gone"`) {
		t.Errorf("delete error should name kind and id: %v", err)
	}

	// A 500 → not a not-found (must surface as a real failure).
	p500 := newTeardownTestProvider(t, newTeardownMock(http.StatusInternalServerError))

	err = p500.deleteProvisionedResource(context.Background(), "d1", "boom")
	if err == nil || isCFNotFound(err) {
		t.Fatalf("expected a non-404 error, got %v", err)
	}
}

func TestIsCFConflict(t *testing.T) {
	provider := newTeardownTestProvider(t, newTeardownMock(http.StatusConflict))

	err := provider.deleteProvisionedResource(context.Background(), "kv", "taken")
	if !isCFConflict(err) || isCFNotFound(err) {
		t.Errorf("409 should be a conflict and not a not-found: %v", err)
	}

	if isCFConflict(errTeardownTestBoom) || isCFConflict(nil) {
		t.Error("non-API errors are not conflicts")
	}
}

func TestWrapTeardownDeleteErr(t *testing.T) {
	err := wrapTeardownDeleteErr("kv", "id", nil)
	if err != nil {
		t.Errorf("nil error must stay nil, got %v", err)
	}

	err = wrapTeardownDeleteErr("kv", "ns-1", errTeardownTestBoom)
	if !errors.Is(err, errTeardownTestBoom) || err.Error() != `delete kv "ns-1": boom` {
		t.Errorf("unexpected wrap: %v", err)
	}
}

func TestR2ObjectIdentifiers(t *testing.T) {
	objects := []s3types.Object{{Key: awsv2.String("a")}, {Key: awsv2.String("b/c")}}

	ids := r2ObjectIdentifiers(objects)
	if len(ids) != 2 || awsv2.ToString(ids[0].Key) != "a" || awsv2.ToString(ids[1].Key) != "b/c" {
		t.Errorf("unexpected identifiers: %+v", ids)
	}

	if got := r2ObjectIdentifiers(nil); len(got) != 0 {
		t.Errorf("nil objects → %v", got)
	}
}

// s3SweepStub serves just enough of the S3 API for sweepR2Bucket: one
// ListObjectsV2 page and DeleteObjects.
type s3SweepStub struct {
	mu          sync.Mutex
	listXML     string
	listStatus  int
	deleteCalls int
	deleteBody  string
	deleteFails bool
	// deleteResult, when set, replaces the empty DeleteResult of a 200 reply.
	deleteResult string
}

func (s *s3SweepStub) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	writer.Header().Set("Content-Type", "application/xml")

	payload := s.listXML
	status := s.listStatus

	if req.Method == http.MethodPost && req.URL.Query().Has("delete") {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			status = http.StatusBadRequest
		}

		s.deleteCalls++
		s.deleteBody = string(raw)
		payload = `<?xml version="1.0" encoding="UTF-8"?><DeleteResult></DeleteResult>`

		if s.deleteResult != "" {
			payload = s.deleteResult
		}

		if s.deleteFails {
			status = http.StatusInternalServerError
			payload = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code>` +
				`<Message>boom</Message></Error>`
		}
	}

	if status == 0 {
		status = http.StatusOK
	}

	writer.WriteHeader(status)

	_, err := io.WriteString(writer, payload)
	if err != nil {
		s.deleteBody = "WRITE-ERROR " + err.Error()
	}
}

func newS3SweepStub(listXML string, listStatus int, deleteFails bool) *s3SweepStub {
	return &s3SweepStub{
		mu:           sync.Mutex{},
		listXML:      listXML,
		listStatus:   listStatus,
		deleteCalls:  0,
		deleteBody:   "",
		deleteFails:  deleteFails,
		deleteResult: "",
	}
}

func newS3SweepProvider(t *testing.T, stub *s3SweepStub) *CloudflareProvider {
	t.Helper()

	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)

	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")
	provider.r2s3 = s3.New(s3.Options{
		Region:       "auto",
		BaseEndpoint: awsv2.String(srv.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("akid", "secret", ""),
		UsePathStyle: true,
		HTTPClient:   srv.Client(),
		Retryer:      awsv2.NopRetryer{},
	})

	return provider
}

const s3SweepTwoObjects = `<?xml version="1.0" encoding="UTF-8"?>` +
	`<ListBucketResult><Name>bkt</Name><KeyCount>2</KeyCount><IsTruncated>false</IsTruncated>` +
	`<Contents><Key>a.txt</Key></Contents><Contents><Key>b/c.txt</Key></Contents></ListBucketResult>`

func TestSweepR2Bucket(t *testing.T) {
	empty := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<ListBucketResult><Name>bkt</Name><KeyCount>0</KeyCount><IsTruncated>false</IsTruncated></ListBucketResult>`
	noSuchBucket := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code>` +
		`<Message>gone</Message></Error>`

	cases := []struct {
		name        string
		stub        *s3SweepStub
		wantErr     string
		wantDeletes int
	}{
		{
			name:        "deletes listed objects",
			stub:        newS3SweepStub(s3SweepTwoObjects, 0, false),
			wantErr:     "",
			wantDeletes: 1,
		},
		{
			name:        "empty bucket makes no delete call",
			stub:        newS3SweepStub(empty, 0, false),
			wantErr:     "",
			wantDeletes: 0,
		},
		{
			name:        "missing bucket is already swept",
			stub:        newS3SweepStub(noSuchBucket, http.StatusNotFound, false),
			wantErr:     "",
			wantDeletes: 0,
		},
		{
			name: "list failure",
			stub: newS3SweepStub(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code></Error>`,
				http.StatusForbidden, false),
			wantErr:     "list objects:",
			wantDeletes: 0,
		},
		{
			name:        "delete failure",
			stub:        newS3SweepStub(s3SweepTwoObjects, 0, true),
			wantErr:     "delete objects:",
			wantDeletes: 1,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			provider := newS3SweepProvider(t, testCase.stub)

			err := provider.sweepR2Bucket(t.Context(), "bkt")
			if testCase.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)) {
				t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
			}

			if testCase.stub.deleteCalls != testCase.wantDeletes {
				t.Errorf("delete calls = %d, want %d", testCase.stub.deleteCalls, testCase.wantDeletes)
			}
		})
	}
}

func TestSweepR2Bucket_DeleteBodyListsEveryKey(t *testing.T) {
	stub := newS3SweepStub(s3SweepTwoObjects, 0, false)
	provider := newS3SweepProvider(t, stub)

	err := provider.sweepR2Bucket(t.Context(), "bkt")
	if err != nil {
		t.Fatalf("sweepR2Bucket: %v", err)
	}

	for _, key := range []string{"<Key>a.txt</Key>", "<Key>b/c.txt</Key>"} {
		if !strings.Contains(stub.deleteBody, key) {
			t.Errorf("delete body %s missing %s", stub.deleteBody, key)
		}
	}
}

// S3-style DeleteObjects answers 200 and lists the keys it could not delete;
// those must fail the sweep rather than be counted as swept.
func TestSweepR2Bucket_PerKeyDeleteErrorsFail(t *testing.T) {
	stub := newS3SweepStub(s3SweepTwoObjects, 0, false)
	stub.deleteResult = `<?xml version="1.0" encoding="UTF-8"?><DeleteResult>` +
		`<Deleted><Key>a.txt</Key></Deleted>` +
		`<Error><Key>b/c.txt</Key><Code>AccessDenied</Code><Message>denied</Message></Error></DeleteResult>`
	provider := newS3SweepProvider(t, stub)

	err := provider.sweepR2Bucket(t.Context(), "bkt")
	if err == nil || !strings.Contains(err.Error(), "b/c.txt") || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("err = %v, want the undeleted key and its code", err)
	}
}

func TestSweepR2Bucket_NoCredentialsFails(t *testing.T) {
	provider := new(CloudflareProvider)
	provider.log = shared.PackageLogger("test", "")

	err := provider.sweepR2Bucket(t.Context(), "bkt")
	if err == nil {
		t.Fatal("expected an error when no R2 client can be built")
	}
}

func teardownKVRecord(name, id string) cfstate.Record {
	return cfstate.Record{
		Kind: "kv", Name: name, ID: id, UpdatedAt: "2026-12-01T00:00:00Z",
		DeletedAt: "", ConfigHash: "", Protected: false, Adopted: false, Jurisdiction: "",
	}
}

func TestTeardownManifestRecord(t *testing.T) {
	protected := teardownKVRecord("keep", "ns-keep")
	protected.Protected = true

	adopted := teardownKVRecord("theirs", "ns-theirs")
	adopted.Adopted = true

	cases := []struct {
		name       string
		status     int
		rec        cfstate.Record
		wantActive bool
		wantFailed int
		wantDelete bool
		wantLive   bool // record remains live (not tombstoned) in survivors.
	}{
		{
			name: "protected is kept", status: 0, rec: protected,
			wantActive: true, wantFailed: 0, wantDelete: false, wantLive: true,
		},
		{
			name: "adopted is tombstoned untouched", status: 0, rec: adopted,
			wantActive: false, wantFailed: 0, wantDelete: false, wantLive: false,
		},
		{
			name: "deleted is tombstoned", status: 0, rec: teardownKVRecord("mine", "ns-mine"),
			wantActive: false, wantFailed: 0, wantDelete: true, wantLive: false,
		},
		{
			name: "already gone is tombstoned", status: http.StatusNotFound, rec: teardownKVRecord("gone", "ns-gone"),
			wantActive: false, wantFailed: 0, wantDelete: true, wantLive: false,
		},
		{
			name: "failure is kept for retry", status: http.StatusInternalServerError,
			rec:        teardownKVRecord("stuck", "ns-stuck"),
			wantActive: true, wantFailed: 1, wantDelete: true, wantLive: true,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			mock := newTeardownMock(testCase.status)
			provider := newTeardownTestProvider(t, mock)
			outcome := teardownOutcome{survivors: cfstate.New(), hasActiveSurvivors: false, failed: nil}

			provider.teardownManifestRecord(t.Context(), &testCase.rec, "2026-12-02T00:00:00Z", &outcome)

			if outcome.hasActiveSurvivors != testCase.wantActive || len(outcome.failed) != testCase.wantFailed {
				t.Errorf("outcome = %+v", outcome)
			}

			if mock.hit("DELETE") != testCase.wantDelete {
				t.Errorf("DELETE sent = %v, want %v (requests=%v)", mock.hit("DELETE"), testCase.wantDelete, mock.requests)
			}

			_, live := outcome.survivors.Get(testCase.rec.Kind, testCase.rec.Name)
			if live != testCase.wantLive {
				t.Errorf("record live in survivors = %v, want %v", live, testCase.wantLive)
			}
		})
	}
}

func TestTeardownProvisionedResources_KeepsFailuresAndRemovesStateWhenClean(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	failing := newTeardownMock(http.StatusInternalServerError)
	provider := newTeardownTestProvider(t, failing)
	provider.apiToken = "test-token"

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	manifest := cfstate.New()
	manifest.SetRecord(new(teardownKVRecord("app-kv", "ns-app")))

	err = cfstate.Save(provider.cfStatePath(), manifest, key)
	if err != nil {
		t.Fatal(err)
	}

	failed := provider.teardownProvisionedResources(t.Context(), new(config.NextDeployConfig))
	if len(failed) != 1 || failed[0] != "kv:app-kv" {
		t.Fatalf("failed = %v, want [kv:app-kv]", failed)
	}

	kept, err := cfstate.Load(provider.cfStatePath(), key)
	if err != nil {
		t.Fatalf("state should still exist after a failed delete: %v", err)
	}

	if _, ok := kept.Get("kv", "app-kv"); !ok {
		t.Fatal("failed record must stay in state for a retry")
	}

	// Re-run against a healthy API: the record is deleted and the state file removed.
	healthy := newTeardownTestProvider(t, newTeardownMock(0))
	healthy.apiToken = "test-token"

	failed = healthy.teardownProvisionedResources(t.Context(), new(config.NextDeployConfig))
	if len(failed) != 0 {
		t.Fatalf("unexpected problems: %v", failed)
	}

	_, statErr := os.Stat(healthy.cfStatePath())
	if !os.IsNotExist(statErr) {
		t.Errorf("state file should be removed after a clean teardown, stat err = %v", statErr)
	}
}

func TestTeardownProvisionedResources_NoTokenOrEmptyState(t *testing.T) {
	provider := newTeardownTestProvider(t, newTeardownMock(0))
	if got := provider.teardownProvisionedResources(t.Context(), new(config.NextDeployConfig)); got != nil {
		t.Errorf("no API token should skip teardown, got %v", got)
	}

	t.Setenv(cfStateKeyEnv, "")
	t.Chdir(t.TempDir())

	provider.apiToken = "test-token"
	if got := provider.teardownProvisionedResources(t.Context(), new(config.NextDeployConfig)); got != nil {
		t.Errorf("no state file should report nothing, got %v", got)
	}
}

func TestRemoveTeardownStateFile(t *testing.T) {
	provider := newTeardownTestProvider(t, newTeardownMock(0))
	dir := t.TempDir()

	if got := provider.removeTeardownStateFile(dir + "/missing.enc"); got != nil {
		t.Errorf("missing file should be fine, got %v", got)
	}

	statePath := dir + "/state.enc"

	err := os.WriteFile(statePath, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if got := provider.removeTeardownStateFile(statePath); got != nil {
		t.Errorf("remove failed: %v", got)
	}

	// A non-empty directory cannot be removed with os.Remove.
	nested := dir + "/nested"

	err = os.MkdirAll(nested+"/child", 0o750)
	if err != nil {
		t.Fatal(err)
	}

	if got := provider.removeTeardownStateFile(nested); len(got) != 1 || got[0] != "resource state file" {
		t.Errorf("want a state-file problem, got %v", got)
	}
}

func TestPersistTeardownState_SavesSurvivors(t *testing.T) {
	t.Setenv(cfStateKeyEnv, "")

	provider := newTeardownTestProvider(t, newTeardownMock(0))
	provider.apiToken = "test-token"

	key, err := provider.cfStateEncryptionKey()
	if err != nil {
		t.Fatal(err)
	}

	statePath := t.TempDir() + "/state.enc"
	outcome := teardownOutcome{survivors: cfstate.New(), hasActiveSurvivors: true, failed: nil}
	outcome.survivors.SetRecord(new(teardownKVRecord("keep", "ns")))

	if got := provider.persistTeardownState(t.Context(), nil, statePath, writeOnlyKeys(key), &outcome); got != nil {
		t.Fatalf("persist: %v", got)
	}

	saved, err := cfstate.Load(statePath, key)
	if err != nil {
		t.Fatalf("load saved state: %v", err)
	}

	if _, ok := saved.Get("kv", "keep"); !ok {
		t.Error("survivor missing from saved state")
	}

	// A regular file where the state directory should be makes Save fail.
	blocker := t.TempDir() + "/blocker"

	err = os.WriteFile(blocker, nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	got := provider.persistTeardownState(t.Context(), nil, blocker+"/state.enc", writeOnlyKeys(key), &outcome)
	if len(got) != 1 || got[0] != "resource state persistence" {
		t.Errorf("want persistence problem for an unwritable path, got %v", got)
	}
}

func TestUnreadableStateProblems(t *testing.T) {
	provider := newTeardownTestProvider(t, newTeardownMock(0))
	dir := t.TempDir()
	statePath := dir + "/cf-state.json.enc"

	if got := provider.unreadableStateProblems(statePath); got != nil {
		t.Errorf("no backups → %v", got)
	}

	err := os.WriteFile(statePath+unreadableStateSuffix+"-1", []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	got := provider.unreadableStateProblems(statePath)
	if len(got) != 1 || !strings.HasPrefix(got[0], "unreadable resource state (") {
		t.Errorf("want one unreadable-state problem, got %v", got)
	}
}

func dnsTeardownConfig(records ...config.CFDNSRecord) *config.NextDeployConfig {
	resources := new(config.CFResources)
	resources.DNS = records

	cloudflareCfg := new(config.CloudflareConfig)
	cloudflareCfg.Resources = resources

	cfg := new(config.NextDeployConfig)
	cfg.Serverless = new(config.ServerlessConfig)
	cfg.Serverless.Cloudflare = cloudflareCfg

	return cfg
}

func TestTeardownDeclaredDNS_SkipsNonProductionAndEmptyConfig(t *testing.T) {
	stub := newCFRouteStub(t)
	provider := newCFRouteStubProvider(t, stub)

	provider.environment = "preview"
	if got := provider.teardownDeclaredDNS(t.Context(), dnsTeardownConfig(dnsDecl("example.com", "www", "A", "1"))); got != nil {
		t.Errorf("preview teardown touched DNS: %v", got)
	}

	provider.environment = "production"
	if got := provider.teardownDeclaredDNS(t.Context(), new(config.NextDeployConfig)); got != nil {
		t.Errorf("no serverless block → %v", got)
	}

	if got := provider.teardownDeclaredDNS(t.Context(), dnsTeardownConfig(dnsDecl("", "www", "A", "1"))); got != nil {
		t.Errorf("incomplete declaration should be skipped, got %v", got)
	}

	if stub.calls(http.MethodGet, "/") != 0 {
		t.Error("skipped teardown made API calls")
	}
}

func TestTeardownDeclaredDNS_DeletesOnlyMatchingRecords(t *testing.T) {
	records := `[` +
		`{"id":"mine","name":"www.example.com","type":"A","content":"1.2.3.4","ttl":1,"proxied":false},` +
		`{"id":"sibling","name":"www.example.com","type":"A","content":"5.6.7.8","ttl":1,"proxied":false}` +
		`]`
	stub := newCFRouteStub(t).
		on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
		on(http.MethodGet, dnsTestRecordsPath, 0, records).
		on(http.MethodDelete, dnsTestRecordsPath+"/mine", 0, `{"id":"mine"}`)
	provider := newCFRouteStubProvider(t, stub)

	failed := provider.teardownDeclaredDNS(t.Context(), dnsTeardownConfig(dnsDecl("example.com", "www", "A", "1.2.3.4")))
	if len(failed) != 0 {
		t.Fatalf("unexpected failures: %v", failed)
	}

	if stub.calls(http.MethodDelete, "/mine") != 1 || stub.calls(http.MethodDelete, "/sibling") != 0 {
		t.Errorf("must delete only the declared record: %+v", stub.requests)
	}
}

func TestTeardownDNSRecord_Failures(t *testing.T) {
	matching := `[{"id":"mine","name":"www.example.com","type":"A","content":"1.2.3.4","ttl":1,"proxied":false}]`

	cases := []struct {
		name  string
		setup func(stub *cfRouteStub)
		want  []string
	}{
		{name: "zone lookup fails", setup: func(*cfRouteStub) {}, want: []string{"dns a/www"}},
		{
			name: "list fails",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult)
			},
			want: []string{"dns A/www.example.com"},
		},
		{
			name: "delete fails",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, matching).
					on(http.MethodDelete, dnsTestRecordsPath+"/mine", http.StatusInternalServerError, "")
			},
			want: []string{"dns A/www.example.com"},
		},
		{
			name: "already deleted is fine",
			setup: func(stub *cfRouteStub) {
				stub.on(http.MethodGet, dnsTestZonesPath, 0, dnsTestZoneResult).
					on(http.MethodGet, dnsTestRecordsPath, 0, matching)
			},
			want: nil,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stub := newCFRouteStub(t)
			testCase.setup(stub)

			provider := newCFRouteStubProvider(t, stub)
			decl := dnsDecl("example.com", "www", "a", "1.2.3.4")

			got := provider.teardownDNSRecord(t.Context(), &decl)
			if strings.Join(got, ",") != strings.Join(testCase.want, ",") {
				t.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
}
